package pdbapi

import (
	"bytes"
	"context"
	"errors"
	"io"
	"slices"
	"sync"
	"time"

	"github.com/voxpupuli/vx-muro/internal/metrics"
	"github.com/voxpupuli/vx-muro/internal/store"
)

// What the commands in progress may hold in memory, all together; under
// command_ack queued, those not yet spooled, the others being bounded by the
// Queue. max_request_bytes and the limits of package wire bound each
// command, not how many a client sends at once.
const (
	// workLimit bounds the commands being decoded, prepared and written, each
	// charged what queued mode charges it (preparedSize) and its staged
	// records; in queued mode only those, until spooled. It is as much as
	// command_queue_size gives queued mode by default: about 38 catalogs of
	// 1,500 resources.
	workLimit = 256 << 20
	// bodiesLimit bounds the bodies received and not yet decoded,
	// decompressed; in queued mode not yet spooled, as sent.
	bodiesLimit = 64 << 20
)

// A body is read into chunks, each as large as what has arrived before it,
// within these sizes, so that a client is charged for what it sends and not
// for what it announces.
const (
	minBodyChunk = 4 << 10
	maxBodyChunk = 256 << 10
)

// errMemoryFull is a command refused because the others left no memory for it
// by its deadline.
var errMemoryFull = errors.New("no memory free for the command")

// memory bounds what the commands in progress hold. A command first holds its
// body (bodies), then, once that has been read and measured, what decoding it
// takes (work). Those that hold work never wait for bodies, and work is taken
// in one piece, so no two commands can wait for each other.
type memory struct {
	bodies intake
	work   turns
}

func newMemory() *memory {
	return &memory{bodies: intake{limit: bodiesLimit, freed: make(chan struct{})}, work: turns{limit: workLimit}}
}

// waitFunc waits until ready is closed; its error means to stop waiting.
type waitFunc func(ready <-chan struct{}) error

// turns shares limit bytes among those that take them, in the order they
// asked: neither a large command nor a small one can be passed over for ever.
// One that asks for more than limit gets it when nothing else is taken.
type turns struct {
	limit int64

	mu      sync.Mutex
	held    int64
	waiting []*turn // oldest first
}

type turn struct {
	n     int64
	given chan struct{} // closed, under turns.mu, once n is added to held
}

// take takes n bytes, waiting for its turn. On an error it has taken none.
func (t *turns) take(n int64, wait waitFunc) error {
	t.mu.Lock()
	return t.await(n, len(t.waiting), wait)
}

// retake gives back held bytes and takes n, ahead of those that wait: it has
// waited its turn. It holds none while it waits, nor after an error. Only
// those that held some when the line stopped can go ahead so, each once, so
// the first in line still gets its turn.
func (t *turns) retake(held, n int64, wait waitFunc) error {
	t.mu.Lock()
	t.held -= held
	return t.await(n, 0, wait)
}

// await takes n bytes, waiting with ahead others before it in line. t.mu is
// held, and released.
func (t *turns) await(n int64, ahead int, wait waitFunc) error {
	c := &turn{n: n, given: make(chan struct{})}
	t.waiting = slices.Insert(t.waiting, ahead, c)
	t.advance()
	t.mu.Unlock()
	select {
	case <-c.given:
		return nil
	default:
	}
	err := wait(c.given)
	if err == nil {
		return nil
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	if i := slices.Index(t.waiting, c); i >= 0 {
		t.waiting = slices.Delete(t.waiting, i, i+1)
	} else {
		t.held -= n // given just as the wait ended
	}
	t.advance()
	return err
}

// give gives n bytes back.
func (t *turns) give(n int64) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.held -= n
	t.advance()
}

// advance gives those at the head of the line what they wait for, as far as
// it fits; t.mu is held.
func (t *turns) advance() {
	for len(t.waiting) > 0 {
		c := t.waiting[0]
		if t.held > 0 && t.held+c.n > t.limit {
			return
		}
		t.held += c.n
		t.waiting = slices.Delete(t.waiting, 0, 1)
		close(c.given)
	}
}

// intake shares limit bytes among bodies that grow as they are read. The
// oldest may always grow, past limit if it must: were it to wait for the
// others while they wait for it, none would finish. So at most limit and one
// body more are held.
type intake struct {
	limit int64

	mu     sync.Mutex
	held   int64
	bodies []*body       // oldest first
	freed  chan struct{} // closed, and replaced, when bytes are given back
}

// body is a command's body as received, decompressed, and what intake counts
// for it.
type body struct {
	chunks [][]byte
	size   int64 // the bytes in chunks
	held   int64 // their capacity
}

func (b *body) reader() io.Reader {
	rs := make([]io.Reader, len(b.chunks))
	for i, c := range b.chunks {
		rs[i] = bytes.NewReader(c)
	}
	return io.MultiReader(rs...)
}

func (in *intake) enter() *body {
	in.mu.Lock()
	defer in.mu.Unlock()
	b := &body{}
	in.bodies = append(in.bodies, b)
	return b
}

