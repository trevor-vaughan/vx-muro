package store

import (
	"bufio"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

const lockHelperEnv = "VX_MURO_LOCK_HELPER"

// TestLockHelper is not a test: the tests below re-run the test binary on it
// to hold a store or spool in another process. It prints "locked" once the
// lock is held, then waits to be killed.
func TestLockHelper(t *testing.T) {
	kind, path, _ := strings.Cut(os.Getenv(lockHelperEnv), "=")
	if kind != "store" && kind != "spool" {
		t.Skip("helper process only")
	}
	var err error
	if kind == "spool" {
		_, err = OpenSpool(path, testLogger())
	} else {
		_, err = Open(path, 1, testLogger())
	}
	if err != nil {
		t.Fatalf("helper open: %v", err)
	}
	if _, err := os.Stdout.WriteString("locked\n"); err != nil {
		t.Fatalf("helper report: %v", err)
	}
	select {}
}

// holdInOtherProcess starts a process that opens the store ("store") or spool
// ("spool") at path and returns once it holds the lock.
func holdInOtherProcess(t testing.TB, kind, path string) *exec.Cmd {
	t.Helper()
	cmd := exec.Command(os.Args[0], "-test.run=^TestLockHelper$")
	// Killed, it cannot remove the home testenv.Main gives it, so that goes where this test cleans up.
	cmd.Env = append(os.Environ(), lockHelperEnv+"="+kind+"="+path, "TMPDIR="+t.TempDir())
	out, err := cmd.StdoutPipe()
	Expect(err).NotTo(HaveOccurred())
	err2 := cmd.Start()
	Expect(err2).NotTo(HaveOccurred())
	// The holder may already be dead, and Wait then reports "signal: killed": neither error matters in cleanup.
	t.Cleanup(func() { _ = cmd.Process.Kill(); _ = cmd.Wait() })
	line, err := bufio.NewReader(out).ReadString('\n')
	Expect(err).NotTo(HaveOccurred(), "helper did not lock: %q, %v", line, err)
	Expect(line).To(BeEquivalentTo("locked\n"), "helper did not lock: %q, %v", line, err)
	return cmd
}

func wantInUse(t testing.TB, err error, path string) {
	t.Helper()
	Expect(err).To(HaveOccurred(), "open succeeded, want a refusal")
	for _, want := range []string{path, "another vx-muro process"} {
		Expect(err.Error()).To(ContainSubstring(want), "error %q does not contain %q", err, want)
	}
}

var _ = Describe("lock", func() {
	It("Store Open Refuses Second Open", func() {
		t := GinkgoTB()
		dir := t.TempDir()
		s := openTest(t, dir)
		_, err := Open(dir, 1, testLogger())
		wantInUse(t, err, filepath.Join(dir, "vx-muro.lock"))
		Expect(s.Close()).To(Succeed())
		s2, err := Open(dir, 1, testLogger())
		Expect(err).NotTo(HaveOccurred(), "Open after Close")
		Expect(s2.Close()).To(Succeed())
	})

	It("Spool Open Refuses Second Open", func() {
		t := GinkgoTB()
		path := filepath.Join(t.TempDir(), "spool.db")
		s, err := OpenSpool(path, testLogger())
		Expect(err).NotTo(HaveOccurred())
		_, err = OpenSpool(path, testLogger())
		wantInUse(t, err, path+".lock")
		Expect(s.Close()).To(Succeed())
		s2, err := OpenSpool(path, testLogger())
		Expect(err).NotTo(HaveOccurred(), "OpenSpool after Close")
		Expect(s2.Close()).To(Succeed())
	})

	DescribeTable("Lock Held By Other Process Until It Dies",
		func(kind string) {
			t := GinkgoTB()
			dir := t.TempDir()
			path, lock := dir, filepath.Join(dir, "vx-muro.lock")
			open := func() (interface{ Close() error }, error) { return Open(path, 1, testLogger()) }
			if kind == "spool" {
				path = filepath.Join(dir, "spool.db")
				lock = path + ".lock"
				open = func() (interface{ Close() error }, error) { return OpenSpool(path, testLogger()) }
			}
			cmd := holdInOtherProcess(t, kind, path)
			held, heldErr := open()
			if heldErr == nil {
				_ = held.Close() // the unexpected success is the failure reported
			}
			Expect(heldErr).To(HaveOccurred(), "open succeeded while another process held the lock")
			wantInUse(t, heldErr, lock)
			Expect(cmd.Process.Signal(syscall.SIGKILL)).To(Succeed())
			_ = cmd.Wait() // the status is "signal: killed" by construction
			h, err := open()
			Expect(err).NotTo(HaveOccurred(), "open after the holder was killed")
			Expect(h.Close()).To(Succeed())
		},
		Entry("store", "store"),
		Entry("spool", "spool"),
	)

	It("Lock File Mode And Legacy Dir", func() {
		t := GinkgoTB()
		dir := t.TempDir()
		// A data dir from before the lock existed: a database, no lock file.
		Expect(openTest(t, dir).Close()).To(Succeed())
		lock := filepath.Join(dir, "vx-muro.lock")
		Expect(os.Remove(lock)).To(Succeed(), "lock file after first Open")
		s, err := Open(dir, 1, testLogger())
		Expect(err).NotTo(HaveOccurred(), "Open of a dir without a lock file")
		defer func() {
			Expect(s.Close()).To(Succeed())
		}()
		fi, err := os.Stat(lock)
		Expect(err).NotTo(HaveOccurred())
		Expect(fi.Mode().Perm()).To(BeEquivalentTo(0o600), "lock file mode %v, want 0600", fi.Mode().Perm())
		Expect(s.Close()).To(Succeed())
		_, err2 := os.Stat(lock)
		Expect(err2).NotTo(HaveOccurred(), "lock file after Close: %v, want it left in place", err2)
	})

	// A lock file left 0644 (by hand, or an older tool) is tightened to 0600, and
	// a lock file vx-muro cannot open is named in the error, so the operator
	// knows which file to fix.
	It("Lock File Tightened And Named On Error", func() {
		t := GinkgoTB()
		dir := t.TempDir()
		lock := filepath.Join(dir, "vx-muro.lock")
		Expect(os.WriteFile(lock, nil, 0o644)).To(Succeed())
		Expect(os.Chmod(lock, 0o644)).To(Succeed())
		s, err := Open(dir, 1, testLogger())
		Expect(err).NotTo(HaveOccurred())
		Expect(s.Close()).To(Succeed())
		fi, err2 := os.Stat(lock)
		Expect(err2).NotTo(HaveOccurred(), "lock file after Open: %v, %v; want mode 0600", fi, err2)
		Expect(fi.Mode().Perm()).To(BeEquivalentTo(0o600), "lock file after Open: %v, %v; want mode 0600", fi, err2)

		bad := filepath.Join(t.TempDir(), "spool.db")
		Expect(os.Mkdir(bad+".lock", 0o700)).To(Succeed())
		_, err3 := OpenSpool(bad, testLogger())
		Expect(err3).To(HaveOccurred(), "OpenSpool with an unopenable lock file = %v, want an error naming %s", err3, bad+".lock")
		Expect(err3.Error()).To(ContainSubstring(bad+".lock"), "OpenSpool with an unopenable lock file = %v, want an error naming %s", err3, bad+".lock")
	})

	// OpenSpool takes the spool's lock before it creates or changes the spool
	// file, so a refused second vx-muro touches nothing.
	It("Spool Locked Before Created", func() {
		t := GinkgoTB()
		path := filepath.Join(t.TempDir(), "sub", "spool.db")
		Expect(os.MkdirAll(filepath.Dir(path), 0o700)).To(Succeed())
		held, err := lockFile(path+".lock", "spool")
		Expect(err).NotTo(HaveOccurred())
		defer func() {
			Expect(held.Close()).To(Succeed())
		}()
		_, err2 := OpenSpool(path, testLogger())
		Expect(err2).To(HaveOccurred(), "OpenSpool while locked = %v, want a refusal", err2)
		Expect(err2.Error()).To(ContainSubstring("is locked"), "OpenSpool while locked = %v, want a refusal", err2)
		_, err3 := os.Lstat(path)
		Expect(err3).To(MatchError(os.ErrNotExist), "spool file after the refusal: %v, want it not created", err3)
	})
})
