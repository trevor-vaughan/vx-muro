package pdbapi

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"math/rand/v2"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing/iotest"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"github.com/prometheus/client_golang/prometheus/testutil"

	"github.com/voxpupuli/vx-muro/internal/collect"
	"github.com/voxpupuli/vx-muro/internal/store"
	"github.com/voxpupuli/vx-muro/internal/testenv"
	"github.com/voxpupuli/vx-muro/internal/wire"
)

// takeRecorder is a Recorder that calls onTake first, on the goroutine that
// prepares the catalog.
type takeRecorder struct {
	Recorder
	onTake func(certname string)
}

func (r takeRecorder) Staged(certname string) collect.Staged {
	s := r.Recorder.Staged(certname)
	take := s.Take
	s.Take = func() []store.CollectionRecord { r.onTake(certname); return take() }
	return s
}

// waitForever is a waitFunc that never gives up.
func waitForever(ready <-chan struct{}) error { <-ready; return nil }

// usage is what the commands of m hold, and how many wait to be decoded.
func usage(m *memory) (bodies, work int64, waiting int) {
	m.bodies.mu.Lock()
	bodies = m.bodies.held
	m.bodies.mu.Unlock()
	m.work.mu.Lock()
	defer m.work.mu.Unlock()
	return bodies, m.work.held, len(m.work.waiting)
}

// nothingHeld waits until the commands of m hold nothing.
func nothingHeld(m *memory) {
	GinkgoHelper()
	eventually("memory given back", func() bool { b, w, n := usage(m); return b == 0 && w == 0 && n == 0 })
}

