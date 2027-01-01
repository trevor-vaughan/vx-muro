package pdbapi

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"runtime"
	"runtime/debug"
	"sync"
	"time"

	"github.com/voxpupuli/vx-muro/internal/metrics"
	"github.com/voxpupuli/vx-muro/internal/store"
	"github.com/voxpupuli/vx-muro/internal/wire"
)

// Errors from Queue.push.
var (
	errQueueFull   = errors.New("command queue full")
	errQueueClosed = errors.New("command queue closed")
)

// feedBatch is how many spooled commands run reads at a time.
const feedBatch = 64

// lookahead is how many commands run prepares ahead of handing them to the
// writer, at once.
var lookahead = runtime.GOMAXPROCS(0)

// Queue applies the commands answered 200 under command_ack: queued. They
// wait in the spool (store.Spool, a SQLite file of their own): a command is
// added to it before its 200 and removed once the store has committed it,
// or once its document is refused. A command still spooled when vx-muro
// stops, whether it was killed or its shutdown drain ran out, is applied
// when it starts again, before the commands answered after.
//
// Rows are removed in spool order, a row only once every row before it is
// done, so a crash never leaves an older command to be replayed after a
// newer one. A command committed but not yet removed is applied twice,
// which every command is safe to (the `Command Jobs Safe To Run Twice` spec).
//
// A write that fails for a reason not of its document's making (classify:
// not committed in time, the store's disk full, an I/O error, a busy or
// failing store) keeps its row: the queue waits for the commands in
// flight, pauses (retryMin, doubling to retryMax), and starts again from
// that row, applying it and every row after it again in order. Head-of-line
// blocking is intended: it keeps each host's order, and a store that stays
// unable to write fills the spool, so new commands get 503 (fail closed).
//
// command_queue_size bounds two things, in bytes: the spool's rows (each
// certname, sender, body as received and staged collection records,
// store.SpoolRow.Size), and the size once prepared (preparedSize) and records
// of the commands read back from the spool and not yet done (being prepared,
// or in the writer's hands), which is what queued mode holds in memory.
//
// One goroutine (run) reads the spool in order, prepares each command
// (decode, validation, PrepareCatalog) on a goroutine of its own, and hands
// the prepared writes to the store's writer in order, each once the
// previous is in the writer's queue (store.OnQueued), so the writer can
// group them into one commit while every host's commands keep their order.
type Queue struct {
	spool        *store.Spool
	limit        int64
	writeTimeout time.Duration
	// preparedSize is what a command is charged against limit in memory,
	// its records aside, before prepare decodes it.
	preparedSize func(e store.SpoolEntry) int64
	// prepare decodes, validates and prepares e; again is set when e's
	// outcome was counted before (it is applied again after a rewind), so
	// it counts nothing a second time.
	prepare func(e store.SpoolEntry, again bool) (applyFunc, int64, error)
	// noteStore is told of each write's error (store.Store.NoteError).
	noteStore func(error)
	m         *metrics.Metrics
	log       *slog.Logger

	stopped chan struct{} // closed when run has finished
	// ctx is every write's context; Close cancels it at its deadline,
	// abandoning the writes not yet committed. What is left stays spooled.
	ctx    context.Context
	cancel context.CancelFunc

	// deleting serialises removing rows in spool order (advance), and
	// guards removeFailing, set while the next row cannot be removed, and
	// removeLogged, when that was last logged.
	deleting      sync.Mutex
	removeFailing bool
	removeLogged  time.Time

	mu sync.Mutex
	// spoolBytes is the spooled rows' size, reservations of commands
	// being added included, at most limit (a command larger than limit
	// alone is admitted to an empty spool); memBytes the prepared size and
	// records of the commands read back and not yet done.
	spoolBytes, memBytes int64
	// track holds the commands handed to the writer (or refused before),
	// in spool order, until their rows are removed.
	track []*queuedCommand
	// retryErr is set by the first write in this round that failed for a
	// reason not its document's, and retrySeq to its row; run then starts
	// again from the first row not yet done.
	retryErr error
	retrySeq int64
	// aloneSeq is a row whose write was not committed within write_timeout:
	// it is next tried alone, nothing else in flight, until it has run
	// alone past its deadline (store.ErrTimeoutAlone) soloAttempts times
	// (aloneTries so far), then dropped.
	aloneSeq   int64
	aloneTries int
	// counted holds the rows whose outcome has been counted and logged,
	// until their removal: a rewind finishes them again.
	counted map[int64]bool
	// panicLogged holds the rows whose preparation panic has been logged,
	// until their removal.
	panicLogged map[int64]bool
	// backoff is the next pause before a retry.
	backoff time.Duration
	// readFailing is set while the spool cannot be read; readLogged is
	// when that was last logged.
	readFailing bool
	readLogged  time.Time
	// room is closed, and replaced, each time either byte count falls or a
	// command is done, waking those waiting for it; more (buffered, 1)
	// wakes run.
	room   chan struct{}
	more   chan struct{}
	closed bool
}

