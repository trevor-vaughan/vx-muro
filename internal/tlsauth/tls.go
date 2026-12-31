// Package tlsauth authenticates and authorizes vx-muro's clients. Every
// connection is mutual TLS against the Puppet CA's trust bundle; the client's
// certname (the leaf certificate's Subject CommonName) must appear in the
// identity map and no certificate in its chain may be revoked by the CA's
// CRL. The identity map's role then decides which paths it may use.
package tlsauth

import (
	"crypto/ecdsa"
	"crypto/ed25519"
	"crypto/elliptic"
	"crypto/fips140"
	"crypto/mldsa"
	"crypto/rsa"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/asn1"
	"encoding/pem"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"slices"
	"strings"
	"sync"

	"github.com/voxpupuli/vx-muro/internal/config"
	"github.com/voxpupuli/vx-muro/internal/metrics"
)

var mldsaSignatures = []x509.SignatureAlgorithm{x509.MLDSA44, x509.MLDSA65, x509.MLDSA87}

// mldsaKeyOIDs are the SubjectPublicKeyInfo algorithms id-ml-dsa-44, -65 and
// -87 (NIST CSOR).
var mldsaKeyOIDs = []asn1.ObjectIdentifier{
	{2, 16, 840, 1, 101, 3, 4, 3, 17},
	{2, 16, 840, 1, 101, 3, 4, 3, 18},
	{2, 16, 840, 1, 101, 3, 4, 3, 19},
}

// isMLDSAKey reports whether c's public key is ML-DSA, by its algorithm OID:
// on FIPS module v1.0.0 crypto/x509 reports ML-DSA as an unknown algorithm
// with a nil key.
func isMLDSAKey(c *x509.Certificate) bool {
	var spki struct {
		Algorithm pkix.AlgorithmIdentifier
		PublicKey asn1.BitString
	}
	if _, err := asn1.Unmarshal(c.RawSubjectPublicKeyInfo, &spki); err != nil {
		return false
	}
	return slices.ContainsFunc(mldsaKeyOIDs, spki.Algorithm.Algorithm.Equal)
}

// keyRefusal returns why this build cannot use c, or "" if it can: ML-DSA on
// FIPS module v1.0.0, which lacks it, or in FIPS 140-3 mode a key that
// crypto/tls's FIPS certificate rule refuses (it accepts RSA of 2048 bits or
// more, ECDSA P-256, P-384 and P-521, Ed25519 and ML-DSA). Go would refuse
// such a key only at the first handshake.
func keyRefusal(c *x509.Certificate) string {
	if fips140.Version() == "v1.0.0" && (isMLDSAKey(c) || slices.Contains(mldsaSignatures, c.SignatureAlgorithm)) {
		return "uses ML-DSA, which the FIPS 140-3 Go Cryptographic Module v1.0.0 lacks"
	}
	if !fips140.Enabled() {
		return ""
	}
	const notApproved = ", which FIPS 140-3 mode does not approve (RSA of 2048 bits or more, ECDSA P-256, P-384 or P-521, Ed25519 and ML-DSA are)"
	switch k := c.PublicKey.(type) {
	case *rsa.PublicKey:
		if k.N.BitLen() < 2048 {
			return fmt.Sprintf("has an RSA-%d key%s", k.N.BitLen(), notApproved)
		}
	case *ecdsa.PublicKey:
		if k.Curve != elliptic.P256() && k.Curve != elliptic.P384() && k.Curve != elliptic.P521() {
			return fmt.Sprintf("has an ECDSA %s key%s", k.Curve.Params().Name, notApproved)
		}
	case ed25519.PublicKey, *mldsa.PublicKey:
	default:
		return fmt.Sprintf("has a %s key%s", c.PublicKeyAlgorithm, notApproved)
	}
	return ""
}