var _ = Describe("the memory of commands in progress", func() {
	var e *env
	BeforeEach(func() { e = newEnv(GinkgoTB()) })

	// A few kilobytes of gzip each. Without a bound across requests, all of
	// them are decoded at once and held until the writer is free.
	It("is bounded however many commands arrive at once", func() {
		const commands = 16
		e.api.cfg.MaxRequestBytes = 32 << 20
		e.api.cfg.WriteTimeout = time.Minute
		value := `{"type":"A","title":"t","tags":[],"exported":false,"parameters":{"p":"` + strings.Repeat("\xff", 3<<20) + `"}}`
		var requests []*http.Request
		for i := range commands {
			name := fmt.Sprint("h", i)
			requests = append(requests, cmdRequest("replace_catalog", "9", name, catalogBody(name, 0, value)))
		}
		// How many of them decoding fits in the bound; the rest wait their turn.
		admitted := int(workLimit / wire.CatalogSize(bytes.NewReader(catalogBody("h0", 0, value))))
		Expect(admitted).To(And(BeNumerically(">", 0), BeNumerically("<", commands)), "admitted at once")
		release := blockWriter(e.st)
		codes := make(chan int, commands)
		for _, r := range requests {
			go func() { codes <- e.do(r).Code }()
		}
		eventually("the others waiting", func() bool { _, _, n := usage(e.api.mem); return n == commands-admitted })
		_, work, _ := usage(e.api.mem)
		Expect(work).To(BeNumerically("<=", workLimit), "bytes admitted of %d commands", commands)
		release()
		for range commands {
			Expect(<-codes).To(Equal(http.StatusOK), "a command that waited its turn")
		}
	})

	// Measured where only bodies are charged: the charge for decoding is an
	// upper bound, whose slack would hide another copy of each body.
	It("holds only their bodies while they wait to be decoded", func() {
		const commands = 16
		e.api.cfg.MaxRequestBytes = 32 << 20
		e.api.cfg.WriteTimeout = time.Minute
		live := func() int64 {
			var m runtime.MemStats
			runtime.GC()
			runtime.ReadMemStats(&m)
			return int64(m.HeapAlloc)
		}
		value := `{"type":"A","title":"t","tags":[],"exported":false,"parameters":{"p":"` + strings.Repeat("x", 3<<20) + `"}}`
		var requests []*http.Request
		for i := range commands {
			name := fmt.Sprint("h", i)
			requests = append(requests, cmdRequest("replace_catalog", "9", name, catalogBody(name, 0, value)))
		}
		Expect(e.api.mem.work.take(workLimit, waitForever)).To(Succeed())
		giveBack := sync.OnceFunc(func() { e.api.mem.work.give(workLimit) })
		DeferCleanup(giveBack)
		before := live()
		codes := make(chan int, commands)
		for _, r := range requests {
			go func() { codes <- e.do(r).Code }()
		}
		eventually("all waiting", func() bool { _, _, n := usage(e.api.mem); return n == commands })
		bodies, _, _ := usage(e.api.mem)
		grown := live() - before
		GinkgoWriter.Printf("%d bytes held, %d charged\n", grown, bodies)
		Expect(bodies).To(BeNumerically(">=", commands*3<<20), "bytes charged")
		Expect(grown).To(BeNumerically("<", bodies*3/2), "bytes held by %d commands", commands)
		giveBack()
		for range commands {
			Expect(<-codes).To(Equal(http.StatusOK), "a command that waited its turn")
		}
	})

	It("charges a command what decoding it can take, whatever it declares, until it is stored", func() {
		release := blockWriter(e.st)
		body := catalogBody("a", 0)
		r := cmdRequest("replace_catalog", "9", "a", body)
		r.Header.Set("X-Uncompressed-Length", "1")
		done := make(chan struct{})
		go func() { defer close(done); defer GinkgoRecover(); wantUUID(e.do(r)) }()
		want := wire.CatalogSize(bytes.NewReader(body))
		eventually("a charged, its body given back", func() bool { b, w, _ := usage(e.api.mem); return b == 0 && w == want })
		release()
		<-done
		nothingHeld(e.api.mem)
	})

	It("refuses a command with 503 when no memory frees in time", func() {
		e.api.cfg.WriteTimeout = 100 * time.Millisecond
		Expect(e.api.mem.work.take(workLimit, waitForever)).To(Succeed())
		start := time.Now()
		w := e.send("replace_facts", "5", "a", factsBody("a", 0, `{}`))
		Expect(time.Since(start)).To(And(BeNumerically(">=", 90*time.Millisecond), BeNumerically("<", 2*time.Second)), "waited")
		wantError(w, http.StatusServiceUnavailable, "replace_facts", "memory", "write_timeout")
		Expect(w.Header().Get("Retry-After")).To(MatchRegexp(`^[1-9][0-9]*$`))
		Expect(testutil.ToFloat64(e.m.CommandMemoryFull)).To(Equal(1.0), "refusals counted")
		Expect(sampleCount(e.m.CommandMemoryWait)).To(Equal(uint64(1)), "waits counted")
		Expect(testutil.ToFloat64(e.m.WriteTimeouts)).To(BeZero(), "write timeouts")
		Expect(e.hasHost("a")).To(BeFalse(), "a stored")

		e.api.mem.work.give(workLimit)
		e.api.cfg.WriteTimeout = testenv.Patience
		wantUUID(e.send("replace_facts", "5", "a", factsBody("a", 0, `{}`)))
		Expect(sampleCount(e.m.CommandMemoryWait)).To(Equal(uint64(1)), "a command that need not wait counted")
		nothingHeld(e.api.mem)
	})

	// Over a real connection: it is net/http that notices the client leave.
	It("stops waiting when the client goes away", func() {
		e.api.cfg.WriteTimeout = time.Minute
		srv := httptest.NewServer(e.h)
		defer srv.Close()
		Expect(e.api.mem.work.take(workLimit, waitForever)).To(Succeed())
		defer e.api.mem.work.give(workLimit)
		ctx, cancel := context.WithCancel(context.Background())
		r, err := http.NewRequestWithContext(ctx, http.MethodPost, srv.URL+commandURL, bytes.NewReader(factsBody("a", 0, `{}`)))
		Expect(err).NotTo(HaveOccurred())
		done := make(chan error, 1)
		go func() {
			resp, err := srv.Client().Do(r)
			if err == nil {
				err = resp.Body.Close()
			}
			done <- err
		}()
		eventually("waiting", func() bool { _, _, n := usage(e.api.mem); return n == 1 })
		cancel()
		Expect(<-done).To(MatchError(context.Canceled))
		eventually("no longer waiting", func() bool { b, w, n := usage(e.api.mem); return b == 0 && w == workLimit && n == 0 })
		Expect(testutil.ToFloat64(e.m.CommandMemoryFull)).To(BeZero(), "counted as refused")
	})

	It("runs commands larger than the whole bound, one at a time", func() {
		e.api.mem.work.limit = 1
		var running, most atomic.Int32
		e.api.rec = takeRecorder{e.rec, func(string) {
			most.Store(max(most.Load(), running.Add(1)))
			time.Sleep(10 * time.Millisecond)
			running.Add(-1)
		}}
		var wg sync.WaitGroup
		for i := range 8 {
			wg.Go(func() {
				defer GinkgoRecover()
				name := fmt.Sprint("h", i)
				wantUUID(e.send("replace_catalog", "9", name, catalogBody(name, 0)))
			})
		}
		wg.Wait()
		Expect(most.Load()).To(Equal(int32(1)), "prepared at once")
		nothingHeld(e.api.mem)
	})

	DescribeTable("is given back",
		func(request func() *http.Request, code int) {
			Expect(e.do(request()).Code).To(Equal(code))
			nothingHeld(e.api.mem)
		},
		Entry("by facts", func() *http.Request { return cmdRequest("replace_facts", "5", "a", factsBody("a", 0, `{}`)) }, 200),
		Entry("by a catalog", func() *http.Request { return cmdRequest("replace_catalog", "9", "a", catalogBody("a", 0)) }, 200),
		Entry("by a deactivation", func() *http.Request { return cmdRequest("deactivate_node", "3", "a", deactivateBody("a", 0)) }, 200),
		Entry("by catalog inputs", func() *http.Request {
			return cmdRequest("replace_catalog_inputs", "1", "a", []byte(`{"certname":"a"}`))
		}, 200),
		Entry("by an invalid document", func() *http.Request { return cmdRequest("replace_facts", "5", "a", []byte(`{`)) }, 400),
		Entry("by a catalog naming another certname", func() *http.Request {
			return cmdRequest("replace_catalog", "9", "a", catalogBody("b", 0))
		}, 400),
		Entry("by a body that is not gzip", func() *http.Request {
			r := httptest.NewRequest(http.MethodPost, commandURL, strings.NewReader("not gzip"))
			r.Header.Set("Content-Encoding", "gzip")
			return r
		}, 400),
		Entry("by a body that fails", func() *http.Request {
			return httptest.NewRequest(http.MethodPost, commandURL, iotest.ErrReader(io.ErrUnexpectedEOF))
		}, 400),
		Entry("by a gzip bomb", func() *http.Request { return gzipBomb("a") }, 413),
		Entry("by a body over the limit", func() *http.Request {
			r := httptest.NewRequest(http.MethodPost, commandURL, strings.NewReader(strings.Repeat(" ", testMax+1)))
			r.ContentLength = -1
			return r
		}, 413),
	)

	It("is given back when preparing a command panics", func() {
		e.api.rec = takeRecorder{e.rec, func(string) { panic("bad catalog") }}
		Expect(func() { e.send("replace_catalog", "9", "a", catalogBody("a", 0)) }).To(PanicWith("bad catalog"))
		nothingHeld(e.api.mem)
	})

	// The command stays in the writer's queue after its answer.
	DescribeTable("is held for an abandoned write until the writer lets go of it",
		func(abandon func(cancel func())) {
			release := blockWriter(e.st)
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			queued := make(chan struct{})
			ctx = store.OnQueued(ctx, func() { close(queued) })
			e.api.cfg.WriteTimeout = 300 * time.Millisecond
			body := factsBody("a", 0, `{}`)
			r := cmdRequest("replace_facts", "5", "a", body).WithContext(ctx)
			done := make(chan struct{})
			go func() { defer close(done); e.do(r) }()
			size := wire.FactsSize(bytes.NewReader(body))
			held := func() bool { b, w, _ := usage(e.api.mem); return b == 0 && w == size }
			eventually("a charged", held)
			Eventually(queued).Should(BeClosed(), "never reached the writer's queue")
			abandon(cancel)
			<-done
			Consistently(held).WithTimeout(200*time.Millisecond).Should(BeTrue(), "held after the answer")
			release()
			nothingHeld(e.api.mem)
			Expect(e.hasHost("a")).To(BeFalse(), "stored")
		},
		Entry("write_timeout passed", func(func()) {}),
		Entry("its client left", func(cancel func()) { cancel() }),
	)

	// It can only be refused, so it must not wait for memory, or take any.
	It("is not taken by a deactivation too large to be one", func() {
		e.api.cfg.MaxRequestBytes = 32 << 20
		Expect(e.api.mem.work.take(workLimit, waitForever)).To(Succeed())
		body := fmt.Appendf(nil, `{"certname":"a","producer_timestamp":%q,"x":%q}`, ts(0), strings.Repeat("x", 1<<20))
		wantError(e.send("deactivate_node", "3", "a", body), http.StatusBadRequest, "too large", fmt.Sprint(wire.MaxDeactivateBytes))
		e.api.mem.work.give(workLimit)
		nothingHeld(e.api.mem)
	})

	// Announcing a large body costs a client nothing.
	It("counts a body as it arrives, not as announced", func() {
		pr, pw := io.Pipe()
		r := httptest.NewRequest(http.MethodPost, commandURL, pr)
		r.ContentLength = testMax
		done := make(chan struct{})
		go func() { defer close(done); e.do(r) }()
		_, err := pw.Write([]byte(`{"certname"`))
		Expect(err).NotTo(HaveOccurred())
		eventually("11 bytes counted", func() bool { b, _, _ := usage(e.api.mem); return b > 0 })
		b, _, _ := usage(e.api.mem)
		Expect(b).To(Equal(int64(minBodyChunk)), "held for 11 bytes")
		Expect(pw.Close()).To(Succeed())
		<-done
		nothingHeld(e.api.mem)
	})

	// Two bodies that fit only one at a time: the first goes on, the second
	// waits, and is refused if that takes too long.
	It("lets the oldest body finish when there is room for no more", func() {
		e.api.mem.bodies.limit = 2 * minBodyChunk
		e.api.cfg.WriteTimeout = 200 * time.Millisecond
		doc := factsBody("a", 0, fmt.Sprintf(`{"x":%q}`, strings.Repeat("y", testMax/2)))
		pr, pw := io.Pipe()
		first := make(chan *httptest.ResponseRecorder, 1)
		go func() { first <- e.do(httptest.NewRequest(http.MethodPost, commandURL, pr)) }()
		_, err := pw.Write(doc[:testMax/4]) // past the limit by itself
		Expect(err).NotTo(HaveOccurred())
		wantError(e.do(httptest.NewRequest(http.MethodPost, commandURL, bytes.NewReader(doc))), http.StatusServiceUnavailable, "memory")

		e.api.cfg.WriteTimeout = testenv.Patience
		second := make(chan *httptest.ResponseRecorder, 1)
		go func() { second <- e.do(httptest.NewRequest(http.MethodPost, commandURL, bytes.NewReader(doc))) }()
		Consistently(second).WithTimeout(50 * time.Millisecond).ShouldNot(Receive())
		_, err = pw.Write(doc[testMax/4:])
		Expect(err).NotTo(HaveOccurred())
		Expect(pw.Close()).To(Succeed())
		Expect((<-first).Code).To(BeElementOf(http.StatusOK, http.StatusServiceUnavailable), "the first, whose own write_timeout may have passed")
		wantUUID(<-second)
		nothingHeld(e.api.mem)
	})
})

