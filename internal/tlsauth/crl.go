package tlsauth

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/asn1"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math/big"
	"net/http"
	"net/url"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/voxpupuli/vx-muro/internal/config"
	"github.com/voxpupuli/vx-muro/internal/metrics"
)

// maxCRLBytes bounds a CRL download or file. Puppet CRLs grow by a few dozen
// bytes per revoked certificate, so this is far beyond any real CA.
const maxCRLBytes = 64 << 20

// fetchTimeout bounds one HTTPS CRL fetch.
const fetchTimeout = 30 * time.Second

// issuerID identifies a CA by subject and key: a re-keyed CA keeps its
// subject, and each key signs its own CRL and certificates.
type issuerID struct {
	subject string // raw DER subject
	keyID   string // Subject Key Identifier; empty if the CA has none
}

func issuerIDOf(ca *x509.Certificate) issuerID {
	return issuerID{subject: string(ca.RawSubject), keyID: string(ca.SubjectKeyId)}
}

// issuerName names ca in messages: its subject, and its key identifier
// when it has one, since two CAs may share a subject.
func issuerName(ca *x509.Certificate) string {
	if len(ca.SubjectKeyId) == 0 {
		return ca.Subject.String()
	}
	return fmt.Sprintf("%s (key id %x)", ca.Subject, ca.SubjectKeyId)
}

// issuerCRL is the loaded CRL of one issuer.
type issuerCRL struct {
	name       string              // issuer, for messages (issuerName)
	number     *big.Int            // CRL number; nil if the CRL has none
	thisUpdate time.Time           // when the CA issued it
	nextUpdate time.Time           // when the CA will issue the next; may be zero
	serials    map[string]struct{} // revoked serial numbers, in decimal
}

// olderThan reports whether c was issued strictly before o: by CRL number
// when both have one, else by ThisUpdate.
func (c issuerCRL) olderThan(o issuerCRL) bool {
	if c.number != nil && o.number != nil {
		return c.number.Cmp(o.number) < 0
	}
	return c.thisUpdate.Before(o.thisUpdate)
}

// crlSet is one verified load of the CRL source: one CRL per issuer.
type crlSet struct {
	// byIssuer maps the identity of the CA that signed each CRL to it.
	byIssuer map[issuerID]issuerCRL
	// oldestThisUpdate and earliestNextUpdate drive the age and stale gauges.
	// earliestNextUpdate is zero when no CRL names a next update.
	oldestThisUpdate, earliestNextUpdate time.Time
}

// CRLStore holds the CA's certificate revocation lists. It answers
// revocation checks from the last set that loaded and verified, and refuses
// to answer at all until one has.
type CRLStore struct {
	source  string
	shown   string // source as logs and errors show it (config.RedactURL)
	refresh time.Duration
	trust   []*x509.Certificate
	client  *http.Client // nil for a file source
	m       *metrics.Metrics
	log     *slog.Logger
	set     atomic.Pointer[crlSet]
	// refreshMu serializes refreshSet, so checkSuccessor compares against the
	// set it replaces, and guards marks.
	refreshMu sync.Mutex
	marks     crlMarks
}

