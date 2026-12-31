package store

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"path/filepath"
	"runtime"
	"runtime/pprof"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/voxpupuli/vx-muro/internal/testenv"
	"github.com/voxpupuli/vx-muro/internal/wire"
)

// batchJob is one command-style job for queueBatch: fn runs in the batch;
// ctx and deadline default to context.Background() and soon().
type batchJob struct {
	ctx      context.Context
	deadline time.Time
	fn       func(ctx context.Context, tx *sql.Tx) (func(), error)
}

// queueBatch holds the writer on a job of its own, queues jobs behind it in
// order (each is in the writer's queue before the next is submitted), then
// releases the writer so it takes them together, and returns each job's
// Submit result in order.
func queueBatch(t testing.TB, s *Store, jobs []batchJob) []error {
	t.Helper()
	release := make(chan struct{})
	holding := make(chan struct{})
	gateDone := make(chan error, 1)
	go func() {
		gateDone <- s.Submit(context.Background(), soon(), func(ctx context.Context, tx *sql.Tx) (func(), error) {
			close(holding)
			<-release
			return nil, nil
		})
	}()
	<-holding

	errs := make([]error, len(jobs))
	var wg sync.WaitGroup
	for i, j := range jobs {
		if j.ctx == nil {
			j.ctx = context.Background()
		}
		if j.deadline.IsZero() {
			j.deadline = soon()
		}
		wg.Go(func() { errs[i] = s.submitCommand(j.ctx, j.deadline, 1, j.fn) })
		waitFor(t, func() bool { return len(s.jobs) == i+1 })
	}
	close(release)
	err := <-gateDone
	Expect(err).NotTo(HaveOccurred())
	wg.Wait()
	return errs
}

// writerFunc is a function as an io.Writer.
type writerFunc func(p []byte) (int, error)

func (f writerFunc) Write(p []byte) (int, error) { return f(p) }

func waitFor(t testing.TB, cond func() bool) {
	t.Helper()
	for deadline := soon(); !cond(); {
		Expect(time.Now().After(deadline)).To(BeFalse(), "condition not met within %v", testenv.Patience)
		time.Sleep(time.Millisecond)
	}
}

// insertMeta is a job that writes key and runs after (if any) post-commit.
func insertMeta(key string, after func()) func(ctx context.Context, tx *sql.Tx) (func(), error) {
	return func(ctx context.Context, tx *sql.Tx) (func(), error) {
		_, err := tx.ExecContext(ctx, `INSERT INTO meta(key, value) VALUES (?, 'v')`, key)
		return after, err
	}
}

func metaKeys(t testing.TB, s *Store, keys ...string) []string {
	t.Helper()
	var got []string
	for _, k := range keys {
		var n int
		err := s.read.QueryRow(`SELECT count(*) FROM meta WHERE key = ?`, k).Scan(&n)
		Expect(err).NotTo(HaveOccurred())
		if n == 1 {
			got = append(got, k)
		}
	}
	return got
}

// recordCommits makes s report the number of jobs in each commit.
func recordCommits(s *Store) func() []int {
	var mu sync.Mutex
	var sizes []int
	s.onCommit = func(n int) {
		mu.Lock()
		defer mu.Unlock()
		sizes = append(sizes, n)
	}
	return func() []int {
		mu.Lock()
		defer mu.Unlock()
		return slices.Clone(sizes)
	}
}

// runSplit queues cmd and then a job that fails, as one batch: cmd's job
// runs in the batch, the failing job sees what it wrote (so it did run),
// the batch rolls back and splits, and cmd's job runs again alone. This is
// what every command job must survive (submitCommand).
func runSplit(t testing.TB, s *Store, certname string, cmd func() error) {
	t.Helper()
	release := make(chan struct{})
	holding := make(chan struct{})
	gateDone := make(chan error, 1)
	go func() {
		gateDone <- s.Submit(context.Background(), soon(), func(ctx context.Context, tx *sql.Tx) (func(), error) {
			close(holding)
			<-release
			return nil, nil
		})
	}()
	<-holding
	cmdDone := make(chan error, 1)
	go func() { cmdDone <- cmd() }()
	waitFor(t, func() bool { return len(s.jobs) == 1 })
	boom := errors.New("boom")
	sawFirstRun := false
	failDone := make(chan error, 1)
	go func() {
		failDone <- s.submitCommand(context.Background(), soon(), 1, func(ctx context.Context, tx *sql.Tx) (func(), error) {
			var n int
			if err := tx.QueryRowContext(ctx, `SELECT count(*) FROM hosts WHERE certname = ?`, certname).Scan(&n); err != nil {
				return nil, err
			}
			sawFirstRun = sawFirstRun || n == 1
			return nil, boom
		})
	}()
	waitFor(t, func() bool { return len(s.jobs) == 2 })
	close(release)
	err2 := <-gateDone
	Expect(err2).NotTo(HaveOccurred())
	err3 := <-cmdDone
	Expect(err3).NotTo(HaveOccurred(), "command: %v", err3)
	err := <-failDone
	Expect(err).To(MatchError(boom), "failing job: %v", err)
	Expect(sawFirstRun).To(BeTrue(), "the command's job did not run in the batch before the split")
}

// parkedInSubmit is how many goroutines the runtime holds blocked in a
// select of Store.submit.
func parkedInSubmit() int {
	var dump bytes.Buffer
	Expect(pprof.Lookup("goroutine").WriteTo(&dump, 2)).To(Succeed())
	n := 0
	for g := range strings.SplitSeq(dump.String(), "\n\n") {
		state, stack, _ := strings.Cut(g, "\n")
		if strings.Contains(state, "[select") && strings.Contains(stack, "store.(*Store).submit(") {
			n++
		}
	}
	return n
}

