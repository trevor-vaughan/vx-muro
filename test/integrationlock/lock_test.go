// Package integrationlock tests that scripts/integration.sh and
// scripts/integration-k8s.sh take turns through scripts/integration-lock.sh:
// two runs serialize, a failed run releases the lock, a run that waits too long
// fails naming the lock, and task integration's cycle keeps the lock from up
// through down. It also checks that both run every suite after one fails silently
// and refuse an unknown MODE, and that integration.sh's up refuses a binary of
// the wrong build for its leg, and that scripts/clean-all.sh takes both locks
// before it removes anything. The scripts run from a
// copy in a temporary root, against stub podman, podman-compose, go, venom, task
// and minikube-deploy.sh that only record their calls, with the lock directory
// ($VXM_INTEGRATION_LOCK_DIR) in a temporary directory. Tests wait for a lock
// by polling flock -n, never by sleeping.
package integrationlock

import (
	"fmt"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/voxpupuli/vx-muro/internal/testenv"
)

// stub is a recording stand-in: it appends "<name> start" and "<name> end"
// around a pause, so overlapping runs show up as interleaved lines.
// VXM_STUB_FAIL names a stub that fails instead; VXM_STUB_SLEEP sets the pause.
// Before the pause a stub waits while the file VXM_STUB_HOLD exists, and fails
// after 10 minutes; the trap makes an interrupt end that loop for certain, not
// only when it lands in a sleep. Set, VXM_STUB_BUILDINFO is what go version -m
// prints, unrecorded.
const stub = `#!/bin/sh
name=$(basename "$0")
case "$name $*" in
    "podman info"*|"podman ps"*) exit 0 ;;
    "podman container exists"*) exit 1 ;;
    "go version -m "*)
        [ -z "$VXM_STUB_BUILDINFO" ] || { printf '%b' "$VXM_STUB_BUILDINFO"; exit 0; } ;;
esac
echo "$name start" >>"$VXM_STUB_RECORD"
if [ -n "$VXM_STUB_HOLD" ]; then
    trap 'trap - INT; kill -INT $$' INT
    n=0
    while [ -e "$VXM_STUB_HOLD" ]; do
        [ $((n += 1)) -le 6000 ] || exit 1
        sleep 0.1
    done
fi
sleep "${VXM_STUB_SLEEP:-1}"
echo "$name end" >>"$VXM_STUB_RECORD"
[ "$name" != "$VXM_STUB_FAIL" ]
`

type sandbox struct {
	root, record, lockDir string
	env                   []string
}

// newSandbox copies the scripts into a temporary root with a stub
// k8s/minikube-deploy.sh and puts stub podman, podman-compose, go and venom
// first on PATH.
func newSandbox() *sandbox {
	repo, err := filepath.Abs("../..")
	Expect(err).NotTo(HaveOccurred())
	s := &sandbox{root: GinkgoT().TempDir(), lockDir: GinkgoT().TempDir()}
	s.record = filepath.Join(s.root, "record")
	bin := filepath.Join(s.root, "stubbin")
	for _, dir := range []string{"scripts", "k8s", "stubbin"} {
		Expect(os.MkdirAll(filepath.Join(s.root, dir), 0o700)).To(Succeed())
	}
	for _, name := range []string{"integration.sh", "integration-k8s.sh", "integration-lock.sh", "integration-images.sh", "venom-quiet.sh", "clean-all.sh"} {
		data, err := os.ReadFile(filepath.Join(repo, "scripts", name))
		Expect(err).NotTo(HaveOccurred())
		Expect(os.WriteFile(filepath.Join(s.root, "scripts", name), data, 0o700)).To(Succeed())
	}
	for _, path := range []string{"stubbin/podman", "stubbin/podman-compose", "stubbin/go", "stubbin/venom", "stubbin/task", "k8s/minikube-deploy.sh"} {
		Expect(os.WriteFile(filepath.Join(s.root, path), []byte(stub), 0o700)).To(Succeed())
	}
	// Empty is unset to the scripts and the stub, whatever the caller exports.
	s.env = append(os.Environ(), "PATH="+bin+":"+os.Getenv("PATH"), "VXM_INTEGRATION_LOCK_DIR="+s.lockDir,
		"VXM_STUB_RECORD="+s.record, "VXM_INTEGRATION_LOCKED=", "VXM_CLEAN_LOCKED=", "VXM_FIPS=", "VXM_STUB_HOLD=",
		"VXM_INTEGRATION_LOCK_TIMEOUT=", "VXM_STUB_FAIL=", "VXM_STUB_SLEEP=", "VXM_STUB_BUILDINFO=")
	return s
}

