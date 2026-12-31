package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"

	"github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

func writeUnit(run, scenario, backend, repeat, compare, ops, state string) {
	dir := filepath.Join(run, scenario, backend, repeat)
	Expect(os.MkdirAll(dir, 0o755)).To(Succeed())
	for name, body := range map[string]string{"compare.json": compare, "ops.json": ops, state: "exit 1\nboom\n"} {
		if name == "" || body == "" {
			continue
		}
		Expect(os.WriteFile(filepath.Join(dir, name), []byte(body), 0o644)).To(Succeed())
	}
}

// findRow is the row of rows named name; the spec fails when there is none.
func findRow(rows []MetricRow, name string) MetricRow {
	for _, r := range rows {
		if r.Name == name {
			return r
		}
	}
	ginkgo.Fail("no row " + name)
	return MetricRow{}
}

// put writes body to run/rel/name, creating the unit's directory.
func put(run, rel, name, body string) {
	dir := filepath.Join(run, rel)
	Expect(os.MkdirAll(dir, 0o755)).To(Succeed())
	Expect(os.WriteFile(filepath.Join(dir, name), []byte(body), 0o644)).To(Succeed())
}

var _ = ginkgo.Describe("summarize", func() {
	var run string

	ginkgo.BeforeEach(func() {
		run = ginkgo.GinkgoT().TempDir()
	})

	ginkgo.It("summarises a run's scenarios and units", func() {
		vxm := func(visible, storage string) (string, string) {
			return `{"fill":{"visible_seconds":` + visible + `,"visibility_poll_errors":0,"replace_catalog":{"p50_ms":2,"p99_ms":9}},"settle":{"visible_seconds":10},
			"paced":{"probe_facts":{"p50_ms":1,"p99_ms":3}},"idle_facts":{"p50_ms":0.5,"p99_ms":1},"full_change":{"visible_seconds":30},
			"footprint":{"processes":1,"threads":20}}`,
				`{"storage":{"total_bytes":` + storage + `,"database_bytes":` + storage + `},"cold_start_seconds":1,"recovery":{"empty_start_seconds":0.5},
			"footprint":{"listen_ports":[18081,19150],"config_files":["vx-muro.yaml"]}}`
		}
		for i, v := range [][2]string{{"100", "1000000000"}, {"120", "1100000000"}, {"90", "900000000"}} {
			c, o := vxm(v[0], v[1])
			writeUnit(run, "c-h1000", "vx-muro", "r"+itoa(i+1), c, o, "done")
		}
		pdbCompare := `{"fill":{"visible_seconds":80,"visibility_poll_errors":2,"replace_catalog":{"p50_ms":5,"p99_ms":20}},"settle":{"visible_seconds":70},
		"paced":{"probe_facts":{"p50_ms":4,"p99_ms":12}},"idle_facts":{"p50_ms":3,"p99_ms":6},"full_change":{"visible_seconds":60},
		"footprint":{"processes":30,"threads":200}}`
		pdbOps := `{"storage":{"total_bytes":5000000000,"database_bytes":800000000},"cold_start_seconds":40,"recovery":{"backup_seconds":5,"restore_seconds":20,"start_seconds":40},
		"footprint":{"listen_ports":[15432,18090,18091],"config_files":["a","b","c"]}}`
		writeUnit(run, "c-h1000", "openvoxdb", "r1", pdbCompare, pdbOps, "done")
		writeUnit(run, "c-h1000", "openvoxdb", "r2", "", "", "failed")
		// A unit without done or failed (interrupted) is left out.
		writeUnit(run, "c-h1000", "openvoxdb", "r3", pdbCompare, "", "")

		s, err := summarize(run)
		Expect(err).NotTo(HaveOccurred())
		Expect(s.Scenarios).To(HaveLen(1), "scenarios")
		sc := s.Scenarios[0]
		Expect(sc.Profile).To(Equal("c"), "scenario profile")
		Expect(sc.Hosts).To(BeEquivalentTo(1000), "scenario hosts")
		fill := findRow(sc.Rows, "Ingest, fill: first command to all queryable (s)")
		got := fill.Values["vx-muro"]
		Expect(got.N).To(BeEquivalentTo(3), "vx-muro fill %+v, want n=3 median 100 (90-120)", got)
		Expect(got.Median).To(BeEquivalentTo(100), "vx-muro fill %+v", got)
		Expect(got.Min).To(BeEquivalentTo(90), "vx-muro fill %+v", got)
		Expect(got.Max).To(BeEquivalentTo(120), "vx-muro fill %+v", got)
		Expect(fill.Verdicts["vx-muro"].Winner).To(Equal("openvoxdb"), "fill verdicts %+v, want openvoxdb (80 s < 100 s)", fill.Verdicts)
		// The scored storage row is the database alone (PostgreSQL's WAL, sized
		// by min_wal_size, is not in it); the total on disk is reported only.
		db := findRow(sc.Rows, "Storage: database (GB)")
		Expect(db.Verdicts["vx-muro"].Winner).To(Equal("openvoxdb"), "database storage %+v, want openvoxdb better", db)
		Expect(db.Values["vx-muro"].Median).To(BeEquivalentTo(1), "database storage %+v, want vx-muro 1 GB", db)
		Expect(db.Values["openvoxdb"].Median).To(BeEquivalentTo(0.8), "database storage %+v, want openvoxdb 0.8 GB", db)
		total := findRow(sc.Rows, "Storage: total on disk, WAL and queue included (GB)")
		Expect(total.Verdicts).To(BeEmpty(), "total storage %+v, want no verdict", total)
		Expect(total.Values["openvoxdb"].Median).To(BeEquivalentTo(5), "total storage %+v, want 5 GB for openvoxdb", total)
		// vx-muro recovery is derived: empty start + fill, and + settle only
		// for profiles whose catalogs need a second pass (not c); OpenVoxDB's
		// is measured (restore + start). Not like for like: reported, not scored.
		rec := findRow(sc.Rows, "Recovery, store lost to complete data (s; vx-muro derived, see docs)")
		Expect(rec.Values["vx-muro"].Median).To(BeEquivalentTo(100.5), "recovery %+v", rec)
		Expect(rec.Values["openvoxdb"].Median).To(BeEquivalentTo(60), "recovery %+v", rec)
		Expect(rec.Verdicts).To(BeEmpty(), "recovery %+v, want no verdict", rec)
		ports := findRow(sc.Rows, "Listening ports")
		Expect(ports.Verdicts).To(BeEmpty(), "ports %+v, want no verdict", ports)
		Expect(ports.Values["openvoxdb"].Median).To(BeEquivalentTo(3), "ports %+v, want 3 for openvoxdb", ports)
		Expect(sc.Failures).To(HaveLen(1), "failures %q, want openvoxdb/r2 with its error", sc.Failures)
		Expect(sc.Failures[0]).To(ContainSubstring("openvoxdb/r2"))
		Expect(sc.Failures[0]).To(ContainSubstring("boom"))
		// Metrics a profile does not have (no exports: no collection) are left out.
		for _, r := range sc.Rows {
			Expect(r.Name).NotTo(HavePrefix("Collection"), "row in a profile without collection data")
		}

		polls := findRow(sc.Rows, "Ingest: visibility polls that failed (retried)")
		Expect(polls.Verdicts).To(BeEmpty(), "poll errors row %+v, want no verdict", polls)
		Expect(polls.Values["openvoxdb"].Median).To(BeEquivalentTo(2), "poll errors row %+v, want 2 for openvoxdb", polls)

		md := s.markdown()
		for _, want := range []string{"## Profile c, 1000 hosts", "| Ingest, fill: first command to all queryable (s) | 100 (90–120, n=3) | 80 (n=1) | OpenVoxDB |", "openvoxdb/r2"} {
			Expect(md).To(ContainSubstring(want), "markdown")
		}
	})

	// A run that spans commits reports each unit's commit, whatever the
	// run-level versions.json (the latest invocation's) says.
	ginkgo.It("reports each unit's commit", func() {
		write := func(rel, body string) {
			Expect(os.MkdirAll(filepath.Dir(filepath.Join(run, rel)), 0o755)).To(Succeed())
			Expect(os.WriteFile(filepath.Join(run, rel), []byte(body), 0o644)).To(Succeed())
		}
		writeUnit(run, "b-h20", "vx-muro", "r1", "", "", "failed") // summarize needs a unit to report on
		write("versions.json", `{"info":{"commit":"ccc"}}`)
		write("b-h20/vx-muro/r1/versions.json", `{"info":{"commit":"bbb-dirty"}}`)
		write("b-h20/openvoxdb/r1/versions.json", `{"info":{"commit":"aaa"}}`)
		write("b-h20/openvoxdb/r2/versions.json", `{"info":{"commit":"aaa"}}`)
		write("superseded/20260101T000000/b-h20/vx-muro/r1/versions.json", `{"info":{"commit":"old"}}`)
		s, err := summarize(run)
		Expect(err).NotTo(HaveOccurred())
		Expect(s.UnitCommits).To(Equal([]string{"aaa", "bbb-dirty"}), "UnitCommits")
	})

	ginkgo.It("refuses a run with no units", func() {
		_, err := summarize(run)
		Expect(err).To(HaveOccurred(), "summarize of a run with no units: no error")
	})

	ginkgo.It("adds the settle pass to the recovery of profile a", func() {
		writeUnit(run, "a-h100", "vx-muro", "r1",
			`{"fill":{"visible_seconds":100},"settle":{"visible_seconds":10}}`,
			`{"storage":{"total_bytes":1,"database_bytes":1},"recovery":{"empty_start_seconds":0.5}}`, "done")
		s, err := summarize(run)
		Expect(err).NotTo(HaveOccurred())
		for _, r := range s.Scenarios[0].Rows {
			if strings.HasPrefix(r.Name, "Recovery, store lost") {
				Expect(r.Values["vx-muro"].Median).To(BeEquivalentTo(110.5), "profile a recovery (empty start + fill + settle)")
				return
			}
		}
		ginkgo.Fail("no recovery row")
	})

	// vx-muro in command_ack queued mode is a third column with its own
	// verdict against OpenVoxDB, as the committed mode has.
	ginkgo.It("scores the queued variant as a third column", func() {
		unit := func(backend, visible string) {
			writeUnit(run, "a-h1000", backend, "r1",
				`{"fill":{"visible_seconds":`+visible+`},"settle":{"visible_seconds":10}}`,
				`{"storage":{"total_bytes":1,"database_bytes":1},"recovery":{"empty_start_seconds":0.5}}`, "done")
		}
		unit("vx-muro", "60")
		unit("vx-muro-queued", "45")
		unit("openvoxdb", "50")
		s, err := summarize(run)
		Expect(err).NotTo(HaveOccurred())
		var fill MetricRow
		for _, r := range s.Scenarios[0].Rows {
			if r.Name == "Ingest, fill: first command to all queryable (s)" {
				fill = r
			}
		}
		Expect(fill.Values["vx-muro-queued"].Median).To(BeEquivalentTo(45), "fill row %+v, want vx-muro-queued 45", fill)
		Expect(fill.Verdicts["vx-muro-queued"].Winner).To(Equal("vx-muro-queued"), "fill row %+v, want vx-muro-queued better", fill)
		Expect(fill.Verdicts["vx-muro"].Winner).To(Equal("openvoxdb"), "fill row %+v", fill)
		md := s.markdown()
		for _, want := range []string{"| Metric | vx-muro | vx-muro (queued) | OpenVoxDB | vx-muro vs OpenVoxDB | vx-muro (queued) vs OpenVoxDB |",
			"| Ingest, fill: first command to all queryable (s) | 60 (n=1) | 45 (n=1) | 50 (n=1) | OpenVoxDB | vx-muro (queued) |"} {
			Expect(md).To(ContainSubstring(want), "markdown")
		}
	})

	// A run without the queued variant keeps the two-backend table.
	ginkgo.It("keeps the two-backend table when only those columns are present", func() {
		writeUnit(run, "a-h100", "vx-muro", "r1", `{"fill":{"visible_seconds":100}}`, `{"storage":{"total_bytes":1}}`, "done")
		writeUnit(run, "a-h100", "openvoxdb", "r1", `{"fill":{"visible_seconds":90}}`, `{"storage":{"total_bytes":1}}`, "done")
		s, err := summarize(run)
		Expect(err).NotTo(HaveOccurred())
		Expect(s.markdown()).To(ContainSubstring("| Metric | vx-muro | OpenVoxDB | vx-muro vs OpenVoxDB |"), "markdown header")
	})

	// A unit the machine's guard stopped or skipped is recorded as such, apart
	// from the backends' failures, and does not fail the summary.
	ginkgo.It("records guard stops apart from failures", func() {
		writeUnit(run, "c-h10000", "vx-muro", "r1",
			`{"fill":{"visible_seconds":100},"settle":{"visible_seconds":10}}`,
			`{"storage":{"total_bytes":1,"database_bytes":1},"recovery":{"empty_start_seconds":0.5}}`, "done")
		dir := filepath.Join(run, "c-h10000", "openvoxdb")
		for name, body := range map[string]string{
			"r1/guarded": "stopped by guard: disk: 249.0 GB free, below 268.4 GB\n",
			"r2/skipped": "skipped by guard: estimated disk need 300.0 GB would leave 200.0 GB free, below 268.4 GB\n",
		} {
			Expect(os.MkdirAll(filepath.Join(dir, filepath.Dir(name)), 0o755)).To(Succeed())
			Expect(os.WriteFile(filepath.Join(dir, name), []byte(body), 0o644)).To(Succeed())
		}
		s, err := summarize(run)
		Expect(err).NotTo(HaveOccurred())
		sc := s.Scenarios[0]
		Expect(sc.Failures).To(BeEmpty(), "failures")
		want := []string{
			"openvoxdb/r1: stopped by guard: disk: 249.0 GB free, below 268.4 GB",
			"openvoxdb/r2: skipped by guard: estimated disk need 300.0 GB would leave 200.0 GB free, below 268.4 GB",
		}
		Expect(sc.GuardStops).To(Equal(want), "guard stops")
		md := s.markdown()
		Expect(md).To(ContainSubstring("Stopped by the machine's guard"), "markdown lacks the guard stops")
		Expect(md).To(ContainSubstring(want[0]), "markdown lacks the guard stops")
	})

	// Ceiling units (rate-c-h<N>, size-c-h<N>) are summarised from their
	// ceiling.json, a guard-stopped one too (its steps so far stand).
	ginkgo.It("summarises the ceiling units", func() {
		put(run, "rate-c-h10000/vx-muro/r1", "ceiling.json", `{"backend":"vx-muro","mode":"rate","sustained_rate_per_sec":40,"hosts_at_30m_interval":72000,
		"top_out":"80/s: visibility lag still growing","rate_steps":[{"rate_per_sec":40,"offered":7200,"sent":7200,"replace_catalog":{"p99_ms":300},"lag_end_seconds":1,"drain_seconds":2,"client_busy_share":0.3},
		{"rate_per_sec":80,"offered":14400,"sent":14400,"replace_catalog":{"p99_ms":900},"lag_end_seconds":60,"drain_seconds":90,"client_busy_share":0.5,"top_out":"visibility lag still growing"}]}`)
		put(run, "rate-c-h10000/vx-muro/r1", "done", "")
		put(run, "rate-c-h10000/openvoxdb/r1", "ceiling.json", `{"backend":"openvoxdb","mode":"rate","sustained_rate_per_sec":20,"hosts_at_30m_interval":36000,
		"generator_bound":true,"top_out":"40/s: 3 commands answered 503","rate_steps":[{"rate_per_sec":20,"offered":3600,"sent":3600,"client_busy_share":0.95,"generator_bound":true}]}`)
		put(run, "rate-c-h10000/openvoxdb/r1", "done", "")
		put(run, "size-c-h10000/vx-muro/r1", "ceiling.json", `{"backend":"vx-muro","mode":"size","largest_passed_hosts":20000,"first_hosts_over_facts_target":20000,"facts_target_ms":5,
		"top_out":"40000 hosts: memory","size_steps":[{"hosts":10000,"fill":{"visible_seconds":100},"paced":{"compiles_per_sec":5.5,"probe_facts":{"p99_ms":2}},"backend_pss_peak_bytes":2000000000,"disk_used_bytes":5000000000}]}`)
		put(run, "size-c-h10000/vx-muro/r1", "guarded", "stopped by guard: disk: 249.0 GB free\n")

		s, err := summarize(run)
		Expect(err).NotTo(HaveOccurred())
		Expect(s.Ceilings).To(HaveLen(3), "ceilings: %+v", s.Ceilings)
		md := s.markdown()
		for _, want := range []string{
			"## Rate ceiling, profile c, 10000 hosts",
			"| vx-muro | 40 | 72000 | 80/s: visibility lag still growing |",
			"| OpenVoxDB | 20 | 36000 | 40/s: 3 commands answered 503 (generator-bound) |",
			"## Size ceiling, profile c, from 10000 hosts",
			"| vx-muro | 20000 | 20000 | 40000 hosts: memory; stopped by guard: disk: 249.0 GB free |",
		} {
			Expect(md).To(ContainSubstring(want), "markdown")
		}
	})

	// A failed ceiling unit is kept apart from a guard stop and fails the
	// summary, as a failed scenario unit does; a guard stop does not.
	ginkgo.It("fails on a failed ceiling unit, not on a guard-stopped one", func() {
		put(run, "rate-c-h10000/vx-muro/r1", "guarded", "stopped by guard: disk: 249.0 GB free\n")
		Expect(summarizeCmd([]string{"-dir", run, "-mode", "llm"})).To(Succeed())

		put(run, "rate-c-h10000/openvoxdb/r1", "failed", "exit 1\nboom\n")
		Expect(summarizeCmd([]string{"-dir", run, "-mode", "llm"})).To(MatchError(ContainSubstring("1 failed ceiling units")))
		s, err := summarize(run)
		Expect(err).NotTo(HaveOccurred())
		Expect(s.Ceilings).To(HaveLen(2))
		Expect(s.Ceilings[0].Stopped).To(Equal("stopped by guard: disk: 249.0 GB free"))
		Expect(s.Ceilings[0].Failed).To(BeEmpty())
		Expect(s.Ceilings[1].Failed).To(Equal("failed: exit 1 boom"))
		Expect(s.Ceilings[1].Stopped).To(BeEmpty())
		Expect(s.markdown()).To(ContainSubstring("| OpenVoxDB | 0 | 0 | failed: exit 1 boom |"))
	})

	ginkgo.It("shows a ceiling's request errors", func() {
		put(run, "rate-c-h10000/vx-muro/r1", "ceiling.json", `{"backend":"vx-muro","mode":"rate","top_out":"fill: 2 request errors: a; b","request_errors":2,"request_error_sample":["a","b"]}`)
		put(run, "rate-c-h10000/vx-muro/r1", "done", "")
		s, err := summarize(run)
		Expect(err).NotTo(HaveOccurred())
		Expect(s.markdown()).To(ContainSubstring("\nvx-muro: 2 request errors: a; b\n"))
	})

	// A size whose fill failed ran no paced phase: what that phase would
	// have measured is not printed as zeros.
	ginkgo.It("prints no paced figures for a size whose fill failed", func() {
		put(run, "size-c-h10000/vx-muro/r1", "ceiling.json", `{"backend":"vx-muro","mode":"size","size_steps":[
		{"hosts":10000,"fill":{"visible_seconds":100},"paced":{"seconds":300,"compiles_per_sec":5.5,"probe_facts":{"n":10,"p99_ms":2}},"backend_pss_peak_bytes":2000000000,"disk_used_bytes":5000000000},
		{"hosts":20000,"fill":{"visible_seconds":90},"backend_pss_peak_bytes":3000000000,"gate":"fill: 1 commands answered 503"}]}`)
		put(run, "size-c-h10000/vx-muro/r1", "done", "")
		s, err := summarize(run)
		Expect(err).NotTo(HaveOccurred())
		md := s.markdown()
		Expect(md).To(ContainSubstring("| 10000 | 100 | 5.5 | 0 | 2 | 2.00 | 5.0 | 0 |  |"))
		Expect(md).To(ContainSubstring("| 20000 | 90 | – | – | – | 3.00 | – | – | fill: 1 commands answered 503 |"))
	})

	// A paced phase whose facts prober got no answer measured no latency: the
	// Summary's zero is not a p99 of 0 ms.
	ginkgo.It("prints no facts p99 for a paced phase without facts samples", func() {
		put(run, "size-c-h10000/vx-muro/r1", "ceiling.json", `{"backend":"vx-muro","mode":"size","size_steps":[
		{"hosts":10000,"fill":{"visible_seconds":100},"paced":{"seconds":300,"compiles_per_sec":5.5,"probe_facts":{"n":0,"p99_ms":0}},"backend_pss_peak_bytes":2000000000,"disk_used_bytes":5000000000}]}`)
		put(run, "size-c-h10000/vx-muro/r1", "done", "")
		s, err := summarize(run)
		Expect(err).NotTo(HaveOccurred())
		Expect(s.markdown()).To(ContainSubstring("| 10000 | 100 | 5.5 | 0 | – | 2.00 | 5.0 | 0 |  |"))
	})

	ginkgo.It("prints no disk use for a size whose reading is missing", func() {
		put(run, "size-c-h10000/vx-muro/r1", "ceiling.json", `{"backend":"vx-muro","mode":"size","size_steps":[
		{"hosts":10000,"fill":{"visible_seconds":100},"paced":{"seconds":300,"compiles_per_sec":5.5},"backend_pss_peak_bytes":2000000000}]}`)
		put(run, "size-c-h10000/vx-muro/r1", "failed", "exit 1\nstatfs refused\n")
		s, err := summarize(run)
		Expect(err).NotTo(HaveOccurred())
		Expect(s.markdown()).To(ContainSubstring("| 10000 | 100 | 5.5 | 0 | – | 2.00 | – | 0 |  |"))
	})

	// The lag gate is judged on the polls that succeeded, so the table says
	// how many did not.
	ginkgo.It("prints a size's failed visibility polls", func() {
		put(run, "size-c-h10000/vx-muro/r1", "ceiling.json", `{"backend":"vx-muro","mode":"size","size_steps":[
		{"hosts":10000,"fill":{"visible_seconds":100},"paced":{"seconds":300,"compiles_per_sec":5.5},"visibility_poll_errors":3,"backend_pss_peak_bytes":2000000000,"disk_used_bytes":5000000000}]}`)
		put(run, "size-c-h10000/vx-muro/r1", "done", "")
		s, err := summarize(run)
		Expect(err).NotTo(HaveOccurred())
		Expect(s.markdown()).To(And(ContainSubstring("| Disk GB | Failed polls | Gate |"),
			ContainSubstring("| 10000 | 100 | 5.5 | 0 | – | 2.00 | 5.0 | 3 |  |")))
	})

	// The collection rows under writes are scored on the prober in its own
	// process; the generator's own prober is reported beside it.
	ginkgo.It("scores the separate-process prober, not the in-process one", func() {
		unit := func(backend, inProcess, separate string) {
			writeUnit(run, "a-h1000", backend, "r1",
				`{"paced":{"probe_collect_50_rows":{"n":10,"p50_ms":`+inProcess+`,"p99_ms":`+inProcess+`,"max_ms":`+inProcess+`},
				"probe_collect_50_rows_separate_process":{"n":10,"p50_ms":`+separate+`,"p99_ms":`+separate+`,"max_ms":`+separate+`}}}`,
				`{}`, "done")
		}
		unit("vx-muro", "9", "2")
		unit("openvoxdb", "4", "3")
		s, err := summarize(run)
		Expect(err).NotTo(HaveOccurred())
		rows := s.Scenarios[0].Rows
		for _, f := range []string{"p50", "p99", "max"} {
			scored := findRow(rows, "Collection, 50 rows, estate-rate writes: "+f+" (ms)")
			Expect(scored.Values["vx-muro"].Median).To(BeEquivalentTo(2), f)
			Expect(scored.Verdicts["vx-muro"].Winner).To(Equal("vx-muro"), f)
			reported := findRow(rows, "Collection, 50 rows, estate-rate writes, generator's process: "+f+" (ms)")
			Expect(reported.Values["vx-muro"].Median).To(BeEquivalentTo(9), f)
			Expect(reported.Verdicts).To(BeEmpty(), f)
		}
	})

	// A value from a unit flagged noisy says so in its cell; the host's noise
	// is reported per backend, not scored.
	// A partial figure misses whole processes: OpenVoxDB's read 0 and won.
	ginkgo.It("leaves out disk writes that could not all be read", func() {
		unit := func(bytes, partial string) string {
			w := `"backend_write_bytes":` + bytes + `,"write_bytes_partial":` + partial
			return `{"fill":{` + w + `},"full_change":{` + w + `},"paced":{"compiles":100},
			"paced_backend_write_bytes":` + bytes + `,"paced_write_bytes_partial":` + partial + `}`
		}
		writeUnit(run, "b-h1000", "vx-muro", "r1", unit("5000000000", "false"), `{}`, "done")
		writeUnit(run, "b-h1000", "vx-muro", "r2", unit("1", "true"), `{}`, "done")
		writeUnit(run, "b-h1000", "openvoxdb", "r1", unit("0", "true"), `{}`, "done")
		s, err := summarize(run)
		Expect(err).NotTo(HaveOccurred())
		for name, want := range map[string]float64{"Disk writes, fill (GB)": 5, "Disk writes, full change (GB)": 5, "Disk writes, estate-rate writes: per compile (kB)": 50000} {
			row := findRow(s.Scenarios[0].Rows, name)
			Expect(row.Values).To(HaveLen(1), name)
			Expect(row.Values["vx-muro"].N).To(Equal(1), name)
			Expect(row.Values["vx-muro"].Median).To(Equal(want), name)
			Expect(row.Verdicts).To(BeEmpty(), name)
		}
		Expect(s.markdown()).To(ContainSubstring("| Disk writes, fill (GB) | 5 (n=1) | – |"))
	})

	ginkgo.It("says how the run was made", func() {
		writeUnit(run, "c-h1000", "vx-muro", "r1", `{}`, `{"cold_start_seconds":1}`, "done")
		put(run, ".", "commands.txt", "task compare:full RUN='x'\ntask compare RUN='x' SCENARIOS='c:1000:1'\n")
		put(run, ".", "versions.json", `{"common":{"cpu":"A CPU","memory":"28 GiB","kernel":"6.1","backend_cpus":"4-7","client_cpus":"0-3","memory_budget_mb":24576,"paced":"5m","idle":"30s"},
			"vx-muro":{"settings":"defaults"},"openvoxdb":{"openvoxdb":"openvoxdb-8","java":"openjdk 21","postgres":"postgres 18"},
			"info":{"commit":"abc","data_dir":"/srv/bench","data_fs":"xfs"}}`)
		put(run, "c-h1000/vx-muro/r1", "versions.json", `{"info":{"commit":"abc"}}`)
		s, err := summarize(run)
		Expect(err).NotTo(HaveOccurred())
		Expect(s.Commands).To(Equal([]string{"task compare:full RUN='x'", "task compare RUN='x' SCENARIOS='c:1000:1'"}))
		md := s.markdown()
		for _, want := range []string{
			"## How this was run\n", "```sh\ntask compare:full RUN='x'\ntask compare RUN='x' SCENARIOS='c:1000:1'\n```\n",
			"| Commit | abc |", "| Stores' directory | /srv/bench |", "| Stores' filesystem | xfs |", "| CPU | A CPU |", "| Memory budget per backend (MB) | 24576 |", "| PostgreSQL | postgres 18 |",
		} {
			Expect(md).To(ContainSubstring(want))
		}
		Expect(strings.Index(md, "## How this was run")).To(BeNumerically("<", strings.Index(md, "## Profile c")))
	})

	ginkgo.It("says nothing of how a run without the records was made", func() {
		writeUnit(run, "c-h1000", "vx-muro", "r1", `{}`, `{"cold_start_seconds":1}`, "done")
		s, err := summarize(run)
		Expect(err).NotTo(HaveOccurred())
		Expect(s.markdown()).NotTo(ContainSubstring("How this was run"))
	})

	ginkgo.It("flags noisy units in their cells", func() {
		quiet := `{"fill":{"visible_seconds":100},"settle":{"visible_seconds":10},"noise":{"fill":{"external_cores":0.2,"swap_in_mib_per_sec":0,"swap_out_mib_per_sec":0.1}}}`
		noisy := `{"fill":{"visible_seconds":140},"settle":{"visible_seconds":10},"contaminated":"fill: 1.60 external cores (limit 1.00)",
		"noise":{"fill":{"external_cores":1.6,"swap_in_mib_per_sec":0.5,"swap_out_mib_per_sec":0.7}}}`
		ops := `{"storage":{"total_bytes":1,"database_bytes":1},"recovery":{"empty_start_seconds":0.5}}`
		writeUnit(run, "c-h1000", "vx-muro", "r1", quiet, ops, "done")
		writeUnit(run, "c-h1000", "vx-muro", "r2", quiet, ops, "done")
		writeUnit(run, "c-h1000", "vx-muro", "r3", noisy, ops, "done")
		s, err := summarize(run)
		Expect(err).NotTo(HaveOccurred())
		md := s.markdown()
		for _, want := range []string{
			"| Ingest, fill: first command to all queryable (s) | 100 (100–140, n=3; 1 noisy) |",
			"| Host noise: external CPU, worst phase mean (cores) | 0.2 (0.2–1.6, n=3; 1 noisy) |",
			"| Host noise: swap traffic, worst phase mean (MiB/s) | 0.1 (0.1–1.2, n=3; 1 noisy) |",
		} {
			Expect(md).To(ContainSubstring(want), "markdown")
		}
	})

	// With both vx-muro modes, each is judged against OpenVoxDB on its own:
	// the two modes' near-tie does not blank the verdict, unrounded medians
	// decide, and a range overlap is only with OpenVoxDB's range.
	ginkgo.It("judges each vx-muro mode against OpenVoxDB on its own", func() {
		ops := `{"storage":{"total_bytes":1,"database_bytes":%s},"recovery":{"empty_start_seconds":0.5}}`
		unitWith := func(backend, rep, db, fill string) {
			writeUnit(run, "a-h1000", backend, rep,
				`{"fill":{"visible_seconds":`+fill+`},"settle":{"visible_seconds":1}}`, strings.Replace(ops, "%s", db, 1), "done")
		}
		// Storage: committed 0.5710004, queued 0.5710001 GB (equal to three
		// decimals) against 1.88: both win. Fill: committed 48 s (47-49)
		// against 50 s (49-51), overlapping; queued 35 s, clear.
		for i, r := range []string{"r1", "r2", "r3"} {
			unitWith("vx-muro", r, "571000400", []string{"47", "48", "49"}[i])
			unitWith("vx-muro-queued", r, "571000100", []string{"35", "35", "35"}[i])
			unitWith("openvoxdb", r, "1880000000", []string{"49", "50", "51"}[i])
		}
		s, err := summarize(run)
		Expect(err).NotTo(HaveOccurred())
		db := findRow(s.Scenarios[0].Rows, "Storage: database (GB)")
		Expect(db.Verdicts["vx-muro"].Winner).To(Equal("vx-muro"), "storage verdicts %+v, want each vx-muro mode better than OpenVoxDB", db.Verdicts)
		Expect(db.Verdicts["vx-muro-queued"].Winner).To(Equal("vx-muro-queued"), "storage verdicts %+v, want each vx-muro mode better than OpenVoxDB", db.Verdicts)
		fill := findRow(s.Scenarios[0].Rows, "Ingest, fill: first command to all queryable (s)")
		v := fill.Verdicts["vx-muro"]
		Expect(v.Winner).To(Equal("vx-muro"), "committed fill verdict %+v, want vx-muro", v)
		Expect(v.Overlap).To(BeTrue(), "committed fill verdict %+v, want ranges overlapping OpenVoxDB's", v)
		v = fill.Verdicts["vx-muro-queued"]
		Expect(v.Winner).To(Equal("vx-muro-queued"), "queued fill verdict %+v, want vx-muro (queued)", v)
		Expect(v.Overlap).To(BeFalse(), "queued fill verdict %+v, want no overlap", v)
		md := s.markdown()
		for _, want := range []string{
			"| Metric | vx-muro | vx-muro (queued) | OpenVoxDB | vx-muro vs OpenVoxDB | vx-muro (queued) vs OpenVoxDB |",
			"| Storage: database (GB) | 0.571 (n=3) | 0.571 (n=3) | 1.88 (n=3) | vx-muro | vx-muro (queued) |",
			"| Ingest, fill: first command to all queryable (s) | 48 (47–49, n=3) | 35 (n=3) | 50 (49–51, n=3) | vx-muro (ranges overlap) | vx-muro (queued) |",
		} {
			Expect(md).To(ContainSubstring(want), "markdown")
		}
	})
})