// stageReal makes staging, a real one, the recorder of e, with 500 exports
// that host has asked for in queries differing queries. A title takes six
// times its bytes in JSON.
func stageReal(e *env, host string, queries int) *collect.Staging {
	GinkgoHelper()
	var up []wire.Resource
	for i := range 500 {
		up = append(up, wire.Resource{Type: "Sshkey", Title: fmt.Sprint(i, strings.Repeat("<", 50)), Exported: true})
	}
	e.idx.Apply(store.ExportDelta{Certname: "exporter", Upserts: up})
	staging := collect.NewStaging(time.Hour, time.Now)
	e.api.rec = staging
	ask(e, host, 0, queries)
	Expect(staging.Len()).To(Equal(queries))
	return staging
}

// ask makes host collect n times, each query matching all 500 exports of
// stageReal; those from the same first on are the same.
func ask(e *env, host string, first, n int) {
	GinkgoHelper()
	for i := first; i < first+n; i++ {
		w := e.get("/pdb/query/v4/resources?query=" + url.QueryEscape(fmt.Sprintf(
			`["and",["=","type","Sshkey"],["=","exported",true],["not",["=","certname",%q]],["not",["=","title","%d"]]]`, host, i)))
		Expect(w.Code).To(Equal(http.StatusOK), "%s", w.Body)
	}
}

