// Package comparectl tests scripts/compare.sh's and scripts/compare-ctl.sh's
// guarantees: the machine-wide locks, the 10,000-host gate, a paused run
// starting nothing, a host missing a tool the run needs, and the control
// script's driver, pause and refusals. The scripts run for real, but never
// against the machine: the suite puts a stub podman on PATH and points both
// machine-wide locks into a temporary directory.
package comparectl

import (
	"bytes"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

func repo() string {
	root, err := filepath.Abs("../..")
	Expect(err).NotTo(HaveOccurred())
	return root
}

// run runs a script with env added and returns its exit code and output.
func run(env []string, name string, args ...string) (int, string) {
	cmd := exec.Command("bash", append([]string{filepath.Join(repo(), "scripts", name)}, args...)...)
	cmd.Env = append(os.Environ(), env...)
	var out bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &out
	// A session of its own: stopDriver kills a driver's whole session, which
	// for a driver run in the foreground must not be the suite's.
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	err := cmd.Run()
	code := 0
	if ee, ok := err.(*exec.ExitError); ok {
		code = ee.ExitCode()
	} else {
		Expect(err).NotTo(HaveOccurred())
	}
	return code, out.String()
}

// compareArgs are scripts/compare.sh's arguments for run in out.
func compareArgs(out, runName, scenarios, data string) []string {
	return []string{out, runName, "human", scenarios, "vx-muro", "5m", "30s", "24576", "0-1", "2-3", data}
}

// holdLock holds a flock(1) lock on path until release is called or the
// spec ends. flock -o keeps the lock in flock itself, not its child, so
// killing it releases the lock.
func holdLock(path string) (release func()) {
	cmd := exec.Command("flock", "-o", path, "sleep", "600")
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true} // its own group: release kills flock and its sleep
	Expect(cmd.Start()).To(Succeed())
	release = func() { _ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL); _ = cmd.Wait() }
	DeferCleanup(release)
	Eventually(func() error { return exec.Command("flock", "-n", path, "true").Run() }).WithPolling(20*time.Millisecond).
		Should(HaveOccurred(), "the lock was not taken")
	return release
}

// statErr reports whether path exists yet, for Eventually.
func statErr(path string) func() error {
	return func() error { _, err := os.Stat(path); return err }
}

// planted makes path something a lock or owner file must never be: a symlink
// (to the returned victim, which holds "precious") or a directory.
func planted(path, what string) (victim string) {
	victim = filepath.Join(filepath.Dir(path), "victim")
	Expect(os.WriteFile(victim, []byte("precious\n"), 0o644)).To(Succeed())
	switch what {
	case "symlink":
		Expect(os.Symlink(victim, path)).To(Succeed())
	case "directory":
		Expect(os.Mkdir(path, 0o755)).To(Succeed())
	default:
		Fail("unknown kind " + what)
	}
	return victim
}

// foreignFile is a regular file that is not this user's.
func foreignFile(dir string) string {
	if os.Getuid() != 0 {
		return "/etc/hosts" // root's
	}
	p := filepath.Join(dir, "foreign")
	Expect(os.WriteFile(p, nil, 0o666)).To(Succeed())
	Expect(os.Chown(p, 65534, 65534)).To(Succeed())
	return p
}

// pausedArgs are compare.sh's arguments for a paused run in dir, which
// ends right after taking the machine's lock.
func pausedArgs(dir string) []string {
	out := filepath.Join(dir, "out")
	Expect(os.MkdirAll(filepath.Join(out, runName, "ctl"), 0o755)).To(Succeed())
	Expect(os.WriteFile(filepath.Join(out, runName, "ctl", "paused"), nil, 0o644)).To(Succeed())
	return compareArgs(out, runName, "c:40:1", filepath.Join(dir, "data"))
}

// lockAwaited reports whether a process is blocked on path's flock(1) lock
// (/proc/locks marks a waiter "->" and names the file by inode).
func lockAwaited(path string) bool {
	info, err := os.Stat(path)
	Expect(err).NotTo(HaveOccurred())
	locks, err := os.ReadFile("/proc/locks")
	Expect(err).NotTo(HaveOccurred())
	inode := fmt.Sprintf(":%d ", info.Sys().(*syscall.Stat_t).Ino)
	for _, l := range strings.Split(string(locks), "\n") {
		if strings.Contains(l, "-> FLOCK") && strings.Contains(l, inode) {
			return true
		}
	}
	return false
}

// pastMomentaryHolder runs script while another process holds lock, releases
// it once the script is blocked on it, and returns how the script ended. A
// script that ends instead of waiting fails the spec.
func pastMomentaryHolder(lock string, script func() (int, string)) (int, string) {
	release := holdLock(lock)
	var code int
	var out string
	done := make(chan struct{})
	go func() {
		defer GinkgoRecover()
		defer close(done)
		code, out = script()
	}()
	Eventually(func() bool {
		select {
		case <-done:
			StopTrying(fmt.Sprintf("ended without waiting for the lock: exit %d: %s", code, out)).Now()
		default:
		}
		return lockAwaited(lock)
	}).WithPolling(10*time.Millisecond).Should(BeTrue(), "never waited for the lock")
	release()
	Eventually(done).Should(BeClosed())
	return code, out
}

// spyDate puts a `date` on PATH (env) that appends what file holds, or
// "nothing", to seen on each call: the scripts call it as they log a line.
func spyDate(dir, file string) (env, seen string) {
	bin := filepath.Join(dir, "datebin")
	Expect(os.MkdirAll(bin, 0o755)).To(Succeed())
	date, err := exec.LookPath("date")
	Expect(err).NotTo(HaveOccurred())
	seen = filepath.Join(dir, "seen")
	Expect(os.WriteFile(filepath.Join(bin, "date"), []byte(`#!/bin/sh
{ cat "`+file+`" 2>/dev/null || echo nothing; } >>"`+seen+`"
exec `+date+` "$@"
`), 0o755)).To(Succeed())
	return "PATH=" + bin + ":" + os.Getenv("PATH"), seen
}

// watchWrites watches dir and returns how each name in it has been written
// since: syscall.IN_MOVED_TO alone for a file only ever renamed into place,
// which a reader can never find empty or half written.
func watchWrites(dir string) func() map[string]uint32 {
	fd, err := syscall.InotifyInit1(syscall.IN_NONBLOCK | syscall.IN_CLOEXEC)
	Expect(err).NotTo(HaveOccurred())
	DeferCleanup(func() { Expect(syscall.Close(fd)).To(Succeed()) })
	_, err = syscall.InotifyAddWatch(fd, dir, syscall.IN_CREATE|syscall.IN_MODIFY|syscall.IN_MOVED_TO)
	Expect(err).NotTo(HaveOccurred())
	return func() map[string]uint32 {
		got := map[string]uint32{}
		buf := make([]byte, 1<<16)
		for {
			n, err := syscall.Read(fd, buf)
			if errors.Is(err, syscall.EAGAIN) {
				return got
			}
			Expect(err).NotTo(HaveOccurred())
			// struct inotify_event: wd, mask, cookie, len, then len bytes of
			// NUL-padded name.
			for b := buf[:n]; len(b) >= syscall.SizeofInotifyEvent; {
				mask := binary.NativeEndian.Uint32(b[4:])
				end := syscall.SizeofInotifyEvent + int(binary.NativeEndian.Uint32(b[12:]))
				got[strings.TrimRight(string(b[syscall.SizeofInotifyEvent:end]), "\x00")] |= mask
				b = b[end:]
			}
		}
	}
}

// ctlEnv points compare-ctl.sh at a test directory, a test lock and stub
// phases (each a short sleep).
func ctlEnv(dir string) []string {
	stub := "sleep 30"
	return []string{
		"VXMC_CTL_OUT=" + filepath.Join(dir, "out"), "VXMC_CTL_LOCK=" + filepath.Join(dir, "dlock"),
		"VXMC_CTL_CONTAINERS=", "VXMC_CTL_PHASES=" + stub + ";" + stub + ";" + stub,
		"VXMC_CTL_SCENARIOS=" + rigScenarios, "VXMC_CTL_BACKENDS=vx-muro",
	}
}

// liveDriver starts what status takes for the run's driver (what the driver
// waits for is read only while one lives), a shell so named which ends when
// its input closes, records it in ctl and returns its pid.
func liveDriver(ctl string) string {
	driver := exec.Command("bash", "-c", "read -r || :", "compare-ctl.sh")
	input, err := driver.StdinPipe()
	Expect(err).NotTo(HaveOccurred())
	Expect(driver.Start()).To(Succeed())
	DeferCleanup(func() {
		Expect(input.Close()).To(Succeed())
		Expect(driver.Wait()).To(Succeed())
	})
	pid := strconv.Itoa(driver.Process.Pid)
	Expect(os.WriteFile(filepath.Join(ctl, "driver.pid"), []byte(pid+"\n"), 0o644)).To(Succeed())
	return pid
}

// liveCompare starts what the control script takes for the run's compare.sh (a
// process whose argument 1 ends in scripts/compare.sh and argument 3 is the
// run), which ends when its input closes.
func liveCompare(dir string) {
	fake := filepath.Join(dir, "scripts", "compare.sh")
	Expect(os.MkdirAll(filepath.Dir(fake), 0o755)).To(Succeed())
	Expect(os.WriteFile(fake, []byte("read -r || :\n"), 0o755)).To(Succeed())
	cmd := exec.Command("bash", fake, filepath.Join(dir, "out"), runName)
	input, err := cmd.StdinPipe()
	Expect(err).NotTo(HaveOccurred())
	Expect(cmd.Start()).To(Succeed())
	DeferCleanup(func() {
		Expect(input.Close()).To(Succeed())
		Expect(cmd.Wait()).To(Succeed())
	})
}

// runName is the specs' run: compare-ctl.sh finds a run's processes by its
// name across the machine, so a suite running beside this one (another
// worktree) must not share it.
var runName = fmt.Sprintf("r%d", os.Getpid())

// rigScenarios are the test runs' phases' scenarios (small, large,
// ceilings), one unit each with the one backend; rigUnits their units.
const rigScenarios = "c:40:1;c:10000:1;rate:10000"

var rigUnits = map[string]string{"small": "c-h40/vx-muro/r1", "large": "c-h10000/vx-muro/r1", "ceilings": "rate-c-h10000/vx-muro/r1"}