// filled is the whole numbers fill sets: large, so that a byte count still
// shows once summarize has rounded it to GB.
const filled = 1_000_000_000

// fill sets every exported field under v to a non-zero value: filled for a
// whole number, 1 for a float, one element for a slice or a map.
func fill(v reflect.Value) {
	switch v.Kind() {
	case reflect.Struct:
		for i := range v.NumField() {
			if v.Type().Field(i).IsExported() {
				fill(v.Field(i))
			}
		}
	case reflect.Pointer:
		v.Set(reflect.New(v.Type().Elem()))
		fill(v.Elem())
	case reflect.Slice:
		v.Set(reflect.MakeSlice(v.Type(), 1, 1))
		fill(v.Index(0))
	case reflect.Map:
		key, elem := reflect.New(v.Type().Key()).Elem(), reflect.New(v.Type().Elem()).Elem()
		fill(key)
		fill(elem)
		v.Set(reflect.MakeMap(v.Type()))
		v.SetMapIndex(key, elem)
	case reflect.String:
		v.SetString("x")
	case reflect.Bool:
		v.SetBool(true)
	case reflect.Int, reflect.Int64:
		v.SetInt(filled)
	case reflect.Uint32, reflect.Uint64:
		v.SetUint(filled)
	case reflect.Float64:
		v.SetFloat(1)
	case reflect.Interface: // Config's values, which summarize does not read
	default:
		ginkgo.Fail("fill: no value for a " + v.Kind().String())
	}
}

