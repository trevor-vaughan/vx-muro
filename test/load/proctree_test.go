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
	"syscall"

	"github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

// fakeProcess is one process of a fake /proc: pid -> ppid, CPU ticks
// (utime, stime, cutime, cstime), threads and PSS in kB.
type fakeProcess struct {
	pid, ppid int
	ticks     [4]int
	threads   int
	pssKB     int
	// vanished leaves out smaps_rollup, as when the process exits
	// between the scan of /proc and the reads.
	vanished bool
	// writeBytes is the io file's write_bytes. noIO leaves the io file out
	// (the process exited before it was read); ioDenied makes it unreadable.
	writeBytes int64
	noIO       bool
	ioDenied   bool
	ioNoWrite  bool // io file without a write_bytes line
}

func writeFakeProc(ps []fakeProcess) string {
	for _, p := range ps {
		if p.ioDenied && os.Geteuid() == 0 {
			ginkgo.Skip("root reads a mode 0 file, so an unreadable io file cannot be faked")
		}
	}
	root := ginkgo.GinkgoT().TempDir()
	for _, p := range ps {
		dir := filepath.Join(root, itoa(p.pid))
		Expect(os.MkdirAll(dir, 0o755)).To(Succeed())
		// Fields from 3 on: state ppid pgrp session tty tpgid flags minflt
		// cminflt majflt cmajflt utime stime cutime cstime priority nice
		// num_threads ...
		stat := itoa(p.pid) + " (a (b) c) S " + itoa(p.ppid) + " 1 1 0 -1 0 0 0 0 0 " +
			itoa(p.ticks[0]) + " " + itoa(p.ticks[1]) + " " + itoa(p.ticks[2]) + " " + itoa(p.ticks[3]) +
			" 20 0 " + itoa(p.threads) + " 0 0\n"
		Expect(os.WriteFile(filepath.Join(dir, "stat"), []byte(stat), 0o644)).To(Succeed())
		if !p.noIO {
			io := "rchar: 5\nwchar: 6\nsyscr: 1\nsyscw: 1\nread_bytes: 7\nwrite_bytes: " + strconv.FormatInt(p.writeBytes, 10) + "\ncancelled_write_bytes: 0\n"
			if p.ioNoWrite {
				io = "rchar: 5\n"
			}
			mode := os.FileMode(0o644)
			if p.ioDenied {
				mode = 0
			}
			ioPath := filepath.Join(dir, "io")
			Expect(os.WriteFile(ioPath, []byte(io), mode)).To(Succeed())
			Expect(os.Chmod(ioPath, mode)).To(Succeed())
		}
		if p.vanished {
			continue
		}
		smaps := "55dca236a000-7fff20ab0000 ---p 00000000 00:00 0  [rollup]\nRss:  999 kB\nPss:  " + itoa(p.pssKB) + " kB\nPss_Anon: 1 kB\n"
		Expect(os.WriteFile(filepath.Join(dir, "smaps_rollup"), []byte(smaps), 0o644)).To(Succeed())
	}
	return root
}

func itoa(n int) string { return strconv.Itoa(n) }

var _ = ginkgo.Describe("treeStat", func() {
	var root string

	ginkgo.BeforeEach(func() {
		root = writeFakeProc([]fakeProcess{
			// Root 10 (a container's init) with children 11 and 12; 12 has 13.
			{pid: 10, ppid: 1, ticks: [4]int{100, 50, 200, 0}, threads: 1, pssKB: 1000},
			{pid: 11, ppid: 10, ticks: [4]int{300, 100, 0, 0}, threads: 40, pssKB: 4000},
			{pid: 12, ppid: 10, ticks: [4]int{10, 10, 0, 0}, threads: 1, pssKB: 2000},
			{pid: 13, ppid: 12, ticks: [4]int{5, 5, 0, 0}, threads: 1, pssKB: 500},
			// Root 20 alone; it exits between the scan and the reads, which
			// leaves it out of PSS but not of CPU or the count.
			{pid: 20, ppid: 1, ticks: [4]int{1, 1, 0, 0}, threads: 2, vanished: true},
			// Not in either tree.
			{pid: 30, ppid: 1, ticks: [4]int{9999, 0, 0, 0}, threads: 1, pssKB: 9999},
		})
	})

	ginkgo.It("sums CPU, PSS, processes and threads over the roots' trees", func() {
		st, err := treeStat(root, []int{10, 20}, nil)
		Expect(err).NotTo(HaveOccurred())
		Expect(st.CPUSeconds).To(Equal(float64(100+50+200+300+100+10+10+5+5+1+1)/100), "CPU seconds")
		Expect(st.PSSBytes).To(Equal(int64(1000+4000+2000+500)*1024), "PSS bytes")
		Expect(st.Processes).To(Equal(5), "processes")
		Expect(st.Threads).To(Equal(45), "threads")
	})

	ginkgo.It("refuses a missing root", func() {
		_, err := treeStat(root, []int{99}, nil)
		Expect(err).To(HaveOccurred(), "treeStat of a missing root: no error")
	})

	ginkgo.It("refuses no roots", func() {
		_, err := treeStat(root, nil, nil)
		Expect(err).To(HaveOccurred(), "treeStat with no roots: no error")
	})
})

