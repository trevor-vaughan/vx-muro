package main

import (
	"bufio"
	"errors"
	"io"
	"math"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"sync"
	"time"

	"github.com/voxpupuli/vx-muro/internal/store"
)

// latencies collects request durations.
type latencies struct {
	mu sync.Mutex
	ms []float64
}

func (l *latencies) add(d time.Duration) {
	l.mu.Lock()
	l.ms = append(l.ms, float64(d)/float64(time.Millisecond))
	l.mu.Unlock()
}

// Summary is a latency distribution in milliseconds over a phase of the
// given length.
type Summary struct {
	N      int     `json:"n"`
	PerSec float64 `json:"per_sec"`
	P50    float64 `json:"p50_ms"`
	P99    float64 `json:"p99_ms"`
	Max    float64 `json:"max_ms"`
}

func (l *latencies) summary(over time.Duration) Summary {
	l.mu.Lock()
	ms := slices.Clone(l.ms)
	l.mu.Unlock()
	if len(ms) == 0 {
		return Summary{}
	}
	slices.Sort(ms)
	q := func(p float64) float64 {
		i := int(math.Ceil(p*float64(len(ms)))) - 1
		return round(ms[max(i, 0)])
	}
	return Summary{N: len(ms), PerSec: round(float64(len(ms)) / over.Seconds()), P50: q(0.50), P99: q(0.99), Max: round(ms[len(ms)-1])}
}

func round(f float64) float64 { return math.Round(f*1000) / 1000 }

// WALSummary is what the sampler saw of SQLite's write-ahead log during a
// phase or step.
type WALSummary struct {
	Samples int `json:"samples"`
	// MaxFileMB is the -wal file's high-water mark.
	MaxFileMB float64 `json:"max_file_mb"`
	// MaxFrames is the longest the live log got, in frames (pages).
	MaxFrames uint32 `json:"max_frames"`
	// Restarts is how often a writer rewound the log to its start.
	Restarts uint32 `json:"restarts"`
	// BackfillAdvances counts samples in which a checkpoint had copied more
	// frames than at the previous sample: checkpoints that made progress.
	BackfillAdvances int `json:"backfill_advances"`
	// MaxBacklog is the most frames written but not yet checkpointed;
	// BacklogShare is the share of samples with any backlog.
	MaxBacklog   uint32  `json:"max_backlog_frames"`
	BacklogShare float64 `json:"backlog_share"`
	// NoReaderShare is the share of samples with no read request in flight
	// from this generator: the gaps in which the log could be restarted.
	NoReaderShare float64 `json:"no_reader_share"`
}

// ProcSummary is the server process's CPU and Go garbage collection during a
// phase or step. GC figures come from GODEBUG=gctrace=1 lines in its log.
type ProcSummary struct {
	CPUSeconds float64 `json:"cpu_seconds"`
	CPUCores   float64 `json:"cpu_cores"`
	// HostBusyCores is the whole machine's busy CPU (generator included),
	// to tell a saturated machine from a slow server.
	HostBusyCores float64 `json:"host_busy_cores"`
	GCs           int     `json:"gcs"`
	GCAssistMs    float64 `json:"gc_assist_cpu_ms"`
	GCBgMs        float64 `json:"gc_background_cpu_ms"`
	GCPauseMs     float64 `json:"gc_stw_clock_ms"`
	MaxHeapMB     int     `json:"max_heap_mb"`
	GCTraceSeen   bool    `json:"gctrace_seen"`
}

// sampler watches the store's WAL every interval and accumulates into the
// current window; window() returns and resets it.
type sampler struct {
	db       string
	procRoot string // /proc, but in tests
	pid      int
	logPath  string
	inFlight func() int64

	mu        sync.Mutex
	w         WALSummary
	backlogN  int
	noReaderN int
	last      walState
	haveLast  bool
	err       error
	cpuStart  float64
	hostStart float64
	startErr  error // cpuStart and hostStart could not be read
	logOffset int64
	started   time.Time
}

func newSampler(dataDir string, pid int, logPath string, inFlight func() int64) *sampler {
	s := &sampler{db: filepath.Join(dataDir, store.DBFile), procRoot: "/proc", pid: pid, logPath: logPath, inFlight: inFlight}
	s.reset()
	return s
}

func (s *sampler) run(stop <-chan struct{}, every time.Duration) {
	t := time.NewTicker(every)
	defer t.Stop()
	for {
		select {
		case <-stop:
			return
		case <-t.C:
			s.sample()
		}
	}
}

