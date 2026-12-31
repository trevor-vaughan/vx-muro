// Package setup obtains vx-muro's own certificate from the Puppet CA and
// prints the Puppet-side configuration that points the stock terminus at it.
package setup

import (
	"context"
	"crypto"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/rsa"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"github.com/voxpupuli/vx-muro/internal/config"
	"github.com/voxpupuli/vx-muro/internal/tlsauth"
)

// Exit codes returned by Run.
const (
	ExitOK          = 0
	ExitError       = 1
	ExitSANRefused  = 2
	ExitEdgesOff    = 3
	ExitNotSigned   = 4
	maxCAResponse   = 1 << 20
	sanRefusedMatch = "which are disallowed" // openvox-server 8.19.0's words; suite 03-negative asserts them and exit 2
)

// Options is everything Run needs; the caller resolves defaults.
type Options struct {
	CAURL         string        // base URL of the Puppet CA, e.g. https://puppet:8140
	CACert        string        // PEM bundle the CA's TLS certificate is verified against
	Certname      string        // certificate name to request
	CertPath      string        // where the signed certificate is written (0644)
	KeyPath       string        // where the private key lives (0600)
	PuppetDBConf  string        // existing puppetdb.conf to check for include_catalog_edges
	ListenPort    string        // port printed in server_urls
	Wait          time.Duration // how long to poll for the signed certificate
	PollInterval  time.Duration // delay between polls
	TLSGroups     []tls.CurveID // key exchange groups the CA client offers (tls_groups)
	TLSMinVersion uint16        // lowest TLS version the CA client accepts (tls_min_version), never below 1.2
	HTTPTransport http.RoundTripper
	WriteConfig   string // when set, write ConfigYAML here (0600) on success unless the file exists
	ConfigYAML    []byte // the service configuration to write, as config.Render produces it
}

// ErrConfigNotRegular is returned by WriteConfig when the target is a
// directory, FIFO, socket or device rather than a file.
var ErrConfigNotRegular = errors.New("configuration path exists and is not a regular file")

// ErrConfigSymlink is returned by WriteConfig when the target is a symlink.
var ErrConfigSymlink = errors.New("refusing to write the configuration through a symlink")

var (
	validCertname = regexp.MustCompile(`\A[-a-z0-9]([-.a-z0-9]*[-a-z0-9])?\z`)
	edgesOffLine  = regexp.MustCompile(`(?i)^include_catalog_edges\s*=\s*false$`)
)

// edgesDisabled reports whether the [main] section of an ini file sets
// include_catalog_edges = false. Trailing # and ; comments are ignored.
func edgesDisabled(conf []byte) bool {
	inMain := false
	for _, line := range strings.Split(string(conf), "\n") {
		if i := strings.IndexAny(line, "#;"); i >= 0 {
			line = line[:i]
		}
		line = strings.TrimSpace(line)
		if strings.HasPrefix(line, "[") && strings.HasSuffix(line, "]") {
			inMain = strings.TrimSpace(line[1:len(line)-1]) == "main"
			continue
		}
		if inMain && edgesOffLine.MatchString(line) {
			return true
		}
	}
	return false
}