// NewCRLStore returns a store reading source, a file path or an https://
// URL, every refresh interval. CRL signatures are verified against trust,
// which also verifies the HTTPS server; an HTTPS fetch offers the key
// exchange groups and accepts TLS from minVersion up (tls_groups and
// tls_min_version), but never below 1.2: a lower minimum is for legacy
// listener clients, and Puppet servers speak 1.2 or later. The newest CRL
// accepted from each issuer is remembered in the file marksPath, which is
// read here and must be missing or valid; "" keeps no file. No CRL is loaded
// until Refresh.
func NewCRLStore(source string, refresh time.Duration, marksPath string, trust []*x509.Certificate, groups []tls.CurveID, minVersion uint16, m *metrics.Metrics, log *slog.Logger) (*CRLStore, error) {
	s := &CRLStore{source: source, shown: config.RedactURL(source), refresh: refresh, trust: trust, m: m, log: log}
	if source == "" {
		return nil, errors.New("crl_source is empty")
	}
	// CRLs are kept per issuer identity, so two CAs with different keys
	// sharing one (same subject and same Subject Key Identifier, or neither
	// has one) would share a CRL.
	seen := map[issuerID]*x509.Certificate{}
	for _, c := range trust {
		id := issuerIDOf(c)
		if o, ok := seen[id]; ok && !bytes.Equal(o.RawSubjectPublicKeyInfo, c.RawSubjectPublicKeyInfo) {
			return nil, fmt.Errorf("trust bundle holds two CAs named %q with different keys and the same Subject Key Identifier (or neither has one), so their CRLs cannot be told apart", c.Subject.String())
		}
		seen[id] = c
	}
	if strings.Contains(source, "://") {
		u, err := url.Parse(source)
		if err != nil {
			// url.Parse's error quotes the raw source, so it is not wrapped.
			return nil, fmt.Errorf("crl_source %s is not a valid URL", s.shown)
		}
		if u.Scheme != "https" {
			return nil, fmt.Errorf("crl_source %s: scheme %q is not supported (use a file path or https://)", s.shown, u.Scheme)
		}
		pool := x509.NewCertPool()
		for _, c := range trust {
			pool.AddCert(c)
		}
		s.client = &http.Client{
			Timeout:   fetchTimeout,
			Transport: &http.Transport{TLSClientConfig: &tls.Config{RootCAs: pool, MinVersion: max(minVersion, tls.VersionTLS12), CurvePreferences: groups}},
			CheckRedirect: func(req *http.Request, via []*http.Request) error {
				if req.URL.Scheme != "https" {
					// Scheme and host only: the target's userinfo, path,
					// query and fragment may carry credentials.
					return fmt.Errorf("refusing CRL redirect to %s://%s: not https", req.URL.Scheme, req.URL.Host)
				}
				if len(via) >= 10 {
					return errors.New("stopped after 10 CRL redirects")
				}
				return nil
			},
		}
	}
	marks, err := readMarks(marksPath)
	if err != nil {
		return nil, err
	}
	s.marks = marks
	return s, nil
}

// Refresh loads the source and, if every CRL in it parses, is signed by a CA
// in the trust bundle and has no critical extension left unprocessed
// (unprocessedCritical), replaces the set in use. A new set that drops an
// issuer the current set has, or holds a CRL older than the newest one ever
// accepted from its issuer, is refused: a file caught mid-rewrite or a
// replayed CRL must not lift revocations. On failure the previous set stays in
// use and the failure counter rises; on success the last-success timestamp is
// set. Either way it updates the age and stale gauges, and then saves the
// marks (saveMarks).
func (s *CRLStore) Refresh(ctx context.Context) error {
	err := s.refreshSet(ctx)
	s.saveMarks()
	return err
}

// refreshSet is Refresh without saving the marks.
func (s *CRLStore) refreshSet(ctx context.Context) error {
	s.refreshMu.Lock()
	defer s.refreshMu.Unlock()
	set, err := s.load(ctx)
	if err == nil {
		err = checkSuccessor(s.set.Load(), set)
	}
	if err == nil {
		err = s.marks.check(set)
	}
	if err == nil {
		s.set.Store(set)
		s.marks.advance(set)
	}
	s.updateGauges()
	if err != nil {
		s.m.CRLRefreshFailures.Inc()
		return fmt.Errorf("%s: %w", s.shown, err)
	}
	s.m.CRLLastRefreshSuccess.SetToCurrentTime()
	return nil
}