func (s *sampler) sample() {
	st, err := readWAL(s.db)
	s.mu.Lock()
	defer s.mu.Unlock()
	if err != nil {
		if s.err == nil {
			s.err = err
		}
		return
	}
	s.w.Samples++
	s.w.MaxFileMB = max(s.w.MaxFileMB, round(float64(st.FileBytes)/(1<<20)))
	s.w.MaxFrames = max(s.w.MaxFrames, st.MaxFrame)
	if st.MaxFrame > st.Backfill {
		s.backlogN++
		s.w.MaxBacklog = max(s.w.MaxBacklog, st.MaxFrame-st.Backfill)
	}
	if s.inFlight() == 0 {
		s.noReaderN++
	}
	if s.haveLast {
		if st.CkptSeq != s.last.CkptSeq {
			s.w.Restarts += st.CkptSeq - s.last.CkptSeq
		}
		if st.CkptSeq == s.last.CkptSeq && st.Backfill > s.last.Backfill {
			s.w.BackfillAdvances++
		}
	}
	s.last, s.haveLast = st, true
}

// reset starts a new window.
func (s *sampler) reset() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.w = WALSummary{}
	s.backlogN, s.noReaderN = 0, 0
	s.cpuStart, s.hostStart, s.startErr = s.cpuSeconds()
	s.logOffset = fileSize(s.logPath)
	s.started = time.Now()
}

// window returns the WAL and process figures since reset, and any error the
// sampler hit.
func (s *sampler) window() (WALSummary, ProcSummary, error) {
	s.mu.Lock()
	w := s.w
	if w.Samples > 0 {
		w.BacklogShare = round(float64(s.backlogN) / float64(w.Samples))
		w.NoReaderShare = round(float64(s.noReaderN) / float64(w.Samples))
	}
	cpuStart, hostStart, off, started := s.cpuStart, s.hostStart, s.logOffset, s.started
	startErr, err := s.startErr, s.err
	s.err = nil
	s.mu.Unlock()

	var p ProcSummary
	cpu, host, endErr := s.cpuSeconds()
	cpuErr := errors.Join(startErr, endErr)
	if cpuErr == nil {
		took := time.Since(started).Seconds()
		p.HostBusyCores = round((host - hostStart) / took)
		p.CPUSeconds = round(cpu - cpuStart)
		p.CPUCores = round(p.CPUSeconds / took)
	}
	if s.logPath != "" {
		if gerr := gcTrace(s.logPath, off, &p); gerr != nil && err == nil {
			err = gerr
		}
	}
	return w, p, errors.Join(err, cpuErr)
}

// cpuSeconds is the server process's CPU so far (0 without a pid; children
// it reaped are included, of which vx-muro has none) and the machine's busy
// CPU.
func (s *sampler) cpuSeconds() (process, host float64, err error) {
	if s.pid > 0 {
		e, err := readProcStat(filepath.Join(s.procRoot, strconv.Itoa(s.pid), "stat"))
		if err != nil {
			return 0, 0, err
		}
		process = e.ticks / 100 // USER_HZ
	}
	h, err := readHostCounters(s.procRoot)
	if err != nil {
		return 0, 0, err
	}
	return process, h.busySeconds, nil
}

func fileSize(p string) int64 {
	if p == "" {
		return 0
	}
	st, err := os.Stat(p)
	if err != nil {
		return 0
	}
	return st.Size()
}

// gcLine matches a GODEBUG=gctrace=1 line: clock phases, then CPU phases
// (STW sweep termination + assist/background/idle + STW mark termination),
// then heap sizes.
var gcLine = regexp.MustCompile(`^gc \d+ @[\d.]+s \d+%: ([\d.]+)\+[\d.]+\+([\d.]+) ms clock, [\d.]+\+([\d.]+)/([\d.]+)/[\d.]+\+[\d.]+ ms cpu, (\d+)->(\d+)->\d+ MB`)

// gcTrace adds up the gctrace lines written to path after offset.
func gcTrace(path string, offset int64, p *ProcSummary) error {
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer func() { _ = f.Close() }() // read-only: nothing to flush
	if _, err := f.Seek(offset, io.SeekStart); err != nil {
		return err
	}
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 64*1024), 4<<20)
	for sc.Scan() {
		m := gcLine.FindStringSubmatch(sc.Text())
		if m == nil {
			continue
		}
		p.GCTraceSeen = true
		p.GCs++
		f := func(i int) float64 { v, _ := strconv.ParseFloat(m[i], 64); return v }
		p.GCPauseMs = round(p.GCPauseMs + f(1) + f(2))
		p.GCAssistMs = round(p.GCAssistMs + f(3))
		p.GCBgMs = round(p.GCBgMs + f(4))
		p.MaxHeapMB = max(p.MaxHeapMB, int(f(5)), int(f(6)))
	}
	return sc.Err()
}

// dirBytes is the total size of the regular files in dir.
func dirBytes(dir string) (int64, error) {
	var n int64
	entries, err := os.ReadDir(dir)
	if err != nil {
		return 0, err
	}
	for _, e := range entries {
		info, err := e.Info()
		if err != nil {
			return 0, err
		}
		if info.Mode().IsRegular() {
			n += info.Size()
		}
	}
	return n, nil
}