// The exports may change, and with them what the same queries would match,
// before the catalog comes.
var _ = Describe("the memory of staged collection records", func() {
	const queries = 20
	catalog := catalogBody("a", 0)

	It("is charged with the catalog, before they are taken", func() {
		e := newEnv(GinkgoTB())
		staging := stageReal(e, "a", queries)
		size := staging.Staged("a").Size
		Expect(size).To(BeNumerically(">", queries*500*48), "less than the references and digests")
		e.idx.RemoveHost("exporter")

		Expect(e.api.mem.work.take(workLimit, waitForever)).To(Succeed())
		release := blockWriter(e.st)
		done := make(chan *httptest.ResponseRecorder, 1)
		go func() { done <- e.send("replace_catalog", "9", "a", catalog) }()
		eventually("waiting", func() bool { _, _, n := usage(e.api.mem); return n == 1 })
		Expect(staging.Len()).To(Equal(queries), "taken before they were charged for")
		e.api.mem.work.give(workLimit)
		eventually("charged", func() bool {
			_, w, _ := usage(e.api.mem)
			return w == wire.CatalogSize(bytes.NewReader(catalog))+size
		})
		release()
		wantUUID(<-done)
		nothingHeld(e.api.mem)
		recs, err := e.st.Collections(context.Background(), "a")
		Expect(err).NotTo(HaveOccurred())
		Expect(recs).To(HaveLen(queries))
	})

	It("is charged in queued mode until the command is spooled", func() {
		e := newQueuedEnv(8<<20, testenv.Patience, nil)
		e.q.mu.Lock()
		e.q.limit = 1 // room for one
		e.q.mu.Unlock()
		staging := stageReal(e, "a", queries)
		e.idx.RemoveHost("exporter")
		s := staging.Staged("a")
		charge := store.SpoolRowSize(s.Size, s.Encoded)
		release := blockWriter(e.st)
		wantUUID(e.send("replace_facts", "5", "b", factsBody("b", 0, `{}`)))

		Expect(e.api.mem.work.take(workLimit, waitForever)).To(Succeed())
		done := make(chan *httptest.ResponseRecorder, 1)
		go func() { done <- e.send("replace_catalog", "9", "a", catalog) }()
		eventually("waiting", func() bool { _, _, n := usage(e.api.mem); return n == 1 })
		Expect(staging.Len()).To(Equal(queries), "taken before they were charged for")
		e.api.mem.work.give(workLimit)
		eventually("taken", func() bool { return staging.Len() == 0 })
		b, w, _ := usage(e.api.mem)
		Expect(w).To(Equal(charge), "held while the spool is full")
		Expect(b).To(Equal(int64(len(gz(catalog)))), "body held while the spool is full")
		release()
		wantUUID(<-done)
		nothingHeld(e.api.mem)
		eventually("stored", func() bool { return e.hasHost("a") })
	})

	It("refuses a queued catalog, its records still staged, when none frees in time", func() {
		e := newQueuedEnv(8<<20, 100*time.Millisecond, nil)
		staging := stageReal(e, "a", queries)
		Expect(e.api.mem.work.take(workLimit, waitForever)).To(Succeed())
		w := e.send("replace_catalog", "9", "a", catalog)
		wantError(w, http.StatusServiceUnavailable, "memory")
		Expect(w.Header().Get("Retry-After")).NotTo(BeEmpty())
		Expect(staging.Len()).To(Equal(queries))
		depth, _, _ := stats(e.q)
		Expect(depth).To(BeZero())
	})

	// However many queries a host makes, one catalog takes no more than that.
	DescribeTable("is refused over a limit, and does not count against the next compile",
		func(queued bool, limits func(e *env, s collect.Staged), fragment string) {
			e := newEnv(GinkgoTB())
			if queued {
				e = newQueuedEnv(64<<20, testenv.Patience, nil)
			}
			staging := stageReal(e, "a", queries)
			limits(e, staging.Staged("a")) // enough for these
			wantUUID(e.send("replace_catalog", "9", "a", catalog))
			nothingHeld(e.api.mem)

			ask(e, "a", 0, queries+1) // one too many
			ask(e, "b", 0, 1)
			// It would wait for this, were it charged first.
			Expect(e.api.mem.work.take(workLimit, waitForever)).To(Succeed())
			wantError(e.send("replace_catalog", "9", "a", catalogBody("a", 1)), http.StatusBadRequest, "invalid replace_catalog", "too large",
				fmt.Sprint(queries+1, " collection queries"), fmt.Sprint((queries+1)*500, " resources"), fragment)
			e.api.mem.work.give(workLimit)
			nothingHeld(e.api.mem)
			Expect(staging.Len()).To(Equal(1), "b's record alone")

			ask(e, "a", 1000, queries) // others: they would add to what was left
			wantUUID(e.send("replace_catalog", "9", "a", catalogBody("a", 2)))
			Expect(staging.Len()).To(Equal(1), "b's record alone")
			Expect(testutil.ToFloat64(e.m.CommandsRefused.WithLabelValues(refusedInvalid))).To(Equal(1.0))
			if queued {
				eventually("applied", queueEmpty(e.q))
				Expect(testutil.ToFloat64(e.m.QueuedCommandsRejected.WithLabelValues(refusedInvalid))).To(BeZero(), "refused after its 200")
			}
			recs, err := e.st.Collections(context.Background(), "a")
			Expect(err).NotTo(HaveOccurred())
			Expect(recs).To(HaveLen(queries), "of the last catalog")
		},
		// The queries asked afterwards have longer filters, which count.
		Entry("committed", false, func(e *env, s collect.Staged) { e.api.maxStaged = s.Size + (1 << 10) }, "bytes, more than"),
		Entry("queued", true, func(e *env, s collect.Staged) { e.api.maxStaged = s.Size + (1 << 10) }, "bytes, more than"),
		Entry("queued, by their text", true, func(e *env, s collect.Staged) { e.api.maxStagedText = s.Encoded + (1 << 10) }, "in the command spool, more than"),
		Entry("queued, in a small spool", true, func(e *env, s collect.Staged) { e.api.cfg.CommandQueueSize = s.Encoded + (1 << 10) }, "in the command spool, more than"),
	)

	It("is held to the limit on its text only where there is a spool", func() {
		for _, queued := range []bool{false, true} {
			e := newEnv(GinkgoTB())
			if queued {
				e = newQueuedEnv(64<<20, testenv.Patience, nil)
			}
			s := stageReal(e, "a", queries).Staged("a")
			Expect(s.Size).To(BeNumerically("<", e.api.maxStaged))
			e.api.maxStagedText = s.Encoded - 1
			w := e.send("replace_catalog", "9", "a", catalog)
			if queued {
				wantError(w, http.StatusBadRequest, "too large", fmt.Sprintf("up to %d bytes in the command spool, more than %d", s.Encoded, s.Encoded-1))
			} else {
				wantUUID(w)
			}
		}
	})

	// What SpoolRowSize allows for grows with the text the spool takes.
	It("covers the text the spool takes", func() {
		e := newEnv(GinkgoTB())
		s := stageReal(e, "a", queries).Staged("a")
		row, err := store.NewSpoolRow(store.SpoolEntry{Records: s.Take()})
		Expect(err).NotTo(HaveOccurred())
		Expect(row.Size()).To(And(BeNumerically("<=", s.Encoded), BeNumerically(">", s.Encoded*9/10)))
	})
})