// saveMarks saves marks not saved yet. A failure is logged at WARN and tried
// again at the next refresh: the new set is in use already, and refusing it
// would hold up its revocations.
func (s *CRLStore) saveMarks() {
	s.refreshMu.Lock()
	defer s.refreshMu.Unlock()
	if err := s.marks.save(); err != nil {
		s.log.Warn("CRL rollback protection not saved; trying again at the next refresh", "path", s.marks.path, "err", err)
	}
}

// checkSuccessor refuses next if it drops an issuer cur has or holds an
// older CRL than cur for any issuer. cur is nil before the first load.
func checkSuccessor(cur, next *crlSet) error {
	if cur == nil {
		return nil
	}
	for issuer, c := range cur.byIssuer {
		n, ok := next.byIssuer[issuer]
		if !ok {
			return fmt.Errorf("new CRL set has no CRL for issuer %q, which the loaded set has", c.name)
		}
		if n.olderThan(c) {
			return fmt.Errorf("CRL for issuer %q is older than the loaded one", c.name)
		}
	}
	return nil
}

func (s *CRLStore) updateGauges() {
	set := s.set.Load()
	if set == nil {
		return
	}
	now := time.Now()
	s.m.CRLAge.Set(now.Sub(set.oldestThisUpdate).Seconds())
	if !set.earliestNextUpdate.IsZero() && now.After(set.earliestNextUpdate) {
		s.m.CRLStale.Set(1)
		s.log.Warn("CRL is past its next update; still enforcing it", "source", s.shown, "next_update", set.earliestNextUpdate)
	} else {
		s.m.CRLStale.Set(0)
	}
}

// Run refreshes the store every refresh interval until ctx is done. After
// each successful refresh it calls onRefresh, if not nil, so live
// connections can be checked against the new set; the marks are saved after
// that, so a slow disk does not hold it up. Failures are logged at WARN; the
// previous set stays in use.
func (s *CRLStore) Run(ctx context.Context, onRefresh func()) {
	t := time.NewTicker(s.refresh)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
		if err := s.refreshSet(ctx); err != nil {
			s.log.Warn("CRL refresh failed; keeping the last good CRL", "source", s.shown, "err", err)
		} else if onRefresh != nil {
			onRefresh()
		}
		s.saveMarks()
	}
}

// Revoked reports whether cert is revoked by the CRL of issuer, the CA
// certificate that verified it. It returns an error, which callers must
// treat as refusal, when no CRL has loaded or none was loaded for issuer.
func (s *CRLStore) Revoked(cert, issuer *x509.Certificate) (bool, error) {
	set := s.set.Load()
	if set == nil {
		return false, errors.New("no CRL has been loaded")
	}
	c, ok := set.byIssuer[issuerIDOf(issuer)]
	if !ok {
		return false, fmt.Errorf("no CRL loaded for issuer %q", issuerName(issuer))
	}
	_, revoked := c.serials[cert.SerialNumber.String()]
	return revoked, nil
}

func (s *CRLStore) read(ctx context.Context) ([]byte, error) {
	if s.client == nil {
		f, err := os.Open(s.source)
		if err != nil {
			return nil, err
		}
		defer func() { _ = f.Close() }() // read-only: nothing to flush
		return readLimited(f)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, s.source, nil)
	if err != nil {
		return nil, err
	}
	resp, err := s.client.Do(req)
	if err != nil {
		// *url.Error quotes the URL with only the password hidden.
		var ue *url.Error
		if errors.As(err, &ue) {
			err = ue.Err
		}
		// Where part of a userinfo was read as the host, the dial or
		// certificate error names it.
		if s.shown == config.HiddenURL {
			return nil, fmt.Errorf("GET %s: request failed (cause withheld: it may quote the URL's credentials)", s.shown)
		}
		return nil, fmt.Errorf("GET %s: %w", s.shown, err)
	}
	defer func() { _ = resp.Body.Close() }() // read-only: nothing to flush
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("GET %s: %s", s.shown, resp.Status)
	}
	return readLimited(resp.Body)
}

