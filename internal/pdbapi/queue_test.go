package pdbapi

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"reflect"
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing/iotest"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/testutil"
	"github.com/voxpupuli/vx-muro/internal/config"
	"github.com/voxpupuli/vx-muro/internal/metrics"
	"github.com/voxpupuli/vx-muro/internal/store"
	"github.com/voxpupuli/vx-muro/internal/testenv"
	"github.com/voxpupuli/vx-muro/internal/wire"
)

// newQueuedEnv is newEnv with command_ack: queued and a queue of size
// bytes, logging to log (nil: discarded). The queue is closed at cleanup.
func newQueuedEnv(size int64, writeTimeout time.Duration, log *slog.Logger) *env {
	GinkgoHelper()
	e := newEnv(GinkgoTB())
	if log == nil {
		log = slog.New(slog.NewTextHandler(io.Discard, nil))
	}
	cfg := config.Config{WriteTimeout: writeTimeout, MaxRequestBytes: testMax, CommandAck: config.AckQueued, CommandQueueSize: size,
		CommandSpoolPath: filepath.Join(GinkgoT().TempDir(), "spool.db")}
	var err error
	e.h, e.q, err = New(e.st, e.idx, e.rec, cfg, e.m, log)
	Expect(err).NotTo(HaveOccurred())
	e.api = e.h.(*api)
	DeferCleanup(func() { e.q.Close(time.Now().Add(time.Second)) })
	return e
}

// stats is Queue.Stats, failing the spec on a spool error.
func stats(q *Queue) (depth int, bytes int64, oldest time.Duration) {
	GinkgoHelper()
	depth, bytes, oldest, err := q.Stats(context.Background())
	Expect(err).NotTo(HaveOccurred())
	return depth, bytes, oldest
}

// rowSize is what a command for a host of one letter, with document doc,
// gzipped, and no staged records takes in the spool.
func rowSize(doc []byte) int64 {
	GinkgoHelper()
	row, err := store.NewSpoolRow(store.SpoolEntry{Certname: "a", Body: gz(doc)})
	Expect(err).NotTo(HaveOccurred())
	return row.Size()
}

// held is the decoded size the queue holds in memory.
func held(q *Queue) int64 {
	q.mu.Lock()
	defer q.mu.Unlock()
	return q.memBytes
}

// eventually polls cond until it holds.
func eventually(what string, cond func() bool) {
	GinkgoHelper()
	Eventually(cond).WithPolling(time.Millisecond).Should(BeTrue(), what)
}

func (e *env) hasHost(certname string) bool {
	GinkgoHelper()
	_, found, err := e.st.Host(context.Background(), certname)
	Expect(err).NotTo(HaveOccurred())
	return found
}

// heldWriter is a log's output that holds the one record of msg: it closes
// reached when given it and returns once release is closed.
type heldWriter struct {
	msg              string
	reached, release chan struct{}
}

func (w *heldWriter) Write(p []byte) (int, error) {
	if bytes.Contains(p, []byte(w.msg)) {
		close(w.reached)
		<-w.release
	}
	return len(p), nil
}

// queueEmpty is the eventually condition for a drained spool.
func queueEmpty(q *Queue) func() bool {
	return func() bool { depth, _, _ := stats(q); return depth == 0 }
}

// spoolAt adds commands to the spool file at path as the handler does,
// without a queue applying them: what a crash between the 200 and the
// store's commit leaves.
func spoolAt(path string, cmds ...store.SpoolEntry) {
	GinkgoHelper()
	spool, err := store.OpenSpool(path, slog.New(slog.DiscardHandler))
	Expect(err).NotTo(HaveOccurred())
	defer func() { Expect(spool.Close()).To(Succeed()) }()
	for _, c := range cmds {
		if c.ReceivedAt.IsZero() {
			c.ReceivedAt = time.Now()
		}
		row, err := store.NewSpoolRow(c)
		Expect(err).NotTo(HaveOccurred())
		_, err = spool.Add(context.Background(), row)
		Expect(err).NotTo(HaveOccurred())
	}
}

func spooled(command, version, certname string, body []byte) store.SpoolEntry {
	GinkgoHelper()
	return store.SpoolEntry{Command: command, Version: version, Certname: certname, Encoding: "gzip",
		Size: int64(len(body)), Body: gz(body)}
}

// startQueued starts queued mode over e's store with the spool at path.
func startQueued(e *env, path string, log *slog.Logger) (*api, *Queue) {
	GinkgoHelper()
	if log == nil {
		log = slog.New(slog.NewTextHandler(io.Discard, nil))
	}
	cfg := config.Config{WriteTimeout: testenv.Patience, MaxRequestBytes: testMax, CommandAck: config.AckQueued,
		CommandQueueSize: 1 << 20, CommandSpoolPath: path}
	h, q, err := New(e.st, e.idx, e.rec, cfg, e.m, log)
	Expect(err).NotTo(HaveOccurred())
	DeferCleanup(func() { q.Close(time.Now().Add(time.Second)) })
	return h.(*api), q
}

func expandingLeaves() []byte { return leafyFacts("a", `{"":0}`) }

func expandingCatalog() []byte {
	_, _, body := hostile["parameters"]()
	return body
}

// declaredSize charges a scripted queue's commands the size they were
// spooled with.
func declaredSize(e store.SpoolEntry) int64 { return e.Size }

// applyAs is a scripted write: a command it does not fail is applied.
func applyAs(write func(context.Context, time.Time) error) applyFunc {
	return func(ctx context.Context, deadline time.Time) (store.CommandResult, error) {
		return store.CommandResult{Applied: true}, write(ctx, deadline)
	}
}

// scriptedQueue starts a queue over a fresh spool of the given commands
// (by certname), whose prepare hands out apply from script, and logs to
// io.Discard.
func scriptedQueue(m *metrics.Metrics, apply func(certname string) error, certnames ...string) (*Queue, *store.Spool) {
	GinkgoHelper()
	path := filepath.Join(GinkgoT().TempDir(), "spool.db")
	var cmds []store.SpoolEntry
	for _, c := range certnames {
		cmds = append(cmds, store.SpoolEntry{Command: "replace_facts", Version: "5", Certname: c, Size: 10, Body: []byte(c)})
	}
	spoolAt(path, cmds...)
	spool, err := store.OpenSpool(path, slog.New(slog.DiscardHandler))
	Expect(err).NotTo(HaveOccurred())
	prepare := func(e store.SpoolEntry, _ bool) (applyFunc, int64, error) {
		return applyAs(func(context.Context, time.Time) error { return apply(e.Certname) }), 10, nil
	}
	q, err := newQueue(spool, 1<<20, testenv.Patience, declaredSize, prepare, func(error) {}, m, slog.New(slog.NewTextHandler(io.Discard, nil)))
	Expect(err).NotTo(HaveOccurred())
	DeferCleanup(func() { q.Close(time.Now().Add(time.Second)) })
	return q, spool
}

// openSpoolWithRows spools cmds at a fresh path, opens that spool for the
// rest of the spec, and returns it with the rows as read back, wantRows of
// them.
func openSpoolWithRows(wantRows int, cmds ...store.SpoolEntry) (*store.Spool, []store.SpoolEntry) {
	GinkgoHelper()
	path := filepath.Join(GinkgoT().TempDir(), "spool.db")
	spoolAt(path, cmds...)
	spool, err := store.OpenSpool(path, slog.New(slog.DiscardHandler))
	Expect(err).NotTo(HaveOccurred())
	DeferCleanup(func() { Expect(spool.Close()).To(Succeed()) })
	rows, err := spool.After(context.Background(), 0, 10)
	Expect(err).NotTo(HaveOccurred())
	Expect(rows).To(HaveLen(wantRows))
	return spool, rows
}