var _ = Describe("batch", func() {
	It("Group Commit One Transaction", func() {
		t := GinkgoTB()
		s := openTest(t, t.TempDir())
		commits := recordCommits(s)
		var mu sync.Mutex
		var order []string
		after := func(k string) func() {
			return func() {
				mu.Lock()
				defer mu.Unlock()
				order = append(order, k)
			}
		}
		errs := queueBatch(t, s, []batchJob{
			{fn: insertMeta("a", after("a"))},
			{fn: insertMeta("b", after("b"))},
			{fn: insertMeta("c", after("c"))},
		})
		for i, err := range errs {
			Expect(err).NotTo(HaveOccurred(), "job %d: %v", i, err)
		}
		// The gate job commits alone, then the three together.
		got2 := commits()
		Expect(slices.Equal(got2, []int{1, 3})).To(BeTrue(), "jobs per commit = %v, want [1 3]", got2)
		Expect(slices.Equal(order, []string{"a", "b", "c"})).To(BeTrue(), "after order = %v, want [a b c]", order)
		got := metaKeys(t, s, "a", "b", "c")
		Expect(got).To(HaveLen(3), "committed = %v, want a b c", got)
	})

	// Checks that a job whose fn fails (after writing) or panics in a batch gets
	// its own error with none of its writes, while the others in the batch
	// commit: each failure splits the batch into the jobs before it, it alone,
	// and the jobs after it.
	It("Group Commit Failing Job Isolated", func() {
		t := GinkgoTB()
		s := openTest(t, t.TempDir())
		commits := recordCommits(s)
		boom := errors.New("boom")
		var afterRan []string
		errs := queueBatch(t, s, []batchJob{
			{fn: insertMeta("a", func() { afterRan = append(afterRan, "a") })},
			{fn: func(ctx context.Context, tx *sql.Tx) (func(), error) {
				if _, err := tx.ExecContext(ctx, `INSERT INTO meta(key, value) VALUES ('b', 'v')`); err != nil {
					return nil, err
				}
				return func() { afterRan = append(afterRan, "b") }, boom
			}},
			{fn: func(ctx context.Context, tx *sql.Tx) (func(), error) {
				if _, err := tx.ExecContext(ctx, `INSERT INTO meta(key, value) VALUES ('c', 'v')`); err != nil {
					return nil, err
				}
				panic("job c")
			}},
			// Reads what a and the failed jobs left: only a's row.
			{fn: func(ctx context.Context, tx *sql.Tx) (func(), error) {
				var n int
				if err := tx.QueryRowContext(ctx, `SELECT count(*) FROM meta WHERE key IN ('a', 'b', 'c')`).Scan(&n); err != nil {
					return nil, err
				}
				if n != 1 {
					return nil, errors.New("job d saw the failed jobs' writes")
				}
				return insertMeta("d", func() { afterRan = append(afterRan, "d") })(ctx, tx)
			}},
		})
		Expect(errs[0]).ToNot(HaveOccurred(), "good jobs: %v, %v", errs[0], errs[3])
		Expect(errs[3]).ToNot(HaveOccurred(), "good jobs: %v, %v", errs[0], errs[3])
		Expect(errs[1]).To(MatchError(boom), "failing job = %v, want boom", errs[1])
		Expect(errs[2]).To(MatchError(ErrInternal), "panicking job = %v, want ErrInternal", errs[2])
		got2 := metaKeys(t, s, "a", "b", "c", "d")
		Expect(slices.Equal(got2, []string{"a", "d"})).To(BeTrue(), "committed = %v, want [a d]", got2)
		Expect(slices.Equal(afterRan, []string{"a", "d"})).To(BeTrue(), "after hooks ran = %v, want [a d]", afterRan)
		// The gate, a (before b), d (after c).
		got := commits()
		Expect(slices.Equal(got, []int{1, 1, 1})).To(BeTrue(), "jobs per commit = %v, want [1 1 1]", got)
	})

	// Checks that a batch does not hold a job past its own deadline: the job with
	// the earliest deadline gets ErrWriteTimeout at that deadline and commits
	// nothing, the others commit.
	It("Group Commit Honours Each Deadline", func() {
		t := GinkgoTB()
		s := openTest(t, t.TempDir())
		tightAnswered := make(chan struct{})
		answeredFirst := true
		jobs := []batchJob{
			{fn: insertMeta("a", nil)},
			{fn: insertMeta("b", nil)},
			// Slower than b's deadline, and not done until b is answered: b
			// must not wait for it.
			{fn: func(ctx context.Context, tx *sql.Tx) (func(), error) {
				time.Sleep(300 * time.Millisecond)
				select {
				case <-tightAnswered:
				case <-time.After(testenv.Patience / 2):
					answeredFirst = false
				}
				return insertMeta("c", nil)(ctx, tx)
			}},
		}
		// b's deadline is set once the gate holds the writer, so it is short
		// from when the batch can start.
		release := make(chan struct{})
		holding := make(chan struct{})
		gateDone := make(chan error, 1)
		go func() {
			gateDone <- s.Submit(context.Background(), soon(), func(ctx context.Context, tx *sql.Tx) (func(), error) {
				close(holding)
				<-release
				return nil, nil
			})
		}()
		<-holding
		errs := make([]error, len(jobs))
		var wg sync.WaitGroup
		for i, j := range jobs {
			deadline := soon()
			if i == 1 {
				deadline = time.Now().Add(150 * time.Millisecond)
			}
			wg.Go(func() {
				errs[i] = s.submitCommand(context.Background(), deadline, 1, j.fn)
				if i == 1 {
					close(tightAnswered)
				}
			})
			waitFor(t, func() bool { return len(s.jobs) == i+1 })
		}
		close(release)
		Expect(<-gateDone).To(Succeed())
		wg.Wait()
		Expect(errs[0]).ToNot(HaveOccurred(), "jobs with time to spare: %v, %v", errs[0], errs[2])
		Expect(errs[2]).ToNot(HaveOccurred(), "jobs with time to spare: %v, %v", errs[0], errs[2])
		Expect(errs[1]).To(MatchError(ErrWriteTimeout), "tight job = %v, want ErrWriteTimeout", errs[1])
		Expect(errors.Is(errs[1], ErrTimeoutAlone)).To(BeFalse(), "tight job = %v, want it not ErrTimeoutAlone (its time went on c, in a shared transaction)", errs[1])
		Expect(answeredFirst).To(BeTrue(), "tight job not answered while the job after it ran")
		got := metaKeys(t, s, "a", "b", "c")
		Expect(slices.Equal(got, []string{"a", "c"})).To(BeTrue(), "committed = %v, want [a c]", got)
	})

	// Checks that a job whose caller goes away while its batch runs never
	// commits, and the rest of the batch still does.
	It("Group Commit Abandoned Job Not Committed", func() {
		t := GinkgoTB()
		s := openTest(t, t.TempDir())
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		errs := queueBatch(t, s, []batchJob{
			{fn: insertMeta("a", nil)},
			{ctx: ctx, fn: insertMeta("b", nil)},
			{fn: func(ctx context.Context, tx *sql.Tx) (func(), error) {
				cancel()
				waitFor(t, func() bool { return s.abandons.Load() > 0 }) // the caller of b gives up
				return insertMeta("c", nil)(ctx, tx)
			}},
		})
		Expect(errs[0]).ToNot(HaveOccurred(), "jobs still wanted: %v, %v", errs[0], errs[2])
		Expect(errs[2]).ToNot(HaveOccurred(), "jobs still wanted: %v, %v", errs[0], errs[2])
		Expect(errs[1]).To(MatchError(context.Canceled), "abandoned job = %v, want context.Canceled", errs[1])
		got := metaKeys(t, s, "a", "b", "c")
		Expect(slices.Equal(got, []string{"a", "c"})).To(BeTrue(), "committed = %v, want [a c]", got)
	})

	// Checks that a job submitted with Submit (purge, expiry: work not written to
	// be run twice) commits in a transaction of its own even with command jobs
	// queued around it, which keep their order.
	It("Submit Never Batched", func() {
		t := GinkgoTB()
		s := openTest(t, t.TempDir())
		commits := recordCommits(s)
		release := make(chan struct{})
		holding := make(chan struct{})
		gateDone := make(chan error, 1)
		go func() {
			gateDone <- s.Submit(context.Background(), soon(), func(ctx context.Context, tx *sql.Tx) (func(), error) {
				close(holding)
				<-release
				return nil, nil
			})
		}()
		<-holding
		var mu sync.Mutex
		var order []string
		after := func(k string) func() {
			return func() {
				mu.Lock()
				defer mu.Unlock()
				order = append(order, k)
			}
		}
		var wg sync.WaitGroup
		errs := make([]error, 4)
		for i, k := range []string{"a", "b", "alone", "c"} {
			wg.Go(func() {
				if k == "alone" {
					errs[i] = s.Submit(context.Background(), soon(), insertMeta(k, after(k)))
					return
				}
				errs[i] = s.submitCommand(context.Background(), soon(), 1, insertMeta(k, after(k)))
			})
			waitFor(t, func() bool { return len(s.jobs) == i+1 })
		}
		close(release)
		Expect(<-gateDone).To(Succeed())
		wg.Wait()
		for i, err := range errs {
			Expect(err).NotTo(HaveOccurred(), "job %d: %v", i, err)
		}
		got := commits()
		Expect(slices.Equal(got, []int{1, 2, 1, 1})).To(BeTrue(), "jobs per commit = %v, want [1 2 1 1]", got)
		Expect(slices.Equal(order, []string{"a", "b", "alone", "c"})).To(BeTrue(), "after order = %v", order)
	})

	// Checks that a batch takes at most maxBatchJobs jobs.
	It("Group Commit Bounded By Jobs", func() {
		t := GinkgoTB()
		s := openTest(t, t.TempDir())
		commits := recordCommits(s)
		release := make(chan struct{})
		holding := make(chan struct{})
		gateDone := make(chan error, 1)
		go func() {
			gateDone <- s.Submit(context.Background(), soon(), func(ctx context.Context, tx *sql.Tx) (func(), error) {
				close(holding)
				<-release
				return nil, nil
			})
		}()
		<-holding
		// Twice what the queue holds: the senders that do not fit wait in
		// Submit and refill the queue while the writer gathers. The jobs are
		// alike, so the order they arrive in does not matter.
		var wg sync.WaitGroup
		errs := make([]error, 2*maxBatchJobs)
		for i := range errs {
			wg.Go(func() {
				errs[i] = s.submitCommand(context.Background(), soon(), 1, func(ctx context.Context, tx *sql.Tx) (func(), error) { return nil, nil })
			})
		}
		// A full queue does not show that the rest are waiting to send yet,
		// without which a batch of any size would end at the queue's length.
		// Every sender, and the gate's, is parked in submit's select once
		// they are.
		waitFor(t, func() bool { return len(s.jobs) == cap(s.jobs) && parkedInSubmit() == len(errs)+1 })
		close(release)
		Expect(<-gateDone).To(Succeed())
		wg.Wait()
		for i, err := range errs {
			Expect(err).NotTo(HaveOccurred(), "job %d: %v", i, err)
		}
		got := commits()
		Expect(len(got)).To(BeNumerically(">=", 3), "jobs per commit = %v", got)
		Expect(got[1]).To(Equal(maxBatchJobs), "jobs per commit = %v, want the first batch of %d", got, maxBatchJobs)
		total := 0
		for _, n := range got[1:] {
			Expect(n).To(BeNumerically("<=", maxBatchJobs), "batch of %d jobs, over maxBatchJobs", n)
			total += n
		}
		Expect(total).To(Equal(len(errs)), "jobs committed = %d, want %d", total, len(errs))
	})

	// Checks that a batch takes, past its first job, no more than maxBatchBytes
	// of them.
	It("Group Commit Bounded By Bytes", func() {
		t := GinkgoTB()
		s := openTest(t, t.TempDir())
		commits := recordCommits(s)
		release := make(chan struct{})
		holding := make(chan struct{})
		gateDone := make(chan error, 1)
		go func() {
			gateDone <- s.Submit(context.Background(), soon(), func(ctx context.Context, tx *sql.Tx) (func(), error) {
				close(holding)
				<-release
				return nil, nil
			})
		}()
		<-holding
		// A small job, then two that each take most of the byte budget, all
		// within the queue's capacity so each is seen queued before the next.
		sizes := []int64{1, maxBatchBytes - 1, maxBatchBytes - 1}
		var wg sync.WaitGroup
		errs := make([]error, len(sizes))
		for i, size := range sizes {
			wg.Go(func() {
				errs[i] = s.submitCommand(context.Background(), soon(), size, func(ctx context.Context, tx *sql.Tx) (func(), error) { return nil, nil })
			})
			waitFor(t, func() bool { return len(s.jobs) == i+1 })
		}
		close(release)
		Expect(<-gateDone).To(Succeed())
		wg.Wait()
		for i, err := range errs {
			Expect(err).NotTo(HaveOccurred(), "job %d: %v", i, err)
		}
		// The small job fills the first big one's budget; the second is alone.
		Expect(commits()).To(Equal([]int{1, 2, 1}), "jobs per commit")
	})

	// Checks that jobs still queued when the store closes get ErrClosed rather
	// than waiting out their deadline.
	It("Close Answers Queued Jobs", func() {
		t := GinkgoTB()
		s, err := Open(t.TempDir(), 4, testLogger())
		Expect(err).NotTo(HaveOccurred())
		release := make(chan struct{})
		holding := make(chan struct{})
		gateDone := make(chan error, 1)
		go func() {
			gateDone <- s.Submit(context.Background(), soon(), func(ctx context.Context, tx *sql.Tx) (func(), error) {
				close(holding)
				<-release
				return nil, nil
			})
		}()
		<-holding
		queued := make(chan error, 1)
		go func() { queued <- s.submitCommand(context.Background(), soon(), 1, insertMeta("q", nil)) }()
		waitFor(t, func() bool { return len(s.jobs) == 1 })
		closed := make(chan error, 1)
		start := time.Now()
		go func() { closed <- s.Close() }()
		Eventually(s.quit).Should(BeClosed(), "Close is not under way")
		close(release)
		Expect(<-gateDone).To(Succeed())
		err2 := <-queued
		Expect(err2).To(MatchError(ErrClosed), "queued job = %v, want ErrClosed", err2)
		// Well under the job's deadline.
		el := time.Since(start)
		Expect(el).To(BeNumerically("<", 30*time.Second), "queued job answered after %v", el)
		Expect(<-closed).To(Succeed())
	})

	// Checks that facts, catalogs and deactivations queued together commit
	// together, each with the effect it has alone, in queue order: a deactivation
	// after a host's catalog deactivates it.
	It("Commands Share ACommit", func() {
		t := GinkgoTB()
		s := openTest(t, t.TempDir())
		commits := recordCommits(s)
		a := res(t, "File", "/a", false, `{"ensure":"file"}`)
		b := res(t, "Service", "b", true, `{"ensure":"running"}`)
		web := catalog("web", t0, []wire.Resource{a, b}, []wire.Edge{edge(a.Ref(), b.Ref(), "before")})
		db := catalog("db", t0, []wire.Resource{a}, nil)
		var mu sync.Mutex
		var order []string
		note := func(k string) {
			mu.Lock()
			defer mu.Unlock()
			order = append(order, k)
		}
		release := make(chan struct{})
		holding := make(chan struct{})
		gateDone := make(chan error, 1)
		go func() {
			gateDone <- s.Submit(context.Background(), soon(), func(ctx context.Context, tx *sql.Tx) (func(), error) {
				close(holding)
				<-release
				return nil, nil
			})
		}()
		<-holding
		cmds := []func() error{
			func() error {
				_, err := s.ReplaceFacts(context.Background(), soon(), facts(t, "web", t0, `{"v":1}`), nil)
				note("facts web")
				return err
			},
			func() error {
				_, err := s.ReplaceCatalog(context.Background(), soon(), web, nil, func(CatalogResult) { note("catalog web") })
				return err
			},
			func() error {
				_, err := s.ReplaceCatalog(context.Background(), soon(), db, nil, func(CatalogResult) { note("catalog db") })
				return err
			},
			func() error {
				_, err := s.Deactivate(context.Background(), soon(), wire.Deactivate{Certname: "db", ProducerTimestamp: t0.Add(time.Minute)},
					func(string) { note("deactivate db") })
				return err
			},
		}
		var wg sync.WaitGroup
		errs := make([]error, len(cmds))
		for i, cmd := range cmds {
			wg.Go(func() { errs[i] = cmd() })
			waitFor(t, func() bool { return len(s.jobs) == i+1 })
		}
		close(release)
		Expect(<-gateDone).To(Succeed())
		wg.Wait()
		for i, err := range errs {
			Expect(err).NotTo(HaveOccurred(), "command %d: %v", i, err)
		}
		got := commits()
		Expect(slices.Equal(got, []int{1, 4})).To(BeTrue(), "jobs per commit = %v, want [1 4]", got)
		// Hooks run in queue order; facts has none, so it is noted on return.
		hooks := slices.DeleteFunc(slices.Clone(order), func(k string) bool { return k == "facts web" })
		Expect(slices.Equal(hooks, []string{"catalog web", "catalog db", "deactivate db"})).To(BeTrue(), "after hooks = %v", hooks)
		assertStored(t, s, web)
		assertStored(t, s, db)
		deactivated2, _ := status(t, s, "db")
		Expect(deactivated2.Valid).To(BeTrue(), "db not deactivated")
		deactivated, _ := status(t, s, "web")
		Expect(deactivated.Valid).To(BeFalse(), "web deactivated")
	})

	// Checks that a write given an OnQueued context calls its hook once it is in
	// the writer's queue, before it is applied, and that writes handed over one
	// hook at a time are applied in that order.
	It("On Queued Runs Once Queued", func() {
		t := GinkgoTB()
		s := openTest(t, t.TempDir())
		commits := recordCommits(s)
		release := make(chan struct{})
		holding := make(chan struct{})
		gateDone := make(chan error, 1)
		go func() {
			gateDone <- s.Submit(context.Background(), soon(), func(ctx context.Context, tx *sql.Tx) (func(), error) {
				close(holding)
				<-release
				return nil, nil
			})
		}()
		<-holding
		var mu sync.Mutex
		var order []string
		var wg sync.WaitGroup
		for _, k := range []string{"a", "b", "c"} {
			queued := make(chan struct{})
			ctx := OnQueued(context.Background(), func() { close(queued) })
			wg.Go(func() {
				defer GinkgoRecover()
				err := s.submitCommand(ctx, soon(), 1, insertMeta(k, func() {
					mu.Lock()
					defer mu.Unlock()
					order = append(order, k)
				}))
				Expect(err).NotTo(HaveOccurred())
			})
			select {
			case <-queued:
			case <-time.After(testenv.Patience):
				Fail("hook not called")
			}
		}
		mu.Lock()
		Expect(order).To(BeEmpty(), "applied before the writer was free: %v", order)
		mu.Unlock()
		close(release)
		Expect(<-gateDone).To(Succeed())
		wg.Wait()
		Expect(slices.Equal(order, []string{"a", "b", "c"})).To(BeTrue(), "applied in order %v", order)
		got := commits()
		Expect(slices.Equal(got, []int{1, 3})).To(BeTrue(), "jobs per commit = %v, want [1 3]", got)
	})

	// Checks that a write refused before it is queued (the store is closed) never
	// calls the hook.
	It("On Queued Not Called When Refused", func() {
		t := GinkgoTB()
		s, err := Open(t.TempDir(), 4, testLogger())
		Expect(err).NotTo(HaveOccurred())
		Expect(s.Close()).To(Succeed())
		called := false
		err = s.submitCommand(OnQueued(context.Background(), func() { called = true }), soon(), 1, insertMeta("x", nil))
		Expect(err).To(MatchError(ErrClosed), "err = %v, hook called %v; want ErrClosed, false", err, called)
		Expect(called).To(BeFalse(), "err = %v, hook called %v; want ErrClosed, false", err, called)
	})

	// Checks that a caller that gives up on a write learns when the writer has
	// let go of it: not when the call returns, and then really, even while the
	// batch the write was taken with goes on.
	It("On Abandoned Tells When The Writer Lets Go", func() {
		t := GinkgoTB()
		s := openTest(t, t.TempDir())
		ctx, cancel := context.WithCancel(context.Background())
		var wait func()
		abandoned, released, freed := make(chan struct{}), make(chan struct{}), make(chan struct{})
		ctx = OnAbandoned(ctx, func(w func()) { wait = w; close(abandoned) })
		var early, held bool
		gate := make(chan struct{})
		results := make(chan error, 4)
		queue := func(n int, submit func() error) {
			go func() { results <- submit() }()
			waitFor(t, func() bool { return len(s.jobs) == n })
		}
		holding := make(chan struct{})
		queue(0, func() error {
			return s.Submit(context.Background(), soon(), func(context.Context, *sql.Tx) (func(), error) {
				close(holding)
				<-gate
				return nil, nil
			})
		})
		<-holding
		queue(1, func() error {
			return s.submitCommand(context.Background(), soon(), 1, func(context.Context, *sql.Tx) (func(), error) {
				cancel() // the next job's caller gives up while the batch runs
				<-abandoned
				go func() { wait(); close(released) }()
				select {
				case <-released:
					early = true
				case <-time.After(100 * time.Millisecond):
				}
				return nil, nil
			})
		})
		queue(2, func() error {
			payload := make([]byte, 1<<20)
			runtime.AddCleanup(&payload[0], func(struct{}) { close(freed) }, struct{}{})
			err := s.submitCommand(ctx, soon(), 1, func(context.Context, *sql.Tx) (func(), error) {
				payload[0]++
				return nil, nil
			})
			if !errors.Is(err, context.Canceled) {
				return fmt.Errorf("the abandoned write returned %v", err)
			}
			return nil
		})
		queue(3, func() error {
			return s.submitCommand(context.Background(), soon(), 1, func(context.Context, *sql.Tx) (func(), error) {
				<-released
				held = true
				for end := time.Now().Add(testenv.Patience / 2); time.Now().Before(end); {
					runtime.GC()
					select {
					case <-freed:
						held = false
						return nil, nil
					case <-time.After(10 * time.Millisecond):
					}
				}
				return nil, nil
			})
		})
		close(gate)
		for range 4 {
			Expect(<-results).To(Succeed())
		}
		Expect(early).To(BeFalse(), "released while the writer still held the write")
		Expect(held).To(BeFalse(), "the write is still in memory after it was released")
	})

	// Checks that the hook is called for a write whose deadline passed or whose
	// store closed as for one whose context ended, and not for one that has an
	// outcome.
	It("On Abandoned Called Only When The Writer Holds The Write", func() {
		t := GinkgoTB()
		s, err := Open(t.TempDir(), 4, testLogger())
		Expect(err).NotTo(HaveOccurred())
		var waits []func()
		ctx := OnAbandoned(context.Background(), func(released func()) { waits = append(waits, released) })
		Expect(s.submitCommand(ctx, soon(), 1, insertMeta("a", nil))).To(Succeed())
		Expect(s.submitCommand(ctx, soon(), 1, func(context.Context, *sql.Tx) (func(), error) { return nil, errors.New("bad") })).To(MatchError("bad"))
		Expect(waits).To(BeEmpty(), "called for a write with an outcome")

		hold := make(chan struct{})
		holding := make(chan struct{})
		gate := make(chan error, 1)
		go func() {
			gate <- s.Submit(context.Background(), soon(), func(context.Context, *sql.Tx) (func(), error) {
				close(holding)
				<-hold
				return nil, nil
			})
		}()
		<-holding
		Expect(s.submitCommand(ctx, time.Now().Add(20*time.Millisecond), 1, insertMeta("b", nil))).To(MatchError(ErrWriteTimeout))
		Expect(waits).To(HaveLen(1), "deadline passed")
		close(hold)
		Expect(<-gate).To(Succeed())
		waits[0]()
		Expect(s.Close()).To(Succeed())
		Expect(s.submitCommand(ctx, soon(), 1, insertMeta("c", nil))).To(MatchError(ErrClosed))
		Expect(waits).To(HaveLen(1), "called for a write never queued")
	})

	// Checks every command (facts, a new catalog, a changed catalog, a
	// reactivating catalog, a deactivation) when its job runs twice because its
	// batch was split: the store ends as after one run, and the after hook runs
	// once, with the result of one run.
	It("Command Jobs Safe To Run Twice", func() {
		t := GinkgoTB()
		a := res(t, "File", "/a", false, `{"ensure":"file"}`)
		b := res(t, "Nagios_host", "b", true, `{"address":"10.0.0.1"}`)
		b2 := res(t, "Nagios_host", "b", true, `{"address":"10.0.0.2"}`)
		first := catalog("web", t0, []wire.Resource{a, b}, []wire.Edge{edge(a.Ref(), b.Ref(), "before")})
		changed := catalog("web", t0.Add(time.Minute), []wire.Resource{a, b2}, nil)
		back := catalog("web", t0.Add(3*time.Minute), []wire.Resource{a, b2}, nil)
		unchanged := catalog("web", t0.Add(4*time.Minute), []wire.Resource{a, b2}, nil)
		steps := []struct {
			name string
			run  func(s *Store, note func(any)) error
		}{
			{"facts", func(s *Store, note func(any)) error {
				applied, err := s.ReplaceFacts(context.Background(), soon(), facts(t, "web", t0, `{"v":1}`), nil)
				note(applied)
				return err
			}},
			{"new catalog", func(s *Store, note func(any)) error {
				_, err := s.ReplaceCatalog(context.Background(), soon(), first, nil, func(r CatalogResult) { note(r) })
				return err
			}},
			{"changed catalog", func(s *Store, note func(any)) error {
				_, err := s.ReplaceCatalog(context.Background(), soon(), changed, nil, func(r CatalogResult) { note(r) })
				return err
			}},
			{"deactivation", func(s *Store, note func(any)) error {
				res, err := s.Deactivate(context.Background(), soon(), wire.Deactivate{Certname: "web", ProducerTimestamp: t0.Add(2 * time.Minute)},
					func(c string) { note(c) })
				note(res)
				return err
			}},
			// Ignored commands report the same, run once or twice.
			{"stale deactivation", func(s *Store, note func(any)) error {
				res, err := s.Deactivate(context.Background(), soon(), wire.Deactivate{Certname: "web", ProducerTimestamp: t0},
					func(c string) { note(c) })
				note(res)
				return err
			}},
			{"stale facts", func(s *Store, note func(any)) error {
				res, err := s.ReplaceFacts(context.Background(), soon(), facts(t, "web", t0.Add(-time.Minute), `{"v":0}`), nil)
				note(res)
				return err
			}},
			{"reactivating catalog", func(s *Store, note func(any)) error {
				_, err := s.ReplaceCatalog(context.Background(), soon(), back, nil, func(r CatalogResult) { note(r) })
				return err
			}},
			{"unchanged catalog", func(s *Store, note func(any)) error {
				_, err := s.ReplaceCatalog(context.Background(), soon(), unchanged, nil, func(r CatalogResult) { note(r) })
				return err
			}},
			{"second deactivation", func(s *Store, note func(any)) error {
				res, err := s.Deactivate(context.Background(), soon(), wire.Deactivate{Certname: "web", ProducerTimestamp: t0.Add(5 * time.Minute)},
					func(c string) { note(c) })
				note(res)
				return err
			}},
			{"reactivating facts", func(s *Store, note func(any)) error {
				applied, err := s.ReplaceFacts(context.Background(), soon(), facts(t, "web", t0.Add(6*time.Minute), `{"v":2}`),
					func(d ExportDelta) { note(d) })
				note(applied)
				return err
			}},
		}
		ref := openTest(t, t.TempDir())
		split := openTest(t, t.TempDir())
		for _, st := range steps {
			var want, got []any
			err := st.run(ref, func(v any) { want = append(want, v) })
			Expect(err).NotTo(HaveOccurred(), "%s, once: %v", st.name, err)
			runSplit(t, split, "web", func() error { return st.run(split, func(v any) { got = append(got, v) }) })
			Expect(want).To(Equal(got), "%s: after hooks %#v, want %#v (one run)", st.name, got, want)
			switch st.name {
			case "unchanged catalog":
				Expect(want).To(HaveLen(1), "unchanged catalog: result %#v, want Unchanged", want)
				Expect(want[0].(CatalogResult).Unchanged).To(BeTrue(), "unchanged catalog: result %#v, want Unchanged", want)
			case "reactivating facts":
				Expect(want).To(HaveLen(2), "reactivating facts: hooks %#v, want the host's export restored", want)
				Expect(len(want[0].(ExportDelta).Upserts)).To(BeEquivalentTo(1), "reactivating facts: hooks %#v, want the host's export restored", want)
			}
			w2, g2 := exports(t, ref), exports(t, split)
			Expect(w2).To(Equal(g2), "%s: exports %v, want %v", st.name, g2, w2)
			wd, we := status(t, ref, "web")
			gd, ge := status(t, split, "web")
			Expect(wd).To(BeEquivalentTo(gd), "%s: status (%v, %v), want (%v, %v)", st.name, gd, ge, wd, we)
			Expect(we).To(BeEquivalentTo(ge), "%s: status (%v, %v), want (%v, %v)", st.name, gd, ge, wd, we)
			w, g3 := rowCount(t, ref), rowCount(t, split)
			Expect(w).To(BeEquivalentTo(g3), "%s: %d resource rows, want %d", st.name, g3, w)
		}
		assertStored(t, split, back)
		wantFacts, _, _, err := ref.Facts(context.Background(), "web")
		Expect(err).NotTo(HaveOccurred())
		gotFacts, _, _, err := split.Facts(context.Background(), "web")
		Expect(err).NotTo(HaveOccurred(), "facts %v (%v), want %v", gotFacts, err, wantFacts)
		Expect(wantFacts).To(Equal(gotFacts), "facts %v (%v), want %v", gotFacts, err, wantFacts)
	})

	// The review's C1 cascade: 40 queued jobs of 50 ms each whose deadlines are
	// 75 ms apart. One at a time every job commits in time; a batch must not do
	// worse (it used to commit 1 of 40: each attempt ran until the next earliest
	// deadline, timed that job out and rolled everything back).
	It("Group Commit Staggered Deadlines All Commit", func() {
		t := GinkgoTB()
		s := openTest(t, t.TempDir())
		release := make(chan struct{})
		holding := make(chan struct{})
		gateDone := make(chan error, 1)
		go func() {
			gateDone <- s.Submit(context.Background(), soon(), func(ctx context.Context, tx *sql.Tx) (func(), error) {
				close(holding)
				<-release
				return nil, nil
			})
		}()
		<-holding
		const n = 40
		base := time.Now().Add(time.Second)
		errs := make([]error, n)
		var wg sync.WaitGroup
		for i := range n {
			deadline := base.Add(time.Duration(i) * 75 * time.Millisecond)
			key := fmt.Sprintf("k%02d", i)
			wg.Go(func() {
				errs[i] = s.submitCommand(context.Background(), deadline, 1, func(ctx context.Context, tx *sql.Tx) (func(), error) {
					time.Sleep(50 * time.Millisecond)
					return insertMeta(key, nil)(ctx, tx)
				})
			})
			waitFor(t, func() bool { return len(s.jobs) == i+1 })
		}
		close(release)
		Expect(<-gateDone).To(Succeed())
		wg.Wait()
		committed := 0
		for i, err := range errs {
			if err == nil {
				committed++
			} else {
				t.Logf("job %d: %v", i, err)
			}
		}
		Expect(committed).To(BeEquivalentTo(n), "%d of %d jobs committed, want all (each alone would)", committed, n)
	})

	// Checks that when a caller gives up on a job its batch has applied, the
	// batch stops there instead of applying the rest only to roll them back: the
	// jobs after it run once.
	It("Group Commit Stops At Abandoned Job", func() {
		t := GinkgoTB()
		s := openTest(t, t.TempDir())
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		var dRuns atomic.Int32
		errs := queueBatch(t, s, []batchJob{
			{fn: insertMeta("a", nil)},
			{ctx: ctx, fn: func(ctx context.Context, tx *sql.Tx) (func(), error) {
				cancel()
				// Wait until the caller has given up.
				waitFor(t, func() bool { return s.abandons.Load() > 0 })
				return insertMeta("b", nil)(ctx, tx)
			}},
			{fn: func(ctx context.Context, tx *sql.Tx) (func(), error) {
				dRuns.Add(1)
				return insertMeta("d", nil)(ctx, tx)
			}},
		})
		Expect(errs[0]).ToNot(HaveOccurred(), "jobs still wanted: %v, %v", errs[0], errs[2])
		Expect(errs[2]).ToNot(HaveOccurred(), "jobs still wanted: %v, %v", errs[0], errs[2])
		Expect(errs[1]).To(MatchError(context.Canceled), "abandoned job = %v, want context.Canceled", errs[1])
		got := metaKeys(t, s, "a", "b", "d")
		Expect(slices.Equal(got, []string{"a", "d"})).To(BeTrue(), "committed = %v, want [a d]", got)
		n := dRuns.Load()
		Expect(n).To(BeEquivalentTo(1), "the job after the abandoned one ran %d times, want 1", n)
	})

	// A batch whose COMMIT fails (here one job leaves a deferred foreign key
	// unsatisfied, which SQLite checks only then) is applied again one job at a
	// time: only the job at fault fails, the jobs the batch had no time for still
	// form the next batch, and nothing of the failed commit stays in what the
	// writer remembers of the rows.
	It("Group Commit Failed Commit Retried One By One", func() {
		t := GinkgoTB()
		logs := &syncBuffer{}
		s, err := Open(t.TempDir(), 4, slog.New(slog.NewTextHandler(logs, nil)))
		Expect(err).NotTo(HaveOccurred())
		t.Cleanup(func() { Expect(s.Close()).To(Succeed()) })
		commits := recordCommits(s)
		holderBase(t, s)
		body := sharedBody(t, s, "b.example")
		var bID int64
		Expect(s.read.QueryRow(`SELECT id FROM hosts WHERE certname = 'b.example'`).Scan(&bID)).To(Succeed())
		before := len(commits())

		release := make(chan struct{})
		holding := make(chan struct{})
		gateDone := make(chan error, 1)
		go func() {
			gateDone <- s.Submit(context.Background(), soon(), func(ctx context.Context, tx *sql.Tx) (func(), error) {
				close(holding)
				<-release
				return nil, nil
			})
		}()
		<-holding
		queue := func(cmd func() error) chan error {
			done := make(chan error, 1)
			queued := len(s.jobs)
			go func() { done <- cmd() }()
			waitFor(t, func() bool { return len(s.jobs) == queued+1 })
			return done
		}
		var hooks []string // appended to on the writer goroutine, read once every job is answered
		// Each catalog holds the stored File[/shared] and a body new to the
		// store, which the failed commit adds and takes back.
		shared := res(t, "File", "/shared", false, `{"v":1}`)
		fresh := res(t, "File", "/fresh", false, `{"v":1}`)
		cats := map[string]wire.Catalog{}
		queueCatalog := func(certname string) chan error {
			c := catalog(certname, t0, []wire.Resource{shared, fresh}, nil)
			cats[certname] = c
			return queue(func() error {
				_, err := s.ReplaceCatalog(context.Background(), soon(), c, nil, func(CatalogResult) { hooks = append(hooks, certname) })
				return err
			})
		}
		dDone := queueCatalog("d.example")
		runs := 0
		orphanDone := queue(func() error {
			return s.submitCommand(context.Background(), soon(), 1, func(ctx context.Context, tx *sql.Tx) (func(), error) {
				runs++
				// In the batch, a last commit of an hour leaves no time for the
				// jobs behind this one, so the batch commits without them.
				s.lastCommit = 0
				if runs == 1 {
					s.lastCommit = time.Hour
				}
				if _, err := tx.ExecContext(ctx, `PRAGMA defer_foreign_keys = 1`); err != nil {
					return nil, err
				}
				if _, err := tx.ExecContext(ctx, `INSERT INTO facts(certname, path, value) VALUES ('orphan.example', '["v"]', '1')`); err != nil {
					return nil, err
				}
				s.holders.remove(body, bID) // a change no row backs
				return func() { hooks = append(hooks, "orphan") }, nil
			})
		})
		eDone, fDone := queueCatalog("e.example"), queueCatalog("f.example")
		close(release)
		Expect(<-gateDone).To(Succeed())
		Expect(<-dDone).To(Succeed(), "the job batched with the one at fault")
		Expect(<-orphanDone).To(MatchError(ContainSubstring("FOREIGN KEY constraint failed")))
		Expect(<-eDone).To(Succeed(), "a job left for the next batch")
		Expect(<-fDone).To(Succeed(), "a job left for the next batch")

		Expect(strings.Count(logs.String(), "group commit did not commit")).To(Equal(1), "failed batches logged")
		Expect(runs).To(Equal(2), "runs of the job at fault: in the batch, then alone")
		Expect(commits()[before:]).To(Equal([]int{1, 1, 2}), "the gate, d alone, then e and f together")
		Expect(hooks).To(Equal([]string{"d.example", "e.example", "f.example"}))
		for _, c := range cats {
			assertStored(t, s, c)
		}
		var orphans int
		Expect(s.read.QueryRow(`SELECT count(*) FROM facts WHERE certname = 'orphan.example'`).Scan(&orphans)).To(Succeed())
		Expect(orphans).To(BeZero(), "rows of the job at fault")
		Expect(s.holders.certnames(body)).To(Equal([]string{"a.example", "b.example", "c.example", "d.example", "e.example", "f.example"}))
		expectHoldersMatchRows(s)
	})

	// A batch whose transaction cannot begin (another process holds the write
	// lock past busy_timeout) is applied one job at a time too, so jobs still in
	// time commit once the lock is free.
	It("Group Commit Failed Begin Retried One By One", func() {
		t := GinkgoTB()
		dir := t.TempDir()
		other, err := sql.Open(driverName, dsn(filepath.Join(dir, "vx-muro.db"), false, storeCacheKiB))
		Expect(err).NotTo(HaveOccurred())
		t.Cleanup(func() { Expect(other.Close()).To(Succeed()) })

		// The lock is taken on the writer goroutine right after the gate job's
		// commit, before the batch begins, and freed when the batch is reported
		// failed, before its jobs are retried.
		var lock *sql.Tx
		var lockErr, unlockErr error
		failed := 0
		log := slog.New(slog.NewTextHandler(writerFunc(func(p []byte) (int, error) {
			if strings.Contains(string(p), "group commit did not commit") {
				failed++
				if lock != nil { // nil when other.Begin failed, which lockErr reports
					unlockErr = lock.Rollback()
				}
			}
			return len(p), nil
		}), nil))
		s, err := Open(dir, 4, log)
		Expect(err).NotTo(HaveOccurred())
		t.Cleanup(func() { Expect(s.Close()).To(Succeed()) })
		_, err = s.write.Exec(`PRAGMA busy_timeout = 1`)
		Expect(err).NotTo(HaveOccurred())
		var commits []int
		s.onCommit = func(n int) {
			if commits = append(commits, n); len(commits) == 1 {
				lock, lockErr = other.Begin()
			}
		}

		var hooks []string
		errs := queueBatch(t, s, []batchJob{
			{fn: insertMeta("a", func() { hooks = append(hooks, "a") })},
			{fn: insertMeta("b", func() { hooks = append(hooks, "b") })},
		})
		Expect(lockErr).NotTo(HaveOccurred(), "taking the write lock")
		Expect(unlockErr).NotTo(HaveOccurred(), "freeing the write lock")
		Expect(failed).To(Equal(1), "batches that failed to begin")
		Expect(errs).To(HaveEach(Succeed()))
		Expect(commits).To(Equal([]int{1, 1, 1}), "the gate, then each job alone")
		Expect(hooks).To(Equal([]string{"a", "b"}))
		Expect(metaKeys(t, s, "a", "b")).To(Equal([]string{"a", "b"}))
	})

	// A job applied on its own after its batch failed to commit had part of its
	// time spent on that batch, so running past its deadline then is
	// ErrWriteTimeout, not ErrTimeoutAlone (which counts toward dropping a queued
	// command).
	It("One By One Timeout Not Alone", func() {
		t := GinkgoTB()
		s := openTest(t, t.TempDir())
		j := &job{ctx: context.Background(), deadline: time.Now().Add(100 * time.Millisecond), batch: true, done: make(chan error, 1),
			fn: func(ctx context.Context, tx *sql.Tx) (func(), error) {
				<-ctx.Done()
				return nil, ctx.Err()
			}}
		// The writer is idle; oneByOne runs on this goroutine as it would on
		// the writer's after a failed commit.
		s.oneByOne([]*job{j}, errors.New("commit failed"))
		err := <-j.done
		Expect(err).To(MatchError(ErrWriteTimeout), "job past its deadline after its batch failed = %v, want ErrWriteTimeout, not ErrTimeoutAlone", err)
		Expect(errors.Is(err, ErrTimeoutAlone)).To(BeFalse(), "job past its deadline after its batch failed = %v, want ErrWriteTimeout, not ErrTimeoutAlone", err)
	})
})