// stopDriver kills a test driver and everything it started: resume starts
// it in a session of its own (setsid), so the whole session goes.
func stopDriver(dir, runName string) {
	// resume returns before the new driver has written its pid: give it a
	// moment.
	var b []byte
	var err error
	for range 60 {
		if b, err = os.ReadFile(filepath.Join(dir, "out", runName, "ctl", "driver.pid")); err == nil {
			break
		}
		time.Sleep(50 * time.Millisecond)
	}
	if err != nil {
		return
	}
	out, err := exec.Command("ps", "-o", "sid=", "-p", strings.TrimSpace(string(b))).Output()
	sid := strings.TrimSpace(string(out))
	if err != nil || sid == "" {
		return
	}
	_ = exec.Command("pkill", "-KILL", "-s", sid).Run()
	// A killed process may still finish a write, into a directory about to be
	// removed. A zombie is gone, though nothing may ever reap it here.
	Eventually(func() string {
		states, _ := exec.Command("ps", "-o", "stat=", "-s", sid).Output()
		return string(states)
	}).WithPolling(20*time.Millisecond).ShouldNot(MatchRegexp(`(?m)^[^Z\s]`), "session %s outlives its kill", sid)
}

// readFile is path's text, empty when it cannot be read.
func readFile(path string) string {
	b, _ := os.ReadFile(path)
	return string(b)
}

// driverRig is a run whose three phases are stub scripts that append their
// name to order.log and then do what their control file says.
type driverRig struct {
	dir, ctl string
	env      []string
}

func newDriverRig() *driverRig {
	dir := GinkgoT().TempDir()
	r := &driverRig{dir: dir, ctl: filepath.Join(dir, "out", runName, "ctl")}
	var cmds []string
	for _, name := range []string{"small", "large", "ceilings"} {
		// A phase waits while its .hold file exists (and fails after 10
		// minutes, so as not to outlive a suite that died), ends 143 if the
		// run was paused meanwhile (as a stopped compare.sh does),
		// otherwise with its .exit code once, or its .fail code every time,
		// before any unit (as a compare.sh whose setup fails does); with
		// .unitfail it records its unit failed and ends 1 (as compare.sh's
		// summary does after a failed unit); otherwise it finishes its unit
		// and ends 0.
		script := filepath.Join(dir, name+".sh")
		unit := filepath.Join(dir, "out", runName, rigUnits[name])
		body := `#!/bin/bash
echo ` + name + ` >>"` + filepath.Join(dir, "order.log") + `"
while [ -e "` + filepath.Join(dir, name+".hold") + `" ]; do
	[ "$SECONDS" -lt 600 ] || { echo "` + name + `: still held after 600 s" >&2; exit 1; }
	sleep 0.05
done
[ ! -e "` + filepath.Join(r.ctl, "paused") + `" ] || exit 143
if [ -e "` + filepath.Join(dir, name+".exit") + `" ]; then
	code=$(cat "` + filepath.Join(dir, name+".exit") + `"); rm "` + filepath.Join(dir, name+".exit") + `"; exit "$code"
fi
[ ! -e "` + filepath.Join(dir, name+".fail") + `" ] || exit "$(cat "` + filepath.Join(dir, name+".fail") + `")"
mkdir -p "` + unit + `"
if [ -e "` + filepath.Join(dir, name+".unitfail") + `" ]; then echo "exit 1" >"` + unit + `/failed"; exit 1; fi
touch "` + unit + `/done"
`
		Expect(os.WriteFile(script, []byte(body), 0o755)).To(Succeed())
		cmds = append(cmds, "bash "+script)
	}
	r.env = []string{
		"VXMC_CTL_OUT=" + filepath.Join(dir, "out"), "VXMC_CTL_LOCK=" + filepath.Join(dir, "dlock"),
		"VXMC_COMPARE_LOCK=" + filepath.Join(dir, "lock"), "VXMC_CTL_CONTAINERS=", "VXMC_CTL_POLL=0.2",
		"VXMC_CTL_PHASES=" + strings.Join(cmds, ";"),
		"VXMC_CTL_SCENARIOS=" + rigScenarios, "VXMC_CTL_BACKENDS=vx-muro", "VXMC_CTL_BACKOFF=1 1 1",
	}
	DeferCleanup(func() { stopDriver(dir, runName) })
	return r
}

func (r *driverRig) set(name, what, value string) {
	Expect(os.WriteFile(filepath.Join(r.dir, name+"."+what), []byte(value), 0o644)).To(Succeed())
}

// release lets the phase name, held by its .hold file, go on.
func (r *driverRig) release(name string) {
	Expect(os.Remove(filepath.Join(r.dir, name+".hold"))).To(Succeed())
}

func (r *driverRig) ctlCmd(args ...string) (int, string) {
	return run(r.env, "compare-ctl.sh", args...)
}

func (r *driverRig) order() string {
	b, _ := os.ReadFile(filepath.Join(r.dir, "order.log"))
	return strings.Join(strings.Fields(string(b)), ",")
}

func (r *driverRig) log() string {
	b, _ := os.ReadFile(filepath.Join(r.ctl, "driver.log"))
	return string(b)
}

// stateLine is the first line of `compare-ctl.sh status`, the run's state.
func (r *driverRig) stateLine() string {
	_, out := r.ctlCmd("status", runName)
	line, _, _ := strings.Cut(out, "\n")
	return line
}

func (r *driverRig) phase() string {
	b, _ := os.ReadFile(filepath.Join(r.ctl, "phase"))
	return strings.TrimSpace(string(b))
}

// waitFor polls cond until it holds.
func (r *driverRig) waitFor(what string, cond func() bool) {
	Eventually(cond).WithPolling(50*time.Millisecond).Should(BeTrue(), func() string {
		return fmt.Sprintf("timed out waiting for %s; order %q, phase %q, log:\n%s", what, r.order(), r.phase(), r.log())
	})
}

// go10k starts the run's driver and expects the command to succeed.
func (r *driverRig) go10k() {
	code, out := r.ctlCmd("go10k", runName)
	Expect(code).To(BeZero(), "go10k: %q", out)
}

// brokenTask is the environment for a `task` that fails (a broken
// Taskfile), with the phases' scenarios to be read from it.
func brokenTask(dir string) []string {
	bin := filepath.Join(dir, "bin")
	Expect(os.MkdirAll(bin, 0o755)).To(Succeed())
	Expect(os.WriteFile(filepath.Join(bin, "task"), []byte("#!/bin/sh\necho broken Taskfile >&2\nexit 1\n"), 0o755)).To(Succeed())
	return []string{"VXMC_CTL_SCENARIOS=", "PATH=" + bin + ":" + os.Getenv("PATH")}
}

// keyRun writes the run with versions.json made from `compare-ctl.sh key`
// (edited by change) and finished units.
func keyRun(env []string, dir string, change func(map[string]any), units ...string) {
	// stdout only: on a cold module cache, go list's "go: downloading" lines
	// go to stderr and are not part of the JSON.
	cmd := exec.Command("bash", filepath.Join(repo(), "scripts", "compare-ctl.sh"), "key", runName)
	cmd.Env = append(os.Environ(), env...)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	Expect(err).NotTo(HaveOccurred(), "key: stderr %q", stderr.String())
	var k map[string]string
	Expect(json.Unmarshal(out, &k)).To(Succeed(), "key output %q", out)
	v := map[string]any{
		"common":         map[string]any{"harness": k["harness"], "go": k["go"], "podman": k["podman"], "kernel": k["kernel"], "cpu": k["cpu"], "memory": k["memory"]},
		"vx-muro":        map[string]any{"source": k["vx_muro_source"], "image": k["vx_muro_image"]},
		"vx-muro-queued": map[string]any{"source": k["vx_muro_source"], "image": k["vx_muro_image"]},
		"openvoxdb":      map[string]any{"openvoxdb": "x", "openvoxdb_image": k["openvoxdb_image"], "postgres_image": k["postgres_image"]},
	}
	change(v)
	b, _ := json.Marshal(v)
	runDir := filepath.Join(dir, "out", runName)
	Expect(os.MkdirAll(runDir, 0o755)).To(Succeed())
	Expect(os.WriteFile(filepath.Join(runDir, "versions.json"), b, 0o644)).To(Succeed())
	for _, u := range units {
		Expect(os.MkdirAll(filepath.Join(runDir, u), 0o755)).To(Succeed())
		Expect(os.WriteFile(filepath.Join(runDir, u, "done"), nil, 0o644)).To(Succeed())
	}
}

// fakeImages returns the env under which the stub podman takes an image's
// ID from <dir>/<role> (vx-muro, openvoxdb or postgres), and a setter for it.
func fakeImages(dir string) (env []string, setID func(role, id string)) {
	setID = func(role, id string) {
		Expect(os.WriteFile(filepath.Join(dir, role), []byte(id+"\n"), 0o644)).To(Succeed())
	}
	return []string{"FAKE_IMAGE_IDS=" + dir}, setID
}

// pathWithout returns the env of a PATH that finds every command this one
// does except the named ones: a directory of links to each, first on PATH
// first, as a host without those tools installed.
func pathWithout(dir string, hidden ...string) []string {
	bin := filepath.Join(dir, "pathbin")
	Expect(os.MkdirAll(bin, 0o755)).To(Succeed())
	for _, d := range filepath.SplitList(os.Getenv("PATH")) {
		entries, err := os.ReadDir(d)
		if err != nil {
			continue // a PATH entry that does not exist finds nothing
		}
		for _, e := range entries {
			link := filepath.Join(bin, e.Name())
			if slices.Contains(hidden, e.Name()) {
				continue
			}
			if _, err := os.Lstat(link); err == nil {
				continue // an earlier PATH entry has it
			}
			Expect(os.Symlink(filepath.Join(d, e.Name()), link)).To(Succeed())
		}
	}
	return []string{"PATH=" + bin}
}

// statusFlags is what status passes the estimator for a run recorded as
// versions (none when empty): a stub in place of the built one, which is
// newer than its sources and so not rebuilt. With scenarios, a stub task
// gives them as compare:ceilings'.
func statusFlags(versions, scenarios string, env ...string) string {
	return statusFlagsIn(GinkgoT().TempDir(), versions, scenarios, env...)
}