var _ = Describe("the command queue", func() {
	It("is absent in committed mode", func() {
		e := newEnv(GinkgoTB())
		Expect(e.q).To(BeNil(), "command_ack committed: New returned a queue")
	})

	// A queued-mode command is answered 200 while the writer is busy, and
	// applied once it is free.
	It("answers before applying", func() {
		e := newQueuedEnv(1<<20, testenv.Patience, nil)
		release := blockWriter(e.st)
		start := time.Now()
		wantUUID(e.send("replace_facts", "5", "a", factsBody("a", 0, `{"kernel":"Linux"}`)))
		// Well under write_timeout, which a wait for the writer could last.
		Expect(time.Since(start)).To(BeNumerically("<", 30*time.Second), "queued command answered late")
		Expect(e.hasHost("a")).To(BeFalse(), "stored while the writer was blocked")
		depth, bytes, _ := stats(e.q)
		Expect(depth).To(Equal(1))
		Expect(bytes).To(Equal(rowSize(factsBody("a", 0, `{"kernel":"Linux"}`))), "the row's size (body as received, no records)")
		release()
		eventually("facts applied", func() bool { return e.hasHost("a") })
		eventually("queue empty", queueEmpty(e.q))
	})

	// The refusals queued mode still makes before answering are those that
	// need no look inside the document: command, version, certname in the
	// query string, content encoding and size.
	It("makes the refusals that need no look inside the document before answering", func() {
		e := newQueuedEnv(1<<20, testenv.Patience, nil)
		blockWriter(e.st)
		wantError(e.send("store_report", "8", "a", []byte(`{}`)), http.StatusBadRequest, "store report")
		wantError(e.send("replace_facts", "4", "a", factsBody("a", 0, `{}`)), http.StatusBadRequest, "replace_facts", "4")
		wantError(e.send("replace_facts", "5", "", factsBody("a", 0, `{}`)), http.StatusBadRequest, "certname is required")
		r := cmdRequest("replace_facts", "5", "a", factsBody("a", 0, `{}`))
		r.Header.Set("Content-Encoding", "br")
		wantError(e.do(r), http.StatusBadRequest, "br")
		big := factsBody("a", 0, fmt.Sprintf(`{"x":%q}`, strings.Repeat("y", testMax)))
		wantError(e.send("replace_facts", "5", "a", big), http.StatusRequestEntityTooLarge, "max_request_bytes")
		r = cmdRequest("replace_facts", "5", "a", []byte(strings.Repeat("x", testMax+1)))
		r.Header.Del("Content-Encoding")
		r.Body = io.NopCloser(strings.NewReader(strings.Repeat("x", testMax+1)))
		r.ContentLength = -1
		wantError(e.do(r), http.StatusRequestEntityTooLarge, "max_request_bytes")
		wantError(e.do(gzipBomb("a")), http.StatusRequestEntityTooLarge, "max_request_bytes")
		wantError(e.do(negativeLength("a")), http.StatusBadRequest, "X-Uncompressed-Length")
		depth, _, _ := stats(e.q)
		Expect(depth).To(BeZero(), "depth after refusals")
	})

	// A body cut short (a read timeout, malformed chunks, a client that
	// stopped sending but still listens) must not look like a 200: the
	// command is in no spool.
	It("refuses a body that cannot be read to its end, counting it unless the client is gone", func() {
		e := newQueuedEnv(1<<20, testenv.Patience, nil)
		cut := io.MultiReader(strings.NewReader(`{"certname":`), iotest.ErrReader(io.ErrUnexpectedEOF))
		wantError(e.do(httptest.NewRequest(http.MethodPost, commandURL, cut)), http.StatusBadRequest, "replace_facts", "unexpected EOF")
		Expect(testutil.ToFloat64(e.m.CommandsRefused.WithLabelValues(refusedInvalid))).To(Equal(1.0), "refused{invalid}")

		ctx, cancel := context.WithCancel(context.Background())
		w := e.do(httptest.NewRequest(http.MethodPost, commandURL, cancelingReader{cancel}).WithContext(ctx))
		wantError(w, http.StatusServiceUnavailable, "not stored")
		Expect(testutil.ToFloat64(e.m.CommandsRefused.WithLabelValues(refusedInvalid))).To(Equal(1.0), "refused{invalid}, client gone")
		depth, _, _ := stats(e.q)
		Expect(depth).To(BeZero(), "spooled")
	})

	// A command that could not be spooled must not be answered 200, nor
	// keep the room it had reserved: enough of them would fill the queue.
	It("answers 500 when the spool cannot take a command, and gives its room back", func() {
		e := newQueuedEnv(1<<20, testenv.Patience, nil)
		db, err := sql.Open(sql.Drivers()[0], e.api.cfg.CommandSpoolPath)
		Expect(err).NotTo(HaveOccurred())
		DeferCleanup(func() { Expect(db.Close()).To(Succeed()) })
		_, err = db.Exec(`ALTER TABLE spool RENAME TO spool_away`)
		Expect(err).NotTo(HaveOccurred())
		wantError(e.send("replace_facts", "5", "a", factsBody("a", 0, `{}`)), http.StatusInternalServerError, "replace_facts", "internal error")
		e.q.mu.Lock()
		reserved := e.q.spoolBytes
		e.q.mu.Unlock()
		Expect(reserved).To(BeZero(), "bytes still reserved")
		_, err = db.Exec(`ALTER TABLE spool_away RENAME TO spool`)
		Expect(err).NotTo(HaveOccurred())
		wantUUID(e.send("replace_facts", "5", "b", factsBody("b", 0, `{}`)))
		eventually("b applied", func() bool { return e.hasHost("b") })
		Expect(e.hasHost("a")).To(BeFalse(), "a, answered 500, stored")
	})

	// The records are taken with the 200, while they are this compile's, and
	// must reach the store with the catalog, whichever start applies it. The
	// matched set is not stored: Materialises shows it was used.
	DescribeTable("stores the staged collection records of a queued catalog",
		func(restart bool) {
			e := newQueuedEnv(1<<20, testenv.Patience, nil)
			body := catalogBody("a", 0, `{"type":"Sshkey","title":"k","exported":false,"tags":["sshkey"],"parameters":{"key":"k"}}`)
			c, err := wire.DecodeCatalog(bytes.NewReader(body))
			Expect(err).NotTo(HaveOccurred())
			digest := strings.Repeat("d1", 32)
			e.rec.stageMatched("a", "Sshkey", `["f"]`, digest, map[wire.Ref]string{c.Resources[0].Ref(): c.Resources[0].BodyDigest()})
			e.rec.stage("b", "Sshkey", `["f"]`, strings.Repeat("d2", 32))
			release := blockWriter(e.st)
			wantUUID(e.send("replace_catalog", "9", "a", body))
			q := e.q
			if restart {
				Expect(e.q.Close(time.Now())).To(Equal(1), "left in the spool")
				_, q = startQueued(e, e.api.cfg.CommandSpoolPath, nil)
			}
			release()
			eventually("queue empty", queueEmpty(q))
			got, err := e.st.Collections(context.Background(), "a")
			Expect(err).NotTo(HaveOccurred())
			Expect(got).To(HaveLen(1))
			Expect(got[0].Digest).To(Equal(digest))
			Expect(got[0].Materialises).To(BeTrue(), "matched set not used")
		},
		Entry("applied at once", false),
		Entry("replayed after a restart", true),
	)

	// Queued mode answers 200 before reading the document, as PuppetDB
	// does: a malformed document, one whose certname does not match the
	// query string's, or one over max_request_bytes once decompressed is
	// then dropped, logged with its certname and reason, and counted, and
	// the commands queued around it are applied.
	It("drops a document rejected after the answer, and applies the commands around it", func() {
		var buf syncBuffer
		e := newQueuedEnv(1<<20, testenv.Patience, slog.New(slog.NewJSONHandler(&buf, nil)))
		wantUUID(e.send("replace_facts", "5", "a", factsBody("a", 0, `{}`)))
		wantUUID(e.send("replace_facts", "5", "bad", []byte(`{"certname":`)))
		wantUUID(e.send("replace_catalog", "9", "other", catalogBody("mismatch", 0)))
		lying := cmdRequest("replace_facts", "5", "huge", factsBody("huge", 0, fmt.Sprintf(`{"x":%q}`, strings.Repeat("y", testMax))))
		lying.Header.Set("X-Uncompressed-Length", "100")
		wantUUID(e.do(lying))
		wantUUID(e.send("replace_facts", "5", "b", factsBody("b", 0, `{}`)))
		eventually("b applied", func() bool { return e.hasHost("b") })
		eventually("queue empty", queueEmpty(e.q))
		Expect(e.hasHost("a")).To(BeTrue(), "a applied")
		for _, h := range []string{"bad", "other", "mismatch", "huge"} {
			Expect(e.hasHost(h)).To(BeFalse(), "%s stored", h)
		}
		Expect(testutil.ToFloat64(e.m.QueuedCommandsRejected.WithLabelValues(refusedInvalid))).To(Equal(2.0), "rejected invalid")
		Expect(testutil.ToFloat64(e.m.QueuedCommandsRejected.WithLabelValues(refusedTooLarge))).To(Equal(1.0), "rejected too_large")
		Expect(testutil.ToFloat64(e.m.QueuedCommandRetries)).To(Equal(0.0), "retries (a rejected document is not retried)")
		logged := map[string]string{}
		for _, line := range strings.Split(strings.TrimSpace(buf.String()), "\n") {
			var rec map[string]any
			if json.Unmarshal([]byte(line), &rec) == nil && rec["msg"] == "queued command rejected" {
				logged[fmt.Sprint(rec["certname"])] = fmt.Sprint(rec["reason"])
			}
		}
		Expect(logged).To(Equal(map[string]string{"bad": refusedInvalid, "other": refusedInvalid, "huge": refusedTooLarge}), "rejections logged; log:\n%s", buf.String())
	})

	// Such a document is the sender's fault, not the store's: retrying it
	// would hold up every command behind it for good.
	It("drops facts over the store's limits without retrying, and applies the commands after them", func() {
		e := newQueuedEnv(1<<20, testenv.Patience, nil)
		wantUUID(e.send("replace_facts", "5", "huge", factsBody("huge", 0, expandingFacts())))
		wantUUID(e.send("replace_facts", "5", "deep", factsBody("deep", 0, deepFacts())))
		wantUUID(e.send("replace_facts", "5", "b", factsBody("b", 0, `{}`)))
		eventually("b applied", func() bool { return e.hasHost("b") })
		eventually("queue empty", queueEmpty(e.q))
		Expect(e.hasHost("huge")).To(BeFalse(), "huge stored")
		Expect(e.hasHost("deep")).To(BeFalse(), "deep stored")
		Expect(testutil.ToFloat64(e.m.QueuedCommandsRejected.WithLabelValues(refusedInvalid))).To(Equal(2.0), "rejected invalid")
		Expect(testutil.ToFloat64(e.m.QueuedCommandRetries)).To(Equal(0.0), "retries")
	})

	// A command arriving to a full queue waits for room until
	// write_timeout, then gets a 503 naming command_queue_size, is counted,
	// and is never applied, while the queued ones are.
	It("answers 503 to a command arriving to a full queue", func() {
		one := rowSize(factsBody("a", 0, `{}`))
		e := newQueuedEnv(3*one, testenv.Patience, nil)
		release := blockWriter(e.st)
		for _, h := range []string{"a", "b", "c"} {
			wantUUID(e.send("replace_facts", "5", h, factsBody(h, 0, `{}`)))
		}
		// This request waits 200ms for room; the queued writes may take longer.
		e.api.cfg.WriteTimeout = 200 * time.Millisecond
		start := time.Now()
		wantError(e.send("replace_facts", "5", "d", factsBody("d", 0, `{}`)), http.StatusServiceUnavailable,
			"replace_facts", "d", "command_queue_size")
		Expect(time.Since(start)).To(BeNumerically(">=", 150*time.Millisecond), "refused too early, want after waiting about write_timeout (200ms)")
		Expect(time.Since(start)).To(BeNumerically("<=", 2*time.Second), "refused too late, want after waiting about write_timeout (200ms)")
		Expect(testutil.ToFloat64(e.m.CommandQueueFull)).To(Equal(1.0), "queue full count")
		release()
		for _, h := range []string{"a", "b", "c"} {
			eventually(h+" applied", func() bool { return e.hasHost(h) })
		}
		Expect(e.hasHost("d")).To(BeFalse(), "refused command was applied")
	})

	// A command arriving to a full queue is queued, not refused, when room
	// frees before its deadline.
	It("queues a command that arrives to a full queue when room frees in time", func() {
		e := newQueuedEnv(int64(len(gz(factsBody("a", 0, `{}`)))), testenv.Patience, nil)
		release := blockWriter(e.st)
		wantUUID(e.send("replace_facts", "5", "a", factsBody("a", 0, `{}`)))
		start := time.Now()
		go func() {
			time.Sleep(100 * time.Millisecond)
			release()
		}()
		wantUUID(e.send("replace_facts", "5", "b", factsBody("b", 0, `{}`)))
		Expect(time.Since(start)).To(BeNumerically(">=", 50*time.Millisecond), "answered before the queue had room")
		eventually("b applied", func() bool { return e.hasHost("b") })
		Expect(testutil.ToFloat64(e.m.CommandQueueFull)).To(Equal(0.0), "queue full count")
	})

	// Queued commands are applied in the order they were answered: of facts
	// with one producer_timestamp, the last sent wins, and a deactivation
	// sent after a host's catalog leaves it deactivated.
	It("applies commands in the order they were answered", func() {
		e := newQueuedEnv(1<<20, testenv.Patience, nil)
		release := blockWriter(e.st)
		for i := range 40 {
			wantUUID(e.send("replace_facts", "5", "a", factsBody("a", 0, fmt.Sprintf(`{"n":%d}`, i))))
			if i == 20 {
				wantUUID(e.send("replace_catalog", "9", "b", catalogBody("b", 1)))
				wantUUID(e.send("deactivate_node", "3", "b", deactivateBody("b", 2)))
			}
		}
		release()
		eventually("queue empty", queueEmpty(e.q))
		vals, _, found, err := e.st.Facts(context.Background(), "a")
		Expect(err).NotTo(HaveOccurred())
		Expect(found).To(BeTrue(), "facts found")
		Expect(fmt.Sprint(vals["n"])).To(Equal("39"), "n (the last sent)")
		h, found, err := e.st.Host(context.Background(), "b")
		Expect(err).NotTo(HaveOccurred())
		Expect(found).To(BeTrue(), "host b found")
		Expect(h.DeactivatedAt.IsZero()).To(BeFalse(), "b not deactivated: %+v", h)
	})

	It("reports the queue depth and the oldest command's age", func() {
		e := newQueuedEnv(1<<20, testenv.Patience, nil)
		release := blockWriter(e.st)
		// The spool keeps whole milliseconds, so an age can start that much early.
		start := time.Now().Truncate(time.Millisecond)
		wantUUID(e.send("replace_facts", "5", "a", factsBody("a", 0, `{}`)))
		time.Sleep(50 * time.Millisecond)
		wantUUID(e.send("replace_facts", "5", "b", factsBody("b", 0, `{}`)))
		depth, bytes, oldest := stats(e.q)
		Expect(depth).To(Equal(2))
		Expect(bytes).To(BeNumerically(">", 0))
		Expect(oldest).To(BeNumerically(">=", 50*time.Millisecond))
		Expect(oldest).To(BeNumerically("<=", time.Since(start)))
		release()
		eventually("queue empty", func() bool { depth, bytes, oldest := stats(e.q); return depth == 0 && bytes == 0 && oldest == 0 })
	})

	// A queued command whose write fails for a reason that is not its
	// document (here, not committed within write_timeout while the writer
	// is held) stays spooled, is logged at WARN and counted as retried, and
	// is applied once the store can take it, in order: of two facts with one
	// producer_timestamp, the second wins.
	It("retries a command whose write failed for a reason other than its document", func() {
		var buf syncBuffer
		e := newQueuedEnv(1<<20, 250*time.Millisecond, slog.New(slog.NewJSONHandler(&buf, nil)))
		release := blockWriter(e.st)
		wantUUID(e.send("replace_facts", "5", "a", factsBody("a", 0, `{"n":1}`)))
		wantUUID(e.send("replace_facts", "5", "a", factsBody("a", 0, `{"n":2}`)))
		eventually("retry counted", func() bool { return testutil.ToFloat64(e.m.QueuedCommandRetries) >= 1 })
		depth, _, _ := stats(e.q)
		Expect(depth).To(Equal(2), "spool holds the commands while the store cannot take them")
		release()
		eventually("spool empty", queueEmpty(e.q))
		vals, _, _, err := e.st.Facts(context.Background(), "a")
		Expect(err).NotTo(HaveOccurred())
		Expect(fmt.Sprint(vals["n"])).To(Equal("2"), "a's facts %v, the last answered", vals)
		Expect(buf.String()).To(ContainSubstring(`"msg":"queued command not stored; retrying"`), "WARN for the retry")
	})

	// Close applies what is queued when the writer can, and refuses
	// commands that arrive after it with a 503.
	It("drains on Close, then refuses with 503", func() {
		e := newQueuedEnv(1<<20, testenv.Patience, nil)
		release := blockWriter(e.st)
		for _, h := range []string{"a", "b", "c"} {
			wantUUID(e.send("replace_facts", "5", h, factsBody(h, 0, `{}`)))
		}
		go func() {
			time.Sleep(50 * time.Millisecond)
			release()
		}()
		Expect(e.q.Close(time.Now().Add(testenv.Patience))).To(BeZero(), "left in the spool")
		for _, h := range []string{"a", "b", "c"} {
			Expect(e.hasHost(h)).To(BeTrue(), "%s not applied by Close", h)
		}
		wantError(e.send("replace_facts", "5", "d", factsBody("d", 0, `{}`)), http.StatusServiceUnavailable, "shutting down")
	})

	// Close returns by its deadline when the writer cannot apply the queue,
	// leaves what it could not apply in the spool (logged with the count,
	// not counted as failed), and the next start applies it, in order.
	It("returns from Close by its deadline, leaving the queue for the next start", func() {
		var buf syncBuffer
		// A write deadline far past testenv.Patience: a Close that waited for
		// the writer, held until release, would not return in time. How soon
		// after drainBy it does return depends on how busy the machine is.
		e := newQueuedEnv(1<<20, time.Hour, slog.New(slog.NewJSONHandler(&buf, nil)))
		release := sync.OnceFunc(blockWriter(e.st))
		defer release()
		for _, h := range []string{"a", "b", "c"} {
			wantUUID(e.send("replace_facts", "5", h, factsBody(h, 0, `{}`)))
		}
		closed := make(chan int, 1)
		go func() { closed <- e.q.Close(time.Now().Add(200 * time.Millisecond)) }()
		var left int
		Eventually(closed).Should(Receive(&left), "Close waited for the blocked writer")
		Expect(left).To(Equal(3), "left in the spool")
		Expect(testutil.ToFloat64(e.m.QueuedCommandRetries)).To(Equal(0.0), "retries (left for the next start is not retried now)")
		Expect(buf.String()).To(ContainSubstring(`"commands":3`), "what was left logged with its count")
		release()
		for _, h := range []string{"a", "b", "c"} {
			Expect(e.hasHost(h)).To(BeFalse(), "%s stored though its write was abandoned", h)
		}
		m := metrics.New(prometheus.NewRegistry())
		_, q, err := New(e.st, e.idx, e.rec, e.api.cfg, m, slog.New(slog.NewTextHandler(io.Discard, nil)))
		Expect(err).NotTo(HaveOccurred())
		DeferCleanup(func() { q.Close(time.Now().Add(time.Second)) })
		Expect(testutil.ToFloat64(m.QueuedCommandsReplayed)).To(Equal(3.0), "replayed")
		for _, h := range []string{"a", "b", "c"} {
			eventually(h+" applied after the restart", func() bool { return e.hasHost(h) })
		}
		eventually("spool empty", queueEmpty(q))
	})

	// A command whose preparation panics after its 200 is rejected (its
	// document caused it: reason internal), logged and removed from the
	// spool, and the queue goes on with the next command.
	It("contains a panic while preparing a command", func() {
		e := newEnv(GinkgoTB())
		spool, err := store.OpenSpool(filepath.Join(GinkgoT().TempDir(), "spool.db"), slog.New(slog.DiscardHandler))
		Expect(err).NotTo(HaveOccurred())
		applied := make(chan struct{})
		prepare := func(se store.SpoolEntry, _ bool) (applyFunc, int64, error) {
			if se.Certname == "bad" {
				panic("bad document")
			}
			return applyAs(func(context.Context, time.Time) error { close(applied); return nil }), 10, nil
		}
		q, err := newQueue(spool, 1<<20, testenv.Patience, declaredSize, prepare, func(error) {}, e.m, slog.New(slog.NewTextHandler(io.Discard, nil)))
		Expect(err).NotTo(HaveOccurred())
		DeferCleanup(func() { q.Close(time.Now().Add(time.Second)) })
		for _, c := range []string{"bad", "good"} {
			Expect(q.push(context.Background(), time.Now().Add(testenv.Patience),
				store.SpoolEntry{ReceivedAt: time.Now(), Command: "replace_facts", Version: "5", Certname: c, Size: 10, Body: []byte("{}")})).To(Succeed())
		}
		Eventually(applied).Should(BeClosed(), "the command after the panic was not applied")
		eventually("spool empty", queueEmpty(q))
		Expect(testutil.ToFloat64(e.m.QueuedCommandsRejected.WithLabelValues(refusedInternal))).To(Equal(1.0), "rejected internal")
	})

	// Measuring a command runs on the queue's own goroutine, where a panic
	// would stop the process, at every start again. The command is charged
	// the size it declared until it is decoded, then what that took.
	It("goes on when measuring a command panics, and charges it once it is decoded", func() {
		const declared, decoded = 10, 5000
		path := filepath.Join(GinkgoT().TempDir(), "spool.db")
		var cmds []store.SpoolEntry
		for _, c := range []string{"bad", "good"} {
			cmds = append(cmds, store.SpoolEntry{Command: "replace_facts", Version: "5", Certname: c, Size: declared, Body: []byte(c)})
		}
		spoolAt(path, cmds...)
		spool, err := store.OpenSpool(path, slog.New(slog.DiscardHandler))
		Expect(err).NotTo(HaveOccurred())
		size := func(e store.SpoolEntry) int64 {
			if e.Certname == "bad" {
				panic("cannot measure it")
			}
			return e.Size
		}
		decode, write := make(chan struct{}), make(chan struct{})
		openDecode, openWrite := sync.OnceFunc(func() { close(decode) }), sync.OnceFunc(func() { close(write) })
		applied := make(chan string, len(cmds))
		prepare := func(e store.SpoolEntry, _ bool) (applyFunc, int64, error) {
			<-decode
			n := int64(declared)
			if e.Certname == "bad" {
				n = decoded
			}
			return applyAs(func(context.Context, time.Time) error {
				<-write
				applied <- e.Certname
				return nil
			}), n, nil
		}
		q, err := newQueue(spool, 1<<20, testenv.Patience, size, prepare, func(error) {}, metrics.New(prometheus.NewRegistry()), slog.New(slog.DiscardHandler))
		Expect(err).NotTo(HaveOccurred())
		DeferCleanup(func() { q.Close(time.Now().Add(time.Second)) })
		DeferCleanup(openWrite)
		DeferCleanup(openDecode)
		// Each is charged its records too: none, spooled as [].
		none := int64(len("[]"))
		eventually("both charged what they declared", func() bool { return held(q) == 2*(declared+none) })
		openDecode()
		eventually("the first charged what decoding it took", func() bool { return held(q) == decoded+declared+2*none })
		openWrite()
		eventually("spool empty", queueEmpty(q))
		eventually("nothing held", func() bool { return held(q) == 0 })
		close(applied)
		var got []string
		for c := range applied {
			got = append(got, c)
		}
		Expect(got).To(ConsistOf("bad", "good"))
	})

	// A rewind prepares a command again that may have been applied and counted.
	It("counts an unchanged catalog the first time it is prepared, not again", func() {
		e := newEnv(GinkgoTB())
		e.mustSend("replace_catalog", "9", "a", catalogBody("a", 0))
		Expect(testutil.ToFloat64(e.m.CatalogsUnchanged)).To(BeZero(), "a new catalog")
		apply := func(minutes int, again bool) {
			GinkgoHelper()
			write, _, err := e.api.prepareQueued(spooled("replace_catalog", "9", "a", catalogBody("a", minutes)), again)
			Expect(err).NotTo(HaveOccurred())
			res, err := write(context.Background(), time.Now().Add(testenv.Patience))
			Expect(err).NotTo(HaveOccurred())
			Expect(res.Applied).To(BeTrue())
		}
		apply(1, true)
		Expect(testutil.ToFloat64(e.m.CatalogsUnchanged)).To(BeZero(), "prepared again")
		apply(2, false)
		Expect(testutil.ToFloat64(e.m.CatalogsUnchanged)).To(Equal(1.0), "prepared the first time")
	})

	// A command whose preparation panicked, dropped while an earlier
	// command's write is retried, is logged once: the rewinds that prepare
	// it again (its row stays until the earlier one is done) do not log the
	// panic and its stack again.
	It("logs a preparation panic once across retries", func() {
		path := filepath.Join(GinkgoT().TempDir(), "spool.db")
		spoolAt(path,
			store.SpoolEntry{Command: "replace_facts", Version: "5", Certname: "a", Size: 10, Body: []byte("a")},
			store.SpoolEntry{Command: "replace_facts", Version: "5", Certname: "bad", Size: 10, Body: []byte("bad")})
		spool, err := store.OpenSpool(path, slog.New(slog.DiscardHandler))
		Expect(err).NotTo(HaveOccurred())
		var failures atomic.Int32
		failures.Store(3)
		prepare := func(se store.SpoolEntry, _ bool) (applyFunc, int64, error) {
			if se.Certname == "bad" {
				panic("bad document")
			}
			return applyAs(func(context.Context, time.Time) error {
				// Long enough for bad to be prepared and dropped first.
				time.Sleep(50 * time.Millisecond)
				if failures.Add(-1) >= 0 {
					return errors.New("database or disk is full (13)")
				}
				return nil
			}), 10, nil
		}
		var buf syncBuffer
		m := metrics.New(prometheus.NewRegistry())
		q, err := newQueue(spool, 1<<20, testenv.Patience, declaredSize, prepare, func(error) {}, m, slog.New(slog.NewJSONHandler(&buf, nil)))
		Expect(err).NotTo(HaveOccurred())
		DeferCleanup(func() { q.Close(time.Now().Add(time.Second)) })
		eventually("spool empty", queueEmpty(q))
		Expect(testutil.ToFloat64(m.QueuedCommandRetries)).To(Equal(3.0), "retries (bad is prepared again after each)")
		Expect(strings.Count(buf.String(), "preparing a queued command panicked")).To(Equal(1), "times the preparation panic was logged")
	})

	// What command_queue_size bounds in memory: a command read back from
	// the spool is held at what decoding it can take, whatever
	// X-Uncompressed-Length said of it, until it is stored; the spool itself
	// counts bodies as received.
	It("charges a command what decoding it can take", func() {
		e := newQueuedEnv(1<<20, testenv.Patience, nil)
		release := blockWriter(e.st)
		pad := `{"type":"File","title":"/a","tags":[],"exported":false,"parameters":{"content":"` + strings.Repeat("x", 5000) + `"}}`
		body := catalogBody("a", 0, pad)
		r := cmdRequest("replace_catalog", "9", "a", body)
		r.Header.Del("X-Uncompressed-Length")
		wantUUID(e.do(r))
		// Each is charged its records too: none, spooled as [].
		none := int64(len("[]"))
		eventually("a held", func() bool { return held(e.q) == wire.CatalogSize(bytes.NewReader(body))+none })
		_, spoolBytes, _ := stats(e.q)
		Expect(spoolBytes).To(Equal(rowSize(body)), "spool bytes (as received)")
		// A header that understates the size changes nothing.
		b2 := catalogBody("b", 0, pad)
		r = cmdRequest("replace_catalog", "9", "b", b2)
		r.Header.Set("X-Uncompressed-Length", "10")
		wantUUID(e.do(r))
		eventually("b held", func() bool {
			return held(e.q) == wire.CatalogSize(bytes.NewReader(body))+wire.CatalogSize(bytes.NewReader(b2))+2*none
		})
		release()
		eventually("queue empty", func() bool { depth, bytes, _ := stats(e.q); return depth == 0 && bytes == 0 && held(e.q) == 0 })
	})

	// Facts wait for the writer as leaves, which can take far more than the
	// document did, so many such commands must not count as small, whatever
	// their headers say.
	It("charges queued facts the size of their leaves", func() {
		e := newQueuedEnv(1<<20, testenv.Patience, nil)
		release := blockWriter(e.st)
		const name, leaves = 10_000, 500
		body := factsBody("a", 0, fmt.Sprintf(`{%q:[0%s]}`, strings.Repeat("k", name), strings.Repeat(",0", leaves-1)))
		r := cmdRequest("replace_facts", "5", "a", body)
		r.Header.Set("X-Uncompressed-Length", "10")
		wantUUID(e.do(r))
		eventually("a held at its leaves' size", func() bool { return held(e.q) > name*leaves })
		release()
		eventually("queue empty", func() bool { depth, _, _ := stats(e.q); return depth == 0 && held(e.q) == 0 })
	})

	// Refused commands are done, and no longer charged, but their rows wait
	// for the ones before: behind a slow write, any number of them.
	It("holds nothing of the refused commands that wait behind a write", func() {
		const refused = 30
		e := newQueuedEnv(256<<20, testenv.Patience, nil)
		release := blockWriter(e.st)
		wantUUID(e.send("replace_facts", "5", "head", factsBody("head", 0, `{}`)))
		// \x7f is quoted as four bytes, each time the error is wrapped.
		long := `{"` + strings.Repeat("\x7f", testMax-10) + `":0}`
		live := func() int64 {
			var m runtime.MemStats
			runtime.GC()
			runtime.ReadMemStats(&m)
			return int64(m.HeapAlloc)
		}
		before := live()
		// Pushed, not sent: rows of a spool written before the handler
		// limited certnames.
		row := spooled("replace_catalog", "9", strings.Repeat("h", 100_000), []byte(long))
		for range refused {
			Expect(e.q.push(context.Background(), time.Now().Add(testenv.Patience), row)).To(Succeed())
		}
		eventually("all refused", func() bool {
			return testutil.ToFloat64(e.m.QueuedCommandsRejected.WithLabelValues(refusedInvalid)) == refused
		})
		var track []*queuedCommand
		eventually("all tracked, only the head charged", func() bool {
			e.q.mu.Lock()
			defer e.q.mu.Unlock()
			track = e.q.track
			return len(track) == refused+1 && e.q.memBytes == track[0].size
		})
		grown := live() - before
		GinkgoWriter.Printf("%d bytes held\n", grown)
		Expect(grown).To(BeNumerically("<", 2<<20), "bytes held")
		for _, c := range track[1:] { // finished: no longer written to
			Expect(c.prepareErr).NotTo(HaveOccurred(), "error kept")
			Expect(c.apply).To(BeNil(), "write kept")
		}
		release()
		eventually("queue empty", queueEmpty(e.q))
		eventually("removed commands unreachable", func() bool {
			e.q.mu.Lock()
			defer e.q.mu.Unlock()
			return !slices.ContainsFunc(track, func(c *queuedCommand) bool { return c != nil })
		})
	})

	// A queued catalog is charged its staged collection records too,
	// against command_queue_size in the spool and in memory: an
	// all-collect-all host's records outweigh its gzipped catalog.
	It("charges a queued catalog its staged collection records", func() {
		e := newQueuedEnv(1<<20, testenv.Patience, nil)
		matched := map[wire.Ref]string{}
		for i := range 500 {
			matched[wire.Ref{Type: "Sshkey", Title: fmt.Sprint("k", i)}] = strings.Repeat("0", 64)
		}
		e.rec.stageMatched("a", "Sshkey", "", strings.Repeat("d", 64), matched)
		release := blockWriter(e.st)
		body := catalogBody("a", 0)
		wantUUID(e.send("replace_catalog", "9", "a", body))
		records := int64(500 * 64)
		_, bytes, _ := stats(e.q)
		Expect(bytes).To(BeNumerically(">=", int64(len(gz(body)))+records), "spool bytes (body as received and records)")
		e.q.mu.Lock()
		reserved := e.q.spoolBytes
		e.q.mu.Unlock()
		Expect(reserved).To(Equal(bytes), "reserved spool bytes vs what the spool counts")
		eventually("a held with its records", func() bool { return held(e.q) >= int64(len(body))+records })
		release()
		eventually("queue empty", func() bool { depth, bytes, _ := stats(e.q); return depth == 0 && bytes == 0 && held(e.q) == 0 })
		// Lowered just after the row is deleted.
		eventually("spoolBytes back to zero", func() bool {
			e.q.mu.Lock()
			defer e.q.mu.Unlock()
			return e.q.spoolBytes == 0
		})
	})
})