// summarize reads compare.json by the names of its fields, and drops a row
// whose name it does not find without a word.
var _ = ginkgo.Describe("summarize against a marshalled CompareReport", func() {
	ginkgo.It("finds every figure it reads", func() {
		var rep CompareReport
		fill(reflect.ValueOf(&rep).Elem())
		// Partial disk writes are left out.
		rep.Fill.WriteBytesPartial, rep.FullChange.WriteBytesPartial, rep.PacedWritePartial = false, false, false
		b, err := json.Marshal(rep)
		Expect(err).NotTo(HaveOccurred())
		run := ginkgo.GinkgoT().TempDir()
		writeUnit(run, "a-h1000", "vx-muro", "r1", string(b),
			`{"storage":{"total_bytes":2000000000,"database_bytes":2000000000},"cold_start_seconds":2,"openvoxdb_retries":2,
			"recovery":{"empty_start_seconds":2,"backup_seconds":2},"footprint":{"listen_ports":[1],"config_files":["a"]}}`, "done")

		s, err := summarize(run)
		Expect(err).NotTo(HaveOccurred())
		for _, m := range metrics {
			Expect(findRow(s.Scenarios[0].Rows, m.name).Values["vx-muro"].Median).NotTo(BeZero(), m.name)
		}
		// Sums, which one renamed part would leave non-zero.
		for name, want := range map[string]float64{
			"Ingest: visibility polls that failed (retried)":     3 * filled,
			"Host noise: swap traffic, worst phase mean (MiB/s)": 2,
		} {
			Expect(findRow(s.Scenarios[0].Rows, name).Values["vx-muro"].Median).To(Equal(want), name)
		}
	})
})

