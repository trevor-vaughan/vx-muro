package main

import (
	"os"
	"path/filepath"

	"github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

// scripts/compare.sh runs these subcommands and reads their stdout; its
// specs stand in a fake that takes any flag.
var _ = ginkgo.Describe("compare.sh's generator command lines", func() {
	// stdout is what cmd prints given args.
	stdout := func(cmd func([]string) error, args ...string) string {
		f, err := os.Create(filepath.Join(ginkgo.GinkgoT().TempDir(), "stdout"))
		Expect(err).NotTo(HaveOccurred())
		saved := os.Stdout
		os.Stdout = f
		defer func() { os.Stdout = saved }()
		Expect(cmd(args)).To(Succeed())
		Expect(f.Close()).To(Succeed())
		b, err := os.ReadFile(f.Name())
		Expect(err).NotTo(HaveOccurred())
		return string(b)
	}

	ginkgo.It("stale -run -current", func() {
		run := ginkgo.GinkgoT().TempDir()
		current := filepath.Join(run, "versions.json")
		writeVersions(current, `{"common":{},"vx-muro":{},"vx-muro-queued":{},"openvoxdb":{}}`)
		writeVersions(filepath.Join(run, "c-h1000/vx-muro/r1/done"), "")
		Expect(stdout(staleCmd, "-run", run, "-current", current)).To(Equal("c-h1000/vx-muro/r1\n"))
	})

	ginkgo.It("diskplan -run -backend -profile -hosts", func() {
		run := ginkgo.GinkgoT().TempDir()
		put(run, "c-h1000/vx-muro/r1", "guard.json", `{"peak_used_bytes":1000}`)
		Expect(stdout(diskPlanCmd, "-run", run, "-backend", "vx-muro", "-profile", "c", "-hosts", "2000")).To(Equal("2400\n"))
	})

	ginkgo.It("outliers -dir", func() {
		dir := ginkgo.GinkgoT().TempDir()
		for rep, body := range map[string]string{
			"r1": `{"fill":{"visible_seconds":100}}`,
			"r2": `{"fill":{"visible_seconds":100}}`,
			"r3": `{"fill":{"visible_seconds":200},"contaminated":"paced: swap"}`,
		} {
			put(dir, rep, "compare.json", body)
			put(dir, rep, "done", "")
		}
		Expect(stdout(outliersCmd, "-dir", dir)).To(Equal("r3\n"))
	})
})