var _ = Describe("the command spool at start", func() {
	// A crash between the 200 and the commit: the commands left in the
	// spool are applied at the next start, in the order they were answered,
	// a host's facts, catalog and deactivation included, and counted as
	// replayed.
	It("replays what a crash left, in order", func() {
		e := newEnv(GinkgoTB())
		path := filepath.Join(GinkgoT().TempDir(), "spool.db")
		var cmds []store.SpoolEntry
		for i := range 10 {
			cmds = append(cmds, spooled("replace_facts", "5", "a", factsBody("a", 0, fmt.Sprintf(`{"n":%d}`, i))))
		}
		cmds = append(cmds,
			spooled("replace_facts", "5", "b", factsBody("b", 0, `{}`)),
			spooled("replace_catalog", "9", "b", catalogBody("b", 1)),
			spooled("deactivate_node", "3", "b", deactivateBody("b", 2)))
		spoolAt(path, cmds...)
		_, q := startQueued(e, path, nil)
		eventually("spool empty", queueEmpty(q))
		Expect(testutil.ToFloat64(e.m.QueuedCommandsReplayed)).To(Equal(float64(len(cmds))), "replayed")
		vals, _, _, err := e.st.Facts(context.Background(), "a")
		Expect(err).NotTo(HaveOccurred())
		Expect(fmt.Sprint(vals["n"])).To(Equal("9"), "a's facts %v, the last spooled", vals)
		h, found, err := e.st.Host(context.Background(), "b")
		Expect(err).NotTo(HaveOccurred())
		Expect(found).To(BeTrue(), "b found")
		Expect(h.DeactivatedAt.IsZero()).To(BeFalse(), "b = %+v, want deactivated", h)
		Expect(h.CatalogAt.IsZero()).To(BeFalse(), "b = %+v, want its catalog stored", h)
	})

	// A crash between the store's commit and the spool's delete: the
	// command is applied again at the next start, to the same effect, and
	// not counted as failed.
	It("replays a command already committed to the same effect", func() {
		e := newEnv(GinkgoTB())
		cat := catalogBody("a", 0, nagios("a-check", "group1", `"/m.pp"`, "3", "10.0.0.1"))
		e.mustSend("replace_catalog", "9", "a", cat) // committed mode: stored
		collectQ := query("/pdb/query/v4/resources", `["and",["=","type","Nagios_host"],["=","exported",true],["not",["=","certname","z"]]]`)
		before := decodeRows(e.get(collectQ))
		path := filepath.Join(GinkgoT().TempDir(), "spool.db")
		spoolAt(path, spooled("replace_catalog", "9", "a", cat))
		_, q := startQueued(e, path, nil)
		eventually("spool empty", queueEmpty(q))
		Expect(testutil.ToFloat64(e.m.QueuedCommandRetries)).To(Equal(0.0), "retries")
		after := decodeRows(e.get(collectQ))
		Expect(before).To(HaveLen(1))
		Expect(reflect.DeepEqual(before, after)).To(BeTrue(), "export index changed by the replay:\nbefore %v\nafter  %v", before, after)
		Expect(testutil.ToFloat64(e.m.CatalogsUnchanged)).To(Equal(1.0), "unchanged catalogs (the replay found it stored)")
	})

	// Spooled commands vx-muro cannot use (a row damaged in the file, a
	// command it does not accept, a body that is not the command's
	// document) are logged, counted, removed, and do not hold up the
	// commands after them.
	It("skips unreadable rows without holding up the rest", func() {
		var buf syncBuffer
		e := newEnv(GinkgoTB())
		path := filepath.Join(GinkgoT().TempDir(), "spool.db")
		spoolAt(path,
			spooled("replace_facts", "5", "damaged", factsBody("damaged", 0, `{}`)),
			spooled("store_report", "8", "bogus", []byte(`{}`)),
			store.SpoolEntry{Command: "replace_facts", Version: "5", Certname: "garbage", Encoding: "gzip", Size: 5, Body: []byte("not gzip")},
			spooled("replace_facts", "5", "good", factsBody("good", 0, `{}`)))
		db, err := sql.Open(sql.Drivers()[0], path)
		Expect(err).NotTo(HaveOccurred())
		_, err = db.Exec(`UPDATE spool SET records = '{' WHERE certname = 'damaged'`)
		Expect(err).NotTo(HaveOccurred())
		Expect(db.Close()).To(Succeed())
		_, q := startQueued(e, path, slog.New(slog.NewJSONHandler(&buf, nil)))
		eventually("good applied", func() bool { return e.hasHost("good") })
		eventually("spool empty", queueEmpty(q))
		Expect(testutil.ToFloat64(e.m.QueuedCommandsRejected.WithLabelValues(refusedUnreadable))).To(Equal(2.0), "rejected unreadable (the damaged row, the command not accepted)")
		Expect(testutil.ToFloat64(e.m.QueuedCommandsRejected.WithLabelValues(refusedInvalid))).To(Equal(1.0), "rejected invalid (the body)")
		for _, h := range []string{"damaged", "bogus", "garbage"} {
			Expect(e.hasHost(h)).To(BeFalse(), "%s stored", h)
		}
	})

	// Spooled before the handler limited certnames, and answered 200.
	It("applies a command whose certname the handler would now refuse", func() {
		e := newEnv(GinkgoTB())
		path := filepath.Join(GinkgoT().TempDir(), "spool.db")
		long := strings.Repeat("h", 10*maxCertname)
		spoolAt(path, spooled("replace_facts", "5", long, factsBody(long, 0, `{}`)))
		_, q := startQueued(e, path, nil)
		eventually("spool empty", queueEmpty(q))
		Expect(e.hasHost(long)).To(BeTrue(), "stored")
	})

	// Facts over the store's limits spooled before a stop: dropped at the
	// next start, and gone at the one after, so they cannot stop vx-muro
	// from starting again and again.
	It("drops facts over the store's limits, for good", func() {
		e := newEnv(GinkgoTB())
		path := filepath.Join(GinkgoT().TempDir(), "spool.db")
		spoolAt(path,
			spooled("replace_facts", "5", "huge", factsBody("huge", 0, expandingFacts())),
			spooled("replace_facts", "5", "deep", factsBody("deep", 0, deepFacts())),
			spooled("replace_facts", "5", "good", factsBody("good", 0, `{}`)))
		_, q := startQueued(e, path, nil)
		eventually("good applied", func() bool { return e.hasHost("good") })
		eventually("spool empty", queueEmpty(q))
		Expect(testutil.ToFloat64(e.m.QueuedCommandsRejected.WithLabelValues(refusedInvalid))).To(Equal(2.0), "rejected invalid")
		Expect(testutil.ToFloat64(e.m.QueuedCommandRetries)).To(Equal(0.0), "retries")
		Expect(q.Close(time.Now().Add(time.Second))).To(BeZero(), "left in the spool")

		_, q = startQueued(e, path, nil)
		Expect(testutil.ToFloat64(e.m.QueuedCommandsReplayed)).To(Equal(3.0), "replayed, all at the first start")
		Expect(q.push(context.Background(), time.Now().Add(testenv.Patience),
			spooled("replace_facts", "5", "late", factsBody("late", 0, `{}`)))).To(Succeed())
		eventually("late applied", func() bool { return e.hasHost("late") })
	})

	// Documents of many small items take the most memory a command can, out
	// of a few kilobytes of gzip. Whatever size they were spooled with, each
	// is charged that before it is decoded, so that the queue holds to its
	// bound when a spool full of them is replayed; one that exceeds the bound
	// by itself still runs, alone.
	DescribeTable("holds its memory bound over a spool of documents that expand",
		func(command, version string, body func() []byte, each, limit int64, atOnce int) {
			e := newEnv(GinkgoTB())
			e.api.cfg.MaxRequestBytes = 32 << 20
			path := filepath.Join(GinkgoT().TempDir(), "spool.db")
			var cmds []store.SpoolEntry
			row := spooled(command, version, "a", body())
			row.Size = 10 // understated
			for range 3 {
				cmds = append(cmds, row)
			}
			spoolAt(path, append(cmds, spooled("replace_facts", "5", "good", factsBody("good", 0, `{}`)))...)
			spool, err := store.OpenSpool(path, slog.New(slog.DiscardHandler))
			Expect(err).NotTo(HaveOccurred())

			var q *Queue
			var mu sync.Mutex
			running, most, undercharged := 0, 0, 0
			started := make(chan struct{})
			prepare := func(se store.SpoolEntry, again bool) (applyFunc, int64, error) {
				<-started
				if se.Certname != "good" {
					mu.Lock()
					running++
					most = max(most, running)
					if held(q) < int64(running)*each {
						undercharged++
					}
					mu.Unlock()
					defer func() { mu.Lock(); running--; mu.Unlock() }()
				}
				return e.api.prepareQueued(se, again)
			}
			q, err = newQueue(spool, limit, testenv.Patience, e.api.preparedSize, prepare, func(error) {}, e.m, slog.New(slog.NewTextHandler(io.Discard, nil)))
			Expect(err).NotTo(HaveOccurred())
			close(started)
			DeferCleanup(func() { q.Close(time.Now().Add(time.Second)) })
			Eventually(func() bool { return e.hasHost("good") }).Should(BeTrue(), "good applied")
			eventually("spool empty", queueEmpty(q))
			Expect(testutil.ToFloat64(e.m.QueuedCommandsRejected.WithLabelValues(refusedInvalid))).To(Equal(3.0), "rejected invalid")
			Expect(testutil.ToFloat64(e.m.QueuedCommandRetries)).To(BeZero(), "retries")
			mu.Lock()
			defer mu.Unlock()
			Expect(undercharged).To(BeZero(), "commands decoded before they were charged for")
			Expect(most).To(BeNumerically("<=", atOnce), "decoded at once")
			Expect(held(q)).To(BeZero(), "held once empty")
		},
		Entry("facts, two fit", "replace_facts", "5", expandingLeaves, int64(wire.MaxFactsBytes), int64(3*wire.MaxFactsBytes-1), 2),
		Entry("facts, each larger than the queue", "replace_facts", "5", expandingLeaves, int64(wire.MaxFactsBytes), int64(1<<20), 1),
		Entry("catalogs, two fit", "replace_catalog", "9", expandingCatalog, int64(wire.MaxCatalogOverhead), int64(3*wire.MaxCatalogOverhead-1), 2),
		Entry("catalogs, each larger than the queue", "replace_catalog", "9", expandingCatalog, int64(wire.MaxCatalogOverhead), int64(1<<20), 1),
	)

	// While the spool cannot be read the queue holds (fail closed) but says
	// so: an ERROR, not repeated every second, and
	// vx_muro_command_spool_read_failing at 1; and it goes on once the
	// spool reads again.
	It("surfaces a spool read failure and recovers", func() {
		var buf syncBuffer
		e := newEnv(GinkgoTB())
		path := filepath.Join(GinkgoT().TempDir(), "spool.db")
		spoolAt(path)
		db, err := sql.Open(sql.Drivers()[0], path)
		Expect(err).NotTo(HaveOccurred())
		DeferCleanup(func() { Expect(db.Close()).To(Succeed()) })
		_, q := startQueued(e, path, slog.New(slog.NewJSONHandler(&buf, nil)))
		_, err = db.Exec(`ALTER TABLE spool RENAME TO spool_away`)
		Expect(err).NotTo(HaveOccurred())
		eventually("read failure surfaced", func() bool { return testutil.ToFloat64(e.m.CommandSpoolReadFailing) == 1 })
		time.Sleep(2500 * time.Millisecond)
		Expect(strings.Count(buf.String(), "reading the command spool failed")).To(Equal(1), "times the read failure was logged in 2.5 s")
		_, err = db.Exec(`ALTER TABLE spool_away RENAME TO spool`)
		Expect(err).NotTo(HaveOccurred())
		eventually("read failure cleared", func() bool { return testutil.ToFloat64(e.m.CommandSpoolReadFailing) == 0 })
		Expect(q.push(context.Background(), time.Now().Add(testenv.Patience),
			spooled("replace_facts", "5", "late", factsBody("late", 0, `{}`)))).To(Succeed())
		eventually("late applied", func() bool { return e.hasHost("late") })
	})
})

