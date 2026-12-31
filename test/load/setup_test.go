package main

import (
	"crypto/x509"
	"encoding/pem"
	"os"
	"path/filepath"
	"time"

	"github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/voxpupuli/vx-muro/internal/config"
)

// A compare or ceiling unit can run for days (fills are untimed, and each
// may wait 12 h to become queryable), on certificates issued at its start.
var _ = ginkgo.Describe("writeSetup", func() {
	ginkgo.It("issues certificates and a CRL that outlast the longest unit", func() {
		dir := ginkgo.GinkgoT().TempDir()
		Expect(writeSetup(dir, 0)).To(Succeed())
		block := func(name string) []byte {
			b, err := os.ReadFile(filepath.Join(dir, "pki", name))
			Expect(err).NotTo(HaveOccurred())
			p, _ := pem.Decode(b)
			Expect(p).NotTo(BeNil(), name)
			return p.Bytes
		}
		atLeast := time.Now().Add(29 * 24 * time.Hour)
		for _, name := range []string{"ca.pem", "server.pem", "compiler.pem", "reader.pem"} {
			c, err := x509.ParseCertificate(block(name))
			Expect(err).NotTo(HaveOccurred())
			Expect(c.NotAfter).To(BeTemporally(">", atLeast), name)
		}
		crl, err := x509.ParseRevocationList(block("crl.pem"))
		Expect(err).NotTo(HaveOccurred())
		Expect(crl.NextUpdate).To(BeTemporally(">", atLeast), "CRL")
	})
})

// `task load` and the compare runs start vx-muro on this file, so it must
// load as the server loads it.
var _ = ginkgo.Describe("writeSetup's vx-muro.yaml", func() {
	ginkgo.DescribeTable("loads with the settings the generator relies on",
		func(nodeTTL time.Duration) {
			dir := ginkgo.GinkgoT().TempDir()
			Expect(writeSetup(dir, nodeTTL)).To(Succeed())
			cfg, _, err := config.Load(filepath.Join(dir, "vx-muro.yaml"), nil, config.PuppetDefaults{})
			Expect(err).NotTo(HaveOccurred())
			Expect(cfg.DataDir).To(Equal(filepath.Join(dir, "data")))
			Expect(cfg.IdentityMap).To(Equal(map[string]config.Role{compilerName: config.RoleCompiler, readerName: config.RoleReader}))
			defaults, _, err := config.Load("", nil, config.PuppetDefaults{Certname: "a.example", LocalCACert: dir, HostCRL: dir, SSLDir: dir, ConfDir: dir})
			Expect(err).NotTo(HaveOccurred())
			wantTTL, wantPurgeTTL := defaults.NodeTTL, defaults.NodePurgeTTL
			if nodeTTL > 0 {
				wantTTL, wantPurgeTTL = nodeTTL, nodeTTL
			}
			Expect(cfg.NodeTTL).To(Equal(wantTTL), "node_ttl")
			Expect(cfg.NodePurgeTTL).To(Equal(wantPurgeTTL), "node_purge_ttl")
		},
		ginkgo.Entry("vx-muro's node_ttl", time.Duration(0)),
		ginkgo.Entry("a short node_ttl, for the purge phase", 90*time.Second),
	)
})