// readCertificates parses every PEM certificate in path; what names the file
// in errors.
func readCertificates(what, path string) ([]*x509.Certificate, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", what, err)
	}
	var certs []*x509.Certificate
	for rest := data; ; {
		var block *pem.Block
		block, rest = pem.Decode(rest)
		if block == nil {
			break
		}
		if block.Type != "CERTIFICATE" {
			continue
		}
		c, err := x509.ParseCertificate(block.Bytes)
		if err != nil {
			return nil, fmt.Errorf("%s %s: %w", what, path, err)
		}
		certs = append(certs, c)
	}
	if len(certs) == 0 {
		return nil, fmt.Errorf("%s %s holds no PEM certificate", what, path)
	}
	return certs, nil
}

// LoadTrustBundle reads every certificate from a PEM file such as Puppet's
// localcacert, which holds the CA chain, refusing any keyRefusal names.
func LoadTrustBundle(path string) ([]*x509.Certificate, error) {
	certs, err := readCertificates("trust bundle", path)
	if err != nil {
		return nil, err
	}
	for _, c := range certs {
		if r := keyRefusal(c); r != "" {
			return nil, fmt.Errorf("trust bundle %s: certificate %q %s", path, c.Subject.CommonName, r)
		}
	}
	return certs, nil
}

// ExposedKey returns the mode of the private key file at path, following
// symlinks, and whether users other than its owner and group can access it.
// Group access is not reported: systemd credentials and Kubernetes fsGroup
// use it. A file that cannot be examined is not reported; loading it is.
func ExposedKey(path string) (mode os.FileMode, exposed bool) {
	fi, err := os.Stat(path)
	if err != nil {
		return 0, false
	}
	mode = fi.Mode().Perm()
	return mode, mode&0o007 != 0
}

// ServerConfig returns the listener's TLS configuration: the service
// certificate, client certificates required and verified against the trust
// bundle crl was built with, offering tls_groups from tls_min_version up,
// then refused unless the certname is in the
// identity map and no certificate in the chain is revoked by crl.
// VerifyConnection also runs on session resumption, so a resumed session is
// checked against the current CRL. A nil crl is an error: there is no
// configuration without revocation checks, and so is an ML-DSA service
// certificate with tls_min_version below 1.3 or a service certificate whose
// key keyRefusal names. Every handshake, refused or not, is counted in
// m.TLSHandshakes by version and group. It sets m.ServerCertificateExpiry.
func ServerConfig(cfg config.Config, crl *CRLStore, m *metrics.Metrics) (*tls.Config, error) {
	if crl == nil {
		return nil, errors.New("no CRL store: client certificates cannot be checked for revocation")
	}
	// Checked before the key pair loads: FIPS module v1.0.0 cannot load an
	// ML-DSA key, and its error would not say why.
	chain, err := readCertificates("service certificate", cfg.Cert)
	if err != nil {
		return nil, err
	}
	if r := keyRefusal(chain[0]); r != "" {
		return nil, fmt.Errorf("service certificate %s %s", cfg.Cert, r)
	}
	cert, err := tls.LoadX509KeyPair(cfg.Cert, cfg.Key)
	if err != nil {
		return nil, fmt.Errorf("service certificate %s: %w", cfg.Cert, err)
	}
	// ML-DSA has no TLS 1.2 signature scheme, so a TLS 1.2 client would
	// fail the handshake after connecting; refuse at start instead.
	if _, ok := cert.Leaf.PublicKey.(*mldsa.PublicKey); ok && cfg.TLSMinVersion < tls.VersionTLS13 {
		return nil, fmt.Errorf("service certificate %s is ML-DSA, which needs tls_min_version 1.3", cfg.Cert)
	}
	m.ServerCertificateExpiry.Set(float64(cert.Leaf.NotAfter.Unix()))
	pool := x509.NewCertPool()
	for _, c := range crl.trust {
		pool.AddCert(c)
	}
	idmap := cfg.IdentityMap
	return &tls.Config{
		Certificates: []tls.Certificate{cert},
		ClientAuth:   tls.RequireAndVerifyClientCert,
		ClientCAs:    pool,
		MinVersion:   cfg.TLSMinVersion,
		// Go ignores the order and prefers the post-quantum hybrids.
		CurvePreferences: cfg.TLSGroups,
		VerifyConnection: func(cs tls.ConnectionState) error {
			m.TLSHandshakes.WithLabelValues(strings.TrimPrefix(tls.VersionName(cs.Version), "TLS "),
				config.TLSGroupName(cs.CurveID)).Inc()
			if len(cs.PeerCertificates) == 0 {
				return fmt.Errorf("no client certificate")
			}
			name := cs.PeerCertificates[0].Subject.CommonName
			// An empty name must never match the map, whatever built it.
			if name == "" {
				return errors.New("client certificate has no CN, so it has no certname")
			}
			if _, ok := idmap[name]; !ok {
				return fmt.Errorf("certificate %q is not in identity_map", name)
			}
			return checkChains(crl, cs.VerifiedChains)
		},
	}, nil
}