// refuseDelete makes every removal of certname's row from the spool at path
// fail until the function it returns is called. Rows removed are listed, in
// order, by removed.
func refuseDelete(path, certname string) (allow func(), removed func() []string) {
	GinkgoHelper()
	db, err := sql.Open(sql.Drivers()[0], path)
	Expect(err).NotTo(HaveOccurred())
	DeferCleanup(func() { Expect(db.Close()).To(Succeed()) })
	exec := func(stmt string) {
		GinkgoHelper()
		_, err := db.Exec(stmt)
		Expect(err).NotTo(HaveOccurred())
	}
	exec(`PRAGMA busy_timeout = 60000`)
	exec(`CREATE TABLE removed (n INTEGER PRIMARY KEY, certname TEXT)`)
	exec(`CREATE TRIGGER note AFTER DELETE ON spool BEGIN INSERT INTO removed (certname) VALUES (OLD.certname); END`)
	exec(`CREATE TRIGGER refuse BEFORE DELETE ON spool WHEN OLD.certname = '` + certname + `' BEGIN SELECT RAISE(ABORT, 'refused by the spec'); END`)
	return func() {
			GinkgoHelper()
			exec(`DROP TRIGGER refuse`)
		}, func() []string {
			GinkgoHelper()
			rows, err := db.Query(`SELECT certname FROM removed ORDER BY n`)
			Expect(err).NotTo(HaveOccurred())
			defer func() { Expect(rows.Close()).To(Succeed()) }()
			names := []string{}
			for rows.Next() {
				var name string
				Expect(rows.Scan(&name)).To(Succeed())
				names = append(names, name)
			}
			Expect(rows.Err()).NotTo(HaveOccurred())
			return names
		}
}