// test/compareeta reads compare.json without this package's types, and takes
// a name it does not find for 0 s.
var _ = ginkgo.Describe("the estimator's compare.json", func() {
	ginkgo.It("has only names a CompareReport has", func() {
		f, err := os.Open("../compareeta/testdata/compare.json")
		Expect(err).NotTo(HaveOccurred())
		ginkgo.DeferCleanup(f.Close)
		dec := json.NewDecoder(f)
		dec.DisallowUnknownFields()
		Expect(dec.Decode(&CompareReport{})).To(Succeed())
	})
})

var _ = ginkgo.Describe("verdicts", func() {
	ginkgo.It("judges every compared backend against OpenVoxDB", func() {
		saved := backends
		ginkgo.DeferCleanup(func() { backends = saved })
		backends = append(slices.Clone(saved), "vx-muro-next")
		v := verdicts(map[string]Stat{"openvoxdb": {raw: 2}, "vx-muro-next": {raw: 1}})
		Expect(v).To(HaveKey("vx-muro-next"))
		Expect(v).NotTo(HaveKey("openvoxdb"))
	})

	ginkgo.It("calls equal medians a tie, not an overlap", func() {
		run := ginkgo.GinkgoT().TempDir()
		for _, b := range []string{"vx-muro", "openvoxdb"} {
			writeUnit(run, "c-h1000", b, "r1", `{"fill":{"visible_seconds":90}}`, `{"storage":{"total_bytes":1}}`, "done")
		}
		s, err := summarize(run)
		Expect(err).NotTo(HaveOccurred())
		fill := findRow(s.Scenarios[0].Rows, "Ingest, fill: first command to all queryable (s)")
		Expect(fill.Verdicts["vx-muro"]).To(Equal(Verdict{Winner: "tie"}))
		Expect(s.markdown()).To(MatchRegexp(`\| Ingest, fill: first command to all queryable \(s\).*\| tie \|`))
	})
})
