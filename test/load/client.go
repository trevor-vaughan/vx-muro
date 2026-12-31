package main

import (
	"bytes"
	"compress/gzip"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"sync"
	"time"

	"github.com/voxpupuli/vx-muro/internal/config"
)

// compareCurves is the one key exchange group the compare harness offers
// both backends: OpenVoxDB's JDK 21 has no hybrid post-quantum group, so
// with vx-muro's defaults vx-muro would negotiate X25519MLKEM768 and
// OpenVoxDB X25519. Plain `load run` keeps the defaults.
var compareCurves = []tls.CurveID{tls.X25519}

// client speaks to the server as the terminus does: the compiler certificate
// for /pdb, the reader certificate for vx-muro's /v1.
type client struct {
	base             string
	compiler, reader *http.Client
	// groups are the key exchange groups the connections negotiated.
	mu     sync.Mutex
	groups map[string]bool
}

// negotiatedGroups names, sorted, the key exchange groups the client's
// connections negotiated (config.TLSGroupName's names).
func (c *client) negotiatedGroups() []string {
	c.mu.Lock()
	defer c.mu.Unlock()
	out := make([]string, 0, len(c.groups))
	for g := range c.groups {
		out = append(out, g)
	}
	slices.Sort(out)
	return out
}

// newClient trusts o.ca and presents o.cert and o.key as the compiler; the
// reader's certificate is o.dir/pki/reader.pem, as `load setup` writes it.
// It offers o.curves as key exchange groups, vx-muro's defaults when empty.
func newClient(o options, conns int) (*client, error) {
	caPEM, err := os.ReadFile(o.ca)
	if err != nil {
		return nil, err
	}
	pool := x509.NewCertPool()
	if !pool.AppendCertsFromPEM(caPEM) {
		return nil, fmt.Errorf("no certificate in %s", o.ca)
	}
	pki := filepath.Join(o.dir, "pki")
	curves := o.curves
	if len(curves) == 0 {
		curves = config.DefaultTLSGroups()
	}
	c := &client{base: o.url, groups: map[string]bool{}}
	mk := func(cert, key string) (*http.Client, error) {
		pair, err := tls.LoadX509KeyPair(cert, key)
		if err != nil {
			return nil, err
		}
		return &http.Client{
			// The terminus gives up after server_url_timeout (30s); a slower
			// answer is a failed compile.
			Timeout: 30 * time.Second,
			Transport: &http.Transport{
				TLSClientConfig: &tls.Config{Certificates: []tls.Certificate{pair}, RootCAs: pool, MinVersion: tls.VersionTLS13,
					CurvePreferences: curves,
					VerifyConnection: func(cs tls.ConnectionState) error {
						c.mu.Lock()
						c.groups[config.TLSGroupName(cs.CurveID)] = true
						c.mu.Unlock()
						return nil
					}},
				MaxIdleConnsPerHost: conns,
				DisableCompression:  true,
			},
		}, nil
	}
	if c.compiler, err = mk(o.cert, o.key); err != nil {
		return nil, err
	}
	if c.reader, err = mk(filepath.Join(pki, "reader.pem"), filepath.Join(pki, "reader.key")); err != nil {
		return nil, err
	}
	return c, nil
}

// command posts one command exactly as openvoxdb-termini's
// Puppet::Util::Puppetdb::Command#submit does: the parameters in its order
// and unescaped, a gzip body, and X-Uncompressed-Length.
func (c *client) command(ctx context.Context, command string, version int, certname string, ts time.Time, payload []byte) (int, error) {
	var gz bytes.Buffer
	w := gzip.NewWriter(&gz)
	if _, err := w.Write(payload); err != nil {
		return 0, err
	}
	if err := w.Close(); err != nil {
		return 0, err
	}
	u := fmt.Sprintf("%s/pdb/cmd/v1?version=%d&certname=%s&command=%s&producer-timestamp=%s",
		c.base, version, certname, command, wireTime(ts))
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, u, &gz)
	if err != nil {
		return 0, err
	}
	req.Header.Set("Accept", "application/json")
	req.Header.Set("Content-Type", "application/json; charset=utf-8")
	req.Header.Set("Content-Encoding", "gzip")
	req.Header.Set("X-Uncompressed-Length", strconv.Itoa(len(payload)))
	resp, err := c.compiler.Do(req)
	if err != nil {
		return 0, err
	}
	defer func() { _ = resp.Body.Close() }() // read-only: nothing to flush
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return resp.StatusCode, err
	}
	if resp.StatusCode != http.StatusOK && resp.StatusCode != http.StatusServiceUnavailable {
		return resp.StatusCode, fmt.Errorf("%s %s: %d %s", command, certname, resp.StatusCode, bytes.TrimSpace(body))
	}
	return resp.StatusCode, nil
}

// get fetches path with hc and returns the status and body. A status other
// than want is an error.
func (c *client) get(ctx context.Context, hc *http.Client, path string, want int) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.base+path, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Accept", "application/json")
	resp, err := hc.Do(req)
	if err != nil {
		return nil, err
	}
	defer func() { _ = resp.Body.Close() }() // read-only: nothing to flush
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode != want {
		return nil, fmt.Errorf("GET %s: %d %s", path, resp.StatusCode, bytes.TrimSpace(body))
	}
	return body, nil
}

// collect runs one collection query in the resource terminus's form
// (Puppet::Resource::Puppetdb#search) and returns the rows, the response
// size, and how long the request took up to the last byte of the body
// (decoding it here is the generator's cost, not vx-muro's).
func (c *client) collect(ctx context.Context, typ, collector, filter string) ([]map[string]any, int, time.Duration, error) {
	q := fmt.Sprintf(`["and",["=","type",%q],["=","exported",true],["not",["=","certname",%q]]`, typ, collector)
	if filter != "" {
		q += "," + filter
	}
	q += "]"
	start := time.Now()
	body, err := c.get(ctx, c.compiler, "/pdb/query/v4/resources?query="+url.QueryEscape(q), http.StatusOK)
	took := time.Since(start)
	if err != nil {
		return nil, 0, 0, err
	}
	dec := json.NewDecoder(bytes.NewReader(body))
	dec.UseNumber()
	var rows []map[string]any
	if err := dec.Decode(&rows); err != nil {
		return nil, 0, 0, fmt.Errorf("collection %s from %s: %w", typ, collector, err)
	}
	return rows, len(body), took, nil
}

// waitReady polls until the server answers a facts lookup for an unknown host
// with its 404, or the timeout passes.
func (c *client) waitReady(ctx context.Context, timeout time.Duration) error {
	deadline := time.Now().Add(timeout)
	var last error
	for time.Now().Before(deadline) {
		if _, last = c.get(ctx, c.compiler, "/pdb/query/v4/nodes/ready.load.example/facts", http.StatusNotFound); last == nil {
			return nil
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(200 * time.Millisecond):
		}
	}
	return fmt.Errorf("server not ready after %s: %w", timeout, last)
}
