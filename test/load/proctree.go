package main

import (
	"bufio"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
)

// TreeStat is what a backend's processes use, summed over every process
// descended from (and including) its root processes: for OpenVoxDB the JVM
// and every PostgreSQL process, for vx-muro its one process.
type TreeStat struct {
	// CPUSeconds is user+system time, children that exited and were
	// reaped included (cutime, cstime), so a short-lived PostgreSQL backend's
	// CPU still counts once it is gone.
	CPUSeconds float64 `json:"cpu_seconds"`
	// PSSBytes is the proportional set size: shared pages (PostgreSQL's
	// shared_buffers) are split between the processes mapping them, so the
	// sum counts them once. The kernel's page cache is not in it.
	PSSBytes int64 `json:"pss_bytes"`
	// WriteBytes is write_bytes from /proc/<pid>/io, summed: what the
	// processes caused to be sent to the block layer. As in CPUSeconds,
	// children that exited and were reaped are included: the kernel adds
	// their count to their parent's.
	WriteBytes int64 `json:"write_bytes"`
	// WritePartial is set when a process's io file could not be read
	// (permission denied, or the process exited): it counted 0 in WriteBytes.
	WritePartial bool `json:"write_bytes_partial,omitempty"`
	Processes    int  `json:"processes"`
	Threads      int  `json:"threads"`
}

// procEntry is one process's /proc/<pid>/stat.
type procEntry struct {
	ppid    int
	ticks   float64 // utime+stime+cutime+cstime
	threads int
}

// readProcStat parses /proc/<pid>/stat. The command name in parentheses may
// hold spaces and parentheses, so fields are counted from the last ')'.
func readProcStat(path string) (procEntry, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return procEntry{}, err
	}
	s := string(b)
	i := strings.LastIndexByte(s, ')')
	if i < 0 {
		return procEntry{}, fmt.Errorf("%s: no command name", path)
	}
	// f[0] is field 3 (state): ppid is field 4, utime..cstime fields 14-17,
	// num_threads field 20.
	f := strings.Fields(s[i+1:])
	if len(f) < 18 {
		return procEntry{}, fmt.Errorf("%s: %d fields", path, len(f)+2)
	}
	var e procEntry
	if e.ppid, err = strconv.Atoi(f[1]); err != nil {
		return procEntry{}, fmt.Errorf("%s: ppid: %w", path, err)
	}
	for _, k := range []int{11, 12, 13, 14} {
		v, err := strconv.ParseFloat(f[k], 64)
		if err != nil {
			return procEntry{}, fmt.Errorf("%s: field %d: %w", path, k+3, err)
		}
		e.ticks += v
	}
	if e.threads, err = strconv.Atoi(f[17]); err != nil {
		return procEntry{}, fmt.Errorf("%s: num_threads: %w", path, err)
	}
	return e, nil
}

// treeStat sums the processes under roots, read from procRoot (/proc). A
// process that exits between the scan and a read is left out of what could
// not be read; a root that does not exist is an error. An io file is only its
// owner's to read, which leaves out the processes of a container's own users
// (all of OpenVoxDB's): readOthers, unless nil, gets the paths of those, once
// for all, and returns the files' contents one after the other.
func treeStat(procRoot string, roots []int, readOthers func(paths []string) ([]byte, error)) (TreeStat, error) {
	if len(roots) == 0 {
		return TreeStat{}, errors.New("treeStat: no root processes")
	}
	dirs, err := os.ReadDir(procRoot)
	if err != nil {
		return TreeStat{}, err
	}
	procs := map[int]procEntry{}
	children := map[int][]int{}
	for _, d := range dirs {
		pid, err := strconv.Atoi(d.Name())
		if err != nil {
			continue
		}
		e, err := readProcStat(filepath.Join(procRoot, d.Name(), "stat"))
		if vanished(err) {
			continue
		}
		if err != nil {
			return TreeStat{}, err
		}
		procs[pid] = e
		children[e.ppid] = append(children[e.ppid], pid)
	}
	var tree []int
	for _, r := range roots {
		if _, ok := procs[r]; !ok {
			return TreeStat{}, fmt.Errorf("treeStat: process %d not found", r)
		}
		queue := []int{r}
		for len(queue) > 0 {
			p := queue[0]
			queue = queue[1:]
			tree = append(tree, p)
			queue = append(queue, children[p]...)
		}
	}

	var st TreeStat
	var ticks float64
	for _, p := range tree {
		e := procs[p]
		ticks += e.ticks
		st.Processes++
		st.Threads += e.threads
		pss, err := readPSS(filepath.Join(procRoot, strconv.Itoa(p), "smaps_rollup"))
		if vanished(err) {
			continue
		}
		if err != nil {
			return TreeStat{}, err
		}
		st.PSSBytes += pss
	}
	var others []string
	for _, p := range tree {
		path := filepath.Join(procRoot, strconv.Itoa(p), "io")
		b, err := os.ReadFile(path)
		if errors.Is(err, fs.ErrPermission) && readOthers != nil {
			others = append(others, path)
			continue
		}
		if err != nil && !vanished(err) && !errors.Is(err, fs.ErrPermission) {
			return TreeStat{}, err
		}
		st.addWrites(b, 1)
	}
	if len(others) > 0 {
		b, err := readOthers(others)
		if err != nil { // some may have exited: what was read counts
			st.WritePartial = true
		}
		st.addWrites(b, len(others))
	}
	st.CPUSeconds = round(ticks / 100) // USER_HZ
	return st, nil
}