var _ = ginkgo.DescribeTable("treeStat sums write_bytes",
	func(ps []fakeProcess, roots []int, want int64, partial bool) {
		st, err := treeStat(writeFakeProc(ps), roots, nil)
		Expect(err).NotTo(HaveOccurred())
		Expect(st.WriteBytes).To(Equal(want), "write bytes")
		Expect(st.WritePartial).To(Equal(partial), "partial")
	},
	ginkgo.Entry("one process",
		[]fakeProcess{{pid: 10, ppid: 1, threads: 1, pssKB: 1, writeBytes: 4096}}, []int{10}, int64(4096), false),
	ginkgo.Entry("a parent and a child",
		[]fakeProcess{
			{pid: 10, ppid: 1, threads: 1, pssKB: 1, writeBytes: 1000},
			{pid: 11, ppid: 10, threads: 1, pssKB: 1, writeBytes: 234},
			{pid: 30, ppid: 1, threads: 1, pssKB: 1, writeBytes: 99999},
		}, []int{10}, int64(1234), false),
	ginkgo.Entry("a child that exited before its io was read",
		[]fakeProcess{
			{pid: 10, ppid: 1, threads: 1, pssKB: 1, writeBytes: 1000},
			{pid: 11, ppid: 10, threads: 1, noIO: true, vanished: true},
		}, []int{10}, int64(1000), true),
	ginkgo.Entry("an io file with no write_bytes line",
		[]fakeProcess{
			{pid: 10, ppid: 1, threads: 1, pssKB: 1, writeBytes: 1000, ioNoWrite: true},
		}, []int{10}, int64(0), true),
	ginkgo.Entry("an io file that cannot be read",
		[]fakeProcess{
			{pid: 10, ppid: 1, threads: 1, pssKB: 1, writeBytes: 1000},
			{pid: 11, ppid: 10, threads: 1, pssKB: 1, writeBytes: 500, ioDenied: true},
		}, []int{10}, int64(1000), true),
)

// OpenVoxDB's processes belong to the container's users, whose io files only
// they can open: the reader given to treeStat gets those, all at once.
var _ = ginkgo.Describe("treeStat's reader of other users' io files", func() {
	ps := []fakeProcess{
		{pid: 10, ppid: 1, threads: 1, pssKB: 1, writeBytes: 1000},
		{pid: 11, ppid: 10, threads: 1, pssKB: 1, ioDenied: true},
		{pid: 12, ppid: 10, threads: 1, pssKB: 1, ioDenied: true},
	}

	ginkgo.DescribeTable("adds what it reads",
		func(out string, fails bool, want int64, partial bool) {
			root := writeFakeProc(ps)
			var asked [][]string
			st, err := treeStat(root, []int{10}, func(paths []string) ([]byte, error) {
				asked = append(asked, paths)
				if fails {
					return []byte(out), errors.New("exit status 1")
				}
				return []byte(out), nil
			})
			Expect(err).NotTo(HaveOccurred())
			Expect(asked).To(Equal([][]string{{filepath.Join(root, "11", "io"), filepath.Join(root, "12", "io")}}))
			Expect(st.WriteBytes).To(Equal(want), "write bytes")
			Expect(st.WritePartial).To(Equal(partial), "partial")
		},
		ginkgo.Entry("every file", "wchar: 1\nwrite_bytes: 20\nwchar: 1\nwrite_bytes: 3\n", false, int64(1023), false),
		ginkgo.Entry("one of the two, the other gone", "write_bytes: 20\n", true, int64(1020), true),
		ginkgo.Entry("none", "", true, int64(1000), true),
		ginkgo.Entry("a figure that is no number", "write_bytes: 20\nwrite_bytes: x\n", false, int64(1020), true),
	)

	ginkgo.It("is not called when every io file can be read", func() {
		_, err := treeStat(writeFakeProc(ps[:1]), []int{10}, func([]string) ([]byte, error) {
			ginkgo.Fail("called")
			return nil, nil
		})
		Expect(err).NotTo(HaveOccurred())
	})
})