// Retry pauses after a write that failed for a reason not its document's.
const (
	retryMin = 100 * time.Millisecond
	retryMax = 30 * time.Second
)

// readLogEvery is how often a spool that stays unreadable, or a row that
// still cannot be removed, is logged again.
const readLogEvery = time.Minute

// outcome is what became of a queued command.
type outcome int

const (
	outcomePending    outcome = iota
	outcomeStored             // committed: remove its row
	outcomeDropped            // its document refused: remove its row
	outcomeRetry              // the store failed: keep the row, apply again
	outcomeRetryAlone         // not committed within write_timeout: keep the row, try it alone
	outcomeKept               // abandoned by shutdown: keep the row for the next start
)

func (o outcome) String() string {
	return [...]string{"pending", "stored", "dropped", "retry", "retry alone", "kept"}[o]
}

// soloAttempts is how many times a row tried alone may run past its
// deadline (store.ErrTimeoutAlone) before it is dropped. A lone attempt
// whose deadline passed before it ran (the writer stalled: a slow disk, a
// long checkpoint) does not count: that is the store's trouble, retried
// for as long as it lasts.
const soloAttempts = 3

// classify sorts a command's result:
//   - its document refused (a *rejection: decode, validation, a panic while
//     preparing it), or its write job panicked (the same code on the same
//     document would panic again): dropped;
//   - its after hook panicked: the write had committed, so stored (the
//     index-stale marker asks for the restart that rebuilds the index);
//   - abandoned because vx-muro is stopping: kept for the next start;
//   - not committed within write_timeout: this row's own trouble, maybe, so
//     it is tried alone; only a lone attempt that ran past its deadline
//     counts toward dropping it (see soloAttempts);
//   - anything else the writer reports (a full disk, an I/O error, a busy
//     or failing store, another internal error) is the store's: retried
//     for as long as it lasts.
func classify(err error) outcome {
	var rej *rejection
	switch {
	case err == nil:
		return outcomeStored
	case errors.As(err, &rej), errors.Is(err, store.ErrJobPanicked):
		return outcomeDropped
	case errors.Is(err, store.ErrAfterPanicked):
		return outcomeStored
	case errors.Is(err, context.Canceled) || errors.Is(err, store.ErrClosed):
		return outcomeKept
	case errors.Is(err, store.ErrWriteTimeout):
		return outcomeRetryAlone
	default:
		return outcomeRetry
	}
}

// dropReason is the vx_muro_queued_commands_rejected_total reason of a
// dropped command's error.
func dropReason(err error) string {
	var rej *rejection
	switch {
	case errors.As(err, &rej):
		return rej.reason
	case errors.Is(err, store.ErrWriteTimeout):
		return refusedWriteTimeout
	default:
		return refusedInternal
	}
}

type queuedCommand struct {
	seq            int64
	name, certname string
	sender         string // store.SpoolEntry.Sender, clipped before it was spooled
	size           int64  // charged to memBytes: prepared size and records
	records        int64  // the records' size as spooled
	accepted       time.Time
	outcome        outcome // set by finish, under Queue.mu
	// written, once c's write was given up on, returns when the store's
	// writer no longer holds it (store.OnAbandoned).
	written func()
	alone   bool // tried alone (aloneSeq)

	// Set by the preparer before ready is closed.
	ready      chan struct{}
	apply      applyFunc
	prepareErr error
}

