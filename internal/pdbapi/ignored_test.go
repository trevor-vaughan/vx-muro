package pdbapi

import (
	"log/slog"
	"path/filepath"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"github.com/prometheus/client_golang/prometheus/testutil"

	"github.com/voxpupuli/vx-muro/internal/testenv"
)

// A command older than what is stored is answered 200 all the same, so only
// the log and the counter say that it changed nothing.
var _ = Describe("a command that is ignored as older than stored data", func() {
	const (
		host    = "a.example.com"
		neverRe = "deactivated a host vx-muro has never seen; check the certname"
	)

	DescribeTable("says so, and not that it was applied",
		func(queued bool) {
			log, buf := debugLog()
			var e *env
			prefix, took := "", "duration_seconds"
			if queued {
				e = newQueuedEnv(1<<20, testenv.Patience, log)
				prefix, took = "queued ", "waited_seconds"
			} else {
				e = newEnv(GinkgoTB())
				e.api.log = log
			}
			// send waits for the command to be done with, applied or not.
			send := func(name, version string, body []byte) {
				GinkgoHelper()
				wantUUID(e.do(from(senderCN, cmdRequest(name, version, host, body))))
				if queued {
					eventually("spool empty", queueEmpty(e.q))
				}
			}
			ignored := func(name string) float64 { return testutil.ToFloat64(e.m.CommandsIgnored.WithLabelValues(name)) }

			send("replace_facts", "5", factsBody(host, 10, `{}`))
			send("replace_catalog", "9", catalogBody(host, 20))
			Expect(logged(buf, prefix+"command applied")).To(HaveLen(2))
			Expect(logged(buf, prefix+"command applied")[0]).To(HaveKeyWithValue(took, BeNumerically(">=", 0)))
			Expect(logged(buf, prefix+"command applied")[0]).NotTo(Or(HaveKey("duration"), HaveKey("waited")))

			send("replace_facts", "5", factsBody(host, 9, `{}`))
			send("replace_catalog", "9", catalogBody(host, 19))
			send("deactivate_node", "3", deactivateBody(host, 15))

			Expect(logged(buf, prefix+"command applied")).To(HaveLen(2), "an ignored command logged as applied:\n%s", buf.String())
			recs := logged(buf, prefix+"command ignored: older than stored data")
			Expect(recs).To(HaveLen(3), "log:\n%s", buf.String())
			for i, want := range []struct {
				command, produced, stored string
			}{
				{"replace_facts", "2026-12-16T10:09:00.000Z", "2026-12-16T10:10:00.000Z"},
				{"replace_catalog", "2026-12-16T10:19:00.000Z", "2026-12-16T10:20:00.000Z"},
				{"deactivate_node", "2026-12-16T10:15:00.000Z", "2026-12-16T10:20:00.000Z"},
			} {
				Expect(recs[i]).To(And(HaveKeyWithValue("level", "WARN"), HaveKeyWithValue("command", want.command),
					HaveKeyWithValue("certname", host), HaveKeyWithValue("sender", senderCN),
					HaveKeyWithValue("producer_timestamp", want.produced),
					HaveKeyWithValue("stored_producer_timestamp", want.stored)))
				Expect(ignored(want.command)).To(Equal(1.0), want.command)
			}
			Expect(logged(buf, neverRe)).To(BeEmpty(), "a known host")
		},
		Entry("committed", false),
		Entry("queued", true),
	)

	It("says so too of commands replayed from the spool at start", func() {
		e := newEnv(GinkgoTB())
		for _, body := range []struct {
			name, version string
			body          []byte
		}{
			{"replace_facts", "5", factsBody(host, 10, `{}`)},
			{"replace_catalog", "9", catalogBody(host, 20)},
		} {
			wantUUID(e.do(from(senderCN, cmdRequest(body.name, body.version, host, body.body))))
		}
		path := filepath.Join(GinkgoT().TempDir(), "spool.db")
		spoolAt(path,
			spooled("replace_facts", "5", host, factsBody(host, 9, `{}`)),
			spooled("replace_catalog", "9", host, catalogBody(host, 19)),
			// As old as the stored facts: a redelivery, which is applied.
			spooled("replace_facts", "5", host, factsBody(host, 10, `{}`)))

		log, buf := debugLog()
		_, q := startQueued(e, path, log)
		eventually("spool empty", queueEmpty(q))

		var ignored []any
		for _, r := range logged(buf, "queued command ignored: older than stored data") {
			ignored = append(ignored, r["command"])
		}
		Expect(ignored).To(ConsistOf("replace_facts", "replace_catalog"), "log:\n%s", buf.String())
		applied := logged(buf, "queued command applied")
		Expect(applied).To(HaveLen(1), "log:\n%s", buf.String())
		Expect(applied[0]).To(HaveKeyWithValue("command", "replace_facts"))
		for _, name := range []string{"replace_facts", "replace_catalog"} {
			Expect(testutil.ToFloat64(e.m.CommandsIgnored.WithLabelValues(name))).To(Equal(1.0), name)
		}
	})

	DescribeTable("warns once of a deactivation of a host never seen",
		func(queued bool) {
			log, buf := debugLog()
			var e *env
			prefix := ""
			if queued {
				e = newQueuedEnv(1<<20, testenv.Patience, log)
				prefix = "queued "
			} else {
				e = newEnv(GinkgoTB())
				e.api.log = log
			}
			// The second is a redelivery: applied, not ignored.
			for range 2 {
				wantUUID(e.do(from(senderCN, cmdRequest("deactivate_node", "3", host, deactivateBody(host, 0)))))
				if queued {
					eventually("spool empty", queueEmpty(e.q))
				}
			}
			recs := logged(buf, neverRe)
			Expect(recs).To(HaveLen(1), "log:\n%s", buf.String())
			Expect(recs[0]).To(And(HaveKeyWithValue("level", slog.LevelWarn.String()),
				HaveKeyWithValue("certname", host), HaveKeyWithValue("sender", senderCN)))
			Expect(logged(buf, prefix+"command applied")).To(HaveLen(2))
			Expect(logged(buf, prefix+"command ignored: older than stored data")).To(BeEmpty())
			Expect(testutil.ToFloat64(e.m.CommandsIgnored.WithLabelValues("deactivate_node"))).To(BeZero())
		},
		Entry("committed", false),
		Entry("queued", true),
	)
})