func readLimited(r io.Reader) ([]byte, error) {
	b, err := io.ReadAll(io.LimitReader(r, maxCRLBytes+1))
	if err != nil {
		return nil, err
	}
	if len(b) > maxCRLBytes {
		return nil, fmt.Errorf("CRL is larger than %d bytes", maxCRLBytes)
	}
	return b, nil
}

func (s *CRLStore) load(ctx context.Context) (*crlSet, error) {
	data, err := s.read(ctx)
	if err != nil {
		return nil, fmt.Errorf("read: %w", err)
	}
	set := &crlSet{byIssuer: map[issuerID]issuerCRL{}}
	rest := data
	blocks := 0
	for {
		var block *pem.Block
		block, rest = pem.Decode(rest)
		if block == nil {
			break
		}
		if block.Type != "X509 CRL" {
			return nil, fmt.Errorf("unexpected PEM block %q", block.Type)
		}
		blocks++
		crl, err := x509.ParseRevocationList(block.Bytes)
		if err != nil {
			return nil, err
		}
		ca, err := s.issuerOf(crl)
		if err != nil {
			return nil, err
		}
		if err := unprocessedCritical(crl); err != nil {
			return nil, err
		}
		id := issuerIDOf(ca)
		c := issuerCRL{name: issuerName(ca), number: crl.Number, thisUpdate: crl.ThisUpdate, nextUpdate: crl.NextUpdate,
			serials: make(map[string]struct{}, len(crl.RevokedCertificateEntries))}
		for _, e := range crl.RevokedCertificateEntries {
			c.serials[e.SerialNumber.String()] = struct{}{}
		}
		if old, ok := set.byIssuer[id]; !ok || old.olderThan(c) {
			set.byIssuer[id] = c
		}
	}
	// A partial last block (a file read mid-rewrite) does not decode; refuse
	// it rather than load the blocks before it.
	if len(bytes.TrimSpace(rest)) != 0 {
		return nil, fmt.Errorf("%d bytes after the last complete PEM X509 CRL", len(bytes.TrimSpace(rest)))
	}
	// pem.Decode passes over a block it cannot read (bad base64, a wrong or
	// missing BEGIN or END line, an indented BEGIN) and returns the next one,
	// so every boundary in the file must belong to a block that decoded.
	if begin, end := bytes.Count(data, []byte("-----BEGIN")), bytes.Count(data, []byte("-----END")); begin > blocks || end > blocks {
		return nil, fmt.Errorf("damaged PEM block: %d BEGIN and %d END boundaries, but %d blocks decode", begin, end, blocks)
	}
	if len(set.byIssuer) == 0 {
		return nil, errors.New("no PEM X509 CRL")
	}
	for _, c := range set.byIssuer {
		if set.oldestThisUpdate.IsZero() || c.thisUpdate.Before(set.oldestThisUpdate) {
			set.oldestThisUpdate = c.thisUpdate
		}
		if !c.nextUpdate.IsZero() && (set.earliestNextUpdate.IsZero() || c.nextUpdate.Before(set.earliestNextUpdate)) {
			set.earliestNextUpdate = c.nextUpdate
		}
	}
	return set, nil
}

// The CRL extensions load processes, through x509.ParseRevocationList:
// signer matches the Authority Key Identifier, olderThan the CRL number.
var (
	oidAuthorityKeyID = asn1.ObjectIdentifier{2, 5, 29, 35}
	oidCRLNumber      = asn1.ObjectIdentifier{2, 5, 29, 20}
)