// Run performs setup and returns a process exit code. Diagnostics go to
// stderr, best effort: a failed stderr write is not reported anywhere; the
// configuration to apply goes to stdout, whose write error is returned as
// ExitError.
func Run(ctx context.Context, o Options, stdout, stderr io.Writer) int {
	if !validCertname.MatchString(o.Certname) {
		_, _ = fmt.Fprintf(stderr, "error: invalid certname %q: lowercase letters, digits, - and . only, and not starting or ending with . (so . and .. are refused)\n", o.Certname)
		return ExitError
	}
	if conf, err := os.ReadFile(o.PuppetDBConf); err == nil {
		if edgesDisabled(conf) {
			_, _ = fmt.Fprintf(stderr, "error: %s sets include_catalog_edges = false; vx-muro needs catalog edges. Remove the setting or set it to true.\n", o.PuppetDBConf)
			return ExitEdgesOff
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		_, _ = fmt.Fprintf(stderr, "error: reading %s: %v\n", o.PuppetDBConf, err)
		return ExitError
	}

	code, err := ensureCert(ctx, o, stderr)
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "error: %v\n", err)
	}
	if code != ExitOK {
		return code
	}
	if o.WriteConfig != "" {
		written, err := WriteConfig(o.WriteConfig, o.ConfigYAML)
		if err != nil {
			_, _ = fmt.Fprintf(stderr, "error: %v\n", err)
			return ExitError
		}
		if written {
			_, _ = fmt.Fprintf(stderr, "wrote configuration %s\n", o.WriteConfig)
		} else {
			_, _ = fmt.Fprintf(stderr, "configuration %s exists; not overwritten\n", o.WriteConfig)
		}
	}
	if err := printConfig(stdout, filepath.Dir(o.PuppetDBConf), o.ListenPort); err != nil {
		_, _ = fmt.Fprintf(stderr, "error: writing configuration: %v\n", err)
		return ExitError
	}
	return ExitOK
}