// spoolBytes is the size the queue has reserved in the spool.
func spoolBytes(q *Queue) int64 {
	q.mu.Lock()
	defer q.mu.Unlock()
	return q.spoolBytes
}

var _ = Describe("a spool row that cannot be removed", func() {
	const failed, works = "removing a spooled command failed; trying again", "removing spooled commands works again"

	// Removed past it, a later row would leave the older command to be
	// replayed over the newer one at the next start.
	It("holds up the removal of the rows after it until it can be removed", func() {
		var buf syncBuffer
		e := newEnv(GinkgoTB())
		path := filepath.Join(GinkgoT().TempDir(), "spool.db")
		names := []string{"a", "b", "c"}
		for _, n := range names {
			spoolAt(path, spooled("replace_facts", "5", n, factsBody(n, 0, `{}`)))
		}
		allow, removed := refuseDelete(path, "a")
		_, q := startQueued(e, path, slog.New(slog.NewJSONHandler(&buf, nil)))
		eventually("every command stored", func() bool {
			q.mu.Lock()
			defer q.mu.Unlock()
			return len(q.track) == len(names) && !slices.ContainsFunc(q.track, func(c *queuedCommand) bool { return c.outcome != outcomeStored })
		})
		_, size, _ := stats(q)
		q.advance() // whatever the queue has tried by now, once more
		Expect(removed()).To(BeEmpty(), "rows removed past the one that cannot be")
		depth, _, _ := stats(q)
		Expect(depth).To(Equal(len(names)))
		Expect(spoolBytes(q)).To(Equal(size), "bytes given back for rows still spooled")

		allow()
		eventually("spool empty", queueEmpty(q))
		Expect(removed()).To(Equal(names), "order of removal")
		eventually("bytes given back", func() bool { return spoolBytes(q) == 0 })
		eventually("recovery logged", func() bool { return strings.Contains(buf.String(), works) })
		// Once more for every readLogEvery the spec took.
		Expect(strings.Count(buf.String(), failed)).To(BeNumerically(">=", 1), "times the failure was logged")
	})

	It("is logged when it starts, then once every readLogEvery, and when it ends", func() {
		var buf syncBuffer
		path := filepath.Join(GinkgoT().TempDir(), "spool.db")
		spoolAt(path, store.SpoolEntry{Command: "replace_facts", Version: "5", Certname: "a", Body: []byte("a")},
			store.SpoolEntry{Command: "replace_facts", Version: "5", Certname: "b", Body: []byte("b")})
		allow, _ := refuseDelete(path, "a")
		spool, err := store.OpenSpool(path, slog.New(slog.DiscardHandler))
		Expect(err).NotTo(HaveOccurred())
		DeferCleanup(func() { Expect(spool.Close()).To(Succeed()) })
		rows, err := spool.After(context.Background(), 0, 10)
		Expect(err).NotTo(HaveOccurred())
		q := &Queue{spool: spool, log: slog.New(slog.NewJSONHandler(&buf, nil)), room: make(chan struct{})}
		for _, r := range rows {
			q.track = append(q.track, &queuedCommand{seq: r.Seq, name: r.Command, certname: r.Certname, outcome: outcomeStored})
		}
		for range 5 {
			q.advance()
		}
		Expect(strings.Count(buf.String(), failed)).To(Equal(1), "logged while it goes on failing")
		q.removeLogged = q.removeLogged.Add(-readLogEvery)
		for range 5 {
			q.advance()
		}
		Expect(strings.Count(buf.String(), failed)).To(Equal(2), "logged after readLogEvery")
		Expect(buf.String()).NotTo(ContainSubstring(works))
		allow()
		q.advance()
		Expect(q.track).To(BeEmpty())
		Expect(strings.Count(buf.String(), works)).To(Equal(1), "recovery logged, for two rows removed")
		Expect(strings.Count(buf.String(), failed)).To(Equal(2))
	})

	// An unreadable row is never applied, so it holds up nothing; it keeps
	// its bytes and is removed at a later start.
	It("is skipped when unreadable, and keeps its bytes", func() {
		var buf syncBuffer
		e := newEnv(GinkgoTB())
		path := filepath.Join(GinkgoT().TempDir(), "spool.db")
		spoolAt(path, spooled("replace_facts", "5", "damaged", factsBody("damaged", 0, `{}`)))
		db, err := sql.Open(sql.Drivers()[0], path)
		Expect(err).NotTo(HaveOccurred())
		_, err = db.Exec(`UPDATE spool SET records = '{'`)
		Expect(err).NotTo(HaveOccurred())
		Expect(db.Close()).To(Succeed())
		spool, err := store.OpenSpool(path, slog.New(slog.DiscardHandler))
		Expect(err).NotTo(HaveOccurred())
		damaged, err := spool.Stats(context.Background())
		Expect(err).NotTo(HaveOccurred())
		Expect(spool.Close()).To(Succeed())
		spoolAt(path, spooled("replace_facts", "5", "good", factsBody("good", 0, `{}`)))
		allow, removed := refuseDelete(path, "damaged")

		_, q := startQueued(e, path, slog.New(slog.NewJSONHandler(&buf, nil)))
		eventually("the row after it stored and removed", func() bool { return slices.Equal(removed(), []string{"good"}) })
		eventually("only the good row's bytes given back", func() bool { return spoolBytes(q) == damaged.Bytes })
		Expect(e.hasHost("good")).To(BeTrue())
		Expect(strings.Count(buf.String(), "removing an unreadable spooled command failed")).To(Equal(1))
		Expect(q.Close(time.Now().Add(testenv.Patience))).To(Equal(1), "rows left at shutdown")

		allow()
		_, q = startQueued(e, path, nil)
		eventually("removed at the next start", queueEmpty(q))
		eventually("its bytes given back", func() bool { return spoolBytes(q) == 0 })
		Expect(e.hasHost("damaged")).To(BeFalse())
	})
})