// grow counts n bytes more for b, waiting until they fit. On an error it has
// counted none.
func (in *intake) grow(b *body, n int64, wait waitFunc) error {
	for {
		in.mu.Lock()
		if in.held+n <= in.limit || in.bodies[0] == b {
			in.held += n
			b.held += n
			in.mu.Unlock()
			return nil
		}
		freed := in.freed
		in.mu.Unlock()
		if err := wait(freed); err != nil {
			return err
		}
	}
}

// leave gives back all b holds.
func (in *intake) leave(b *body) {
	in.mu.Lock()
	defer in.mu.Unlock()
	i := slices.Index(in.bodies, b)
	in.bodies = slices.Delete(in.bodies, i, i+1)
	in.shrink(b, b.held)
}

// shrink gives back n bytes of b's; in.mu is held.
func (in *intake) shrink(b *body, n int64) {
	in.held -= n
	b.held -= n
	close(in.freed)
	in.freed = make(chan struct{})
}

// commandMemory is what one command holds of memory, until release.
type commandMemory struct {
	mem      *memory
	m        *metrics.Metrics
	ctx      context.Context // the request's: waiting ends with it
	deadline time.Time       // waiting ends then
	waited   time.Duration
	work     int64
	// written, once the command's write was given up on, returns when the
	// store's writer no longer holds it (store.OnAbandoned).
	written func()
}

// wait is a waitFunc that gives up at the command's deadline, with
// errMemoryFull, or when its client leaves.
func (c *commandMemory) wait(ready <-chan struct{}) error {
	start := time.Now()
	defer func() { c.waited += time.Since(start) }()
	timer := time.NewTimer(time.Until(c.deadline))
	defer timer.Stop()
	select {
	case <-ready:
		return nil
	case <-timer.C:
		return errMemoryFull
	case <-c.ctx.Done():
		return c.ctx.Err()
	}
}

// receiver reads src and keeps what it reads in body, taking the memory for
// it first. While it waits for that it does not read, and net/http notices that
// a client has left only by reading, so that wait can last until the deadline.
type receiver struct {
	c    *commandMemory
	src  io.Reader
	body *body
	err  error // what ended the reading, io.EOF included
}

func (r *receiver) Read(p []byte) (int, error) {
	if r.err != nil {
		return 0, r.err
	}
	n, err := r.src.Read(p)
	if kept := r.keep(p[:n]); kept != nil {
		err = kept
	}
	r.err = err
	return n, err
}

func (r *receiver) keep(p []byte) error {
	b := r.body
	for len(p) > 0 {
		last := len(b.chunks) - 1
		if last < 0 || len(b.chunks[last]) == cap(b.chunks[last]) {
			size := min(max(b.size, minBodyChunk), maxBodyChunk)
			if err := r.c.mem.bodies.grow(b, size, r.c.wait); err != nil {
				return err
			}
			b.chunks = append(b.chunks, make([]byte, 0, size))
			last++
		}
		chunk := b.chunks[last]
		n := min(len(p), cap(chunk)-len(chunk))
		b.chunks[last] = append(chunk, p[:n]...)
		b.size += int64(n)
		p = p[n:]
	}
	return nil
}

// take takes n bytes of work for the command, which must hold none.
func (c *commandMemory) take(n int64) error {
	if err := c.mem.work.take(n, c.wait); err != nil {
		return err
	}
	c.work = n
	return nil
}

// retake takes n bytes of work in place of those the command holds, without
// waiting behind the commands that came after it.
func (c *commandMemory) retake(n int64) error {
	held := c.work
	c.work = 0
	if err := c.mem.work.retake(held, n, c.wait); err != nil {
		return err
	}
	c.work = n
	return nil
}

// join returns b's bytes as one slice, which then is all that b is counted
// for. While it is made the chunks are held as well, and counted.
func (c *commandMemory) join(b *body) ([]byte, error) {
	if err := c.mem.bodies.grow(b, b.size, c.wait); err != nil {
		return nil, err
	}
	raw := make([]byte, 0, b.size)
	for _, chunk := range b.chunks {
		raw = append(raw, chunk...)
	}
	b.chunks = nil
	c.mem.bodies.mu.Lock()
	defer c.mem.bodies.mu.Unlock()
	c.mem.bodies.shrink(b, b.held-b.size)
	return raw, nil
}

// give gives back the work the command holds.
func (c *commandMemory) give() {
	c.mem.work.give(c.work)
	c.work = 0
}

// writing is the context to write the command with.
func (c *commandMemory) writing() context.Context {
	return store.OnAbandoned(c.ctx, func(released func()) { c.written = released })
}

// release gives back what the command holds, at once or, when the writer
// still holds its write, once it does not.
func (c *commandMemory) release() {
	if c.waited > 0 {
		c.m.CommandMemoryWait.Observe(c.waited.Seconds())
	}
	if c.written == nil {
		c.give()
		return
	}
	go func() {
		c.written()
		c.give()
	}()
}