// newQueue starts the queue over spool, which may hold commands spooled
// before a restart: they are applied first.
func newQueue(spool *store.Spool, limit int64, writeTimeout time.Duration, preparedSize func(store.SpoolEntry) int64,
	prepare func(store.SpoolEntry, bool) (applyFunc, int64, error), noteStore func(error), m *metrics.Metrics, log *slog.Logger) (*Queue, error) {
	st, err := spool.Stats(context.Background())
	if err != nil {
		return nil, store.AdviseIfSpoolDamaged(err, spool.Path())
	}
	q := &Queue{spool: spool, limit: limit, writeTimeout: writeTimeout, preparedSize: preparedSize, prepare: prepare, noteStore: noteStore, m: m, log: log,
		stopped: make(chan struct{}), room: make(chan struct{}), more: make(chan struct{}, 1),
		spoolBytes: st.Bytes, backoff: retryMin, counted: map[int64]bool{}, panicLogged: map[int64]bool{}}
	q.ctx, q.cancel = context.WithCancel(context.Background())
	if st.Rows > 0 {
		m.QueuedCommandsReplayed.Add(float64(st.Rows))
		log.Info("replaying spooled commands answered 200 before the last stop", "commands", st.Rows,
			"spool", spool.Path(), "oldest", st.Oldest)
	}
	go q.run()
	return q, nil
}

