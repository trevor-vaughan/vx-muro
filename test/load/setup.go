package main

import (
	"fmt"
	"log"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/voxpupuli/vx-muro/internal/testpki"
)

// fatalTB lets testpki, which reports through testing.TB, run outside a
// test: Fatal ends the program. testpki calls only Helper and Fatal; the
// embedded nil TB panics on anything else, which would be a testpki change
// this program must follow.
type fatalTB struct{ testing.TB }

func (fatalTB) Helper()           {}
func (fatalTB) Fatal(args ...any) { log.Fatal(args...) }

const (
	compilerName = "compiler.load.example"
	readerName   = "reader.load.example"
	// pkiLifetime outlasts the longest compare or ceiling unit, which is
	// measured on the certificates issued at its start: fills are untimed
	// and each may wait -visible-timeout (12 h) to become queryable.
	pkiLifetime = 30 * 24 * time.Hour
)

// writeSetup mints a CA, a server certificate for localhost, a compiler and
// a reader client certificate and an empty CRL under dir/pki, and writes
// dir/vx-muro.yaml with the store at dir/data. A nodeTTL above zero sets
// node_ttl and node_purge_ttl to it.
func writeSetup(dir string, nodeTTL time.Duration) error {
	pki := filepath.Join(dir, "pki")
	if err := os.MkdirAll(pki, 0o700); err != nil {
		return err
	}
	t := fatalTB{}
	ca := testpki.NewCA(t, "Load Test CA", testpki.Lifetime(pkiLifetime))
	testpki.WriteFile(t, pki, "ca.pem", ca.CertPEM())
	now := time.Now()
	testpki.WriteFile(t, pki, "crl.pem", ca.CRL(t, now.Add(-time.Minute), now.Add(pkiLifetime)))
	for _, name := range []string{"server", "compiler", "reader"} {
		cn := name + ".load.example"
		leaf := ca.Leaf(t, cn, testpki.Lifetime(pkiLifetime))
		testpki.WriteFile(t, pki, name+".pem", leaf.CertPEM)
		testpki.WriteFile(t, pki, name+".key", leaf.KeyPEM)
	}
	conf := fmt.Sprintf(`site: load.example
data_dir: %[1]s/data
listen: %[2]s
metrics_listen: %[3]s
cert: %[1]s/pki/server.pem
key: %[1]s/pki/server.key
trust_bundle: %[1]s/pki/ca.pem
crl_source: %[1]s/pki/crl.pem
# error: a fresh store logs a cold-store WARN on every collection for a whole
# run_interval, and the log shares stderr with the gctrace lines parsed.
log_level: error
identity_map:
  %[4]s: compiler
  %[5]s: reader
`, dir, listenAddr, metricsAddr, compilerName, readerName)
	if nodeTTL > 0 {
		conf += fmt.Sprintf("node_ttl: %[1]s\nnode_purge_ttl: %[1]s\n", nodeTTL)
	}
	return os.WriteFile(filepath.Join(dir, "vx-muro.yaml"), []byte(conf), 0o600)
}