var _ = Describe("classify", func() {
	rej := &rejection{reason: refusedInvalid, err: errors.New("bad document")}
	DescribeTable("maps a write error to a queued outcome",
		func(err error, want outcome) {
			Expect(classify(err)).To(Equal(want), "classify(%v)", err)
		},
		Entry("stored", nil, outcomeStored),
		Entry("document refused", rej, outcomeDropped),
		Entry("document refused, wrapped", fmt.Errorf("prepare: %w", rej), outcomeDropped),
		Entry("write timeout: tried alone", store.ErrWriteTimeout, outcomeRetryAlone),
		Entry("write timeout running alone", store.ErrTimeoutAlone, outcomeRetryAlone),
		Entry("disk full", errors.New("database or disk is full (13)"), outcomeRetry),
		Entry("I/O error", errors.New("disk I/O error (10)"), outcomeRetry),
		Entry("busy", errors.New("database is locked (5)"), outcomeRetry),
		Entry("the write job panicked", fmt.Errorf("%w: %w: boom", store.ErrInternal, store.ErrJobPanicked), outcomeDropped),
		Entry("the after hook panicked, after the commit", fmt.Errorf("%w: %w: boom", store.ErrInternal, store.ErrAfterPanicked), outcomeStored),
		Entry("another internal error", store.ErrInternal, outcomeRetry),
		Entry("anything else", errors.New("constraint failed"), outcomeRetry),
		Entry("shutdown", context.Canceled, outcomeKept),
		Entry("store closed", store.ErrClosed, outcomeKept),
	)
})