// unprocessedCritical returns an error naming the first critical extension
// of crl or of one of its entries that load does not process, if any. Such a
// CRL may list only some of the issuer's revocations (a delta CRL, or one
// partitioned by an Issuing Distribution Point) or those of another issuer,
// and RFC 5280 (5.2, 5.3) forbids relying on it.
func unprocessedCritical(crl *x509.RevocationList) error {
	for _, e := range crl.Extensions {
		if e.Critical && !e.Id.Equal(oidAuthorityKeyID) && !e.Id.Equal(oidCRLNumber) {
			return fmt.Errorf("CRL from %q has the critical extension %s, which vx-muro does not support (delta and partitioned CRLs are refused)", crl.Issuer.String(), e.Id)
		}
	}
	for _, r := range crl.RevokedCertificateEntries {
		for _, e := range r.Extensions {
			if e.Critical {
				return fmt.Errorf("CRL from %q has the critical extension %s on the entry for serial %s, which vx-muro does not support", crl.Issuer.String(), e.Id, r.SerialNumber)
			}
		}
	}
	return nil
}

// signer returns the trust-bundle CA that signed a CRL or certificate with
// issuer rawIssuer and Authority Key Identifier aki: its subject is
// rawIssuer, its Subject Key Identifier is aki when aki is set, and
// checkSignature accepts it. ok is false when no CA qualifies; err is set
// when CAs of more than one identity do.
func (s *CRLStore) signer(rawIssuer, aki []byte, checkSignature func(*x509.Certificate) error) (ca *x509.Certificate, ok bool, err error) {
	for _, c := range s.trust {
		if !bytes.Equal(c.RawSubject, rawIssuer) {
			continue
		}
		if len(aki) != 0 && !bytes.Equal(aki, c.SubjectKeyId) {
			continue
		}
		if checkSignature(c) != nil {
			continue
		}
		if ca != nil && issuerIDOf(ca) != issuerIDOf(c) {
			return nil, false, errors.New("verifies against more than one CA in the trust bundle")
		}
		ca = c
	}
	return ca, ca != nil, nil
}

// issuerOf returns the trust-bundle CA that signed crl.
func (s *CRLStore) issuerOf(crl *x509.RevocationList) (*x509.Certificate, error) {
	ca, ok, err := s.signer(crl.RawIssuer, crl.AuthorityKeyId, crl.CheckSignatureFrom)
	if err != nil {
		return nil, fmt.Errorf("CRL from %q %w", crl.Issuer.String(), err)
	}
	if !ok {
		return nil, fmt.Errorf("CRL from %q is not signed by a CA in the trust bundle", crl.Issuer.String())
	}
	return ca, nil
}

// checkChains refuses a connection unless every verified chain is free of
// revoked certificates. Every certificate except a self-signed trust anchor
// at the end of the chain is checked against the CRL of the CA that signed
// it: the next certificate in the chain, or for a trust anchor that is not
// self-signed (Go ends a chain at the first trusted CA, often an
// intermediate) its signer in the trust bundle. A missing CRL for any
// issuer in the chain refuses the connection.
func checkChains(crl *CRLStore, chains [][]*x509.Certificate) error {
	if len(chains) == 0 {
		return errors.New("no verified certificate chain")
	}
	for _, chain := range chains {
		for i, c := range chain {
			var issuer *x509.Certificate
			if i < len(chain)-1 {
				issuer = chain[i+1]
			} else {
				// A link certificate (old key signing the new under one
				// name) has issuer equal to subject but is not self-signed.
				if bytes.Equal(c.RawIssuer, c.RawSubject) && c.CheckSignatureFrom(c) == nil {
					break
				}
				ca, ok, err := crl.signer(c.RawIssuer, c.AuthorityKeyId, c.CheckSignatureFrom)
				if err != nil {
					return fmt.Errorf("issuer of certificate %q %w", c.Subject.String(), err)
				}
				if !ok {
					return fmt.Errorf("certificate %q has no issuer in the trust bundle, so no CRL covers it", c.Subject.String())
				}
				issuer = ca
			}
			revoked, err := crl.Revoked(c, issuer)
			if err != nil {
				return err
			}
			if revoked {
				return fmt.Errorf("certificate %q (serial %s) is revoked", c.Subject.CommonName, c.SerialNumber)
			}
		}
	}
	return nil
}