// ConnTracker follows the server's live connections so they can be checked
// again after the CRL changes. Install ConnState as http.Server.ConnState.
//
// The server must set at least one of ReadHeaderTimeout, ReadTimeout and
// WriteTimeout to a positive value: net/http sets each TLS handshake's
// deadline to the smallest positive one of the three, and with none positive
// a handshake has no deadline, so Revalidate can wait on a stalled client
// forever.
type ConnTracker struct {
	log   *slog.Logger
	mu    sync.Mutex
	conns map[net.Conn]bool // true once the server has seen a request on it
}

// NewConnTracker returns an empty tracker.
func NewConnTracker(log *slog.Logger) *ConnTracker {
	return &ConnTracker{log: log, conns: map[net.Conn]bool{}}
}

// ConnState records connection state changes; use it as http.Server.ConnState.
func (t *ConnTracker) ConnState(c net.Conn, s http.ConnState) {
	t.mu.Lock()
	defer t.mu.Unlock()
	switch s {
	case http.StateNew:
		t.conns[c] = false
	case http.StateActive, http.StateIdle:
		if _, ok := t.conns[c]; ok {
			t.conns[c] = true
		}
	case http.StateClosed, http.StateHijacked:
		delete(t.conns, c)
	}
}

// Revalidate closes every live connection whose peer chain is now revoked,
// or no longer covered by a loaded CRL, and returns once all are checked.
// Connections that have carried a request finished their handshake, so they
// are checked at once. Others may still be handshaking, and reading their
// state waits for the handshake to end, so they are checked concurrently;
// the wait is bounded by the server's handshake deadline, the smallest
// positive one of its ReadHeaderTimeout, ReadTimeout and WriteTimeout.
func (t *ConnTracker) Revalidate(crl *CRLStore) {
	t.mu.Lock()
	snapshot := make(map[net.Conn]bool, len(t.conns))
	for c, active := range t.conns {
		snapshot[c] = active
	}
	t.mu.Unlock()
	var wg sync.WaitGroup
	for c, active := range snapshot {
		if active {
			t.check(crl, c)
		} else {
			wg.Go(func() { t.check(crl, c) })
		}
	}
	wg.Wait()
}

func (t *ConnTracker) check(crl *CRLStore, c net.Conn) {
	tc, ok := c.(*tls.Conn)
	if !ok {
		t.log.Warn("closing a connection that is not TLS", "remote", c.RemoteAddr().String())
		_ = c.Close()
		return
	}
	cs := tc.ConnectionState()
	if !cs.HandshakeComplete {
		// The handshake failed (the server closes the connection) or has
		// not started. One that starts later runs VerifyConnection against
		// the new set, which is stored before Revalidate is called.
		return
	}
	if err := checkChains(crl, cs.VerifiedChains); err != nil {
		t.log.Warn("closing live connection after CRL refresh", "certname", cs.PeerCertificates[0].Subject.CommonName,
			"remote", c.RemoteAddr().String(), "err", err)
		// Close the transport directly: a TLS close_notify could block behind
		// a write in progress.
		_ = tc.NetConn().Close()
	}
}