// push spools e and returns once it is spooled. When the spool holds
// commands and adding e's row would pass limit bytes, it waits for room
// until deadline, then returns errQueueFull; it returns errQueueClosed
// after Close, ctx's error if ctx ends first, and a spool error if the
// spool cannot take it.
func (q *Queue) push(ctx context.Context, deadline time.Time, e store.SpoolEntry) error {
	row, err := store.NewSpoolRow(e)
	if err != nil {
		return err
	}
	n := row.Size()
	timer := time.NewTimer(time.Until(deadline))
	defer timer.Stop()
	for {
		q.mu.Lock()
		if q.closed {
			q.mu.Unlock()
			return errQueueClosed
		}
		if q.spoolBytes == 0 || q.spoolBytes+n <= q.limit {
			q.spoolBytes += n // reserved; given back if the insert fails
			q.mu.Unlock()
			break
		}
		room := q.room
		q.mu.Unlock()
		select {
		case <-room:
		case <-timer.C:
			return errQueueFull
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	if _, err := q.spool.Add(ctx, row); err != nil {
		q.mu.Lock()
		q.spoolBytes -= n
		q.freed()
		q.mu.Unlock()
		return err
	}
	q.wake()
	return nil
}

// freed wakes those waiting for room; q.mu is held.
func (q *Queue) freed() {
	close(q.room)
	q.room = make(chan struct{})
}

// Stats reads from the spool the number of commands answered and not yet
// stored, the bytes their rows take (store.SpoolRow.Size), and how long the
// oldest of them has waited (0 when there are none).
func (q *Queue) Stats(ctx context.Context) (depth int, bytes int64, oldest time.Duration, err error) {
	st, err := q.spool.Stats(ctx)
	if err != nil {
		q.spool.NoteError(err)
		return 0, 0, 0, err
	}
	if st.Rows > 0 {
		oldest = time.Since(st.Oldest)
	}
	return int(st.Rows), st.Bytes, oldest, nil
}

// wake wakes run.
func (q *Queue) wake() {
	select {
	case q.more <- struct{}{}:
	default:
	}
}

// run reads the spool in order, prepares and dispatches each command, and
// starts again from a command whose write must be retried. After Close it
// goes on until every spooled command is done or the queue is cancelled.
func (q *Queue) run() {
	var inflight sync.WaitGroup
	defer close(q.stopped)
	defer inflight.Wait()
	var last int64
	var pending []*queuedCommand // being prepared, not yet dispatched, in order

	// dispatchTo hands the prepared commands at the head of pending to the
	// writer, in order, waiting for each, until at most n are left; then,
	// without waiting, those ready.
	var dispatch func(wait bool)
	dispatchTo := func(n int) {
		for len(pending) > n && !q.retrying() {
			q.dispatchOne(&pending, &inflight)
		}
		dispatch(false)
	}
	// dispatch hands the prepared commands at the head of pending to the
	// writer, in order: all of them when wait is set, else those ready.
	dispatch = func(wait bool) {
		for len(pending) > 0 && !q.retrying() {
			c := pending[0]
			if !wait {
				select {
				case <-c.ready:
				default:
					return
				}
			}
			q.dispatchOne(&pending, &inflight)
		}
	}
	// discard gives back what the commands not yet dispatched hold.
	discard := func() {
		for _, c := range pending {
			<-c.ready
			q.mu.Lock()
			q.memBytes -= c.size
			q.freed()
			q.mu.Unlock()
		}
		pending = nil
	}

	for q.ctx.Err() == nil {
		if q.retrying() {
			discard()
			inflight.Wait()
			first, pause, err := q.rewind()
			q.log.Warn("queued commands held: a write could not be stored; applying again from it, in order, after a pause",
				"seq", first, "pause", pause.String(), "error", err)
			last = first - 1
			q.wait(pause)
			continue
		}
		entries, err := q.spool.After(q.ctx, last, feedBatch)
		if err != nil {
			if q.ctx.Err() == nil {
				dispatch(true)
				q.readFailed(err)
				q.wait(time.Second)
			}
			continue
		}
		q.readWorks()
		if len(entries) == 0 {
			dispatch(true)
			q.advance()
			q.mu.Lock()
			finished := q.closed && len(q.track) == 0 && !q.retrying0()
			q.mu.Unlock()
			if finished {
				return
			}
			t := time.NewTimer(time.Second) // removals that failed are retried
			select {
			case <-q.more:
			case <-t.C:
			case <-q.ctx.Done():
			}
			t.Stop()
			continue
		}
		for i, e := range entries {
			if q.retrying() {
				break // read again after the rewind
			}
			if e.Err != nil {
				last = e.Seq
				q.unreadable(e)
				continue
			}
			size := q.sizeOf(e) + e.RecordsSize
			if !q.tryReserve(size) {
				dispatch(true)
				if q.retrying() || !q.reserveMemory(size) {
					break // e is read again next round
				}
			}
			last = e.Seq
			// At most lookahead commands are prepared ahead of dispatch:
			// decoding one takes several times its decoded size while it
			// runs.
			dispatchTo(lookahead - 1)
			c := &queuedCommand{seq: e.Seq, name: e.Command, certname: wire.Clip(e.Certname), sender: e.Sender, size: size,
				records: e.RecordsSize, accepted: e.ReceivedAt, ready: make(chan struct{})}
			q.mu.Lock()
			c.alone = e.Seq == q.aloneSeq
			again := q.counted[e.Seq]
			q.mu.Unlock()
			if c.alone {
				// Nothing else in flight, so its write has a transaction of
				// its own, and nothing after it until it is done.
				dispatch(true)
				inflight.Wait()
			}
			go q.prepareOne(c, e, again)
			// The batch must not keep e's body and records once its
			// preparation is done with them.
			entries[i] = store.SpoolEntry{}
			pending = append(pending, c)
			if c.alone {
				dispatch(true)
				inflight.Wait()
				continue
			}
			dispatch(false)
		}
	}
	discard()
}

// dispatchOne waits for the command at the head of pending to be prepared
// and hands it to the writer (or finishes it, refused), tracking it.
func (q *Queue) dispatchOne(pending *[]*queuedCommand, inflight *sync.WaitGroup) {
	c := (*pending)[0]
	<-c.ready
	(*pending)[0] = nil // reslicing alone would keep it reachable
	*pending = (*pending)[1:]
	q.mu.Lock()
	q.track = append(q.track, c)
	q.mu.Unlock()
	if c.prepareErr != nil {
		q.finish(c, store.CommandResult{}, c.prepareErr)
		return
	}
	queued, done := make(chan struct{}), make(chan struct{})
	ctx := store.OnQueued(q.ctx, func() { close(queued) })
	ctx = store.OnAbandoned(ctx, func(released func()) { c.written = released })
	inflight.Go(func() {
		defer close(done)
		res, err := c.apply(ctx, time.Now().Add(q.writeTimeout))
		q.finish(c, res, err)
	})
	select {
	case <-queued:
	case <-done:
	}
}

// prepareOne prepares c from e on its own goroutine and closes c.ready.
func (q *Queue) prepareOne(c *queuedCommand, e store.SpoolEntry, again bool) {
	defer close(c.ready)
	// Off the request goroutine, nothing else recovers a panic here; one
	// bad document must not stop the process or the queue. It is logged
	// once per row: a rewind prepares the row again, and it may have been
	// dropped, or discarded unfinished, the first time.
	defer func() {
		if v := recover(); v != nil {
			q.mu.Lock()
			first := !q.panicLogged[c.seq]
			q.panicLogged[c.seq] = true
			q.mu.Unlock()
			if first {
				q.log.Error("preparing a queued command panicked", "command", c.name, "certname", c.certname,
					"sender", c.sender, "panic", fmt.Sprint(v), "stack", string(debug.Stack()))
			}
			c.prepareErr = &rejection{reason: refusedInternal, err: fmt.Errorf("internal error preparing the command: %v", v)}
		}
	}()
	var decoded int64
	c.apply, decoded, c.prepareErr = q.prepare(e, again)
	q.recharge(c, decoded)
}

// retrying reports whether a write of this round must be retried.
func (q *Queue) retrying() bool {
	q.mu.Lock()
	defer q.mu.Unlock()
	return q.retrying0()
}

func (q *Queue) retrying0() bool { return q.retryErr != nil }

// rewind ends a round with a write to retry, once nothing is in flight:
// the rows still spooled from the first tracked one on are read again.
// It returns that row's sequence number, the pause to take first, and the
// write's error.
func (q *Queue) rewind() (first int64, pause time.Duration, err error) {
	q.advance()
	q.mu.Lock()
	defer q.mu.Unlock()
	if len(q.track) > 0 {
		first = q.track[0].seq
	}
	err, pause = q.retryErr, q.backoff
	q.track, q.retryErr = nil, nil
	q.backoff = min(2*q.backoff, retryMax)
	return first, pause, err
}

// wait sleeps for d or until the queue is cancelled.
func (q *Queue) wait(d time.Duration) {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-t.C:
	case <-q.ctx.Done():
	}
}

// tryReserve reserves size more decoded bytes if they fit within limit
// (or nothing is held).
func (q *Queue) tryReserve(size int64) bool {
	q.mu.Lock()
	defer q.mu.Unlock()
	if q.memBytes == 0 || q.memBytes+size <= q.limit {
		q.memBytes += size
		return true
	}
	return false
}

// reserveMemory waits until size more decoded bytes fit, and reserves them;
// false if the queue is cancelled first.
func (q *Queue) reserveMemory(size int64) bool {
	for {
		if q.tryReserve(size) {
			return true
		}
		q.mu.Lock()
		room := q.room
		q.mu.Unlock()
		select {
		case <-room:
		case <-q.ctx.Done():
			return false
		}
	}
}

// sizeOf is preparedSize(e). It runs on run's goroutine, where a panic would
// stop the process, and again at every start: e then counts as its declared
// size, and preparing it, which reads it the same way, is what reports it.
func (q *Queue) sizeOf(e store.SpoolEntry) (size int64) {
	defer func() {
		if recover() != nil {
			size = e.Size
		}
	}()
	return q.preparedSize(e)
}

// recharge raises what c is charged to its decoded size (and its records),
// when that is known and more than it was charged before it was prepared,
// which only a sizeOf that panicked leaves so. The queue may then hold more
// than limit bytes until commands finish.
func (q *Queue) recharge(c *queuedCommand, decoded int64) {
	q.mu.Lock()
	defer q.mu.Unlock()
	if more := decoded + c.records - c.size; more > 0 {
		q.memBytes += more
		c.size += more
	}
}

// unreadable removes a spool row that cannot be read back, logged and
// counted as rejected, so that it never holds up the rows after it. Its
// bytes, and only its, are given back. (Removing it out of order is
// harmless: it is never applied.)
func (q *Queue) unreadable(e store.SpoolEntry) {
	q.m.QueuedCommandsRejected.WithLabelValues(refusedUnreadable).Inc()
	q.log.Error("spooled command unreadable; removed", "seq", e.Seq, "spool", q.spool.Path(), "error", e.Err)
	q.spool.NoteError(e.Err)
	n, err := q.spool.Delete(context.Background(), e.Seq)
	if err != nil {
		q.log.Error("removing an unreadable spooled command failed", "seq", e.Seq, "error", err)
		q.spool.NoteError(err)
		return
	}
	q.mu.Lock()
	q.spoolBytes -= n
	q.freed()
	q.mu.Unlock()
}

// readFailed records that the spool cannot be read: the queue holds until
// it can (fail closed), vx_muro_command_spool_read_failing is 1, and the
// ERROR is logged when it starts and then at most every readLogEvery.
func (q *Queue) readFailed(err error) {
	q.spool.NoteError(err)
	q.m.CommandSpoolReadFailing.Set(1)
	q.mu.Lock()
	logIt := !q.readFailing || time.Since(q.readLogged) >= readLogEvery
	q.readFailing = true
	if logIt {
		q.readLogged = time.Now()
	}
	q.mu.Unlock()
	if logIt {
		q.log.Error("reading the command spool failed; queued commands are held until it reads again", "spool", q.spool.Path(), "error", err)
	}
}

// readWorks clears what readFailed recorded.
func (q *Queue) readWorks() {
	q.mu.Lock()
	was := q.readFailing
	q.readFailing = false
	q.mu.Unlock()
	if was {
		q.m.CommandSpoolReadFailing.Set(0)
		q.log.Info("reading the command spool works again", "spool", q.spool.Path())
	}
}

// finish records what became of c (classify; res is its write's, if it had
// one), logs and counts it, and removes the rows it can (advance).
func (q *Queue) finish(c *queuedCommand, res store.CommandResult, err error) {
	q.noteStore(err)
	o := classify(err)
	q.mu.Lock()
	if o == outcomeRetryAlone && c.alone && errors.Is(err, store.ErrTimeoutAlone) {
		q.aloneTries++
		if q.aloneTries >= soloAttempts {
			o = outcomeDropped
		}
	}
	// c stays tracked until its row is removed, possibly long after (rows
	// go in order); nothing that was charged for may stay with it.
	c.apply, c.prepareErr = nil, nil
	if c.written == nil {
		q.memBytes -= c.size
	} else {
		// Nothing waits for this: it ends once the writer gets to the
		// write, or stops.
		go q.giveBack(c.written, c.size)
		c.written = nil
	}
	switch o {
	case outcomeRetry, outcomeRetryAlone:
		if q.retryErr == nil {
			q.retryErr, q.retrySeq = err, c.seq
			if o == outcomeRetryAlone && q.aloneSeq != c.seq {
				q.aloneSeq, q.aloneTries = c.seq, 0
			}
		}
	case outcomeStored, outcomeDropped:
		if c.seq == q.retrySeq {
			// The row that failed is done: the next failure starts the
			// pauses over.
			q.backoff, q.retrySeq = retryMin, 0
		}
		if c.seq == q.aloneSeq {
			q.aloneSeq, q.aloneTries = 0, 0
		}
	}
	first := !q.counted[c.seq]
	if o == outcomeStored || o == outcomeDropped {
		q.counted[c.seq] = true
	}
	q.freed()
	q.mu.Unlock()
	switch {
	case o == outcomeStored && first:
		q.m.CommandDuration.WithLabelValues(c.name).Observe(time.Since(c.accepted).Seconds())
		logDone(q.log, q.m, "queued ", c.name, c.certname, c.sender, res, err,
			slog.Float64("waited_seconds", time.Since(c.accepted).Seconds()))
	case o == outcomeDropped && first:
		reason := dropReason(err)
		q.m.QueuedCommandsRejected.WithLabelValues(reason).Inc()
		var rej *rejection
		if errors.As(err, &rej) {
			q.log.Warn("queued command rejected", "command", c.name, "certname", c.certname, "sender", c.sender,
				"reason", reason, "error", rej.err)
		} else {
			q.log.Error("queued command dropped: its write failed and would fail again", "command", c.name, "certname", c.certname,
				"sender", c.sender, "reason", reason, "error", err)
		}
	case o == outcomeRetry || o == outcomeRetryAlone:
		q.m.QueuedCommandRetries.Inc()
		q.log.Warn("queued command not stored; retrying", "command", c.name, "certname", c.certname,
			"sender", c.sender, "alone", c.alone, "waited_seconds", time.Since(c.accepted).Seconds(), "error", err)
	}
	// Only now: once it is set, another command's finish may remove c's row.
	q.mu.Lock()
	c.outcome = o
	q.mu.Unlock()
	q.advance()
	q.wake()
}

// giveBack gives back size bytes of memory once written has returned.
func (q *Queue) giveBack(written func(), size int64) {
	written()
	q.mu.Lock()
	defer q.mu.Unlock()
	q.memBytes -= size
	q.freed()
}

// advance removes, in spool order, the rows of the tracked commands at the
// head that are done for good (stored or dropped), stopping at the first
// that is not. A removal that fails stops it too; it is tried again later,
// and logged at ERROR when that starts and then at most every readLogEvery.
func (q *Queue) advance() {
	q.deleting.Lock()
	defer q.deleting.Unlock()
	for {
		q.mu.Lock()
		if len(q.track) == 0 {
			q.mu.Unlock()
			return
		}
		c := q.track[0]
		o := c.outcome
		q.mu.Unlock()
		if o != outcomeStored && o != outcomeDropped {
			return
		}
		n, err := q.spool.Delete(context.Background(), c.seq)
		if err != nil {
			q.spool.NoteError(err)
			if !q.removeFailing || time.Since(q.removeLogged) >= readLogEvery {
				q.removeFailing, q.removeLogged = true, time.Now()
				q.log.Error("removing a spooled command failed; trying again", "command", c.name, "certname", c.certname,
					"sender", c.sender, "error", err)
			}
			return
		}
		if q.removeFailing {
			q.removeFailing = false
			q.log.Info("removing spooled commands works again", "spool", q.spool.Path())
		}
		q.mu.Lock()
		q.spoolBytes -= n
		q.track[0] = nil // reslicing alone would keep it reachable
		q.track = q.track[1:]
		delete(q.counted, c.seq)
		delete(q.panicLogged, c.seq)
		q.freed()
		q.mu.Unlock()
	}
}

// Close stops accepting commands and applies the spooled ones until
// drainBy; then it abandons the writes not yet committed. What is not
// applied stays in the spool, to be applied at the next start; Close logs
// how many, closes the spool and returns that number.
func (q *Queue) Close(drainBy time.Time) (left int) {
	q.mu.Lock()
	if q.closed {
		q.mu.Unlock()
		<-q.stopped
		return 0
	}
	q.closed = true
	q.mu.Unlock()
	q.wake()
	timer := time.NewTimer(time.Until(drainBy))
	defer timer.Stop()
	select {
	case <-q.stopped:
	case <-timer.C:
		q.cancel()
		<-q.stopped
	}
	q.cancel()
	st, err := q.spool.Stats(context.Background())
	if err != nil {
		q.log.Error("reading the command spool at shutdown failed", "error", err)
		q.spool.NoteError(err)
	} else if st.Rows > 0 {
		left = int(st.Rows)
		q.log.Warn("shutdown: commands answered 200 and not yet stored stay in the spool; they are applied at the next start",
			"commands", left, "spool", q.spool.Path())
	}
	if err := q.spool.Close(); err != nil {
		q.log.Error("closing the command spool failed", "error", err)
		q.spool.NoteError(err)
	}
	return left
}
