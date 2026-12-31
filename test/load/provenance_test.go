package main

import (
	"os"
	"path/filepath"

	"github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

func writeVersions(path, body string) {
	Expect(os.MkdirAll(filepath.Dir(path), 0o755)).To(Succeed())
	Expect(os.WriteFile(path, []byte(body), 0o644)).To(Succeed())
}

var _ = ginkgo.Describe("staleUnits", func() {
	var run string

	ginkgo.BeforeEach(func() {
		run = ginkgo.GinkgoT().TempDir()
	})

	ginkgo.It("reports the units whose key changed", func() {
		const (
			common  = `"common":{"harness":"h1","backend_cpus":"6-11","memory_budget_mb":24576}`
			vxm1    = `"vx-muro":{"source":"v1"}`
			vxm2    = `"vx-muro":{"source":"v2"}`
			vxmq1   = `"vx-muro-queued":{"source":"v1","settings":"command_ack queued"}`
			vxmq2   = `"vx-muro-queued":{"source":"v2","settings":"command_ack queued"}`
			pdb     = `"openvoxdb":{"openvoxdb":"8.19.0","postgres":"18.4"}`
			info1   = `"info":{"commit":"aaaa"}`
			info2   = `"info":{"commit":"bbbb"}`
			current = `{` + common + `,` + vxm2 + `,` + vxmq2 + `,` + pdb + `,` + info2 + `}`
		)
		unit := func(rel, versions, marker string) {
			dir := filepath.Join(run, rel)
			writeVersions(filepath.Join(dir, "versions.json"), versions)
			if marker != "" {
				writeVersions(filepath.Join(dir, marker), "")
			}
		}
		// Recorded with vx-muro source v1: its OpenVoxDB units stay valid (the
		// vx-muro source is not part of their key, nor is the commit), its
		// vx-muro units are stale.
		unit("a-h1000/openvoxdb/r1", `{`+common+`,`+vxm1+`,`+pdb+`,`+info1+`}`, "done")
		unit("a-h1000/openvoxdb/r2", `{`+common+`,`+vxm1+`,`+pdb+`,`+info1+`}`, "failed")
		unit("a-h1000/vx-muro/r1", `{`+common+`,`+vxm1+`,`+pdb+`,`+info1+`}`, "done")
		unit("a-h1000/vx-muro/r2", `{`+common+`,`+vxm2+`,`+pdb+`,`+info1+`}`, "done")
		// vx-muro in command_ack queued mode is keyed on its own part: stale
		// when its source changed, valid otherwise.
		unit("a-h1000/vx-muro-queued/r1", `{`+common+`,`+vxm2+`,`+vxmq1+`,`+pdb+`}`, "done")
		unit("a-h1000/vx-muro-queued/r2", `{`+common+`,`+vxm1+`,`+vxmq2+`,`+pdb+`}`, "done")
		// A different harness (generator, script or settings) makes every
		// backend's units stale.
		unit("b-h1000/openvoxdb/r1", `{"common":{"harness":"h0","backend_cpus":"6-11","memory_budget_mb":24576},`+vxm2+`,`+pdb+`}`, "done")
		// A unit recorded before keys existed (a flat versions.json) is stale.
		unit("b-h1000/vx-muro/r1", `{"vx_muro_commit":"b69680c","paced":"5m"}`, "done")
		// A failed unit is rerun when its key changed: the failure may have
		// been the old build's.
		unit("c-h1000/vx-muro/r2", `{`+common+`,`+vxm1+`,`+pdb+`}`, "failed")
		// An unfinished unit (no marker) is rerun anyway, never reported.
		unit("c-h1000/vx-muro/r1", `{`+common+`,`+vxm1+`}`, "")
		// Superseded units and the run's own files are not units.
		unit("superseded/x/a-h1000/vx-muro/r1", `{}`, "done")

		got, err := staleUnits(run, []byte(current))
		Expect(err).NotTo(HaveOccurred())
		Expect(got).To(Equal([]string{"a-h1000/vx-muro-queued/r1", "a-h1000/vx-muro/r1", "b-h1000/openvoxdb/r1", "b-h1000/vx-muro/r1", "c-h1000/vx-muro/r2"}), "stale units")

		// A finished unit without versions.json cannot be vouched for: stale.
		Expect(os.Remove(filepath.Join(run, "a-h1000/openvoxdb/r1/versions.json"))).To(Succeed())
		got, err = staleUnits(run, []byte(current))
		Expect(err).NotTo(HaveOccurred())
		Expect(got).To(ContainElement("a-h1000/openvoxdb/r1"), "stale units; want the unit without versions.json")
	})

	ginkgo.It("refuses current versions without a key per backend", func() {
		_, err := staleUnits(run, []byte(`{"common":{}}`))
		Expect(err).To(HaveOccurred(), "current versions without a key per backend: no error")
	})

	// Units the guard stopped or skipped are finished too: kept while their key
	// holds, rerun when it changes.
	ginkgo.It("treats guard-stopped and skipped units as finished", func() {
		cur := `{"common":{"harness":"h1"},"vx-muro":{"source":"v1"},"vx-muro-queued":{"source":"v1"},"openvoxdb":{"openvoxdb":"x"}}`
		old := `{"common":{"harness":"h0"},"vx-muro":{"source":"v1"},"vx-muro-queued":{"source":"v1"},"openvoxdb":{"openvoxdb":"x"}}`
		for rel, v := range map[string][2]string{
			"c-h10000/openvoxdb/r1": {cur, "guarded"},
			"c-h10000/openvoxdb/r2": {old, "skipped"},
		} {
			writeVersions(filepath.Join(run, rel, "versions.json"), v[0])
			writeVersions(filepath.Join(run, rel, v[1]), "x")
		}
		got, err := staleUnits(run, []byte(cur))
		Expect(err).NotTo(HaveOccurred())
		Expect(got).To(Equal([]string{"c-h10000/openvoxdb/r2"}), "stale units")
	})

	// Ceiling units are units too.
	ginkgo.It("covers the ceiling units", func() {
		cur := `{"common":{"harness":"h1"},"vx-muro":{"source":"v2"},"vx-muro-queued":{"source":"v2"},"openvoxdb":{"openvoxdb":"x"}}`
		old := `{"common":{"harness":"h1"},"vx-muro":{"source":"v1"},"vx-muro-queued":{"source":"v1"},"openvoxdb":{"openvoxdb":"x"}}`
		for _, rel := range []string{"rate-c-h10000/vx-muro/r1", "size-c-h10000/openvoxdb/r1"} {
			writeVersions(filepath.Join(run, rel, "versions.json"), old)
			writeVersions(filepath.Join(run, rel, "done"), "")
		}
		got, err := staleUnits(run, []byte(cur))
		Expect(err).NotTo(HaveOccurred())
		Expect(got).To(Equal([]string{"rate-c-h10000/vx-muro/r1"}), "stale units")
	})
})