var _ = Describe("the memory of queued bodies", func() {
	It("counts each as it arrives, and refuses one that does not fit in time", func() {
		e := newQueuedEnv(1<<20, 200*time.Millisecond, nil)
		e.api.mem.bodies.limit = 2 * minBodyChunk
		doc := factsBody("a", 0, fmt.Sprintf(`{"x":%q}`, strings.Repeat("y", testMax/2)))
		pr, pw := io.Pipe()
		done := make(chan struct{})
		go func() { defer close(done); e.do(httptest.NewRequest(http.MethodPost, commandURL, pr)) }()
		_, err := pw.Write(doc[:testMax/4]) // past the limit by itself
		Expect(err).NotTo(HaveOccurred())
		eventually("counted", func() bool { b, _, _ := usage(e.api.mem); return b >= testMax/4 })
		wantError(e.do(httptest.NewRequest(http.MethodPost, commandURL, bytes.NewReader(doc))), http.StatusServiceUnavailable, "memory")
		Expect(pw.CloseWithError(io.ErrUnexpectedEOF)).To(Succeed())
		<-done
		nothingHeld(e.api.mem)
		e.api.cfg.WriteTimeout = testenv.Patience
		wantUUID(e.do(httptest.NewRequest(http.MethodPost, commandURL, bytes.NewReader(doc))))
		eventually("stored", func() bool { return e.hasHost("a") })
		nothingHeld(e.api.mem)
	})
})