var _ = Describe("the queue's retry and ordering", func() {
	// A command whose write fails for a reason not its own (a full disk)
	// holds up the commands after it: it stays spooled with them, is
	// retried after a pause, and then it and every command after it are
	// applied in spool order, each finally once after the failures stop.
	It("retries in spool order", func() {
		m := metrics.New(prometheus.NewRegistry())
		var mu sync.Mutex
		var log []string
		failures := 2
		q, _ := scriptedQueue(m, func(c string) error {
			mu.Lock()
			defer mu.Unlock()
			if c == "b" && failures > 0 {
				failures--
				return errors.New("database or disk is full (13)")
			}
			log = append(log, c)
			return nil
		}, "a", "b", "c", "d")
		eventually("spool empty", queueEmpty(q))
		Expect(testutil.ToFloat64(m.QueuedCommandRetries)).To(Equal(2.0), "retries")
		mu.Lock()
		defer mu.Unlock()
		Expect(len(log)).To(BeNumerically(">=", 4), "applied %v", log)
		Expect(log[0]).To(Equal("a"), "applied %v, want a first", log)
		Expect(log[len(log)-3:]).To(Equal([]string{"b", "c", "d"}), "applied %v, want b, c, d last, in that order", log)
	})

	// A command's spool row is removed only once every command before it
	// is done (commands of one group commit finish in any order), so a
	// crash never leaves an older command to be replayed after a newer
	// one; and a stored command waiting for that no longer holds its
	// prepared write.
	It("deletes spool rows in spool order", func() {
		spool, rows := openSpoolWithRows(2,
			store.SpoolEntry{Command: "replace_facts", Version: "5", Certname: "a", Body: []byte("a")},
			store.SpoolEntry{Command: "replace_facts", Version: "5", Certname: "b", Body: []byte("b")})
		m := metrics.New(prometheus.NewRegistry())
		q := &Queue{spool: spool, noteStore: func(error) {}, m: m, log: slog.New(slog.NewTextHandler(io.Discard, nil)), room: make(chan struct{}),
			more: make(chan struct{}, 1), spoolBytes: 2 * int64(len("a"+"a[]")), backoff: retryMin, counted: map[int64]bool{}}
		noop := applyAs(func(context.Context, time.Time) error { return nil })
		a := &queuedCommand{seq: rows[0].Seq, name: "replace_facts", certname: "a", apply: noop}
		b := &queuedCommand{seq: rows[1].Seq, name: "replace_facts", certname: "b", apply: noop}
		q.track = []*queuedCommand{a, b}
		q.finish(b, store.CommandResult{Applied: true}, nil) // b's commit is reported first
		left, _ := spool.After(context.Background(), 0, 10)
		Expect(left).To(HaveLen(2), "rows left after b alone is stored (b's removal waits for a)")
		Expect(b.apply).To(BeNil(), "b, stored and waiting for a, still holds its prepared write")
		q.finish(a, store.CommandResult{Applied: true}, nil)
		left, _ = spool.After(context.Background(), 0, 10)
		Expect(left).To(BeEmpty(), "rows left once a and b are stored")
		Expect(q.spoolBytes).To(BeZero(), "spoolBytes")
	})

	// Removing an unreadable spool row gives back that row's bytes and no
	// more: a reservation a command arriving at that moment has made
	// survives it.
	It("keeps a concurrent reservation when removing an unreadable row", func() {
		spool, rows := openSpoolWithRows(1,
			store.SpoolEntry{Command: "replace_facts", Version: "5", Certname: "a", Size: 5, Body: []byte("12345")})
		m := metrics.New(prometheus.NewRegistry())
		// The row's 8 bytes (certname, body, and no records as []) plus 1000 a
		// command arriving has reserved.
		q := &Queue{spool: spool, m: m, log: slog.New(slog.NewTextHandler(io.Discard, nil)), room: make(chan struct{}), spoolBytes: 1008}
		q.unreadable(store.SpoolEntry{Seq: rows[0].Seq, Err: errors.New("damaged")})
		Expect(q.spoolBytes).To(Equal(int64(1000)), "spoolBytes after removing an 8-byte row")
	})

	// No more than lookahead commands are being prepared at once: decoding
	// takes several times a command's decoded size while it runs, which the
	// memory bound does not count.
	It("prepares at most lookahead commands at once", func() {
		path := filepath.Join(GinkgoT().TempDir(), "spool.db")
		n := 4 * lookahead
		var cmds []store.SpoolEntry
		for i := range n {
			cmds = append(cmds, store.SpoolEntry{Command: "replace_facts", Version: "5", Certname: fmt.Sprint(i), Size: 1, Body: []byte("x")})
		}
		spoolAt(path, cmds...)
		spool, err := store.OpenSpool(path, slog.New(slog.DiscardHandler))
		Expect(err).NotTo(HaveOccurred())
		var active, peak atomic.Int32
		prepare := func(store.SpoolEntry, bool) (applyFunc, int64, error) {
			a := active.Add(1)
			for p := peak.Load(); a > p && !peak.CompareAndSwap(p, a); p = peak.Load() {
			}
			time.Sleep(20 * time.Millisecond)
			active.Add(-1)
			return applyAs(func(context.Context, time.Time) error { return nil }), 1, nil
		}
		q, err := newQueue(spool, 1<<30, testenv.Patience, declaredSize, prepare, func(error) {}, metrics.New(prometheus.NewRegistry()), slog.New(slog.NewTextHandler(io.Discard, nil)))
		Expect(err).NotTo(HaveOccurred())
		DeferCleanup(func() { q.Close(time.Now().Add(time.Second)) })
		eventually("spool empty", queueEmpty(q))
		Expect(int(peak.Load())).To(BeNumerically("<=", lookahead), "commands prepared at once")
	})

	// A failure of the whole store (a full disk) is retried however often
	// it recurs: the command is never dropped, and once the store writes
	// again it and the commands after it are applied in order.
	It("never drops a command for a store-wide failure", func() {
		m := metrics.New(prometheus.NewRegistry())
		var mu sync.Mutex
		var log []string
		failures := 5
		q, _ := scriptedQueue(m, func(c string) error {
			mu.Lock()
			defer mu.Unlock()
			if c == "b" && failures > 0 {
				failures--
				return errors.New("database or disk is full (13)")
			}
			log = append(log, c)
			return nil
		}, "a", "b", "c")
		eventually("spool empty", queueEmpty(q))
		Expect(testutil.ToFloat64(m.QueuedCommandRetries)).To(Equal(5.0), "retries")
		for _, reason := range []string{refusedWriteTimeout, refusedInternal, refusedInvalid} {
			Expect(testutil.ToFloat64(m.QueuedCommandsRejected.WithLabelValues(reason))).To(Equal(0.0),
				"rejected %s (a store-wide failure drops nothing)", reason)
		}
		mu.Lock()
		defer mu.Unlock()
		Expect(log[len(log)-2:]).To(Equal([]string{"b", "c"}), "applied %v, want b then c last", log)
	})

	// A command that is not committed within write_timeout is tried again
	// alone (nothing else in flight), and once it has run alone past its
	// deadline (store.ErrTimeoutAlone) soloAttempts times it is dropped as
	// committed mode would answer it (503), logged and counted as
	// write_timeout; the commands after it are then applied, in order.
	It("drops a command that times out alone soloAttempts times", func() {
		m := metrics.New(prometheus.NewRegistry())
		var mu sync.Mutex
		var log []string
		var q *Queue
		bAttempts := 0
		var othersWithB []int // other tracked commands at each of b's attempts after the first
		q, _ = scriptedQueue(m, func(c string) error {
			mu.Lock()
			defer mu.Unlock()
			if c == "b" {
				bAttempts++
				if bAttempts > 1 {
					q.mu.Lock()
					othersWithB = append(othersWithB, len(q.track)-1)
					q.mu.Unlock()
				}
				return store.ErrTimeoutAlone
			}
			log = append(log, c)
			return nil
		}, "a", "b", "c", "d")
		eventually("spool empty", queueEmpty(q))
		mu.Lock()
		defer mu.Unlock()
		Expect(bAttempts).To(Equal(1+soloAttempts), "b tried once batched and %d times alone", soloAttempts)
		Expect(othersWithB).To(HaveLen(soloAttempts))
		for i, n := range othersWithB {
			Expect(n).To(BeZero(), "b's attempt %d shares the queue with %d other commands, want it alone", i+2, n)
		}
		Expect(testutil.ToFloat64(m.QueuedCommandsRejected.WithLabelValues(refusedWriteTimeout))).To(Equal(1.0), "rejected write_timeout")
		Expect(log).To(Equal([]string{"a", "c", "d"}), "applied")
	})

	// A write timeout that is not the command's own (store.ErrWriteTimeout
	// without ErrTimeoutAlone: the deadline passed before it ran alone, as
	// behind a stalled writer) never counts toward soloAttempts: the
	// command is retried, alone, for as long as it recurs, and is then
	// applied with the commands after it, in order.
	It("never drops a command whose write timeout is not its own", func() {
		m := metrics.New(prometheus.NewRegistry())
		var mu sync.Mutex
		var log []string
		failures := soloAttempts + 1
		q, _ := scriptedQueue(m, func(c string) error {
			mu.Lock()
			defer mu.Unlock()
			if c == "b" && failures > 0 {
				failures--
				return store.ErrWriteTimeout
			}
			log = append(log, c)
			return nil
		}, "a", "b", "c")
		eventually("spool empty", queueEmpty(q))
		Expect(testutil.ToFloat64(m.QueuedCommandsRejected.WithLabelValues(refusedWriteTimeout))).To(Equal(0.0),
			"rejected write_timeout (b never ran alone past its deadline)")
		mu.Lock()
		defer mu.Unlock()
		Expect(log[len(log)-2:]).To(Equal([]string{"b", "c"}), "applied %v, want b then c last", log)
	})

	// The store-wide case end to end: while the writer is stalled (held by
	// another job) for far longer than soloAttempts lone attempts of
	// write_timeout, the head command keeps timing out alone, and nothing
	// is dropped; once the writer is free, every command is applied, in
	// order.
	It("drops nothing while the writer is stalled", func() {
		var buf syncBuffer
		e := newQueuedEnv(1<<20, 250*time.Millisecond, slog.New(slog.NewJSONHandler(&buf, nil)))
		release := blockWriter(e.st)
		wantUUID(e.send("replace_facts", "5", "a", factsBody("a", 0, `{"n":1}`)))
		wantUUID(e.send("replace_facts", "5", "a", factsBody("a", 0, `{"n":2}`)))
		wantUUID(e.send("replace_facts", "5", "b", factsBody("b", 0, `{}`)))
		eventually("more lone attempts than soloAttempts", func() bool {
			return strings.Count(buf.String(), `"alone":true`) > soloAttempts
		})
		release()
		eventually("spool empty", queueEmpty(e.q))
		Expect(testutil.ToFloat64(e.m.QueuedCommandsRejected.WithLabelValues(refusedWriteTimeout))).To(Equal(0.0), "rejected write_timeout during a stall")
		vals, _, _, err := e.st.Facts(context.Background(), "a")
		Expect(err).NotTo(HaveOccurred())
		Expect(fmt.Sprint(vals["n"])).To(Equal("2"), "a's facts %v, the last answered", vals)
		Expect(e.hasHost("b")).To(BeTrue(), "b applied after the stall")
	})

	// The writer drops a write given up on only when it gets to it. The row is
	// not read back beside it meanwhile: here one alone is over the limit.
	It("charges a write that timed out until the writer lets go of it", func() {
		var buf syncBuffer
		e := newQueuedEnv(1, 250*time.Millisecond, slog.New(slog.NewJSONHandler(&buf, nil)))
		release := blockWriter(e.st)
		doc := factsBody("a", 0, `{}`)
		wantUUID(e.send("replace_facts", "5", "a", doc))
		eventually("timed out", func() bool { return strings.Contains(buf.String(), "queued command not stored; retrying") })
		size := held(e.q)
		Expect(size).To(BeNumerically(">=", wire.FactsSize(bytes.NewReader(doc))))
		Consistently(func() int64 { return held(e.q) }).WithTimeout(500*time.Millisecond).WithPolling(time.Millisecond).Should(Equal(size), "held by the queue")
		release()
		eventually("stored", func() bool { return e.hasHost("a") })
		eventually("nothing held", func() bool { return held(e.q) == 0 })
	})

	It("closes in time though the writer still holds a write", func() {
		e := newQueuedEnv(1<<20, 100*time.Millisecond, nil)
		blockWriter(e.st)
		wantUUID(e.send("replace_facts", "5", "a", factsBody("a", 0, `{}`)))
		time.Sleep(200 * time.Millisecond)
		start := time.Now()
		Expect(e.q.Close(start.Add(200*time.Millisecond))).To(Equal(1), "commands left in the spool")
		Expect(time.Since(start)).To(BeNumerically("<", 3*time.Second))
	})

	// A command whose write job panics (in the writer, on its document) is
	// dropped at once, counted as internal, not retried.
	It("drops a command whose write job panics", func() {
		m := metrics.New(prometheus.NewRegistry())
		var applied atomic.Bool
		q, _ := scriptedQueue(m, func(c string) error {
			if c == "a" {
				return fmt.Errorf("%w: %w: index out of range", store.ErrInternal, store.ErrJobPanicked)
			}
			applied.Store(true)
			return nil
		}, "a", "b")
		eventually("spool empty", queueEmpty(q))
		Expect(testutil.ToFloat64(m.QueuedCommandsRejected.WithLabelValues(refusedInternal))).To(Equal(1.0), "rejected internal")
		Expect(testutil.ToFloat64(m.QueuedCommandRetries)).To(Equal(0.0), "retries")
		Expect(applied.Load()).To(BeTrue(), "b applied")
	})

	// The pause before a retry grows while the row that failed keeps
	// failing, whatever other rows commit meanwhile, and goes back to
	// retryMin once that row commits.
	It("resets the backoff only when the failed row commits", func() {
		spool, rows := openSpoolWithRows(2,
			store.SpoolEntry{Command: "replace_facts", Version: "5", Certname: "a", Body: []byte("a")},
			store.SpoolEntry{Command: "replace_facts", Version: "5", Certname: "b", Body: []byte("b")})
		q := &Queue{spool: spool, noteStore: func(error) {}, m: metrics.New(prometheus.NewRegistry()), log: slog.New(slog.NewTextHandler(io.Discard, nil)),
			room: make(chan struct{}), more: make(chan struct{}, 1), spoolBytes: 2, backoff: 800 * time.Millisecond,
			retrySeq: rows[0].Seq, counted: map[int64]bool{}}
		a := &queuedCommand{seq: rows[0].Seq, name: "replace_facts", certname: "a"}
		b := &queuedCommand{seq: rows[1].Seq, name: "replace_facts", certname: "b"}
		q.track = []*queuedCommand{a, b}
		q.finish(b, store.CommandResult{Applied: true}, nil)
		Expect(q.backoff).To(Equal(800*time.Millisecond), "backoff after another row committed, want it unchanged")
		q.finish(a, store.CommandResult{Applied: true}, nil)
		Expect(q.backoff).To(Equal(retryMin), "backoff after the failed row committed")
	})

	// A store that stays unwritable is retried ever less often, but still
	// often enough to notice that it has recovered.
	It("doubles the backoff at each rewind, up to retryMax", func() {
		q := &Queue{backoff: retryMin}
		var pauses []time.Duration
		for range 11 {
			_, pause, _ := q.rewind()
			pauses = append(pauses, pause)
		}
		Expect(pauses).To(Equal([]time.Duration{
			retryMin, 2 * retryMin, 4 * retryMin, 8 * retryMin, 16 * retryMin, 32 * retryMin,
			64 * retryMin, 128 * retryMin, 256 * retryMin, retryMax, retryMax,
		}))
	})

	// A row finished again after a rewind (a retry re-applies the rows
	// after the failed one) is not counted or logged again.
	It("counts each row once", func() {
		spool, rows := openSpoolWithRows(2,
			store.SpoolEntry{Command: "replace_facts", Version: "5", Certname: "a", Body: []byte("a")},
			store.SpoolEntry{Command: "replace_facts", Version: "5", Certname: "b", Body: []byte("b")})
		m := metrics.New(prometheus.NewRegistry())
		q := &Queue{spool: spool, noteStore: func(error) {}, m: m, log: slog.New(slog.NewTextHandler(io.Discard, nil)),
			room: make(chan struct{}), more: make(chan struct{}, 1), spoolBytes: 2, backoff: retryMin, counted: map[int64]bool{}}
		rej := &rejection{reason: refusedInvalid, err: errors.New("bad")}
		// a is still pending, so b's row stays; b is read again after a
		// rewind and refused again.
		a := &queuedCommand{seq: rows[0].Seq, certname: "a"}
		for range 2 {
			b := &queuedCommand{seq: rows[1].Seq, certname: "b"}
			q.track = []*queuedCommand{a, b}
			q.finish(b, store.CommandResult{}, rej)
		}
		Expect(testutil.ToFloat64(m.QueuedCommandsRejected.WithLabelValues(refusedInvalid))).To(Equal(1.0), "rejected for one row refused twice")
	})

	// The `prepares at most lookahead commands at once` spec with the first
	// command failing once: the cap holds while a retry is pending too.
	It("prepares at most lookahead commands at once while retrying", func() {
		path := filepath.Join(GinkgoT().TempDir(), "spool.db")
		n := 4 * lookahead
		var cmds []store.SpoolEntry
		for i := range n {
			cmds = append(cmds, store.SpoolEntry{Command: "replace_facts", Version: "5", Certname: fmt.Sprint(i), Size: 1, Body: []byte("x")})
		}
		spoolAt(path, cmds...)
		spool, err := store.OpenSpool(path, slog.New(slog.DiscardHandler))
		Expect(err).NotTo(HaveOccurred())
		var active, peak atomic.Int32
		var failed atomic.Bool
		prepare := func(e store.SpoolEntry, _ bool) (applyFunc, int64, error) {
			a := active.Add(1)
			for p := peak.Load(); a > p && !peak.CompareAndSwap(p, a); p = peak.Load() {
			}
			time.Sleep(20 * time.Millisecond)
			active.Add(-1)
			return applyAs(func(context.Context, time.Time) error {
				if e.Certname == "0" && failed.CompareAndSwap(false, true) {
					return errors.New("database or disk is full (13)")
				}
				return nil
			}), 1, nil
		}
		q, err := newQueue(spool, 1<<30, testenv.Patience, declaredSize, prepare, func(error) {}, metrics.New(prometheus.NewRegistry()), slog.New(slog.NewTextHandler(io.Discard, nil)))
		Expect(err).NotTo(HaveOccurred())
		DeferCleanup(func() { q.Close(time.Now().Add(time.Second)) })
		eventually("spool empty", queueEmpty(q))
		Expect(int(peak.Load())).To(BeNumerically("<=", lookahead), "commands prepared at once around a retry")
	})
})