// ensureCert leaves a matching key and certificate at the configured paths.
// Anything already at o.CertPath is used or refused, never replaced: a wrong
// --cert may name another service's certificate.
func ensureCert(ctx context.Context, o Options, stderr io.Writer) (int, error) {
	key, err := loadKey(o.KeyPath)
	if err != nil {
		return ExitError, err
	}
	if key != nil {
		if mode, exposed := tlsauth.ExposedKey(o.KeyPath); exposed {
			_, _ = fmt.Fprintf(stderr, "warning: private key %s is mode %04o, accessible to other users; run: chmod 0600 %s\n", o.KeyPath, mode, o.KeyPath)
		}
	}
	// Lstat, so that a symlink to nothing counts as something there.
	if _, err := os.Lstat(o.CertPath); !errors.Is(err, os.ErrNotExist) {
		cert, err := loadCert(o.CertPath)
		var why string
		switch {
		case err != nil:
			why = fmt.Sprintf("cannot be read as a certificate (%v), so it is not known to be for the key %s", err, o.KeyPath)
		case key == nil:
			why = fmt.Sprintf("has no private key: there is no key at %s", o.KeyPath)
		case !matches(cert.PublicKey, key):
			why = fmt.Sprintf("is not for the key %s", o.KeyPath)
		default:
			_, _ = fmt.Fprintf(stderr, "certificate %s already matches key %s; nothing to request\n", o.CertPath, o.KeyPath)
			// Warn only: a hand-copied pair that works today must not start being refused.
			const warning = "warning: certificate %s: %v; Puppet's connections to vx-muro can fail\n"
			if pool, err := loadPool(o.CACert); err != nil {
				_, _ = fmt.Fprintf(stderr, warning, o.CertPath, err)
			} else if err := checkCert(cert, o.Certname, pool); err != nil {
				_, _ = fmt.Fprintf(stderr, warning+"To replace it, make sure the CA's ca.conf sets `allow-subject-alt-names: true` (if not, the CA refuses the new one; restart puppetserver after changing it), then run on the CA host:\n"+
					"  puppetserver ca clean --certname %s\n"+
					"then remove %s, re-run `vx-muro setup` and restart vx-muro.\n"+
					"Once the certificate is signed, set allow-subject-alt-names back to false and restart puppetserver again.\n", o.CertPath, err, o.Certname, o.CertPath)
			}
			return ExitOK, nil
		}
		return ExitError, fmt.Errorf("certificate %s %s. Nothing was changed.\n"+
			"If --cert or --key names the wrong file, correct it. To request a new certificate instead, remove %s and re-run `vx-muro setup`; "+
			"if the CA already signed one for another key, first run on the CA host:\n  puppetserver ca clean --certname %s", o.CertPath, why, o.CertPath, o.Certname)
	}
	if key != nil {
		// The run that wrote the key may have failed to sync its directory.
		// writeDurable writes nothing into a directory it cannot open, so one
		// that refuses that holds no key of ours to sync.
		if err := syncDir(filepath.Dir(o.KeyPath)); err != nil && !errors.Is(err, fs.ErrPermission) {
			return ExitError, err
		}
	} else {
		if key, err = ecdsa.GenerateKey(elliptic.P256(), rand.Reader); err != nil {
			return ExitError, err
		}
		der, err := x509.MarshalPKCS8PrivateKey(key)
		if err != nil {
			return ExitError, err
		}
		// Linked like the certificate below: a key that appeared meanwhile,
		// or a symlink to nothing, is not replaced.
		if err := writeDurable(o.KeyPath, pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der}), 0o600, func(tmp string) error { return os.Link(tmp, o.KeyPath) }); err != nil {
			if errors.Is(err, os.ErrExist) {
				return ExitError, fmt.Errorf("%s appeared while setup ran, or is a symlink to nothing; not overwritten", o.KeyPath)
			}
			return ExitError, err
		}
	}

	csr, err := x509.CreateCertificateRequest(rand.Reader, &x509.CertificateRequest{
		Subject:  pkix.Name{CommonName: o.Certname},
		DNSNames: []string{"localhost", o.Certname},
	}, key)
	if err != nil {
		return ExitError, err
	}
	pool, err := loadPool(o.CACert)
	if err != nil {
		return ExitError, err
	}
	ca, err := newCAClient(o, pool)
	if err != nil {
		return ExitError, err
	}
	csrPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE REQUEST", Bytes: csr})
	if code, err := ca.submit(ctx, o.Certname, csrPEM, key, stderr); code != ExitOK || err != nil {
		return code, err
	}

	unsigned := fmt.Sprintf("certificate request for %s is submitted but not signed yet.\nOn the CA host run:\n  puppetserver ca sign --certname %s\n", o.Certname, o.Certname)
	const refusedToSign = "If the CA refuses to sign it, set \"allow-subject-alt-names: true\" in the CA's ca.conf, restart puppetserver and sign again: " +
		"vx-muro needs \"localhost\" as a subject alternative name, which a Puppet CA refuses by default. Once the certificate is signed, set allow-subject-alt-names back to false and restart puppetserver again.\n"
	waited := false
	certPEM, err := ca.waitForCert(ctx, o, func() {
		waited = true
		_, _ = fmt.Fprintf(stderr, "%s%sWaiting up to %s for it to be signed.\n", unsigned, refusedToSign, o.Wait)
	})
	if err != nil {
		return ExitError, err
	}
	if certPEM == nil {
		if waited {
			_, _ = fmt.Fprintf(stderr, "certificate for %s was not signed within %s; once it is signed, re-run `vx-muro setup`.\n", o.Certname, o.Wait)
		} else {
			_, _ = fmt.Fprintf(stderr, "%sthen re-run `vx-muro setup`.\n%s", unsigned, refusedToSign)
		}
		return ExitNotSigned, nil
	}
	cert, err := parseCert(certPEM)
	if err != nil {
		return ExitError, fmt.Errorf("CA returned an unusable certificate: %w", err)
	}
	if err := checkCert(cert, o.Certname, pool); err != nil {
		return ExitError, fmt.Errorf("refusing the certificate the CA returned: %w", err)
	}
	if !matches(cert.PublicKey, key) {
		return ExitError, fmt.Errorf("the CA's certificate for %s does not match %s (a certificate was signed for another key); clean it on the CA with `puppetserver ca clean --certname %s` and re-run", o.Certname, o.KeyPath, o.Certname)
	}
	// Linked, not renamed, into place: a file that appeared during the wait
	// is not replaced.
	if err := writeDurable(o.CertPath, certPEM, 0o644, func(tmp string) error { return os.Link(tmp, o.CertPath) }); err != nil {
		if errors.Is(err, os.ErrExist) {
			return ExitError, fmt.Errorf("%s appeared while setup ran; not overwritten", o.CertPath)
		}
		return ExitError, err
	}
	_, _ = fmt.Fprintf(stderr, "wrote certificate %s\n", o.CertPath)
	return ExitOK, nil
}