// benchTree is the benchmark's processes read from procRoot (/proc): the
// roots, each named container's conmon (`conmon ... -n NAME`; a container's
// processes are its children) and, unless guardExe is empty, every
// `guardExe guard`, each with all its descendants, once each. A root that
// is not there, or a process that exits while being read, has the zero
// procEntry or is left out.
func benchTree(procRoot string, roots []int, containers []string, guardExe string) (map[int]procEntry, error) {
	dirs, err := os.ReadDir(procRoot)
	if err != nil {
		return nil, err
	}
	names := map[string]bool{}
	for _, c := range containers {
		names[c] = true
	}
	procs := map[int]procEntry{}
	children := map[int][]int{}
	queue := append([]int(nil), roots...)
	for _, d := range dirs {
		pid, err := strconv.Atoi(d.Name())
		if err != nil {
			continue
		}
		dir := filepath.Join(procRoot, d.Name())
		e, err := readProcStat(filepath.Join(dir, "stat"))
		if vanished(err) {
			continue
		}
		if err != nil {
			return nil, err
		}
		procs[pid] = e
		children[e.ppid] = append(children[e.ppid], pid)
		cmd, err := os.ReadFile(filepath.Join(dir, "cmdline"))
		if vanished(err) {
			continue
		}
		if err != nil {
			return nil, err
		}
		args := strings.Split(strings.TrimRight(string(cmd), "\x00"), "\x00")
		if guardExe != "" && len(args) > 1 && args[0] == guardExe && args[1] == "guard" {
			queue = append(queue, pid)
		}
		if filepath.Base(args[0]) == "conmon" {
			for i := 0; i+1 < len(args); i++ {
				if args[i] == "-n" && names[args[i+1]] {
					queue = append(queue, pid)
				}
			}
		}
	}
	tree := map[int]procEntry{}
	for len(queue) > 0 {
		p := queue[0]
		queue = queue[1:]
		if _, seen := tree[p]; seen {
			continue
		}
		tree[p] = procs[p]
		queue = append(queue, children[p]...)
	}
	return tree, nil
}

// vanished reports whether err means the process is gone: ENOENT opening one
// of its /proc files, or ESRCH reading one opened before it exited.
func vanished(err error) bool {
	return errors.Is(err, fs.ErrNotExist) || errors.Is(err, syscall.ESRCH)
}

// readPSS returns the Pss line of a smaps_rollup file, in bytes.
func readPSS(path string) (int64, error) {
	f, err := os.Open(path)
	if err != nil {
		return 0, err
	}
	defer func() { _ = f.Close() }() // read-only: nothing to flush
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		rest, ok := strings.CutPrefix(sc.Text(), "Pss:")
		if !ok {
			continue
		}
		kb, err := strconv.ParseInt(strings.TrimSuffix(strings.TrimSpace(rest), " kB"), 10, 64)
		if err != nil {
			return 0, fmt.Errorf("%s: %w", path, err)
		}
		return kb * 1024, nil
	}
	if err := sc.Err(); err != nil {
		return 0, err
	}
	return 0, fmt.Errorf("%s: no Pss line", path)
}

// writeDelta is the disk writes between two snapshots of one tree. It is
// partial when either snapshot was, or when the counter fell (clamped to 0).
func writeDelta(before, after TreeStat) (bytes int64, partial bool) {
	bytes = after.WriteBytes - before.WriteBytes
	partial = before.WritePartial || after.WritePartial
	if bytes < 0 {
		bytes, partial = 0, true
	}
	return bytes, partial
}

// addWrites adds the write_bytes lines of b, the contents of n
// /proc/<pid>/io files, and marks st partial when there are fewer than n (a
// process that exited, or a kernel without task IO accounting).
func (st *TreeStat) addWrites(b []byte, n int) {
	for _, line := range strings.Split(string(b), "\n") {
		rest, ok := strings.CutPrefix(line, "write_bytes:")
		if !ok {
			continue
		}
		if w, err := strconv.ParseInt(strings.TrimSpace(rest), 10, 64); err == nil {
			st.WriteBytes += w
			n--
		}
	}
	if n > 0 {
		st.WritePartial = true
	}
}

// readInUserns reads /proc/<pid>/io files of the rootless containers' users,
// as root of podman's user namespace (about 0.1 s a call).
func readInUserns(paths []string) ([]byte, error) {
	return exec.Command("podman", append([]string{"unshare", "cat"}, paths...)...).Output()
}