// statusFlagsIn is statusFlags for a run in dir's out directory, which the
// spec can have put files into.
func statusFlagsIn(dir, versions, scenarios string, env ...string) string {
	out := filepath.Join(dir, "out")
	Expect(os.MkdirAll(filepath.Join(out, runName), 0o755)).To(Succeed())
	Expect(os.MkdirAll(filepath.Join(out, ".bin"), 0o755)).To(Succeed())
	Expect(os.WriteFile(filepath.Join(out, ".bin", "compareeta"), []byte("#!/bin/sh\necho \"eta $*\"\n"), 0o755)).To(Succeed())
	if versions != "" {
		Expect(os.WriteFile(filepath.Join(out, runName, "versions.json"), []byte(versions), 0o644)).To(Succeed())
	}
	if scenarios != "" {
		env = append(env, stubTask(dir, "c:40:1", scenarios))
	}
	code, log := run(append(ctlEnv(dir), env...), "compare-ctl.sh", "status", runName)
	Expect(code).To(BeZero(), "status:\n%s", log)
	return log
}

// dryLine is what `task --dry --verbose` prints for a task running
// compare.sh on scenarios.
func dryLine(scenarios string) string {
	return `task: [compare:run] bash "/repo/scripts/compare.sh" ".test-output/compare" "x" "human" "` + scenarios +
		`" "vx-muro" "5m" "30s" "24576" "" "" ".test-output/compare-data"`
}

// stubTask puts a `task` on PATH (the returned env) whose --dry gives the
// scenarios of compare:matrix and compare:ceilings, and which otherwise
// appends its arguments after `-x -d <repo>` to <dir>/task.log.
func stubTask(dir, matrix, ceilings string) string {
	bin := filepath.Join(dir, "taskbin")
	Expect(os.MkdirAll(bin, 0o755)).To(Succeed())
	Expect(os.WriteFile(filepath.Join(bin, "task"), []byte(`#!/bin/bash
case " $* " in
*" --dry "*" compare:matrix "*) echo '`+dryLine(matrix)+`' >&2 ;;
*" --dry "*" compare:ceilings "*) echo '`+dryLine(ceilings)+`' >&2 ;;
*) shift 3; IFS='|'; echo "$*" >>"`+filepath.Join(dir, "task.log")+`" ;;
esac
`), 0o755)).To(Succeed())
	return "PATH=" + bin + ":" + os.Getenv("PATH")
}

var _ = Describe("scripts/compare.sh", func() {
	DescribeTable("refuses ten thousand hosts ungated",
		func(sc string) {
			dir := GinkgoT().TempDir()
			env := []string{"VXMC_COMPARE_LOCK=" + filepath.Join(dir, "lock")}
			code, out := run(env, "compare.sh", compareArgs(filepath.Join(dir, "out"), runName, sc, filepath.Join(dir, "data"))...)
			Expect(code).To(Equal(2), "%s: %q; want 2 naming task compare:10k", sc, out)
			Expect(out).To(ContainSubstring("task compare:10k RUN=" + runName))
			Expect(filepath.Join(dir, "out")).NotTo(BeADirectory(), "a refused run created its output directory")
		},
		Entry("b:10000:1", "b:10000:1"),
		Entry("rate:10000", "rate:10000"),
		Entry("c:40:1 size:20000", "c:40:1 size:20000"),
	)

	It("refuses while another runs", func() {
		dir := GinkgoT().TempDir()
		lock := filepath.Join(dir, "lock")
		Expect(os.WriteFile(lock+".owner", []byte("pid 42, run other\n"), 0o644)).To(Succeed())
		holdLock(lock)
		code, out := run([]string{"VXMC_COMPARE_LOCK=" + lock}, "compare.sh",
			compareArgs(filepath.Join(dir, "out"), runName, "c:40:1", filepath.Join(dir, "data"))...)
		Expect(code).To(Equal(75), "%q; want 75 naming the other run", out)
		Expect(out).To(ContainSubstring("another compare run is active (pid 42, run other)"))
		Expect(filepath.Join(dir, "out")).NotTo(BeADirectory(), "a refused run created its output directory")
	})

	// The driver's probes of the lock hold it for a moment; a run starting
	// then must not give up.
	It("starts despite a momentary holder of the run lock", func() {
		dir := GinkgoT().TempDir()
		lock := filepath.Join(dir, "lock")
		args := pausedArgs(dir)
		code, log := pastMomentaryHolder(lock, func() (int, string) {
			return run([]string{"VXMC_COMPARE_LOCK=" + lock}, "compare.sh", args...)
		})
		Expect(code).To(BeZero(), "%q", log)
		Expect(log).To(ContainSubstring("is paused"))
	})

	// The holder writes its name just after it takes the lock: until then the
	// refusal names the lock.
	It("names the lock while its holder has not named itself", func() {
		dir := GinkgoT().TempDir()
		lock := filepath.Join(dir, "lock")
		Expect(os.WriteFile(lock+".owner", nil, 0o644)).To(Succeed())
		holdLock(lock)
		code, out := run([]string{"VXMC_COMPARE_LOCK=" + lock}, "compare.sh",
			compareArgs(filepath.Join(dir, "out"), runName, "c:40:1", filepath.Join(dir, "data"))...)
		Expect(code).To(Equal(75), "%q", out)
		Expect(out).To(ContainSubstring("another compare run is active (lock " + lock + ")"))
	})

	// A paused run starts nothing: a pause that lands while compare.sh starts
	// (after the driver checked) takes effect before any build or unit.
	It("starts nothing when paused", func() {
		dir := GinkgoT().TempDir()
		out := filepath.Join(dir, "out")
		Expect(os.MkdirAll(filepath.Join(out, runName, "ctl"), 0o755)).To(Succeed())
		Expect(os.WriteFile(filepath.Join(out, runName, "ctl", "paused"), nil, 0o644)).To(Succeed())
		lock := filepath.Join(dir, "lock")
		code, log := run([]string{"VXMC_COMPARE_LOCK=" + lock}, "compare.sh", compareArgs(out, runName, "c:40:1", filepath.Join(dir, "data"))...)
		Expect(code).To(BeZero(), "%q; want 0 saying it is paused", log)
		Expect(log).To(ContainSubstring("is paused"))
		for _, p := range []string{filepath.Join(out, runName, "bin"), filepath.Join(out, runName, "versions.json")} {
			_, err := os.Stat(p)
			Expect(err).To(HaveOccurred(), "%s exists: a paused run did work", p)
		}
		// The lock went with it.
		Expect(exec.Command("flock", "-n", lock, "true").Run()).To(Succeed(), "the lock is still held after the run ended")
	})

	// /tmp is shared: another user can create the lock's names first, and a
	// write through their symlink would overwrite a file of this user's.
	DescribeTable("refuses a lock or owner file that could be another user's",
		func(suffix, what string) {
			dir := GinkgoT().TempDir()
			lock := filepath.Join(dir, "lock")
			victim := planted(lock+suffix, what)
			code, log := run([]string{"VXMC_COMPARE_LOCK=" + lock}, "compare.sh", pausedArgs(dir)...)
			Expect(code).To(Equal(1), "%q; want 1, refusing", log)
			Expect(log).To(ContainSubstring("refusing " + lock + suffix + ":"))
			Expect(log).NotTo(ContainSubstring("another compare run"))
			Expect(os.ReadFile(victim)).To(Equal([]byte("precious\n")))
		},
		Entry("lock is a symlink", "", "symlink"),
		Entry("lock is a directory", "", "directory"),
		Entry("owner is a symlink", ".owner", "symlink"),
		Entry("owner is a directory", ".owner", "directory"),
	)

	It("refuses another user's lock file without reporting an active run", func() {
		dir := GinkgoT().TempDir()
		lock := foreignFile(dir)
		code, log := run([]string{"VXMC_COMPARE_LOCK=" + lock}, "compare.sh", pausedArgs(dir)...)
		Expect(code).To(Equal(1), "%q; want 1, refusing", log)
		Expect(log).To(ContainSubstring("refusing " + lock + ":"))
		Expect(log).NotTo(ContainSubstring("another compare run"))
	})

	// A tool missing from the host stops the run before its first unit, not
	// hours in when a unit first calls it.
	DescribeTable("refuses to start without a tool it needs",
		func(hidden ...string) {
			dir := GinkgoT().TempDir()
			out := filepath.Join(dir, "out")
			env := append(pathWithout(dir, append(hidden, "fincore")...), "VXMC_COMPARE_LOCK="+filepath.Join(dir, "lock"))
			// A stub: this host may lack the real one.
			Expect(os.WriteFile(filepath.Join(dir, "pathbin", "fincore"), []byte("#!/bin/sh\n"), 0o755)).To(Succeed())
			code, log := run(env, "compare.sh", compareArgs(out, runName, "c:40:1", filepath.Join(dir, "data"))...)
			Expect(code).To(Equal(2), "%q; want 2 naming %v", log, hidden)
			Expect(log).To(ContainSubstring("missing commands: " + strings.Join(hidden, " ")))
			Expect(out).NotTo(BeADirectory(), "a refused run created its output directory")
		},
		Entry("sqlite3", "sqlite3"),
		Entry("jq", "jq"),
		Entry("podman", "podman"),
		Entry("every one missing, named at once", "jq", "sqlite3"),
	)
})