type caClient struct {
	base *url.URL
	http *http.Client
}

// loadPool reads the CA bundle that the CA's TLS certificate and vx-muro's
// certificate are verified against.
func loadPool(path string) (*x509.CertPool, error) {
	pemBytes, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("reading CA certificate: %w", err)
	}
	pool := x509.NewCertPool()
	if !pool.AppendCertsFromPEM(pemBytes) {
		return nil, fmt.Errorf("%s contains no PEM certificate", path)
	}
	return pool, nil
}

// checkCert requires the certificate to be the one vx-muro needs: named
// certname, valid for https://localhost, and issued by the trusted CA.
func checkCert(cert *x509.Certificate, certname string, pool *x509.CertPool) error {
	if cert.Subject.CommonName != certname {
		return fmt.Errorf("subject CN %q is not %q", cert.Subject.CommonName, certname)
	}
	if err := cert.VerifyHostname("localhost"); err != nil {
		return fmt.Errorf("not valid for localhost (the terminus connects to https://localhost): %w", err)
	}
	if _, err := cert.Verify(x509.VerifyOptions{Roots: pool, KeyUsages: []x509.ExtKeyUsage{x509.ExtKeyUsageAny}}); err != nil {
		return fmt.Errorf("does not chain to the CA bundle: %w", err)
	}
	return nil
}

func newCAClient(o Options, pool *x509.CertPool) (*caClient, error) {
	base, err := url.Parse(o.CAURL)
	if err != nil || base.Host == "" {
		return nil, fmt.Errorf("invalid CA URL %q", o.CAURL)
	}
	if base.Scheme != "https" {
		return nil, fmt.Errorf("invalid CA URL %q: it must be https, or the CA is not verified", o.CAURL)
	}
	rt := o.HTTPTransport
	if rt == nil {
		rt = &http.Transport{TLSClientConfig: &tls.Config{RootCAs: pool, MinVersion: max(o.TLSMinVersion, tls.VersionTLS12), CurvePreferences: o.TLSGroups}}
	}
	return &caClient{base: base, http: &http.Client{Transport: rt, Timeout: 30 * time.Second, CheckRedirect: httpsOnly}}, nil
}

// httpsOnly refuses a redirect that would leave TLS. A client's own
// CheckRedirect replaces net/http's limit, so it is kept here.
func httpsOnly(req *http.Request, via []*http.Request) error {
	switch {
	case req.URL.Scheme != "https":
		return errors.New("refusing a redirect to a URL that is not https")
	case len(via) >= 10:
		return errors.New("stopped after 10 redirects")
	}
	return nil
}

func (c *caClient) do(ctx context.Context, method, path string, body []byte) (int, []byte, error) {
	u := c.base.JoinPath(path)
	var rdr io.Reader
	if body != nil {
		rdr = strings.NewReader(string(body))
	}
	req, err := http.NewRequestWithContext(ctx, method, u.String(), rdr)
	if err != nil {
		return 0, nil, err
	}
	if body != nil {
		req.Header.Set("Content-Type", "text/plain")
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return 0, nil, err
	}
	defer func() { _ = resp.Body.Close() }() // read-only: nothing to flush, the read error is returned
	data, err := io.ReadAll(io.LimitReader(resp.Body, maxCAResponse))
	return resp.StatusCode, data, err
}