// Over real connections: it is net/http that ends a read, and a context, and
// that answers for a handler that does not.
var _ = Describe("a client that stops sending", func() {
	serve := func(queued, http2 bool, read, write time.Duration) (*env, *httptest.Server) {
		e := newEnv(GinkgoTB())
		if queued {
			e = newQueuedEnv(1<<20, time.Second, nil)
		}
		e.api.cfg.WriteTimeout = write
		srv := httptest.NewUnstartedServer(e.h)
		srv.Config.ReadTimeout = read
		if srv.EnableHTTP2 = http2; http2 {
			srv.StartTLS()
		} else {
			srv.Start()
		}
		DeferCleanup(srv.Close)
		return e, srv
	}
	doc := factsBody("a", 0, `{}`)
	// post sends a command's head and the first n bytes of doc, and leaves
	// the connection open.
	post := func(srv *httptest.Server, n int) net.Conn {
		GinkgoHelper()
		c, err := net.Dial("tcp", srv.Listener.Addr().String())
		Expect(err).NotTo(HaveOccurred())
		DeferCleanup(c.Close)
		_, err = fmt.Fprintf(c, "POST %s HTTP/1.1\r\nHost: x\r\nContent-Length: %d\r\n\r\n%s", commandURL, len(doc), doc[:n])
		Expect(err).NotTo(HaveOccurred())
		Expect(c.SetReadDeadline(time.Now().Add(testenv.Patience))).To(Succeed())
		return c
	}
	status := func(c net.Conn) int {
		GinkgoHelper()
		resp, err := http.ReadResponse(bufio.NewReader(c), nil)
		Expect(err).NotTo(HaveOccurred())
		Expect(resp.Body.Close()).To(Succeed())
		return resp.StatusCode
	}

	DescribeTable("gets 503 at write_timeout, and holds nothing after",
		func(queued bool) {
			e, srv := serve(queued, false, time.Minute, 300*time.Millisecond)
			start := time.Now()
			Expect(status(post(srv, 10))).To(Equal(http.StatusServiceUnavailable))
			Expect(time.Since(start)).To(And(BeNumerically(">=", 250*time.Millisecond), BeNumerically("<", 5*time.Second)))
			nothingHeld(e.api.mem)
			Expect(testutil.ToFloat64(e.m.WriteTimeouts)).To(Equal(1.0))
			Expect(e.hasHost("a")).To(BeFalse())
		},
		Entry("committed", false), Entry("queued", true),
	)

	DescribeTable("is told of the read timeout when that is what ended it",
		func(queued bool) {
			_, srv := serve(queued, false, 300*time.Millisecond, time.Minute)
			c := post(srv, 10)
			resp, err := http.ReadResponse(bufio.NewReader(c), nil)
			Expect(err).NotTo(HaveOccurred())
			body, err := io.ReadAll(resp.Body)
			Expect(err).NotTo(HaveOccurred())
			Expect(resp.StatusCode).To(Equal(http.StatusServiceUnavailable))
			Expect(string(body)).To(And(ContainSubstring("the read timeout (300ms)"), Not(ContainSubstring("write_timeout"))))
		},
		Entry("committed", false), Entry("queued", true),
	)

	It("gets 503 over HTTP/2, its connection still good", func() {
		e, srv := serve(false, true, time.Minute, 300*time.Millisecond)
		pr, pw := io.Pipe()
		defer func() { Expect(pw.Close()).To(Succeed()) }()
		var conns atomic.Int32
		tr := srv.Client().Transport.(*http.Transport)
		dial := &net.Dialer{}
		tr.DialContext = func(ctx context.Context, network, addr string) (net.Conn, error) {
			conns.Add(1)
			return dial.DialContext(ctx, network, addr)
		}
		go func() { _, _ = pw.Write(doc[:10]) }() // ends with the pipe
		resp, err := srv.Client().Post(srv.URL+commandURL, "", pr)
		Expect(err).NotTo(HaveOccurred())
		Expect(resp.ProtoMajor).To(Equal(2))
		Expect(resp.StatusCode).To(Equal(http.StatusServiceUnavailable))
		Expect(resp.Body.Close()).To(Succeed())
		e.api.cfg.WriteTimeout = testenv.Patience
		resp, err = srv.Client().Post(srv.URL+commandURL, "", bytes.NewReader(doc))
		Expect(err).NotTo(HaveOccurred())
		Expect(resp.StatusCode).To(Equal(http.StatusOK))
		Expect(resp.Body.Close()).To(Succeed())
		Expect(conns.Load()).To(Equal(int32(1)), "connections")
	})

	// A half-closed connection still carries the answer.
	DescribeTable("is not told 200 when it has closed its side",
		func(queued bool, sent int) {
			e, srv := serve(queued, false, time.Minute, 300*time.Millisecond)
			blockWriter(e.st)
			if queued {
				e.q.mu.Lock()
				e.q.limit, e.q.spoolBytes = 1, 1 // full
				e.q.mu.Unlock()
			}
			c := post(srv, sent)
			Expect(c.(*net.TCPConn).CloseWrite()).To(Succeed())
			Expect(status(c)).To(Equal(http.StatusServiceUnavailable))
		},
		Entry("committed, halfway", false, 10), Entry("committed, waiting for the writer", false, len(doc)),
		Entry("queued, halfway", true, 10), Entry("queued, waiting for room", true, len(doc)),
	)

	// The deadline is the command's: neither the connection's next request
	// nor a wait after the body has come may run into it.
	It("leaves a kept connection alone", func() {
		_, srv := serve(false, false, time.Minute, time.Second)
		c := post(srv, len(doc))
		br := bufio.NewReader(c)
		for i := range 3 {
			if i > 0 {
				time.Sleep(1100 * time.Millisecond) // past write_timeout
				_, err := fmt.Fprintf(c, "POST %s HTTP/1.1\r\nHost: x\r\nContent-Length: %d\r\n\r\n%s", commandURL, len(doc), doc)
				Expect(err).NotTo(HaveOccurred())
			}
			resp, err := http.ReadResponse(br, nil)
			Expect(err).NotTo(HaveOccurred())
			_, err = io.Copy(io.Discard, resp.Body)
			Expect(err).NotTo(HaveOccurred())
			Expect(resp.StatusCode).To(Equal(http.StatusOK), "request %d", i)
		}
	})
})