// An exited child's writes pass to the parent that reaps it, in the tree
// too, so processes that come and go between the snapshots lose nothing.
var _ = ginkgo.DescribeTable("writeDelta",
	func(before, after TreeStat, want int64, partial bool) {
		got, gotPartial := writeDelta(before, after)
		Expect(got).To(Equal(want), "bytes")
		Expect(gotPartial).To(Equal(partial), "partial")
	},
	ginkgo.Entry("counter up", TreeStat{WriteBytes: 100}, TreeStat{WriteBytes: 350}, int64(250), false),
	ginkgo.Entry("counter up, another number of processes",
		TreeStat{WriteBytes: 100, Processes: 3}, TreeStat{WriteBytes: 350, Processes: 2}, int64(250), false),
	ginkgo.Entry("counter fell: clamped and partial", TreeStat{WriteBytes: 500}, TreeStat{WriteBytes: 300}, int64(0), true),
	ginkgo.Entry("start snapshot partial", TreeStat{WriteBytes: 100, WritePartial: true}, TreeStat{WriteBytes: 200}, int64(100), true),
	ginkgo.Entry("end snapshot partial", TreeStat{WriteBytes: 100}, TreeStat{WriteBytes: 200, WritePartial: true}, int64(100), true),
)

// The kernel's side of the above: what a child wrote is in its parent's
// io file once the parent has waited for it.
var _ = ginkgo.It("counts the writes of a child that exited and was reaped", func() {
	dir, err := os.MkdirTemp(".", "writes-") // not TMPDIR: tmpfs writes nothing
	Expect(err).NotTo(HaveOccurred())
	ginkgo.DeferCleanup(os.RemoveAll, dir)
	cmd := exec.Command("sh", "-c", `dd if=/dev/zero of="$0/f" bs=1M count=4 conv=fsync 2>/dev/null; echo done; read -r _`, dir)
	in, err := cmd.StdinPipe()
	Expect(err).NotTo(HaveOccurred())
	out, err := cmd.StdoutPipe()
	Expect(err).NotTo(HaveOccurred())
	Expect(cmd.Start()).To(Succeed())
	line, err := bufio.NewReader(out).ReadString('\n')
	Expect(err).NotTo(HaveOccurred())
	Expect(line).To(Equal("done\n"))
	st, err := treeStat("/proc", []int{cmd.Process.Pid}, nil)
	Expect(err).NotTo(HaveOccurred())
	Expect(in.Close()).To(Succeed())
	_ = cmd.Wait() // read fails at the end of its input
	if st.WriteBytes == 0 {
		ginkgo.Skip("the working directory's filesystem charges no writes")
	}
	Expect(st.Processes).To(Equal(1), "dd is still there")
	Expect(st.WriteBytes).To(BeNumerically(">=", 4<<20))
})

// A process that exits while it is being read gives ENOENT for a file
// opened after its exit, or ESRCH from a read of an already open one
// (smaps_rollup); either way it is gone, not an error.
var _ = ginkgo.Describe("vanished", func() {
	ginkgo.DescribeTable("tells a process that exited from a real error",
		func(err error, want bool) {
			Expect(vanished(err)).To(Equal(want), "vanished(%v)", err)
		},
		ginkgo.Entry("open ENOENT", &fs.PathError{Op: "open", Path: "/proc/1/smaps_rollup", Err: syscall.ENOENT}, true),
		ginkgo.Entry("read ESRCH", &fs.PathError{Op: "read", Path: "/proc/1/smaps_rollup", Err: syscall.ESRCH}, true),
		ginkgo.Entry("wrapped read ESRCH", fmt.Errorf("wrapped: %w", &fs.PathError{Op: "read", Path: "x", Err: syscall.ESRCH}), true),
		ginkgo.Entry("open EACCES", &fs.PathError{Op: "open", Path: "/proc/1/smaps_rollup", Err: syscall.EACCES}, false),
		ginkgo.Entry("no Pss line", errors.New("no Pss line"), false),
	)
})