// task is the stub task's path, clean-all.sh's argument.
func (s *sandbox) task() string { return filepath.Join(s.root, "stubbin", "task") }

// lock is the sandbox path of the lock named name (integration or k8s).
func (s *sandbox) lock(name string) string {
	return filepath.Join(s.lockDir, fmt.Sprintf("vx-muro-%s-%d.lock", name, os.Getuid()))
}

// waitHeld polls until another process holds the lock at path and has
// recorded its pid there, and returns that pid.
func waitHeld(path string) int {
	deadline := time.Now().Add(testenv.Patience)
	for time.Now().Before(deadline) {
		data, _ := os.ReadFile(path)
		pid, err := strconv.Atoi(strings.TrimSpace(string(data)))
		if err == nil && exec.Command("flock", "-n", path, "true").Run() != nil {
			return pid
		}
		time.Sleep(20 * time.Millisecond)
	}
	Fail(fmt.Sprintf("nothing took %s within %s", path, testenv.Patience))
	return 0
}

type run struct {
	cmd *exec.Cmd
	out string // combined output, a file so it can be read while the run is under way
}

// start starts scripts/<script> <args...> in the sandbox, in its own process
// group; extra is added to its environment. The group is killed when the spec
// ends, so a failed spec leaves no process behind.
func (s *sandbox) start(extra []string, script string, args ...string) *run {
	f, err := os.CreateTemp(s.root, "output-")
	Expect(err).NotTo(HaveOccurred())
	defer func() { _ = f.Close() }() // the child writes through its own descriptor; this one is never written
	r := &run{cmd: exec.Command("bash", append([]string{filepath.Join(s.root, "scripts", script)}, args...)...), out: f.Name()}
	r.cmd.Env = append(append([]string{}, s.env...), extra...)
	r.cmd.Stdout, r.cmd.Stderr = f, f
	r.cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	Expect(r.cmd.Start()).To(Succeed())
	DeferCleanup(func() {
		if err := syscall.Kill(-r.cmd.Process.Pid, syscall.SIGKILL); err != nil {
			Expect(err).To(MatchError(syscall.ESRCH), "killing the run's process group")
		}
		if r.cmd.ProcessState == nil {
			// Only reaps: the spec failed before wait, so the exit status is moot.
			_ = r.cmd.Wait()
		}
	})
	return r
}

// startHeld is start for a run whose stubs wait until release is called.
func (s *sandbox) startHeld(extra []string, script string, args ...string) (r *run, release func()) {
	hold, err := os.CreateTemp(s.root, "hold-")
	Expect(err).NotTo(HaveOccurred())
	Expect(hold.Close()).To(Succeed())
	r = s.start(append([]string{"VXM_STUB_HOLD=" + hold.Name()}, extra...), script, args...)
	return r, func() { Expect(os.Remove(hold.Name())).To(Succeed()) }
}

// waitStub waits until the stub name has started.
func (s *sandbox) waitStub(name string) {
	Eventually(func() string { return readFile(s.record) }).Should(ContainSubstring(name+" start"), "%s never started", name)
}

// waitQueued waits until r has said that it waits for the lock.
func (r *run) waitQueued() {
	Eventually(func() string { return readFile(r.out) }).Should(ContainSubstring("waiting up to"), "the run never waited for the lock")
}