// submit uploads the CSR, made with key. One refused because the CA already
// holds a request or certificate for that key is not an error: waitForCert
// settles whether it is signed.
func (c *caClient) submit(ctx context.Context, name string, csr []byte, key crypto.Signer, stderr io.Writer) (int, error) {
	status, body, err := c.do(ctx, http.MethodPut, "/puppet-ca/v1/certificate_request/"+url.PathEscape(name), csr)
	if err != nil {
		return ExitError, fmt.Errorf("submitting CSR: %w", err)
	}
	msg := strings.TrimSpace(string(body))
	switch {
	case status >= 200 && status < 300:
		return ExitOK, nil
	case status == http.StatusBadRequest && strings.Contains(msg, sanRefusedMatch):
		_, _ = fmt.Fprintf(stderr, "error: the CA refused the CSR: %s\n\nvx-muro needs `localhost` as a subject alternative name.\n"+
			"Set `allow-subject-alt-names: true` in the CA's ca.conf, restart puppetserver, and re-run `vx-muro setup`.\n"+
			"Once the certificate is signed, set allow-subject-alt-names back to false and restart puppetserver again.\n", msg)
		return ExitSANRefused, nil
	}
	refused := fmt.Errorf("CA rejected the CSR: HTTP %d: %s", status, msg)
	if status != http.StatusBadRequest {
		return ExitError, refused
	}
	// A duplicate is told from any other refusal by what the CA holds: the
	// wording of its message is not an interface.
	what, pub, err := c.held(ctx, name)
	switch {
	case err != nil:
		return ExitError, fmt.Errorf("%w; asking the CA what it holds for %s: %w", refused, name, err)
	case pub == nil:
		// Also what a refused `localhost` name looks like if the CA words it
		// other than sanRefusedMatch.
		return ExitError, fmt.Errorf("%w\nThe CA holds nothing for %s. A possible cause is that it refuses the `localhost` subject alternative name: "+
			"if so, set `allow-subject-alt-names: true` in the CA's ca.conf, restart puppetserver, and re-run `vx-muro setup`; once the certificate is signed, set allow-subject-alt-names back to false and restart puppetserver again", refused, name)
	case !matches(pub, key):
		return ExitError, fmt.Errorf("%w; the %s the CA holds for %s is for another key: clean it on the CA with `puppetserver ca clean --certname %s` and re-run", refused, what, name, name)
	}
	_, _ = fmt.Fprintf(stderr, "CA already has a %s for %s; waiting for it\n", what, name)
	return ExitOK, nil
}

// held returns the public key of the certificate the CA holds for name or,
// if there is none, of the pending certificate request, and which of the two
// it is. A nil key and nil error mean the CA holds neither. puppetserver
// answers these GETs without a client certificate. The certificate is asked
// for again last: the request may have been signed between the first two.
func (c *caClient) held(ctx context.Context, name string) (what string, pub crypto.PublicKey, err error) {
	for _, resource := range []string{"certificate", "certificate_request", "certificate"} {
		status, body, err := c.do(ctx, http.MethodGet, "/puppet-ca/v1/"+resource+"/"+url.PathEscape(name), nil)
		switch {
		case err != nil:
			return "", nil, fmt.Errorf("fetching %s: %w", resource, err)
		case status == http.StatusOK:
			if what, pub, err = parsePublicKey(body); err != nil {
				return "", nil, fmt.Errorf("reading %s: %w", resource, err)
			}
			return what, pub, nil
		case status != http.StatusNotFound:
			return "", nil, fmt.Errorf("fetching %s: HTTP %d: %s", resource, status, strings.TrimSpace(string(body)))
		}
	}
	return "", nil, nil
}

// parsePublicKey returns the public key of a PEM certificate or certificate
// request, and which of the two it is.
func parsePublicKey(data []byte) (what string, pub crypto.PublicKey, err error) {
	block, _ := pem.Decode(data)
	switch {
	case block != nil && block.Type == "CERTIFICATE":
		cert, err := x509.ParseCertificate(block.Bytes)
		if err != nil {
			return "", nil, err
		}
		return "certificate", cert.PublicKey, nil
	case block != nil && block.Type == "CERTIFICATE REQUEST":
		csr, err := x509.ParseCertificateRequest(block.Bytes)
		if err != nil {
			return "", nil, err
		}
		return "certificate request", csr.PublicKey, nil
	}
	return "", nil, errors.New("no PEM certificate or certificate request found")
}