var _ = Describe("scripts/compare-ctl.sh", func() {
	It("allows one driver at a time", func() {
		dir := GinkgoT().TempDir()
		env := ctlEnv(dir)
		DeferCleanup(func() { stopDriver(dir, "a") })
		code, out := run(env, "compare-ctl.sh", "resume", "a")
		Expect(code).To(BeZero(), "resume a: %q", out)
		// The driver writes its pid once it holds its lock. Probing the lock
		// instead would hold it, and could make the driver lose it.
		Eventually(statErr(filepath.Join(dir, "out", "a", "ctl", "driver.pid"))).WithPolling(20*time.Millisecond).
			Should(Succeed(), "the driver never started")
		code, out = run(env, "compare-ctl.sh", "resume", "b")
		Expect(code).To(Equal(75), "resume b while a's driver runs: %q; want 75 naming run a", out)
		Expect(out).To(ContainSubstring("another compare driver is active (pid"))
		Expect(out).To(ContainSubstring("run a)"))
	})

	// Probes of the driver's lock (resume, another drive) hold it for a
	// moment; a driver starting then must not give up.
	It("starts a driver despite a momentary holder of its lock", func() {
		r := newDriverRig()
		Expect(os.MkdirAll(r.ctl, 0o755)).To(Succeed())
		Expect(os.WriteFile(filepath.Join(r.ctl, "go-10k"), nil, 0o644)).To(Succeed())
		code, out := pastMomentaryHolder(filepath.Join(r.dir, "dlock"), func() (int, string) { return r.ctlCmd("drive", runName) })
		Expect(code).To(BeZero(), "drive: %q", out)
		Expect(r.order()).To(Equal("small,large,ceilings"))
	})

	DescribeTable("refuses to resume over a lock or owner file that could be another user's",
		func(env, suffix, what string) {
			r := newDriverRig()
			lock := filepath.Join(r.dir, "planted")
			victim := planted(lock+suffix, what)
			r.env = append(r.env, env+"="+lock)
			code, out := r.ctlCmd("resume", runName)
			Expect(code).To(Equal(1), "resume: %q; want 1, refusing", out)
			Expect(out).To(ContainSubstring("refusing " + lock + suffix + ":"))
			Expect(filepath.Join(r.ctl, "driver.pid")).NotTo(BeAnExistingFile())
			code, out = r.ctlCmd("drive", runName)
			Expect(code).To(Equal(1), "drive: %q; want 1, refusing", out)
			Expect(out).To(ContainSubstring("refusing " + lock + suffix + ":"))
			Expect(os.ReadFile(victim)).To(Equal([]byte("precious\n")))
			Expect(r.order()).To(BeEmpty(), "want nothing run")
		},
		Entry("driver lock is a symlink", "VXMC_CTL_LOCK", "", "symlink"),
		Entry("driver owner is a symlink", "VXMC_CTL_LOCK", ".owner", "symlink"),
		Entry("driver owner is a directory", "VXMC_CTL_LOCK", ".owner", "directory"),
		Entry("run lock is a symlink", "VXMC_COMPARE_LOCK", "", "symlink"),
		Entry("run owner is a symlink", "VXMC_COMPARE_LOCK", ".owner", "symlink"),
	)

	// The run's lock can be planted after the driver started: it stops, saying
	// why, rather than wait for a run that does not exist.
	It("stops the driver when the run lock is planted while it waits", func() {
		r := newDriverRig()
		lock := filepath.Join(r.dir, "lock")
		r.go10k()
		r.waitFor("the first driver to finish", func() bool {
			_, err := os.Stat(filepath.Join(r.ctl, "driver.pid"))
			return r.phase() == "complete" && err != nil
		})
		Expect(os.Remove(filepath.Join(r.dir, "order.log"))).To(Succeed())
		Expect(os.Remove(filepath.Join(r.ctl, "go-10k"))).To(Succeed())
		code, out := r.ctlCmd("resume", runName)
		Expect(code).To(BeZero(), "resume: %q", out)
		r.waitFor("the gate", func() bool { return r.phase() == "waiting-10k" })
		Expect(os.RemoveAll(lock)).To(Succeed())
		planted(lock, "symlink")
		Expect(os.WriteFile(filepath.Join(r.ctl, "go-10k"), nil, 0o644)).To(Succeed())
		r.waitFor("the driver to stop", func() bool {
			_, err := os.Stat(filepath.Join(r.ctl, "failed"))
			return err == nil
		})
		Expect(r.stateLine()).To(HavePrefix("run " + runName + ": failed: large (refusing " + lock + ":"))
		Expect(r.order()).To(Equal("small"), "want large not started")
	})

	DescribeTable("names the driver's lock while its holder has not named itself",
		func(command string) {
			r := newDriverRig()
			lock := filepath.Join(r.dir, "dlock")
			Expect(os.WriteFile(lock+".owner", nil, 0o644)).To(Succeed())
			holdLock(lock)
			code, out := r.ctlCmd(command, runName)
			Expect(code).To(Equal(75), "%q", out)
			Expect(out).To(ContainSubstring("another compare driver is active (lock " + lock + ")"))
		},
		Entry("resume", "resume"),
		Entry("drive", "drive"),
	)

	It("refuses go10k while paused", func() {
		dir := GinkgoT().TempDir()
		env := ctlEnv(dir)
		ctl := filepath.Join(dir, "out", runName, "ctl")
		Expect(os.MkdirAll(ctl, 0o755)).To(Succeed())
		Expect(os.WriteFile(filepath.Join(ctl, "paused"), nil, 0o644)).To(Succeed())
		code, out := run(env, "compare-ctl.sh", "go10k", runName)
		Expect(code).To(Equal(1), "%q; want 1, resume first", out)
		Expect(out).To(ContainSubstring("is paused: resume it first"))
		for _, f := range []string{"go-10k", "driver.pid"} {
			_, err := os.Stat(filepath.Join(ctl, f))
			Expect(err).To(HaveOccurred(), "%s written: go10k acted on a paused run", f)
		}
		_, err := os.Stat(filepath.Join(ctl, "paused"))
		Expect(err).NotTo(HaveOccurred(), "go10k cleared the pause")
	})

	Describe("the driver", func() {
		// The phases come from the arguments the Taskfile's tasks give
		// compare.sh: compare:matrix's scenarios split at 10,000 hosts.
		It("splits the Taskfile's scenarios into phases", func() {
			r := newDriverRig()
			r.env = append(r.env, "VXMC_CTL_SCENARIOS=", "VXMC_CTL_PHASES=",
				stubTask(r.dir, "a:1000:1 c:9999:1 b:10000:1 b:20000:1", "rate:10000"))
			Expect(os.MkdirAll(r.ctl, 0o755)).To(Succeed())
			Expect(os.WriteFile(filepath.Join(r.ctl, "go-10k"), nil, 0o644)).To(Succeed())
			for _, u := range []string{"a-h1000", "c-h9999", "b-h10000", "b-h20000", "rate-c-h10000"} {
				dir := filepath.Join(r.dir, "out", runName, u, "vx-muro", "r1")
				Expect(os.MkdirAll(dir, 0o755)).To(Succeed())
				Expect(os.WriteFile(filepath.Join(dir, "done"), nil, 0o644)).To(Succeed())
			}
			code, out := r.ctlCmd("drive", runName)
			Expect(code).To(BeZero(), "drive: %q", out)
			Expect(strings.Split(strings.TrimSpace(readFile(filepath.Join(r.dir, "task.log"))), "\n")).To(Equal([]string{
				"compare|RUN=" + runName + "|SCENARIOS=a:1000:1 c:9999:1",
				"compare|RUN=" + runName + "|SCENARIOS=b:10000:1 b:20000:1",
				"compare:ceilings|RUN=" + runName,
			}))
		})

		// The same with the real Taskfile, so that a change to the order of the
		// arguments it passes compare.sh does not go unnoticed.
		It("reads the scenarios and backends from the real Taskfile", func() {
			r := newDriverRig()
			task, err := exec.LookPath("task")
			Expect(err).NotTo(HaveOccurred())
			bin := filepath.Join(r.dir, "bin")
			Expect(os.MkdirAll(bin, 0o755)).To(Succeed())
			log := filepath.Join(r.dir, "task.log")
			Expect(os.WriteFile(filepath.Join(bin, "task"), []byte(`#!/bin/bash
case " $* " in
*" --dry "*) exec `+task+` "$@" ;;
*) shift 3; IFS='|'; echo "$*" >>"`+log+`"; exit 1 ;;
esac
`), 0o755)).To(Succeed())
			r.env = append(r.env, "VXMC_CTL_SCENARIOS=", "VXMC_CTL_PHASES=", "VXMC_CTL_BACKOFF=0",
				"PATH="+bin+":"+os.Getenv("PATH"))
			// Past the gate, so that a wrong split fails rather than waits there.
			Expect(os.MkdirAll(r.ctl, 0o755)).To(Succeed())
			Expect(os.WriteFile(filepath.Join(r.ctl, "go-10k"), nil, 0o644)).To(Succeed())
			code, out := r.ctlCmd("drive", runName)
			Expect(code).To(Equal(1), "drive: %q", out)
			first, _, _ := strings.Cut(readFile(log), "\n")
			Expect(first).To(MatchRegexp(`^compare\|RUN=` + runName + `\|SCENARIOS=[abc]:[0-9]{1,4}:[0-9]+( [abc]:[0-9]{1,4}:[0-9]+)*$`))

			// The backends and the paced phase's length reach only status,
			// which hands them to the estimator.
			bindir := filepath.Join(r.dir, "out", ".bin")
			Expect(os.MkdirAll(bindir, 0o755)).To(Succeed())
			Expect(os.WriteFile(filepath.Join(bindir, "compareeta"), []byte("#!/bin/sh\necho \"eta $*\"\n"), 0o755)).To(Succeed())
			code, out = r.ctlCmd("status", runName)
			Expect(code).To(BeZero(), "status: %q", out)
			Expect(out).To(ContainSubstring(" -backends vx-muro vx-muro-queued openvoxdb -paced 5m "))
		})

		// While another compare run holds the machine, no phase starts and the run
		// does not end: it waits, then runs every phase in order.
		// status says so, naming the holder, and the driver log repeats it while it
		// lasts.
		It("waits for the machine", func() {
			r := newDriverRig()
			lock := filepath.Join(r.dir, "lock")
			Expect(os.WriteFile(lock+".owner", []byte("pid 42, run other\n"), 0o644)).To(Succeed())
			release := holdLock(lock)
			r.go10k()
			r.waitFor("the busy notice, twice", func() bool { return strings.Count(r.log(), "holds the machine") >= 2 })
			Expect(r.order()).To(BeEmpty(), "with the machine held, want nothing run")
			Expect(r.phase()).NotTo(Equal("complete"))
			Expect(r.stateLine()).To(HavePrefix("run " + runName + ": waiting: another compare run holds the machine (pid 42, run other);"))
			release()
			r.waitFor("the run to complete", func() bool { return r.phase() == "complete" })
			Expect(r.order()).To(Equal("small,large,ceilings"))
		})

		// status reads what the driver waits for at any moment, and right after
		// the log says so: it must never find it missing or half written.
		It("writes what it waits for whole, before it logs it", func() {
			r := newDriverRig()
			Expect(os.MkdirAll(r.ctl, 0o755)).To(Succeed())
			waiting := filepath.Join(r.ctl, "waiting")
			env, seen := spyDate(r.dir, waiting)
			release := holdLock(filepath.Join(r.dir, "lock"))
			done := make(chan struct{})
			go func() {
				defer GinkgoRecover()
				defer close(done)
				run(append(r.env, env), "compare-ctl.sh", "drive", runName)
			}()
			Eventually(statErr(seen)).WithPolling(20 * time.Millisecond).Should(Succeed())
			Eventually(statErr(waiting)).WithPolling(20 * time.Millisecond).Should(Succeed())
			// Held open, so that its inode cannot be given to its replacement.
			first, err := os.Open(waiting)
			Expect(err).NotTo(HaveOccurred())
			defer func() { Expect(first.Close()).To(Succeed()) }()
			old, err := first.Stat()
			Expect(err).NotTo(HaveOccurred())
			Eventually(func() bool {
				now, err := os.Stat(waiting)
				return err == nil && !os.SameFile(old, now)
			}).WithPolling(20*time.Millisecond).Should(BeTrue(), "ctl/waiting is rewritten in place")
			logged, err := os.ReadFile(seen)
			Expect(err).NotTo(HaveOccurred())
			Expect(string(logged)).To(HavePrefix("another compare run holds the machine"), "logged before ctl/waiting was written")
			// The driver stops at the 10,000-host gate; let it through.
			Expect(os.WriteFile(filepath.Join(r.ctl, "go-10k"), nil, 0o644)).To(Succeed())
			release()
			Eventually(done).Should(BeClosed())
		})

		// status reads these at any moment, resume the driver's pid too: each
		// must appear whole.
		DescribeTable("replaces the files status reads whole",
			func(arrange func(r *driverRig), names ...string) {
				r := newDriverRig()
				Expect(os.MkdirAll(r.ctl, 0o755)).To(Succeed())
				Expect(os.WriteFile(filepath.Join(r.ctl, "go-10k"), nil, 0o644)).To(Succeed())
				arrange(r)
				writes := watchWrites(r.ctl)
				code, out := r.ctlCmd("drive", runName)
				Expect(code).To(Equal(1), "drive: %q", out)
				got := writes()
				for _, name := range names {
					Expect(got).To(HaveKeyWithValue(name, uint32(syscall.IN_MOVED_TO)), "ctl/%s", name)
				}
			},
			Entry("a phase that keeps failing", func(r *driverRig) {
				r.set("small", "fail", "1")
				r.env = append(r.env, "VXMC_CTL_BACKOFF=0")
			}, "driver.pid", "phase", "waiting", "failed"),
			Entry("no plan", func(r *driverRig) { r.env = append(r.env, brokenTask(r.dir)...) }, "driver.pid", "failed"),
			Entry("an unsafe run lock", func(r *driverRig) {
				planted(filepath.Join(r.dir, "lock"), "symlink")
			}, "driver.pid", "phase", "failed"),
		)

		It("writes a retry's reason before it logs it", func() {
			r := newDriverRig()
			Expect(os.MkdirAll(r.ctl, 0o755)).To(Succeed())
			env, seen := spyDate(r.dir, filepath.Join(r.ctl, "waiting"))
			r.set("small", "fail", "1")
			r.env = append(r.env, env, "VXMC_CTL_BACKOFF=0")
			code, out := r.ctlCmd("drive", runName)
			Expect(code).To(Equal(1), "drive: %q", out)
			Expect(os.ReadFile(seen)).To(ContainSubstring("retrying small in 0 s"))
		})

		// A phase that ends 75 (the machine's lock, passed through by task -x) runs
		// again; it is not a finished phase.
		It("retries a phase refused by the lock", func() {
			r := newDriverRig()
			r.set("small", "exit", "75")
			r.go10k()
			r.waitFor("the run to complete", func() bool { return r.phase() == "complete" })
			Expect(r.order()).To(Equal("small,small,large,ceilings"), "want small run again after its refusal")
		})

		// A phase whose compare.sh fails before finishing its units (its setup
		// failing, say) is not a finished phase: it runs again, then the run goes on.
		It("retries a failed phase", func() {
			r := newDriverRig()
			r.set("small", "exit", "1")
			r.go10k()
			r.waitFor("the run to complete", func() bool { return r.phase() == "complete" })
			Expect(r.order()).To(Equal("small,small,large,ceilings"), "want small run again after its failure")
		})

		// A unit that failed is a finished unit: compare.sh then ends 1 (its
		// summary reports the failure), but the phase is finished and the run goes
		// on; status counts the failed unit.
		It("goes on past a failed unit", func() {
			r := newDriverRig()
			r.set("small", "unitfail", "")
			r.go10k()
			r.waitFor("the run to complete", func() bool { return r.phase() == "complete" })
			Expect(r.order()).To(Equal("small,large,ceilings"), "want each phase once")
			Expect(r.stateLine()).To(HavePrefix("run " + runName + ": complete: 3 of 3 units finished, 1 failed;"))
		})

		// A retry's wait shows in status; a resume cuts it short.
		It("shows a retry in status", func() {
			r := newDriverRig()
			// Longer than the wait for the run to complete below.
			r.env = append(r.env, "VXMC_CTL_BACKOFF=600 600 600")
			r.set("small", "exit", "1")
			r.go10k()
			r.waitFor("the retry notice", func() bool { return strings.Contains(r.log(), "retrying small") })
			got := r.stateLine()
			Expect(got).To(HavePrefix("run " + runName + ": waiting: retrying small in 10 min"))
			Expect(got).To(ContainSubstring("attempt 2 of 4"))
			code, out := r.ctlCmd("resume", runName)
			Expect(code).To(BeZero(), "resume: %q", out)
			r.waitFor("the run to complete", func() bool { return r.phase() == "complete" })
			Expect(r.order()).To(Equal("small,small,large,ceilings"))
		})

		// A resume while a phase runs does not cut that phase's first retry wait.
		It("keeps a phase's backoff when resumed during the phase", func() {
			r := newDriverRig()
			r.env = append(r.env, "VXMC_CTL_BACKOFF=60 60 60")
			r.set("small", "hold", "")
			r.set("small", "exit", "1")
			r.go10k()
			r.waitFor("small to start", func() bool { return r.order() == "small" })
			code, out := r.ctlCmd("resume", runName)
			Expect(code).To(BeZero(), "resume: %q", out)
			r.release("small")
			r.waitFor("the retry notice", func() bool { return strings.Contains(r.log(), "retrying small") })
			time.Sleep(1500 * time.Millisecond)
			Expect(r.order()).To(Equal("small"), "want the retry still waiting")
		})

		// When the phases' scenarios cannot be read from the Taskfile (task --dry
		// failing), the driver runs nothing and stops failed, saying why, and
		// status warns that it cannot check the units.
		It("stops when the plan cannot be read", func() {
			r := newDriverRig()
			r.env = append(r.env, brokenTask(r.dir)...)
			r.go10k()
			r.waitFor("the driver to give up", func() bool {
				_, err := os.Stat(filepath.Join(r.ctl, "failed"))
				return err == nil
			})
			Expect(r.order()).To(BeEmpty(), "want nothing run")
			_, out := r.ctlCmd("status", runName)
			Expect(out).To(HavePrefix("run "+runName+": failed: "), "status:\n%s", out)
			Expect(out).To(ContainSubstring("task --dry"))
			Expect(out).To(ContainSubstring("WARNING: cannot list the run's units"))
		})

		// A phase that keeps failing, or keeps ending 0 without finishing its units,
		// is tried a bounded number of times; then the driver stops, the run is not
		// complete, no later phase ran, and status says which phase failed.
		DescribeTable("stops on a phase that keeps failing",
			func(code string) {
				r := newDriverRig()
				r.set("small", "fail", code)
				r.go10k()
				r.waitFor("the driver to stop", func() bool {
					_, err := os.Stat(filepath.Join(r.ctl, "driver.pid"))
					return r.order() != "" && err != nil && exec.Command("flock", "-n", filepath.Join(r.dir, "dlock"), "true").Run() == nil
				})
				Expect(r.order()).To(Equal("small,small,small,small"), "want small tried 4 times and nothing after it")
				Expect(r.phase()).NotTo(Equal("complete"), "phase complete after a failed phase")
				got := r.stateLine()
				Expect(got).To(HavePrefix("run " + runName + ": failed: small"))
				Expect(got).To(ContainSubstring("driver.log"))
			},
			Entry("exit 1", "1"),
			Entry("exit 0", "0"),
		)

		// A pause in the middle of a phase stops it; nothing starts until resume,
		// which runs that phase again and goes on in order.
		It("pauses mid-phase and resumes", func() {
			r := newDriverRig()
			r.set("small", "hold", "")
			r.go10k()
			r.waitFor("small to start", func() bool { return r.order() == "small" })
			code, out := r.ctlCmd("pause", runName)
			Expect(code).To(BeZero(), "pause: %q", out)
			r.release("small")
			r.waitFor("the driver to wait", func() bool { return strings.Contains(r.log(), "paused during phase small") })
			time.Sleep(time.Second)
			Expect(r.order()).To(Equal("small"), "while paused: want nothing more")
			code, out = r.ctlCmd("resume", runName)
			Expect(code).To(BeZero(), "resume: %q", out)
			r.waitFor("the run to complete", func() bool { return r.phase() == "complete" })
			Expect(r.order()).To(Equal("small,small,large,ceilings"))
		})

		// pause and stop end the run's scripts/compare.sh, whose trap ends the
		// unit under way, and wait for it to end.
		DescribeTable("stops a running compare.sh", func(command string) {
			r := newDriverRig()
			fake := filepath.Join(r.dir, "scripts", "compare.sh")
			Expect(os.MkdirAll(filepath.Dir(fake), 0o755)).To(Succeed())
			Expect(os.WriteFile(fake, []byte(`sleep 120 &
trap 'kill $!; sleep 1; echo stopped >"$1/stopped"; exit 143' TERM
touch "$1/ready"
wait
`), 0o755)).To(Succeed())
			// As mains() finds it: the script, the out directory, the run.
			cmd := exec.Command("bash", fake, r.dir, runName)
			Expect(cmd.Start()).To(Succeed())
			done := make(chan struct{})
			go func() { _ = cmd.Wait(); close(done) }()
			DeferCleanup(func() { _ = cmd.Process.Signal(syscall.SIGTERM); Eventually(done).Should(BeClosed()) })
			Eventually(statErr(filepath.Join(r.dir, "ready"))).WithPolling(20 * time.Millisecond).Should(Succeed())
			code, out := r.ctlCmd(command, runName)
			Expect(code).To(BeZero(), "%s: %q", command, out)
			Expect(out).To(ContainSubstring("SIGTERM to scripts/compare.sh"))
			// Written a second into its trap: the command waited for it.
			Expect(filepath.Join(r.dir, "stopped")).To(BeAnExistingFile())
		},
			Entry("on pause", "pause"),
			Entry("on stop", "stop"),
		)

		// stop ends the driver and the phase it runs, and leaves the run stopped,
		// not paused: compare:full (go10k) starts it again with a new driver.
		It("stops mid-phase and starts again with a new driver", func() {
			r := newDriverRig()
			r.set("small", "hold", "")
			r.go10k()
			r.waitFor("small to start", func() bool { return r.order() == "small" })
			driver := strings.TrimSpace(readFile(filepath.Join(r.ctl, "driver.pid")))
			code, out := r.ctlCmd("stop", runName)
			Expect(code).To(BeZero(), "stop: %q", out)
			Expect(out).NotTo(MatchRegexp("paused|resume"))
			Expect(readFile("/proc/"+driver+"/cmdline")).To(BeEmpty(), "the driver is still there")
			Expect(exec.Command("flock", "-w", "3", filepath.Join(r.dir, "dlock"), "true").Run()).To(Succeed(), "the driver lock is still held")
			Expect(exec.Command("pgrep", "-f", filepath.Join(r.dir, "small.sh")).Run()).NotTo(Succeed(), "the phase is still running")
			Expect(filepath.Join(r.ctl, "paused")).NotTo(BeAnExistingFile())
			Expect(r.stateLine()).To(HavePrefix("run " + runName + ": stopped: 0 of 3 units finished"))
			r.release("small")
			code, out = r.ctlCmd("go10k", runName)
			Expect(code).To(BeZero(), "go10k: %q", out)
			Expect(out).To(ContainSubstring("driver started"))
			Expect(r.stateLine()).NotTo(ContainSubstring("stopped"))
			r.waitFor("the run to complete", func() bool { return r.phase() == "complete" })
			Expect(r.order()).To(Equal("small,small,large,ceilings"))
		})

		It("stops a run that is already paused", func() {
			r := newDriverRig()
			r.set("small", "hold", "")
			r.go10k()
			r.waitFor("small to start", func() bool { return r.order() == "small" })
			driver := strings.TrimSpace(readFile(filepath.Join(r.ctl, "driver.pid")))
			code, out := r.ctlCmd("pause", runName)
			Expect(code).To(BeZero(), "pause: %q", out)
			r.release("small")
			r.waitFor("the driver to wait", func() bool { return strings.Contains(r.log(), "paused during phase small") })
			code, out = r.ctlCmd("stop", runName)
			Expect(code).To(BeZero(), "stop: %q", out)
			Expect(readFile("/proc/"+driver+"/cmdline")).To(BeEmpty(), "the driver is still there")
			Expect(r.stateLine()).To(HavePrefix("run " + runName + ": stopped"))
		})

		// resume returns before the new driver has written driver.pid.
		It("stops a driver that is only just starting", func() {
			r := newDriverRig()
			r.set("small", "hold", "")
			r.go10k()
			code, out := r.ctlCmd("stop", runName)
			Expect(code).To(BeZero(), "stop: %q", out)
			r.release("small")
			Consistently(func() error {
				return exec.Command("pgrep", "-f", "compare-ctl[.]sh drive "+runName+"$").Run()
			}).WithTimeout(time.Second).Should(HaveOccurred(), "a driver outlives the stop")
		})

		It("leaves another run's driver alone on stop", func() {
			r := newDriverRig()
			fake := filepath.Join(r.dir, "scripts", "compare-ctl.sh")
			Expect(os.MkdirAll(filepath.Dir(fake), 0o755)).To(Succeed())
			Expect(os.WriteFile(fake, []byte("read -r || :\n"), 0o755)).To(Succeed())
			other := exec.Command("bash", fake, "drive", runName+"x")
			input, err := other.StdinPipe()
			Expect(err).NotTo(HaveOccurred())
			Expect(other.Start()).To(Succeed())
			code, out := r.ctlCmd("stop", runName)
			Expect(code).To(BeZero(), "stop: %q", out)
			Expect(input.Close()).To(Succeed())
			Expect(other.Wait()).To(Succeed(), "the other run's driver was killed")
		})

		It("fails a pause that leaves a container behind", func() {
			r := newDriverRig()
			bin := filepath.Join(r.dir, "bin")
			Expect(os.MkdirAll(bin, 0o755)).To(Succeed())
			Expect(os.WriteFile(filepath.Join(bin, "podman"), []byte("#!/bin/sh\n[ \"$1 $2 $3\" = \"container exists vxmc-left\" ]\n"), 0o755)).To(Succeed())
			r.env = append(r.env, "VXMC_CTL_CONTAINERS=vxmc-gone vxmc-left", "PATH="+bin+":"+os.Getenv("PATH"))
			code, out := r.ctlCmd("pause", runName)
			Expect(code).To(Equal(1), "pause: %q", out)
			Expect(out).To(ContainSubstring("left behind after the stop:\ncontainer vxmc-left\n"))
			Expect(out).NotTo(ContainSubstring("vxmc-gone"))
		})

		It("fails a pause that leaves a load generator behind", func() {
			r := newDriverRig()
			// A shell that goes by the generator's name, until its input closes.
			load := exec.Command("bash", "-c", "read -r || :")
			load.Args[0] = filepath.Join(r.dir, "out", runName, "bin", "load")
			input, err := load.StdinPipe()
			Expect(err).NotTo(HaveOccurred())
			Expect(load.Start()).To(Succeed())
			DeferCleanup(func() {
				Expect(input.Close()).To(Succeed())
				Expect(load.Wait()).To(Succeed())
			})
			code, out := r.ctlCmd("pause", runName)
			Expect(code).To(Equal(1), "pause: %q", out)
			Expect(out).To(ContainSubstring(fmt.Sprintf("left behind after the stop:\n%d %s ", load.Process.Pid, load.Args[0])))
		})

		// A driver killed mid-run and started again by resume runs the phases from
		// the first again (finished units are skipped by compare.sh), in order.
		It("keeps the order across a restart", func() {
			r := newDriverRig()
			r.set("large", "hold", "")
			r.go10k()
			r.waitFor("large to start", func() bool { return r.order() == "small,large" })
			stopDriver(r.dir, runName)
			r.waitFor("the driver to stop", func() bool {
				return exec.Command("flock", "-n", filepath.Join(r.dir, "dlock"), "true").Run() == nil
			})
			r.release("large")
			code, out := r.ctlCmd("resume", runName)
			Expect(code).To(BeZero(), "resume: %q", out)
			r.waitFor("the run to complete", func() bool { return r.phase() == "complete" })
			Expect(r.order()).To(Equal("small,large,small,large,ceilings"))
		})

		// A driver waiting for the provenance to come back says so in status; a
		// FORCE=1 resume lets one phase through, and the next phase checks again.
		It("waits for the provenance to come back", func() {
			r := newDriverRig()
			same := func(map[string]any) {}
			changed := func(v map[string]any) { v["common"].(map[string]any)["harness"] = "old" }
			keyRun(r.env, r.dir, same)
			r.set("small", "hold", "")
			r.go10k()
			r.waitFor("small to start", func() bool { return r.order() == "small" })
			keyRun(r.env, r.dir, changed)
			r.release("small")
			r.waitFor("the drift wait before large", func() bool { return strings.Contains(r.log(), "phase large waits") })
			got := r.stateLine()
			Expect(got).To(HavePrefix("run " + runName + ": waiting: provenance changed since the run started"))
			Expect(got).To(ContainSubstring("(changed: harness)"))
			Expect(got).To(ContainSubstring("FORCE=1"))
			code, out := run(append(r.env, "FORCE=1"), "compare-ctl.sh", "resume", runName)
			Expect(code).To(BeZero(), "resume FORCE=1: %q", out)
			r.waitFor("the drift wait before ceilings", func() bool { return strings.Contains(r.log(), "phase ceilings waits") })
			Expect(r.order()).To(Equal("small,large"), "want large let through and ceilings held")
			_, err := os.Stat(filepath.Join(r.ctl, "force-supersede"))
			Expect(err).To(HaveOccurred(), "force-supersede still there after the phase it authorised")
			keyRun(r.env, r.dir, same)
			r.waitFor("the run to complete", func() bool { return r.phase() == "complete" })
		})
	})

	It("gives the same command list for a missing and an unknown command", func() {
		list := regexp.MustCompile(`compare-ctl\.sh ([a-z0-9|]+) <run>`)
		code, missing := run(nil, "compare-ctl.sh")
		Expect(code).NotTo(BeZero())
		code, unknown := run(ctlEnv(GinkgoT().TempDir()), "compare-ctl.sh", "nope", runName)
		Expect(code).To(Equal(2), "%q", unknown)
		Expect(list.FindString(missing)).To(ContainSubstring("key"))
		Expect(list.FindString(unknown)).To(Equal(list.FindString(missing)))
	})

	// The ceilings' steps are the run's own, as versions.json records them,
	// whatever the shell that asks for status has set.
	Describe("status of the ceilings", func() {
		It("takes them from the run's record", func() {
			got := statusFlags(`{"common":{"ceiling_rates":"1,2","ceiling_step":"9m","ceiling_sizes":"100,200"}}`, "",
				"VXMC_CEILING_RATES=7", "VXMC_CEILING_STEP=1s", "VXMC_CEILING_SIZES=5")
			Expect(got).To(MatchRegexp(`(?m)-rates 1,2 -step 9m -sizes 100,200( |$)`))
		})

		It("keeps a recorded default size list", func() {
			got := statusFlags(`{"common":{"ceiling_rates":"1,2","ceiling_step":"9m","ceiling_sizes":""}}`, "", "VXMC_CEILING_SIZES=5")
			Expect(got).To(MatchRegexp(`(?m)-step 9m -sizes ( -|$)`))
		})

		It("takes them from the environment for a run with no record yet", func() {
			got := statusFlags("", "", "VXMC_CEILING_RATES=7", "VXMC_CEILING_STEP=1s", "VXMC_CEILING_SIZES=5")
			Expect(got).To(MatchRegexp(`(?m)-rates 7 -step 1s -sizes 5( |$)`))
		})
	})

	// What the estimator is told of the run's state decides whether it gives a
	// finish time, a duration or the unit under way.
	Describe("status of the run's state", func() {
		// put writes a file of dir's out directory, made at.
		put := func(dir, rel, text string, at time.Time) {
			p := filepath.Join(dir, "out", rel)
			Expect(os.MkdirAll(filepath.Dir(p), 0o755)).To(Succeed())
			Expect(os.WriteFile(p, []byte(text), 0o644)).To(Succeed())
			Expect(os.Chtimes(p, at, at)).To(Succeed())
		}
		// stateFlags are the flags after those of the plan, the last of which
		// is -sizes.
		stateFlags := func(dir string, env ...string) string {
			_, flags, ok := strings.Cut(statusFlagsIn(dir, "", "rate:40", append(env, "VXMC_CEILING_SIZES=5")...), " -sizes 5")
			Expect(ok).To(BeTrue(), "the estimator did not run")
			return strings.TrimSpace(flags)
		}
		now := time.Now()

		DescribeTable("gives the estimator",
			func(arrange func(dir string), want string) {
				dir := GinkgoT().TempDir()
				arrange(dir)
				Expect(stateFlags(dir)).To(Equal(want))
			},
			Entry("no flag for a run that was not started", func(string) {}, ""),
			Entry("no flag for a phase that waits for nothing", func(dir string) {
				put(dir, runName+"/ctl/phase", "small\n", now)
			}, ""),
			Entry("-paused", func(dir string) { put(dir, runName+"/ctl/paused", "", now) }, "-paused"),
			Entry("-gated at the 10,000-host gate", func(dir string) {
				put(dir, runName+"/ctl/phase", "waiting-10k\n", now)
			}, "-gated"),
			Entry("-active with a compare.sh of the run", liveCompare, "-active"),
			Entry("each that holds", func(dir string) {
				put(dir, runName+"/ctl/paused", "", now)
				put(dir, runName+"/ctl/phase", "waiting-10k\n", now)
				liveCompare(dir)
			}, "-paused -active -gated"),
		)

		It("gives the newest other run with a summary as the prior", func() {
			dir := GinkgoT().TempDir()
			// Named so that neither the first nor the last by name is right.
			put(dir, "a-older/summary.json", "{}", now.Add(-3*time.Hour))
			put(dir, "b-newest/summary.json", "{}", now.Add(-time.Hour))
			put(dir, "c-old/summary.json", "{}", now.Add(-2*time.Hour))
			put(dir, "d-unfinished/versions.json", "{}", now)
			put(dir, runName+"/summary.json", "{}", now)
			Expect(stateFlags(dir)).To(Equal("-prior " + filepath.Join(dir, "out", "b-newest")))
			Expect(stateFlags(dir, "VXMC_CTL_PRIOR=/some/run")).To(Equal("-prior /some/run"))
		})

		It("gives no prior when only the run itself has a summary", func() {
			dir := GinkgoT().TempDir()
			put(dir, runName+"/summary.json", "{}", now)
			Expect(stateFlags(dir)).To(BeEmpty())
		})
	})

	// A run whose recorded provenance differs from this checkout's: status
	// warns how many finished units a resume would supersede, and resume
	// refuses unless FORCE=1.
	It("guards against a provenance change", func() {
		dir := GinkgoT().TempDir()
		env := ctlEnv(dir)
		DeferCleanup(func() { stopDriver(dir, runName) })
		units := []string{"a-h1000/vx-muro/r1", "a-h1000/vx-muro-queued/r1", "a-h1000/openvoxdb/r1"}

		// Unchanged: no warning.
		keyRun(env, dir, func(map[string]any) {}, units...)
		_, out := run(env, "compare-ctl.sh", "status", runName)
		Expect(out).NotTo(ContainSubstring("supersede"), "status with the recorded key warns")

		// Only vx-muro's source changed: its two modes' units would rerun.
		keyRun(env, dir, func(v map[string]any) {
			v["vx-muro"].(map[string]any)["source"] = "old"
			v["vx-muro-queued"].(map[string]any)["source"] = "old"
		}, units...)
		_, out = run(env, "compare-ctl.sh", "status", runName)
		Expect(out).To(ContainSubstring("resume would supersede 2 finished units"), "status after a vx-muro change")

		// The harness changed: every finished unit would rerun; resume refuses.
		keyRun(env, dir, func(v map[string]any) { v["common"].(map[string]any)["harness"] = "old" }, units...)
		_, out = run(env, "compare-ctl.sh", "status", runName)
		Expect(out).To(ContainSubstring("resume would supersede 3 finished units (changed: harness)"), "status after a harness change")
		code, out := run(env, "compare-ctl.sh", "resume", runName)
		Expect(code).To(Equal(1), "resume: %q; want 1 naming FORCE=1", out)
		Expect(out).To(ContainSubstring("FORCE=1"))
		_, err := os.Stat(filepath.Join(dir, "out", runName, "ctl", "driver.pid"))
		Expect(err).To(HaveOccurred(), "a refused resume started a driver")
		code, out = run(append(env, "FORCE=1"), "compare-ctl.sh", "resume", runName)
		Expect(code).To(BeZero(), "resume FORCE=1: %q", out)
		Expect(out).To(ContainSubstring("driver started"))
	})

	// A unit is keyed on the machine too: with another CPU or memory every
	// finished unit would rerun.
	DescribeTable("guards against another machine",
		func(field string) {
			dir := GinkgoT().TempDir()
			env := ctlEnv(dir)
			keyRun(env, dir, func(v map[string]any) { v["common"].(map[string]any)[field] = "another" }, "a-h1000/vx-muro/r1", "a-h1000/openvoxdb/r1")
			_, out := run(env, "compare-ctl.sh", "status", runName)
			Expect(out).To(ContainSubstring("resume would supersede 2 finished units (changed: " + field + ")"))
			code, out := run(env, "compare-ctl.sh", "resume", runName)
			Expect(code).To(Equal(1), "resume: %q", out)
			Expect(out).To(ContainSubstring("FORCE=1"))
			Expect(filepath.Join(dir, "out", runName, "ctl", "driver.pid")).NotTo(BeAnExistingFile())
		},
		Entry("the CPU model", "cpu"),
		Entry("the memory", "memory"),
	)

	// A run whose versions.json does not hold the machine says nothing of it.
	It("does not take a machine that was not recorded for a change", func() {
		r := newDriverRig()
		keyRun(r.env, r.dir, func(v map[string]any) {
			delete(v["common"].(map[string]any), "cpu")
			delete(v["common"].(map[string]any), "memory")
		}, rigUnits["small"])
		_, out := r.ctlCmd("status", runName)
		Expect(out).NotTo(ContainSubstring("supersede"))
		code, out := r.ctlCmd("resume", runName)
		Expect(code).To(BeZero(), "resume: %q", out)
		Expect(out).To(ContainSubstring("driver started"))
	})

	// A provenance check that cannot be made is not one that found nothing:
	// nothing that would supersede units goes on.
	DescribeTable("with a provenance check that fails",
		func(versions string) {
			r := newDriverRig()
			keyRun(r.env, r.dir, func(map[string]any) {})
			record := filepath.Join(r.dir, "out", runName, "versions.json")
			good, err := os.ReadFile(record)
			Expect(err).NotTo(HaveOccurred())
			Expect(os.WriteFile(record, []byte(versions), 0o644)).To(Succeed())

			code, out := r.ctlCmd("resume", runName)
			Expect(code).To(Equal(1), "resume: %q", out)
			Expect(out).To(ContainSubstring("cannot check"))
			code, out = run(append(r.env, "FORCE=1"), "compare-ctl.sh", "resume", runName)
			Expect(code).To(Equal(1), "resume FORCE=1: %q", out)
			Expect(filepath.Join(r.ctl, "driver.pid")).NotTo(BeAnExistingFile())

			Expect(os.MkdirAll(r.ctl, 0o755)).To(Succeed())
			done := make(chan struct{})
			go func() {
				defer GinkgoRecover()
				defer close(done)
				r.ctlCmd("drive", runName)
			}()
			DeferCleanup(func() {
				stopDriver(r.dir, runName)
				Eventually(done).Should(BeClosed())
			})
			r.waitFor("the driver to wait", func() bool {
				return strings.Contains(r.log()+readFile(filepath.Join(r.ctl, "waiting")), "cannot check")
			})
			Expect(r.order()).To(BeEmpty(), "want no phase started")
			Expect(os.WriteFile(record, good, 0o644)).To(Succeed())
			r.waitFor("small to run", func() bool { return strings.HasPrefix(r.order(), "small") })
		},
		Entry("an unreadable record", "{"),
		// The key command itself fails: taskset refuses the CPU list.
		Entry("no key", `{"common":{"client_cpus":"nonsense"}}`),
	)

	It("warns in status when the provenance cannot be checked", func() {
		dir := GinkgoT().TempDir()
		env := ctlEnv(dir)
		keyRun(env, dir, func(v map[string]any) { v["openvoxdb"] = "not an object" })
		_, out := run(env, "compare-ctl.sh", "status", runName)
		Expect(out).To(ContainSubstring("WARNING: cannot check"))
		Expect(out).To(ContainSubstring("based on"), "status stopped before the ETA")
	})

	// The ceilings' steps come from the record, which a run killed while
	// writing it leaves cut short.
	It("gives the warning and no ETA in status with a record cut short", func() {
		out := statusFlags(`{"common":{`, "rate:10000")
		Expect(out).To(ContainSubstring("WARNING: cannot check"))
		Expect(out).To(ContainSubstring("ETA unavailable"))
		Expect(out).NotTo(ContainSubstring("eta -run"), "the estimator ran")
	})

	// An image's ID changing under a run (a `task integration` rebuilds
	// localhost/vxmi-openvoxdb:latest, a pull moves a tag) is provenance drift
	// like any other: status warns with the units a resume would supersede, and
	// resume refuses without FORCE=1. A vx-muro image change costs vx-muro's
	// two modes' units, an OpenVoxDB or PostgreSQL image change OpenVoxDB's.
	Describe("an image change", Ordered, func() {
		var (
			env   []string
			setID func(role, id string)
		)

		BeforeAll(func() {
			dir := GinkgoT().TempDir()
			var fake []string
			fake, setID = fakeImages(GinkgoT().TempDir())
			env = append(ctlEnv(dir), fake...)
			DeferCleanup(func() { stopDriver(dir, runName) })
			units := []string{"a-h1000/vx-muro/r1", "a-h1000/vx-muro-queued/r1", "a-h1000/openvoxdb/r1"}
			keyRun(env, dir, func(map[string]any) {}, units...)
		})

		It("does not warn while the recorded images are unchanged", func() {
			_, out := run(env, "compare-ctl.sh", "status", runName)
			Expect(out).NotTo(ContainSubstring("supersede"), "status with the recorded images warns")
		})

		DescribeTable("guards the resume",
			func(role, want string) {
				setID(role, role+"-2")
				DeferCleanup(func() { setID(role, role+"-1") })
				_, out := run(env, "compare-ctl.sh", "status", runName)
				Expect(out).To(ContainSubstring(want), "status after a %s image change", role)
				code, out := run(env, "compare-ctl.sh", "resume", runName)
				Expect(code).To(Equal(1), "resume after a %s image change: %q; want 1 naming FORCE=1", role, out)
				Expect(out).To(ContainSubstring("FORCE=1"))
			},
			Entry("vx-muro", "vx-muro", "resume would supersede 2 finished units (changed: vx-muro image)"),
			Entry("openvoxdb", "openvoxdb", "resume would supersede 1 finished units (changed: openvoxdb image)"),
			Entry("postgres", "postgres", "resume would supersede 1 finished units (changed: postgres image)"),
		)
	})

	// status names a complete run as complete, and a run whose driver is gone
	// (a crash, a reboot) with the command that carries it on.
	Describe("status", Ordered, func() {
		var (
			dir, ctl string
			env      []string
		)

		BeforeAll(func() {
			dir = GinkgoT().TempDir()
			env = ctlEnv(dir)
			ctl = filepath.Join(dir, "out", runName, "ctl")
			Expect(os.MkdirAll(ctl, 0o755)).To(Succeed())
		})

		state := func(env []string, phase string) string {
			Expect(os.WriteFile(filepath.Join(ctl, "phase"), []byte(phase+"\n"), 0o644)).To(Succeed())
			_, out := run(env, "compare-ctl.sh", "status", runName)
			line, _, _ := strings.Cut(out, "\n")
			return line
		}

		It("names a run whose driver is gone and the command that carries it on", func() {
			Expect(state(env, "small")).To(HavePrefix("run " + runName + ": driver not running (resume with task compare:resume RUN=" + runName + ");"))
		})

		// complete only with every unit finished.
		It("is incomplete when complete without every unit", func() {
			Expect(state(env, "complete")).To(HavePrefix("run " + runName + ": incomplete: 0 of 3 units finished"))
		})

		It("is complete with every unit finished", func() {
			for _, u := range rigUnits {
				Expect(os.MkdirAll(filepath.Join(dir, "out", runName, u), 0o755)).To(Succeed())
				Expect(os.WriteFile(filepath.Join(dir, "out", runName, u, "done"), nil, 0o644)).To(Succeed())
			}
			Expect(state(env, "complete")).To(HavePrefix("run " + runName + ": complete: 3 of 3 units finished;"))
		})

		// With the units not listable (task --dry failing), never complete: a
		// run resumed after completing whose driver then failed at the plan is
		// failed; otherwise the state is unknown. status still ends 0, without
		// an ETA.
		DescribeTable("with the units not listable",
			func(failed bool, want string) {
				// The state a finished run leaves: phase complete, every unit done.
				Expect(os.WriteFile(filepath.Join(ctl, "phase"), []byte("complete\n"), 0o644)).To(Succeed())
				for _, u := range rigUnits {
					Expect(os.MkdirAll(filepath.Join(dir, "out", runName, u), 0o755)).To(Succeed())
					Expect(os.WriteFile(filepath.Join(dir, "out", runName, u, "done"), nil, 0o644)).To(Succeed())
				}
				broken := append(append([]string{}, env...), brokenTask(dir)...)
				f := filepath.Join(ctl, "failed")
				if failed {
					Expect(os.WriteFile(f, []byte("plan (task --dry gave no scenarios)\n"), 0o644)).To(Succeed())
				} else {
					Expect(os.RemoveAll(f)).To(Succeed())
				}
				code, out := run(broken, "compare-ctl.sh", "status", runName)
				Expect(code).To(BeZero(), "status:\n%s", out)
				Expect(out).To(HavePrefix(want))
				Expect(out).To(ContainSubstring("ETA unavailable"))
			},
			Entry("no failed file", false, "run "+runName+": state unknown: "),
			Entry("failed file", true, "run "+runName+": failed: plan"),
		)
	})

	// The driver removes ctl/failed and ctl/waiting whenever it likes, also
	// between status finding one and reading it. A cat that removes the file
	// it is asked for makes that moment.
	DescribeTable("status when the driver removes a file as it is read",
		func(name string) {
			dir := GinkgoT().TempDir()
			ctl := filepath.Join(dir, "out", runName, "ctl")
			Expect(os.MkdirAll(ctl, 0o755)).To(Succeed())
			Expect(os.WriteFile(filepath.Join(ctl, "phase"), []byte("small\n"), 0o644)).To(Succeed())
			file := filepath.Join(ctl, name)
			Expect(os.WriteFile(file, []byte("why\n"), 0o644)).To(Succeed())
			pid := liveDriver(ctl)
			bin := filepath.Join(dir, "catbin")
			Expect(os.MkdirAll(bin, 0o755)).To(Succeed())
			cat, err := exec.LookPath("cat")
			Expect(err).NotTo(HaveOccurred())
			Expect(os.WriteFile(filepath.Join(bin, "cat"), []byte(`#!/bin/sh
[ "$1" != "`+file+`" ] || rm "$1"
exec `+cat+` "$@"
`), 0o755)).To(Succeed())

			code, out := run(append(ctlEnv(dir), "PATH="+bin+":"+os.Getenv("PATH")), "compare-ctl.sh", "status", runName)

			Expect(file).NotTo(BeAnExistingFile(), "status did not read %s", name)
			Expect(code).To(BeZero(), "status:\n%s", out)
			Expect(out).To(HavePrefix("run " + runName + ": running; phase small; driver pid " + pid))
		},
		Entry("failed", "failed"),
		Entry("waiting", "waiting"),
	)

	// The first read can miss a file the driver is publishing, and the driver
	// can remove it before the second.
	It("reads a state file removed between its two reads as absent", func() {
		dir := GinkgoT().TempDir()
		ctl := filepath.Join(dir, "out", runName, "ctl")
		Expect(os.MkdirAll(ctl, 0o755)).To(Succeed())
		Expect(os.WriteFile(filepath.Join(ctl, "phase"), []byte("small\n"), 0o644)).To(Succeed())
		file := filepath.Join(ctl, "failed")
		Expect(os.WriteFile(file, []byte("why\n"), 0o644)).To(Succeed())
		liveDriver(ctl)
		bin := filepath.Join(dir, "catbin")
		Expect(os.MkdirAll(bin, 0o755)).To(Succeed())
		cat, err := exec.LookPath("cat")
		Expect(err).NotTo(HaveOccurred())
		Expect(os.WriteFile(filepath.Join(bin, "cat"), []byte(`#!/bin/sh
if [ "$1" = "`+file+`" ]; then
	[ -e "`+file+`.read" ] || { : >"`+file+`.read"; exit 1; }
	rm "$1"
fi
exec `+cat+` "$@"
`), 0o755)).To(Succeed())

		code, out := run(append(ctlEnv(dir), "PATH="+bin+":"+os.Getenv("PATH")), "compare-ctl.sh", "status", runName)

		Expect(file).NotTo(BeAnExistingFile(), "status did not read the file twice")
		Expect(code).To(BeZero(), "status:\n%s", out)
		Expect(out).To(HavePrefix("run " + runName + ": running; phase small;"))
		Expect(out).NotTo(ContainSubstring("cat: "))
	})

	// A file that is there and cannot be read is not one that is not there. A
	// directory in its place cannot be read by root either.
	DescribeTable("status with a file it cannot read",
		func(name string) {
			dir := GinkgoT().TempDir()
			ctl := filepath.Join(dir, "out", runName, "ctl")
			file := filepath.Join(ctl, name)
			Expect(os.MkdirAll(file, 0o755)).To(Succeed())
			if name != "phase" {
				Expect(os.WriteFile(filepath.Join(ctl, "phase"), []byte("small\n"), 0o644)).To(Succeed())
			}
			liveDriver(ctl)

			code, out := run(ctlEnv(dir), "compare-ctl.sh", "status", runName)

			Expect(code).To(Equal(1), "status:\n%s", out)
			Expect(out).To(ContainSubstring("cat: " + file + ": Is a directory"))
			Expect(out).NotTo(ContainSubstring("run " + runName + ":"))
		},
		Entry("failed", "failed"),
		Entry("waiting", "waiting"),
		Entry("phase", "phase"),
	)

	// status with a unit under way (a compare.sh of the run is running) goes on
	// to the ETA whether or not the driver's log names the unit yet: with no
	// "== <unit>" line yet it must not stop early.
	Describe("status with a unit running", Ordered, func() {
		var (
			env     []string
			logPath string
		)

		BeforeAll(func() {
			dir := GinkgoT().TempDir()
			env = ctlEnv(dir)
			ctl := filepath.Join(dir, "out", runName, "ctl")
			Expect(os.MkdirAll(ctl, 0o755)).To(Succeed())
			liveCompare(dir)
			logPath = filepath.Join(ctl, "driver.log")
		})

		// No driver.log at all: a run started by `task compare` without the driver.
		It("goes on to the ETA with no driver log", func() {
			code, out := run(env, "compare-ctl.sh", "status", runName)
			Expect(code).To(BeZero(), "no driver log; want an ETA:\n%s", out)
			Expect(out).To(ContainSubstring("based on"))
		})

		DescribeTable("with a driver log",
			func(log, want string) {
				Expect(os.WriteFile(logPath, []byte(log), 0o644)).To(Succeed())
				code, out := run(env, "compare-ctl.sh", "status", runName)
				Expect(code).To(BeZero(), "driver log %q; want an ETA and %q:\n%s", log, want, out)
				Expect(out).To(ContainSubstring("based on"))
				Expect(out).To(ContainSubstring(want))
			},
			Entry("without a unit line", "no unit line yet\n", ""),
			Entry("naming the unit", "10:00:00 phase small\n10:00:01 == c-h40/vx-muro/r1\n", "unit under way: c-h40/vx-muro/r1"),
		)
	})
})