// wait returns the exit code and combined output.
func (r *run) wait() (int, string) {
	err := r.cmd.Wait()
	if ee, ok := err.(*exec.ExitError); ok {
		return ee.ExitCode(), readFile(r.out)
	}
	Expect(err).NotTo(HaveOccurred())
	return 0, readFile(r.out)
}

func (s *sandbox) lines() []string {
	data, err := os.ReadFile(s.record)
	Expect(err).NotTo(HaveOccurred())
	return strings.Fields(strings.ReplaceAll(string(data), " ", "_"))
}

// serialized fails unless every "start" in the record is followed by its own
// "end" before the next "start".
func serialized(lines []string) {
	for i := 0; i < len(lines); i += 2 {
		name := strings.TrimSuffix(lines[i], "_start")
		ok := name != lines[i] && i+1 < len(lines) && lines[i+1] == name+"_end"
		Expect(ok).To(BeTrue(), "runs overlapped: %v", lines)
	}
}

func readFile(path string) string {
	data, _ := os.ReadFile(path)
	return string(data)
}

// plantForeignFile creates path as a file another user owns and anyone may
// write, so only the ownership check keeps a run from using it. Root gives it
// to nobody; anyone else to a subordinate ID through rootless podman, and
// where that does not work the spec is skipped.
func plantForeignFile(path string) error {
	if err := os.WriteFile(path, nil, 0o600); err != nil {
		return err
	}
	if err := os.Chmod(path, 0o666); err != nil {
		return err
	}
	if os.Getuid() == 0 {
		return os.Chown(path, 65534, 65534)
	}
	if out, err := exec.Command("podman", "unshare", "chown", "1:1", path).CombinedOutput(); err != nil {
		Skip(fmt.Sprintf("making another user's file needs root or rootless podman: podman unshare chown: %v: %s", err, out))
	}
	return nil
}

var lockName = map[string]string{"integration.sh": "integration", "integration-k8s.sh": "k8s"}