// waitForCert polls until the CA returns the certificate or o.Wait elapses
// (nil, nil). It always checks at least once. pending is called once, when the
// first answer is "not signed" and another check will follow.
func (c *caClient) waitForCert(ctx context.Context, o Options, pending func()) ([]byte, error) {
	deadline := time.Now().Add(o.Wait)
	for {
		status, body, err := c.do(ctx, http.MethodGet, "/puppet-ca/v1/certificate/"+url.PathEscape(o.Certname), nil)
		switch {
		case err != nil:
			return nil, fmt.Errorf("fetching certificate: %w", err)
		case status == http.StatusOK:
			return body, nil
		case status != http.StatusNotFound:
			return nil, fmt.Errorf("fetching certificate: HTTP %d: %s", status, strings.TrimSpace(string(body)))
		}
		if !time.Now().Add(o.PollInterval).Before(deadline) {
			return nil, nil
		}
		if pending != nil {
			pending()
			pending = nil
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(o.PollInterval):
		}
	}
}

// printConfig writes the files, in Puppet's confdir, and settings the Puppet
// server needs.
func printConfig(w io.Writer, confdir, port string) error {
	_, err := fmt.Fprintf(w, "# %s\n[main]\nserver_urls = https://localhost:%s\n\n"+
		"# %s\n---\nserver:\n  facts:\n    terminus: puppetdb\n    cache: yaml\n\n"+
		"# %s, in the [server] section\nstoreconfigs = true\nstoreconfigs_backend = puppetdb\n\n"+
		"Also remove `puppetdb` from the `reports` setting: vx-muro does not store reports.\n",
		filepath.Join(confdir, "puppetdb.conf"), port, filepath.Join(confdir, "routes.yaml"), filepath.Join(confdir, "puppet.conf"))
	return err
}

// loadKey reads an existing ECDSA or RSA private key; a nil key and nil error
// mean there is none. RSA is accepted because `puppetserver ca generate` makes
// RSA keys.
func loadKey(path string) (crypto.Signer, error) {
	advice := fmt.Sprintf("If --key names the wrong file, correct it; otherwise remove %s to let setup generate a new key", path)
	data, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	block, _ := pem.Decode(data)
	if block == nil {
		return nil, fmt.Errorf("%s exists but is not PEM; refusing to overwrite it. %s", path, advice)
	}
	if k, err := x509.ParseECPrivateKey(block.Bytes); err == nil {
		return k, nil
	}
	if k, err := x509.ParsePKCS1PrivateKey(block.Bytes); err == nil {
		return k, nil
	}
	parsed, err := x509.ParsePKCS8PrivateKey(block.Bytes)
	if err != nil {
		return nil, fmt.Errorf("%s exists but is not a usable private key; refusing to overwrite it. %s", path, advice)
	}
	switch k := parsed.(type) {
	case *ecdsa.PrivateKey:
		return k, nil
	case *rsa.PrivateKey:
		return k, nil
	default:
		return nil, fmt.Errorf("%s holds a key that is neither ECDSA nor RSA. %s", path, advice)
	}
}

func loadCert(path string) (*x509.Certificate, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	return parseCert(data)
}

func parseCert(data []byte) (*x509.Certificate, error) {
	block, _ := pem.Decode(data)
	if block == nil || block.Type != "CERTIFICATE" {
		return nil, errors.New("no PEM certificate found")
	}
	return x509.ParseCertificate(block.Bytes)
}

// matches reports whether pub is key's public half.
func matches(pub crypto.PublicKey, key crypto.Signer) bool {
	own, ok := key.Public().(interface{ Equal(crypto.PublicKey) bool })
	return ok && own.Equal(pub)
}