var _ = Describe("turns", func() {
	errGaveUp := errors.New("gave up")

	// take starts taking n bytes of t and returns once that waits, or has
	// them; giveUp ends the wait.
	take := func(t *turns, n int64) (got chan error, giveUp func()) {
		got = make(chan error, 1)
		stop, waiting := make(chan struct{}), make(chan struct{})
		go func() {
			err := t.take(n, func(ready <-chan struct{}) error {
				close(waiting)
				select {
				case <-ready:
					return nil
				case <-stop:
					return errGaveUp
				}
			})
			got <- err
		}()
		select {
		case <-waiting:
		case err := <-got:
			got <- err
		}
		return got, sync.OnceFunc(func() { close(stop) })
	}

	It("gives in the order asked, passing over neither large nor small", func() {
		t := &turns{limit: 10}
		Expect(t.take(6, waitForever)).To(Succeed())
		large, _ := take(t, 20)
		small, _ := take(t, 1) // would fit now
		Consistently(small).WithTimeout(50*time.Millisecond).ShouldNot(Receive(), "the small one passed the large one")
		t.give(6)
		Eventually(large).Should(Receive(Succeed()))
		Consistently(small).WithTimeout(50*time.Millisecond).ShouldNot(Receive(), "ran beside one larger than the limit")
		t.give(20)
		Eventually(small).Should(Receive(Succeed()))
		t.give(1)
		Expect(t.held).To(BeZero())
	})

	It("lets one that has had its turn change what it holds ahead of those waiting", func() {
		t := &turns{limit: 10}
		Expect(t.take(6, waitForever)).To(Succeed())
		Expect(t.take(2, waitForever)).To(Succeed())
		large, _ := take(t, 20)
		Expect(t.retake(6, 8, func(<-chan struct{}) error { return errGaveUp })).To(Succeed(), "waited though it fits")
		// It does not fit now, and holds nothing while it waits.
		again := make(chan error, 1)
		go func() { again <- t.retake(8, 9, waitForever) }()
		Eventually(func() int64 { t.mu.Lock(); defer t.mu.Unlock(); return t.held }).Should(Equal(int64(2)))
		t.give(2)
		Eventually(again).Should(Receive(Succeed()))
		Consistently(large).WithTimeout(50 * time.Millisecond).ShouldNot(Receive())
		t.give(9)
		Eventually(large).Should(Receive(Succeed()))
		t.give(20)
		Expect(t.retake(0, 11, waitForever)).To(Succeed())
		Expect(t.retake(11, 5, func(<-chan struct{}) error { return errGaveUp })).To(Succeed())
		t.give(5)
		Expect(t.held).To(BeZero())
	})

	It("goes on to the next when the first in line gives up", func() {
		t := &turns{limit: 10}
		Expect(t.take(6, waitForever)).To(Succeed())
		large, giveUp := take(t, 20)
		small, _ := take(t, 1)
		giveUp()
		Eventually(large).Should(Receive(MatchError(errGaveUp)))
		Eventually(small).Should(Receive(Succeed()))
		Expect(t.held).To(Equal(int64(7)))
	})

	// The wait can end at the moment the bytes are given.
	It("takes nothing for one that gives up as it is given", func() {
		t := &turns{limit: 10}
		Expect(t.take(10, waitForever)).To(Succeed())
		err := t.take(5, func(ready <-chan struct{}) error {
			t.give(10)
			<-ready
			return errGaveUp
		})
		Expect(err).To(MatchError(errGaveUp))
		Expect(t.held).To(BeZero())
	})

	It("holds to its limit, and loses nothing, under contention", func() {
		const limit = 100
		t := &turns{limit: limit}
		var held, takers, over atomic.Int64
		var wg sync.WaitGroup
		for range 32 {
			wg.Go(func() {
				for range 200 {
					n := 1 + rand.Int64N(120)
					if t.take(n, func(ready <-chan struct{}) error {
						select {
						case <-ready:
							return nil
						case <-time.After(time.Duration(rand.IntN(200)) * time.Microsecond):
							return errGaveUp
						}
					}) != nil {
						continue
					}
					takers.Add(1)
					if h := held.Add(n); h > limit && takers.Load() > 1 {
						over.Add(1)
					}
					runtime.Gosched()
					held.Add(-n)
					takers.Add(-1)
					t.give(n)
				}
			})
		}
		wg.Wait()
		Expect(over.Load()).To(BeZero(), "times over the limit by more than one alone")
		Expect(t.held).To(BeZero())
		Expect(t.waiting).To(BeEmpty())
	})
})

var _ = Describe("intake", func() {
	// Each holds a part of what the others wait for, all at once.
	It("lets every body finish, over its limit by one body at most", func() {
		const limit, size, bodies = 10, 8, 16
		in := &intake{limit: limit, freed: make(chan struct{})}
		var most atomic.Int64
		var wg sync.WaitGroup
		for range bodies {
			wg.Go(func() {
				defer GinkgoRecover()
				b := in.enter()
				defer in.leave(b)
				for range size {
					Expect(in.grow(b, 1, waitForever)).To(Succeed())
					in.mu.Lock()
					most.Store(max(most.Load(), in.held))
					in.mu.Unlock()
					runtime.Gosched()
				}
			})
		}
		wg.Wait()
		Expect(most.Load()).To(BeNumerically("<=", limit+size))
		Expect(in.held).To(BeZero())
		Expect(in.bodies).To(BeEmpty())
	})
})