var _ = Describe("the sender of a queued command", func() {
	const host = "a.example.com"

	// sendFrom sends, as senderCN, a command for host.
	sendFrom := func(e *env, command, version string, body []byte) *httptest.ResponseRecorder {
		GinkgoHelper()
		return e.do(from(senderCN, cmdRequest(command, version, host, body)))
	}

	It("is logged when the command is queued and applied, a deactivation at INFO", func() {
		log, buf := debugLog()
		e := newQueuedEnv(1<<20, testenv.Patience, log)
		wantUUID(sendFrom(e, "deactivate_node", "3", deactivateBody(host, 0)))
		eventually("queue empty", queueEmpty(e.q))
		wantSent(buf, "command queued", "DEBUG", senderCN, host)
		wantSent(buf, "queued command applied", "INFO", senderCN, host)
	})

	DescribeTable("logs other commands applied at DEBUG",
		func(command, version string, body []byte) {
			log, buf := debugLog()
			e := newQueuedEnv(1<<20, testenv.Patience, log)
			wantUUID(sendFrom(e, command, version, body))
			eventually("queue empty", queueEmpty(e.q))
			wantSent(buf, "queued command applied", "DEBUG", senderCN, host)
		},
		Entry("facts", "replace_facts", "5", factsBody(host, 0, `{}`)),
		Entry("a catalog", "replace_catalog", "9", catalogBody(host, 0)),
	)

	// Clipped once, as the handler spools it.
	It("is clipped when too long", func() {
		log, buf := debugLog()
		e := newQueuedEnv(1<<20, testenv.Patience, log)
		long := strings.Repeat("c", 5000)
		wantUUID(e.do(from(long, cmdRequest("deactivate_node", "3", host, deactivateBody(host, 0)))))
		eventually("queue empty", queueEmpty(e.q))
		wantSent(buf, "queued command applied", "INFO", wire.Clip(long), host)
	})

	It("is logged when the command is rejected", func() {
		log, buf := debugLog()
		e := newQueuedEnv(1<<20, testenv.Patience, log)
		wantUUID(sendFrom(e, "replace_facts", "5", []byte(`{"certname":`)))
		eventually("queue empty", queueEmpty(e.q))
		wantSent(buf, "queued command rejected", "WARN", senderCN, host)
	})

	// The spool keeps it for the start after a stop; a row from a format 1
	// spool has none.
	It("is logged after a restart on the same spool, empty when the row has none", func() {
		path := filepath.Join(GinkgoT().TempDir(), "spool.db")
		e := newEnv(GinkgoTB())
		release := blockWriter(e.st)
		h, q := startQueued(e, path, nil)
		e.h = h
		wantUUID(sendFrom(e, "deactivate_node", "3", deactivateBody(host, 0)))
		Expect(q.Close(time.Now())).To(Equal(1), "left in the spool")
		release()
		spoolAt(path, spooled("deactivate_node", "3", "old.example.com", deactivateBody("old.example.com", 0)))
		log, buf := debugLog()
		_, q = startQueued(e, path, log)
		eventually("queue empty", queueEmpty(q))
		recs := logged(buf, "queued command applied")
		Expect(recs).To(HaveLen(2), "log:\n%s", buf.String())
		// In either order: the writes are waited for each on its own.
		Expect(recs).To(ConsistOf(
			And(HaveKeyWithValue("sender", senderCN), HaveKeyWithValue("certname", host)),
			And(HaveKeyWithValue("sender", ""), HaveKeyWithValue("certname", "old.example.com"))))
	})

	// Another command's finish may remove rows at any time.
	It("is logged before the command's row is removed", func() {
		path := filepath.Join(GinkgoT().TempDir(), "spool.db")
		spoolAt(path, spooled("deactivate_node", "3", host, deactivateBody(host, 0)))
		w := &heldWriter{msg: "queued command applied", reached: make(chan struct{}), release: make(chan struct{})}
		_, q := startQueued(newEnv(GinkgoTB()), path, slog.New(slog.NewJSONHandler(w, nil)))
		release := sync.OnceFunc(func() { close(w.release) })
		DeferCleanup(release)
		Eventually(w.reached).Should(BeClosed(), "applied record being written")
		q.advance()
		depth, _, _ := stats(q)
		Expect(depth).To(Equal(1), "rows spooled while the record is being written")
		release()
		eventually("queue empty", queueEmpty(q))
	})

	It("is logged when the write is retried", func() {
		log, buf := debugLog()
		e := newQueuedEnv(1<<20, 250*time.Millisecond, log)
		release := blockWriter(e.st)
		wantUUID(sendFrom(e, "replace_facts", "5", factsBody(host, 0, `{}`)))
		eventually("retry logged", func() bool { return len(logged(buf, "queued command not stored; retrying")) > 0 })
		release()
		eventually("queue empty", queueEmpty(e.q))
		for _, rec := range logged(buf, "queued command not stored; retrying") {
			Expect(rec).To(And(HaveKeyWithValue("sender", senderCN), HaveKeyWithValue("certname", host)))
		}
	})

	It("is logged when the command is dropped, its panic and failed removal too", func() {
		path := filepath.Join(GinkgoT().TempDir(), "spool.db")
		cmd := store.SpoolEntry{Command: "replace_facts", Version: "5", Certname: host, Sender: senderCN, Body: []byte("x")}
		bad := cmd
		bad.Certname = "bad"
		spoolAt(path, cmd, bad)
		allow, _ := refuseDelete(path, host)
		spool, err := store.OpenSpool(path, slog.New(slog.DiscardHandler))
		Expect(err).NotTo(HaveOccurred())
		prepare := func(se store.SpoolEntry, _ bool) (applyFunc, int64, error) {
			if se.Certname == "bad" {
				panic("bad document")
			}
			return applyAs(func(context.Context, time.Time) error {
				return fmt.Errorf("%w: %w: index out of range", store.ErrInternal, store.ErrJobPanicked)
			}), 1, nil
		}
		log, buf := debugLog()
		q, err := newQueue(spool, 1<<20, testenv.Patience, declaredSize, prepare, func(error) {}, metrics.New(prometheus.NewRegistry()), log)
		Expect(err).NotTo(HaveOccurred())
		DeferCleanup(func() { q.Close(time.Now().Add(time.Second)) })
		eventually("removal failed", func() bool { return len(logged(buf, "removing a spooled command failed; trying again")) > 0 })
		wantSent(buf, "queued command dropped: its write failed and would fail again", "ERROR", senderCN, host)
		wantSent(buf, "removing a spooled command failed; trying again", "ERROR", senderCN, host)
		eventually("panic logged", func() bool { return len(logged(buf, "preparing a queued command panicked")) > 0 })
		wantSent(buf, "preparing a queued command panicked", "ERROR", senderCN, "bad")
		allow()
		eventually("queue empty", queueEmpty(q))
	})

	DescribeTable("is logged when the command is not queued",
		func(msg, level string, code int, arrange func(*env, *http.Request) *http.Request) {
			log, buf := debugLog()
			e := newQueuedEnv(1, 250*time.Millisecond, log)
			r := arrange(e, from(senderCN, cmdRequest("replace_facts", "5", host, factsBody(host, 0, `{}`))))
			Expect(e.do(r).Code).To(Equal(code))
			recs := logged(buf, msg)
			Expect(recs).To(HaveLen(1), "log:\n%s", buf.String())
			Expect(recs[0]).To(And(HaveKeyWithValue("level", level), HaveKeyWithValue("sender", senderCN),
				HaveKeyWithValue("certname", host)))
		},
		Entry("a full queue", "command not queued: the command queue stayed full for write_timeout", "WARN",
			http.StatusServiceUnavailable, func(e *env, r *http.Request) *http.Request {
				blockWriter(e.st)
				wantUUID(e.send("replace_facts", "5", "b", factsBody("b", 0, `{}`)))
				return r
			}),
		Entry("a closed queue", "command refused while shutting down", "INFO",
			http.StatusServiceUnavailable, func(e *env, r *http.Request) *http.Request {
				e.q.Close(time.Now().Add(time.Second))
				return r
			}),
		Entry("a client gone", "client went away before the command was queued", "INFO",
			http.StatusServiceUnavailable, func(e *env, r *http.Request) *http.Request {
				blockWriter(e.st)
				wantUUID(e.send("replace_facts", "5", "b", factsBody("b", 0, `{}`)))
				ctx, cancel := context.WithCancel(r.Context())
				cancel()
				return r.WithContext(ctx)
			}),
		Entry("a spool that fails", "command not spooled", "ERROR",
			http.StatusInternalServerError, func(e *env, r *http.Request) *http.Request {
				db, err := sql.Open(sql.Drivers()[0], e.api.cfg.CommandSpoolPath)
				Expect(err).NotTo(HaveOccurred())
				DeferCleanup(func() { Expect(db.Close()).To(Succeed()) })
				_, err = db.Exec(`CREATE TRIGGER full BEFORE INSERT ON spool BEGIN SELECT RAISE(FAIL, 'full'); END`)
				Expect(err).NotTo(HaveOccurred())
				return r
			}),
	)
})

// A format-1 spool holds commands answered 200 by the build before: upgrading
// applies them, though nothing says who sent them.
var _ = Describe("a format 1 spool", func() {
	It("has its commands applied", func() {
		path := filepath.Join(GinkgoT().TempDir(), "spool.db")
		db, err := sql.Open(sql.Drivers()[0], path)
		Expect(err).NotTo(HaveOccurred())
		_, err = db.Exec(`CREATE TABLE spool (
			seq         INTEGER PRIMARY KEY AUTOINCREMENT,
			received_at INTEGER NOT NULL,
			command     TEXT NOT NULL,
			version     TEXT NOT NULL,
			certname    TEXT NOT NULL,
			encoding    TEXT NOT NULL,
			size        INTEGER NOT NULL,
			records     TEXT NOT NULL,
			body        BLOB NOT NULL
		); PRAGMA user_version = 1;`)
		Expect(err).NotTo(HaveOccurred())
		for _, c := range []store.SpoolEntry{
			spooled("replace_facts", "5", "a", factsBody("a", 0, `{}`)),
			spooled("deactivate_node", "3", "b", deactivateBody("b", 0)),
		} {
			_, err = db.Exec(`INSERT INTO spool (received_at, command, version, certname, encoding, size, records, body)
				VALUES (?, ?, ?, ?, ?, ?, '[]', ?)`, time.Now().UnixMilli(), c.Command, c.Version, c.Certname, c.Encoding, c.Size, c.Body)
			Expect(err).NotTo(HaveOccurred())
		}
		Expect(db.Close()).To(Succeed())

		e := newEnv(GinkgoTB())
		log, buf := debugLog()
		_, q := startQueued(e, path, log)
		eventually("queue empty", queueEmpty(q))
		Expect(e.hasHost("a")).To(BeTrue(), "facts applied")
		b, found, err := e.st.Host(context.Background(), "b")
		Expect(err).NotTo(HaveOccurred())
		Expect(found).To(BeTrue(), "deactivation applied")
		Expect(b.DeactivatedAt.IsZero()).To(BeFalse(), "deactivation applied")
		// In either order: the writes are waited for each on its own.
		Expect(logged(buf, "queued command applied")).To(ConsistOf(
			And(HaveKeyWithValue("certname", "a"), HaveKeyWithValue("sender", "")),
			And(HaveKeyWithValue("certname", "b"), HaveKeyWithValue("sender", ""))), "log:\n%s", buf.String())
	})
})