// makeDir creates dir and its missing parents, mode 0700, and syncs each new
// directory's entry in its parent. A parent that cannot be opened or synced
// fails with the new directory not left behind: a retry would take it for one
// that was always there and not sync its entry.
func makeDir(dir string) error {
	if _, err := os.Stat(dir); !errors.Is(err, os.ErrNotExist) {
		return err
	}
	if err := makeDir(filepath.Dir(dir)); err != nil {
		return err
	}
	parent, err := os.Open(filepath.Dir(dir))
	if err != nil {
		return err
	}
	defer func() { _ = parent.Close() }() // read-only directory handle; Sync reports the durability error
	err = os.Mkdir(dir, 0o700)
	if errors.Is(err, os.ErrExist) { // another process made it since: not ours to remove
		return parent.Sync()
	}
	if err != nil {
		return err
	}
	if err := parent.Sync(); err != nil {
		return errors.Join(err, os.Remove(dir))
	}
	return nil
}

// syncDir fsyncs dir, so that the entries in it survive a power loss.
func syncDir(dir string) error {
	d, err := os.Open(dir)
	if err != nil {
		return err
	}
	defer func() { _ = d.Close() }() // read-only directory handle; Sync reports the durability error
	return d.Sync()
}

// writeDurable writes data to a temp file beside path, creating the directory
// 0700 if missing, and calls publish to link that file into place, after which
// the temporary name is removed. The file, its directory and the parent of
// every directory created are fsynced, so a power loss cannot leave an empty
// key that setup refuses to overwrite, or lose a new directory with the key
// whose CSR was already sent.
func writeDurable(path string, data []byte, mode os.FileMode, publish func(tmp string) error) error {
	dir := filepath.Dir(path)
	if err := makeDir(dir); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, ".tmp-"+filepath.Base(path))
	if err != nil {
		return err
	}
	defer func() { _ = os.Remove(tmp.Name()) }() // for the error paths; gone already on success
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close() // the write error is the one returned
		return err
	}
	if err := tmp.Chmod(mode); err != nil {
		_ = tmp.Close() // the write error is the one returned
		return err
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close() // the write error is the one returned
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	// Opened before publish, so that one which cannot be opened fails the
	// write with nothing in place.
	d, err := os.Open(dir)
	if err != nil {
		return err
	}
	defer func() { _ = d.Close() }() // read-only directory handle; Sync reports the durability error
	if err := publish(tmp.Name()); err != nil {
		return err
	}
	// The temporary name is now a second name for the file, the private key
	// included: removed before the sync, so that the removal is durable too.
	if err := os.Remove(tmp.Name()); err != nil {
		return err
	}
	return d.Sync()
}

// WriteConfig creates path holding data, mode 0600, and reports whether it
// did. An existing file is left untouched (false, nil); a symlink is refused
// with ErrConfigSymlink and never followed. The data must load as a complete
// configuration without Puppet, the check `vx-muro config check` makes, and
// is fsynced in a temp file beside path before os.Link publishes it: Link
// fails if path appeared meanwhile, so a racing writer is never replaced.
func WriteConfig(path string, data []byte) (written bool, err error) {
	if fi, err := os.Lstat(path); err == nil {
		if fi.Mode()&os.ModeSymlink != 0 {
			return false, fmt.Errorf("%w: %s", ErrConfigSymlink, path)
		}
		if !fi.Mode().IsRegular() {
			return false, fmt.Errorf("%w: %s", ErrConfigNotRegular, path)
		}
		return false, nil
	} else if !errors.Is(err, os.ErrNotExist) {
		return false, err
	}
	exists := false
	err = writeDurable(path, data, 0o600, func(tmp string) error {
		if _, _, err := config.Load(tmp, nil, config.PuppetDefaults{}); err != nil {
			return fmt.Errorf("generated configuration is invalid, not written: %w", err)
		}
		err := os.Link(tmp, path)
		exists = errors.Is(err, os.ErrExist)
		written = err == nil
		return err
	})
	if exists {
		return false, nil
	}
	return written, err
}