var _ = Describe("scripts/integration*.sh locking", func() {
	DescribeTable("concurrent runs serialize",
		func(script string) {
			s := newSandbox()
			first, release := s.startHeld(nil, script, "down", filepath.Join(s.root, "out"), "llm")
			waitHeld(s.lock(lockName[script]))
			second := s.start(nil, script, "down", filepath.Join(s.root, "out2"), "llm")
			second.waitQueued()
			release()
			code1, out1 := first.wait()
			code2, out2 := second.wait()
			Expect(code1).To(BeZero(), "first:\n%s", out1)
			Expect(code2).To(BeZero(), "second:\n%s", out2)
			Expect(out2).To(ContainSubstring(" run or task clean:all (pid "), "the waiting run did not say what may hold the lock")
			Expect(out2).To(ContainSubstring("holds " + s.lockDir))
			lines := s.lines()
			Expect(lines).To(HaveLen(4), "want two recorded runs")
			serialized(lines)
		},
		Entry("integration.sh", "integration.sh"),
		Entry("integration-k8s.sh", "integration-k8s.sh"),
	)

	It("releases the lock after a failure", func() {
		s := newSandbox()
		failing := s.start([]string{"VXM_STUB_FAIL=podman-compose"}, "integration.sh", "down", filepath.Join(s.root, "out"), "llm")
		code, out := failing.wait()
		Expect(code).NotTo(BeZero(), "the failing run exited 0:\n%s", out)
		next := s.start([]string{"VXM_INTEGRATION_LOCK_TIMEOUT=2"}, "integration.sh", "down", filepath.Join(s.root, "out"), "llm")
		code, out = next.wait()
		Expect(code).To(BeZero(), "the run after a failed one, want 0:\n%s", out)
		Expect(out).NotTo(ContainSubstring("waiting"))
	})

	// A run killed outright releases the lock although the child it started (the
	// stub, standing in for a daemon such as conmon) keeps running.
	It("releases the lock when the run is killed", func() {
		s := newSandbox()
		killed, _ := s.startHeld(nil, "integration.sh", "down", filepath.Join(s.root, "out"), "llm")
		pid := waitHeld(s.lock("integration"))
		s.waitStub("podman-compose")
		Expect(syscall.Kill(pid, syscall.SIGKILL)).To(Succeed())
		code, _ := killed.wait()
		Expect(code).NotTo(BeZero(), "the killed run exited 0")
		next := s.start([]string{"VXM_INTEGRATION_LOCK_TIMEOUT=2", "VXM_STUB_SLEEP=0"}, "integration.sh", "down", filepath.Join(s.root, "out"), "llm")
		code, out := next.wait()
		Expect(code).To(BeZero(), "the run after a killed one, want 0:\n%s", out)
		Expect(syscall.Kill(-killed.cmd.Process.Pid, syscall.SIGKILL)).To(Succeed(), "the killed run's child did not outlive it")
	})

	It("times out naming the holder", func() {
		s := newSandbox()
		holder, release := s.startHeld([]string{"VXM_STUB_SLEEP=0"}, "integration-k8s.sh", "down", filepath.Join(s.root, "out"), "llm")
		pid := waitHeld(s.lock("k8s"))
		waiter := s.start([]string{"VXM_INTEGRATION_LOCK_TIMEOUT=1"}, "integration-k8s.sh", "down", filepath.Join(s.root, "out"), "llm")
		code, out := waiter.wait()
		Expect(code).To(Equal(75), "want 75 naming the holder's pid %d and the timeout:\n%s", pid, out)
		Expect(out).To(ContainSubstring("gave up after 1s waiting for another integration:k8s run or task clean:all to release"))
		Expect(out).To(ContainSubstring(fmt.Sprintf("pid %d", pid)))
		release()
		code, out = holder.wait()
		Expect(code).To(BeZero(), "holder:\n%s", out)
	})

	// task integration's cycle runs down even when up fails, under the lock it
	// took for up: a down started meanwhile waits until the cycle's down is done.
	It("holds the lock through the cycle's down", func() {
		s := newSandbox()
		cycle, release := s.startHeld([]string{"VXM_STUB_FAIL=go"}, "integration.sh", "cycle", filepath.Join(s.root, "out"), "llm")
		waitHeld(s.lock("integration"))
		down := s.start(nil, "integration.sh", "down", filepath.Join(s.root, "out2"), "llm")
		down.waitQueued()
		release()
		code, out := cycle.wait()
		Expect(code).NotTo(BeZero(), "the cycle whose up failed exited 0:\n%s", out)
		code, out = down.wait()
		Expect(code).To(BeZero(), "down:\n%s", out)
		want := []string{"go_start", "go_end", "podman-compose_start", "podman-compose_end", "podman-compose_start", "podman-compose_end"}
		Expect(s.lines()).To(Equal(want), "the cycle's up and down, then the other down")
	})

	// A signal to the run's process group during up (Ctrl-C, a timeout's TERM,
	// a closed terminal's HUP): the cycle's exit trap runs down still under the
	// lock, so a waiting run starts only after it.
	DescribeTable("keeps the lock through down when the cycle is signalled",
		func(sig syscall.Signal) {
			// Inherited by the run's outer shell, which then survives the
			// signal with or without the script's own trap.
			if signal.Ignored(sig) {
				Skip(fmt.Sprintf("this test run ignores %v (nohup?), so it cannot show that the lock is shielded from it", sig))
			}
			s := newSandbox()
			cycle, release := s.startHeld(nil, "integration.sh", "cycle", filepath.Join(s.root, "out"), "llm")
			waitHeld(s.lock("integration"))
			s.waitStub("go")
			down := s.start(nil, "integration.sh", "down", filepath.Join(s.root, "out2"), "llm")
			down.waitQueued()
			Expect(syscall.Kill(-cycle.cmd.Process.Pid, sig)).To(Succeed())
			s.waitStub("podman-compose")
			release()
			code, out := cycle.wait()
			Expect(code).NotTo(BeZero(), "the signalled cycle exited 0:\n%s", out)
			code, out = down.wait()
			Expect(code).To(BeZero(), "down:\n%s", out)
			want := []string{"go_start", "podman-compose_start", "podman-compose_end", "podman-compose_start", "podman-compose_end"}
			Expect(s.lines()).To(Equal(want), "up interrupted, the cycle's down, then the other down")
		},
		Entry("INT", syscall.SIGINT),
		Entry("TERM", syscall.SIGTERM),
		Entry("HUP", syscall.SIGHUP),
	)

	// A locked command that itself exits 75 is not reported as a lock timeout.
	It("does not report a command's exit 75 as a timeout", func() {
		s := newSandbox()
		cmd := exec.Command("bash", "-c", `. "$1"; run_locked integration test bash -c 'exit 75'`, "bash", filepath.Join(s.root, "scripts/integration-lock.sh"))
		cmd.Env = s.env
		out, err := cmd.CombinedOutput()
		ee, ok := err.(*exec.ExitError)
		Expect(ok).To(BeTrue(), "err %v, want exit 75:\n%s", err, out)
		Expect(ee.ExitCode()).To(Equal(75))
		Expect(string(out)).NotTo(ContainSubstring("gave up"))
	})

	// The lock path is refused when it is a symlink, not a regular file or
	// another user's: a name another user created in /tmp must not redirect or
	// block the run.
	DescribeTable("an unsafe lock path is refused",
		func(plant func(path string) error) {
			s := newSandbox()
			Expect(plant(s.lock("integration"))).To(Succeed())
			code, out := s.start(nil, "integration.sh", "down", filepath.Join(s.root, "out"), "llm").wait()
			Expect(code).NotTo(BeZero(), "want a refusal naming the lock file and who can remove it:\n%s", out)
			Expect(out).To(ContainSubstring("refusing lock file"))
			Expect(out).To(ContainSubstring("its owner (ls -l shows who) or root"))
			_, err := os.Stat(s.record)
			Expect(err).To(HaveOccurred(), "the run went ahead: %s", readFile(s.record))
			_, err = os.Lstat(filepath.Join(s.lockDir, "target"))
			Expect(err).To(HaveOccurred(), "the symlink's target was created")
		},
		Entry("symlink", func(path string) error { return os.Symlink(filepath.Join(filepath.Dir(path), "target"), path) }),
		Entry("directory", func(path string) error { return os.Mkdir(path, 0o700) }),
		Entry("fifo", func(path string) error { return syscall.Mkfifo(path, 0o600) }),
		Entry("another user's file", plantForeignFile),
	)

	// A misspelled MODE must not run in human mode, nor wait for the lock
	// first.
	DescribeTable("an unknown MODE is refused before the lock is taken",
		func(script string) {
			s := newSandbox()
			code, out := s.start(nil, script, "down", filepath.Join(s.root, "out"), "lm").wait()
			Expect(code).To(Equal(2), out)
			Expect(out).To(ContainSubstring("unknown mode 'lm' (want human or llm)"))
			Expect(s.record).NotTo(BeAnExistingFile(), "the run went ahead: %s", readFile(s.record))
			Expect(s.lock(lockName[script])).NotTo(BeAnExistingFile(), "the lock was taken")
		},
		Entry("integration.sh", "integration.sh"),
		Entry("integration-k8s.sh", "integration-k8s.sh"),
	)

	// up refuses a binary that is not the static build of its leg: a leg must
	// not test the other crypto build. The build info is as go version -m
	// prints it, the module with its snapshot hash.
	const (
		static   = `\tbuild\tCGO_ENABLED=0\n`
		dynamic  = `\tbuild\tCGO_ENABLED=1\n`
		fipsPin  = `\tbuild\tGOFIPS140=v1.26.0-cd900eea\n`
		fipsElse = `\tbuild\tGOFIPS140=v1.0.0-c2097c7c\n`
	)
	DescribeTable("integration.sh up takes only the static binary of its leg",
		func(fips, buildInfo, refusal string) {
			s := newSandbox()
			Expect(os.MkdirAll(filepath.Join(s.root, "bin"), 0o700)).To(Succeed())
			Expect(os.WriteFile(filepath.Join(s.root, "bin/vx-muro"), nil, 0o700)).To(Succeed())
			code, out := s.start([]string{"VXM_FIPS=" + fips, "VXM_FIPS_MODULE=v1.26.0", "VXM_STUB_BUILDINFO=" + buildInfo, "VXM_STUB_SLEEP=0"},
				"integration.sh", "up", filepath.Join(s.root, "out"), "llm").wait()
			if refusal == "" {
				Expect(code).To(BeZero(), out)
				Expect(readFile(s.record)).To(ContainSubstring("podman-compose start"), "the stack was not started")
				return
			}
			Expect(code).To(Equal(1), out)
			Expect(out).To(ContainSubstring(refusal))
			Expect(s.record).NotTo(BeAnExistingFile(), "up went on: %s", readFile(s.record))
		},
		Entry("standard leg, standard build", "0", static, ""),
		Entry("standard leg, FIPS build", "0", static+fipsPin, "is a FIPS-module build (v1.26.0-cd900eea)"),
		Entry("standard leg, not static", "0", dynamic, "is not a static (CGO_ENABLED=0) build"),
		Entry("FIPS leg, the pinned module", "1", static+fipsPin, ""),
		Entry("FIPS leg, standard build", "1", static, "is built against FIPS module 'none', not v1.26.0"),
		Entry("FIPS leg, another module", "1", static+fipsElse, "is built against FIPS module 'v1.0.0-c2097c7c', not v1.26.0"),
		Entry("FIPS leg, not static", "1", dynamic+fipsPin, "is not a static (CGO_ENABLED=0) build"),
		Entry("neither leg", "2", static, "VXM_FIPS must be 0 or 1, not '2'"),
	)

	// In llm mode a failed suite whose output is empty does not stop the run:
	// every suite still runs and the run fails, whatever saving the pod logs
	// afterwards (the cluster test's) returns.
	DescribeTable("continues after a silent failure",
		func(script, suiteDir string) {
			s := newSandbox()
			suites := filepath.Join(s.root, suiteDir)
			Expect(os.MkdirAll(filepath.Join(suites, "bin"), 0o700)).To(Succeed())
			// integration-k8s.sh puts the suites' bin first on PATH.
			Expect(os.WriteFile(filepath.Join(suites, "bin/kubectl"), []byte("#!/bin/sh\necho pod/stub\n"), 0o700)).To(Succeed())
			for _, name := range []string{"01-a.venom.yml", "02-b.venom.yml"} {
				Expect(os.WriteFile(filepath.Join(suites, name), nil, 0o600)).To(Succeed())
			}
			code, out := s.start([]string{"VXM_STUB_FAIL=venom", "VXM_STUB_SLEEP=0"}, script, "run", filepath.Join(s.root, "out"), "llm").wait()
			Expect(code).NotTo(BeZero(), "want non-zero with both suites reported failed:\n%s", out)
			Expect(strings.Count(out, "FAILED suite")).To(Equal(2), "output:\n%s", out)
			Expect(strings.Count(readFile(s.record), "venom start")).To(Equal(2), "venom runs")
		},
		Entry("integration.sh", "integration.sh", "test/integration/suites"),
		Entry("integration-k8s.sh", "integration-k8s.sh", "test/integration/k8s"),
	)

	// clean-all.sh runs task clean and removes .tools and the images both kinds
	// of run use, so it waits for both locks, integration first, and cleans and
	// removes nothing until then.
	DescribeTable("clean-all.sh waits for a run",
		func(script, name string) {
			s := newSandbox()
			tool := filepath.Join(s.root, ".tools", "tool")
			Expect(os.MkdirAll(filepath.Dir(tool), 0o700)).To(Succeed())
			Expect(os.WriteFile(tool, nil, 0o600)).To(Succeed())
			holder, release := s.startHeld([]string{"VXM_STUB_SLEEP=0"}, script, "down", filepath.Join(s.root, "out"), "llm")
			waitHeld(s.lock(name))
			// The holder has made its one stub call, so any other is clean-all's.
			Eventually(func() string { return readFile(s.record) }).Should(ContainSubstring(" start"))
			held := readFile(s.record)

			code, out := s.start([]string{"VXM_INTEGRATION_LOCK_TIMEOUT=1", "VXM_STUB_SLEEP=0"}, "clean-all.sh", s.task()).wait()
			Expect(code).To(Equal(75), out)
			Expect(out).To(ContainSubstring("gave up after 1s"))
			Expect(out).To(ContainSubstring("holds " + s.lock(name)))
			Expect(readFile(s.record)).To(Equal(held), "clean-all cleaned or removed an image")
			Expect(tool).To(BeAnExistingFile())

			clean := s.start([]string{"VXM_STUB_SLEEP=0"}, "clean-all.sh", s.task())
			clean.waitQueued()
			Expect(readFile(s.record)).To(Equal(held), "clean-all cleaned or removed an image")
			Expect(tool).To(BeAnExistingFile())
			// integration before k8s: waiting for k8s, it already holds integration.
			if name == "k8s" {
				waitHeld(s.lock("integration"))
			} else {
				Expect(s.lock("k8s")).NotTo(BeAnExistingFile(), "the k8s lock was taken first")
			}
			release()
			code, out = holder.wait()
			Expect(code).To(BeZero(), "holder:\n%s", out)
			code, out = clean.wait()
			Expect(code).To(BeZero(), "clean-all:\n%s", out)
			Expect(tool).NotTo(BeAnExistingFile())
			lines := s.lines()
			serialized(lines)
			// The holder's call, task clean, then one rmi for each of the seven images.
			Expect(lines).To(HaveLen(18))
			Expect(lines[2:4]).To(Equal([]string{"task_start", "task_end"}), "clean runs before the images go")
		},
		Entry("integration.sh", "integration.sh", "integration"),
		Entry("integration-k8s.sh", "integration-k8s.sh", "k8s"),
	)

	It("clean-all.sh fails, removing nothing more, when task clean fails", func() {
		s := newSandbox()
		tool := filepath.Join(s.root, ".tools", "tool")
		Expect(os.MkdirAll(filepath.Dir(tool), 0o700)).To(Succeed())
		Expect(os.WriteFile(tool, nil, 0o600)).To(Succeed())
		code, out := s.start([]string{"VXM_STUB_FAIL=task", "VXM_STUB_SLEEP=0"}, "clean-all.sh", s.task()).wait()
		Expect(code).NotTo(BeZero(), out)
		Expect(s.lines()).To(Equal([]string{"task_start", "task_end"}), "an image was removed")
		Expect(tool).To(BeAnExistingFile())
	})

	// Ctrl-C while a run waits for the lock aborts it: it exits non-zero and its
	// command never runs, not even once the holder releases the lock.
	It("aborts when interrupted while waiting", func() {
		s := newSandbox()
		holder, release := s.startHeld([]string{"VXM_STUB_SLEEP=0"}, "integration.sh", "down", filepath.Join(s.root, "out"), "llm")
		waitHeld(s.lock("integration"))
		waiter := s.start([]string{"VXM_STUB_SLEEP=0"}, "integration.sh", "down", filepath.Join(s.root, "out2"), "llm")
		waiter.waitQueued()
		Expect(syscall.Kill(-waiter.cmd.Process.Pid, syscall.SIGINT)).To(Succeed())
		code, out := waiter.wait()
		Expect(code).NotTo(BeZero(), "the interrupted waiter exited 0:\n%s", out)
		release()
		code, out = holder.wait()
		Expect(code).To(BeZero(), "holder:\n%s", out)
		Expect(s.lines()).To(Equal([]string{"podman-compose_start", "podman-compose_end"}), "only the holder's down")
	})
})
