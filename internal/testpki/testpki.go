// Package testpki builds throwaway certificate authorities, leaf certificates
// and CRLs for tests. It mirrors a Puppet CA: leaf certificates carry the
// certname as Subject CommonName and are valid for both client and server
// authentication. Only tests and the load generator (test/load) import it;
// the latter passes a testing.TB that supports only Helper and Fatal.
package testpki

import (
	"crypto"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/mldsa"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"math/big"
	"net"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"
)

var serial atomic.Int64

func nextSerial() *big.Int { return big.NewInt(serial.Add(1)) }

// CA is a certificate authority that can issue certificates and CRLs.
type CA struct {
	Cert *x509.Certificate
	Key  crypto.Signer
}

// Leaf is an issued end-entity certificate.
type Leaf struct {
	Cert    *x509.Certificate
	TLS     tls.Certificate
	CertPEM []byte
	KeyPEM  []byte
}

// Option selects how a CA or leaf is built. The default is an ECDSA P-256 key
// and a certificate that expires after 24 h.
type Option func(*options)

type options struct {
	mldsa    bool
	lifetime time.Duration
}

func apply(opts []Option) options {
	o := options{lifetime: 24 * time.Hour}
	for _, f := range opts {
		f(&o)
	}
	return o
}

// Lifetime makes the CA or leaf expire d from now. It does not carry over to
// what a CA issues, nor to its CRLs, whose next update is CRL's argument.
func Lifetime(d time.Duration) Option { return func(o *options) { o.lifetime = d } }

// MLDSA65 gives the CA or leaf an ML-DSA-65 key. A CA with this key signs the
// certificates and CRLs it issues with ML-DSA-65, whatever key the leaf has.
func MLDSA65() Option { return func(o *options) { o.mldsa = true } }

// newKey returns a fresh private key for o, ECDSA P-256 unless it asks for
// ML-DSA-65.
func newKey(t testing.TB, o options) crypto.Signer {
	t.Helper()
	if o.mldsa {
		k, err := mldsa.GenerateKey(mldsa.MLDSA65())
		if err != nil {
			t.Fatal(err)
		}
		return k
	}
	k, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	return k
}

func create(t testing.TB, tmpl, parent *x509.Certificate, pub crypto.PublicKey, signer crypto.Signer) *x509.Certificate {
	t.Helper()
	der, err := x509.CreateCertificate(rand.Reader, tmpl, parent, pub, signer)
	if err != nil {
		t.Fatal(err)
	}
	c, err := x509.ParseCertificate(der)
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func caTemplate(cn string, lifetime time.Duration) *x509.Certificate {
	return &x509.Certificate{
		SerialNumber:          nextSerial(),
		Subject:               pkix.Name{CommonName: cn},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(lifetime),
		IsCA:                  true,
		BasicConstraintsValid: true,
		KeyUsage:              x509.KeyUsageCertSign | x509.KeyUsageCRLSign,
	}
}

// NewCA returns a self-signed root CA named cn.
func NewCA(t testing.TB, cn string, opts ...Option) *CA {
	t.Helper()
	o := apply(opts)
	k := newKey(t, o)
	tmpl := caTemplate(cn, o.lifetime)
	return &CA{Cert: create(t, tmpl, tmpl, k.Public(), k), Key: k}
}

// Intermediate returns a CA named cn signed by ca.
func (ca *CA) Intermediate(t testing.TB, cn string, opts ...Option) *CA {
	t.Helper()
	o := apply(opts)
	k := newKey(t, o)
	return &CA{Cert: create(t, caTemplate(cn, o.lifetime), ca.Cert, k.Public(), ca.Key), Key: k}
}

// Leaf issues a certificate for certname, valid for client and server
// authentication, with localhost and 127.0.0.1 as alternative names.
func (ca *CA) Leaf(t testing.TB, certname string, opts ...Option) Leaf {
	t.Helper()
	o := apply(opts)
	k := newKey(t, o)
	c := create(t, &x509.Certificate{
		SerialNumber: nextSerial(),
		Subject:      pkix.Name{CommonName: certname},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(o.lifetime),
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth, x509.ExtKeyUsageClientAuth},
		DNSNames:     []string{"localhost"},
		IPAddresses:  []net.IP{net.IPv4(127, 0, 0, 1)},
	}, ca.Cert, k.Public(), ca.Key)
	der, err := x509.MarshalPKCS8PrivateKey(k)
	if err != nil {
		t.Fatal(err)
	}
	l := Leaf{
		Cert:    c,
		CertPEM: pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: c.Raw}),
		KeyPEM:  pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der}),
	}
	if l.TLS, err = tls.X509KeyPair(l.CertPEM, l.KeyPEM); err != nil {
		t.Fatal(err)
	}
	return l
}

// CertPEM returns the CA certificate in PEM form.
func (ca *CA) CertPEM() []byte {
	return pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: ca.Cert.Raw})
}

// CRL returns a PEM CRL signed by ca, valid from thisUpdate to nextUpdate,
// that revokes the given certificates.
func (ca *CA) CRL(t testing.TB, thisUpdate, nextUpdate time.Time, revoked ...*x509.Certificate) []byte {
	t.Helper()
	entries := make([]x509.RevocationListEntry, len(revoked))
	for i, c := range revoked {
		entries[i] = x509.RevocationListEntry{SerialNumber: c.SerialNumber, RevocationTime: thisUpdate}
	}
	der, err := x509.CreateRevocationList(rand.Reader, &x509.RevocationList{
		Number:                    nextSerial(),
		ThisUpdate:                thisUpdate,
		NextUpdate:                nextUpdate,
		RevokedCertificateEntries: entries,
	}, ca.Cert, ca.Key)
	if err != nil {
		t.Fatal(err)
	}
	return pem.EncodeToMemory(&pem.Block{Type: "X509 CRL", Bytes: der})
}

// WriteFile writes data to name under dir and returns the path.
func WriteFile(t testing.TB, dir, name string, data []byte) string {
	t.Helper()
	p := filepath.Join(dir, name)
	if err := os.WriteFile(p, data, 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}
