package comparectl

// The task variables a compare run is started with must reach its background
// phases, and a resume must keep them. The phases here are a stub `task`.

import (
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

// settingsRig is a driver rig whose driver reads its plan from, and runs its
// phases with, a stub task; every unit is already finished.
func settingsRig() *driverRig {
	r := newDriverRig()
	r.env = append(r.env, "VXMC_CTL_SCENARIOS=", "VXMC_CTL_PHASES=", stubTask(r.dir, "c:40:1 b:10000:1", "rate:10000"))
	for _, u := range []string{"c-h40", "b-h10000", "rate-c-h10000"} {
		dir := filepath.Join(r.dir, "out", runName, u, "vx-muro", "r1")
		Expect(os.MkdirAll(dir, 0o755)).To(Succeed())
		Expect(os.WriteFile(filepath.Join(dir, "done"), nil, 0o644)).To(Succeed())
	}
	Expect(os.MkdirAll(r.ctl, 0o755)).To(Succeed())
	Expect(os.WriteFile(filepath.Join(r.ctl, "go-10k"), nil, 0o644)).To(Succeed())
	return r
}

// phaseCalls are the phases' task calls with settings, the variables each is
// expected to carry after its own.
func phaseCalls(settings ...string) []string {
	calls := []string{
		"compare|RUN=" + runName + "|SCENARIOS=c:40:1",
		"compare|RUN=" + runName + "|SCENARIOS=b:10000:1",
		"compare:ceilings|RUN=" + runName,
	}
	for i := range calls {
		calls[i] = strings.Join(append([]string{calls[i]}, settings...), "|")
	}
	return calls
}

// phasesOf runs the driver command with env and returns the task calls of
// the phases it then ran, once the driver has ended.
func phasesOf(r *driverRig, command string, env ...string) []string {
	log := filepath.Join(r.dir, "task.log")
	Expect(os.RemoveAll(log)).To(Succeed())
	code, out := run(append(r.env, env...), "compare-ctl.sh", command, runName)
	Expect(code).To(BeZero(), "%s: %q", command, out)
	r.waitFor("the driver to end", func() bool {
		_, err := os.Stat(filepath.Join(r.ctl, "driver.pid"))
		return strings.Count(readFile(log), "\n") == 3 && err != nil &&
			exec.Command("flock", "-n", filepath.Join(r.dir, "dlock"), "true").Run() == nil
	})
	return strings.Split(strings.TrimSpace(readFile(log)), "\n")
}

var _ = Describe("scripts/compare-ctl.sh settings", func() {
	given := []string{"VXMC_SET_DATA_DIR=/mnt/big disk", "VXMC_SET_BACKENDS=vx-muro openvoxdb", "VXMC_SET_MEMORY_MB=4096"}
	// In the order the script passes them.
	passed := []string{"BACKENDS=vx-muro openvoxdb", "MEMORY_MB=4096", "DATA_DIR=/mnt/big disk"}

	// started is a rig whose run was started with given.
	started := func() *driverRig {
		r := settingsRig()
		calls := phasesOf(r, "go10k", given...)
		// The stub's plan has the one backend, whatever it is given.
		Expect(calls).To(Equal(phaseCalls(passed...)))
		return r
	}

	It("gives the run's settings to every phase, and to a later resume's", func() {
		r := started()
		Expect(phasesOf(r, "resume")).To(Equal(phaseCalls(passed...)))
		Expect(phasesOf(r, "go10k")).To(Equal(phaseCalls(passed...)))
		Expect(phasesOf(r, "resume", given[0])).To(Equal(phaseCalls(passed...)), "the same value again")
	})

	DescribeTable("refuses a setting that contradicts the run's",
		func(command, setting, says string) {
			r := started()
			record := readFile(filepath.Join(r.ctl, "settings"))
			Expect(os.Remove(filepath.Join(r.ctl, "go-10k"))).To(Succeed())
			Expect(os.WriteFile(filepath.Join(r.ctl, "paused"), nil, 0o644)).To(Succeed())
			if command == "go10k" {
				Expect(os.Remove(filepath.Join(r.ctl, "paused"))).To(Succeed())
			}
			code, out := run(append(r.env, setting), "compare-ctl.sh", command, runName)
			Expect(code).To(Equal(1), "%q", out)
			Expect(out).To(ContainSubstring(says))
			Expect(out).To(ContainSubstring("FORCE=1"))
			Expect(readFile(filepath.Join(r.ctl, "settings"))).To(Equal(record))
			Expect(filepath.Join(r.ctl, "driver.pid")).NotTo(BeAnExistingFile())
			Expect(filepath.Join(r.ctl, "go-10k")).NotTo(BeAnExistingFile())
			if command == "resume" {
				Expect(filepath.Join(r.ctl, "paused")).To(BeAnExistingFile())
			}
		},
		Entry("resume, another value", "resume", "VXMC_SET_DATA_DIR=/mnt/other", "started with DATA_DIR=/mnt/big disk"),
		Entry("go10k, another value", "go10k", "VXMC_SET_MEMORY_MB=1", "started with MEMORY_MB=4096"),
		Entry("resume, one the run left at its default", "resume", "VXMC_SET_DURATION=1m", "started with DURATION at its default"),
	)

	It("replaces the run's settings with FORCE=1", func() {
		r := started()
		forced := []string{"BACKENDS=vx-muro openvoxdb", "DURATION=1m", "MEMORY_MB=4096", "DATA_DIR=/mnt/other"}
		Expect(phasesOf(r, "resume", "FORCE=1", "VXMC_SET_DATA_DIR=/mnt/other", "VXMC_SET_DURATION=1m")).
			To(Equal(phaseCalls(forced...)))
		Expect(phasesOf(r, "resume")).To(Equal(phaseCalls(forced...)))
	})

	// A run started before settings were recorded has none.
	It("resumes a run with no record on the defaults", func() {
		r := settingsRig()
		Expect(os.WriteFile(filepath.Join(r.ctl, "phase"), []byte("large\n"), 0o644)).To(Succeed())
		Expect(phasesOf(r, "resume")).To(Equal(phaseCalls()))
	})

	// A setting is data: task expands {{ }}, and compare.sh's task puts the
	// value inside double quotes on a shell command line.
	DescribeTable("refuses a value that a shell or task would evaluate",
		func(value string) {
			r := settingsRig()
			for _, command := range []string{"resume", "go10k"} {
				code, out := run(append(r.env, "VXMC_SET_DATA_DIR="+value), "compare-ctl.sh", command, runName)
				Expect(code).To(Equal(2), "%s: %q", command, out)
				Expect(out).To(ContainSubstring("DATA_DIR"))
			}
			Expect(filepath.Join(r.ctl, "settings")).NotTo(BeAnExistingFile())
			Expect(filepath.Join(r.ctl, "driver.pid")).NotTo(BeAnExistingFile())
		},
		Entry("command substitution", "/tmp/$(id)"),
		Entry("a variable", "/tmp/$HOME"),
		Entry("backquotes", "/tmp/`id`"),
		Entry("a double quote", `/tmp/a"b`),
		Entry("a backslash", `/tmp/a\b`),
		Entry("a second line", "/tmp/a\nMEMORY_MB=1"),
		Entry("a task template", "/tmp/{{.HOME}}"),
	)

	It("does not run phases on a record it cannot read", func() {
		r := settingsRig()
		Expect(os.WriteFile(filepath.Join(r.ctl, "settings"), []byte("DATA_DIR=/tmp/$(id)\n"), 0o644)).To(Succeed())
		code, out := r.ctlCmd("drive", runName)
		Expect(code).To(Equal(1), "%q", out)
		Expect(out).To(ContainSubstring("settings: not a setting"))
		Expect(filepath.Join(r.dir, "task.log")).NotTo(BeAnExistingFile())
	})

	// Through the real Taskfile: the control tasks hand the variables to the
	// script, and `task compare` takes them as the script passes them.
	DescribeTable("takes task variables from the control tasks",
		func(task string) {
			r, taskRun := controlTasks()
			marker := filepath.Join(r.dir, "evaluated")

			out, err := taskRun(nil, task, "DATA_DIR=$(touch "+marker+")")
			Expect(err).To(HaveOccurred(), "%s", out)
			Expect(marker).NotTo(BeAnExistingFile())

			out, err = taskRun(nil, task, "DATA_DIR=/mnt/big disk", "BACKENDS=vx-muro openvoxdb", "DURATION=1m", "IDLE=2s",
				"MEMORY_MB=4096", "BACKEND_CPUS=0-1", "CLIENT_CPUS=2,3")
			Expect(err).NotTo(HaveOccurred(), "%s", out)
			Expect(readFile(filepath.Join(r.ctl, "settings"))).To(Equal("BACKENDS=vx-muro openvoxdb\nDURATION=1m\n" +
				"IDLE=2s\nMEMORY_MB=4096\nBACKEND_CPUS=0-1\nCLIENT_CPUS=2,3\nDATA_DIR=/mnt/big disk\n"))
		},
		Entry("compare:resume", "compare:resume"),
		Entry("compare:10k", "compare:10k"),
		Entry("compare:full", "compare:full"),
	)

	DescribeTable("says where the stores go",
		func(want string, given ...string) {
			_, taskRun := controlTasks()
			out, err := taskRun(nil, "compare:full", given...)
			Expect(err).NotTo(HaveOccurred(), "%s", out)
			Expect(string(out)).To(MatchRegexp(`(?m) stores go under ` + want + ` \(DATA_DIR\)$`))
		},
		Entry("the default, in the test output directory", `\S+/compare-data`),
		Entry("the one given", "/mnt/big disk", "DATA_DIR=/mnt/big disk"),
	)

	DescribeTable("says what the run targets",
		func(backends, names string, want ...string) {
			r, taskRun := controlTasks()
			var given []string
			if backends != "" {
				given = []string{"BACKENDS=" + backends}
			}
			realPlan := []string{"VXMC_CTL_SCENARIOS="}
			out, err := taskRun(realPlan, "compare:full", given...)
			Expect(err).NotTo(HaveOccurred(), "%s", out)
			var got []string
			for _, line := range strings.Split(string(out), "\n") {
				if _, target, ok := strings.Cut(line, " target: "); ok {
					got = append(got, target)
				}
			}
			Expect(got).To(Equal(want))
			r.waitFor("the driver to name them", func() bool {
				return strings.Contains(readFile(filepath.Join(r.ctl, "driver.log")), "phase small targets "+names+"; scenarios ")
			})
			status, err := taskRun(realPlan, "compare:status")
			Expect(err).NotTo(HaveOccurred(), "%s", status)
			Expect(string(status)).To(ContainSubstring("\ntargets: " + names + "\n"))
		},
		Entry("all by default", "", "vx-muro, vx-muro-queued, openvoxdb",
			"vx-muro (default mode: a command is answered once stored)",
			"vx-muro-queued (vx-muro with command_ack: queued: answered once queued)",
			"openvoxdb (stock OpenVoxDB with PostgreSQL)"),
		Entry("those given", "openvoxdb vx-muro", "openvoxdb, vx-muro",
			"openvoxdb (stock OpenVoxDB with PostgreSQL)",
			"vx-muro (default mode: a command is answered once stored)"),
	)

	// The plan and the estimate come from `task --dry` of the real Taskfile
	// with the run's settings.
	It("plans and estimates a run with its settings", func() {
		r := newDriverRig()
		r.env = append(r.env, "VXMC_CTL_SCENARIOS=", "VXMC_CTL_PHASES=")
		Expect(os.MkdirAll(r.ctl, 0o755)).To(Succeed())
		Expect(os.WriteFile(filepath.Join(r.ctl, "settings"), []byte("BACKENDS=openvoxdb\nDURATION=1m\n"), 0o644)).To(Succeed())
		bindir := filepath.Join(r.dir, "out", ".bin")
		Expect(os.MkdirAll(bindir, 0o755)).To(Succeed())
		Expect(os.WriteFile(filepath.Join(bindir, "compareeta"), []byte("#!/bin/sh\necho \"eta $*\"\n"), 0o755)).To(Succeed())
		code, out := r.ctlCmd("status", runName)
		Expect(code).To(BeZero(), "status: %q", out)
		Expect(out).To(ContainSubstring(" -backends openvoxdb -paced 1m "))
	})
})

// controlTasks is a driver rig for running the real control tasks: the plan
// and the phases are stubs, and TEST_DIR/compare, which the tasks give the
// script, is the rig's out directory.
func controlTasks() (*driverRig, func(env []string, task string, vars ...string) (string, error)) {
	r := newDriverRig()
	r.env = append(r.env, "VXMC_CTL_SCENARIOS="+rigScenarios, "VXMC_CTL_PHASES=true;true;true", "VXMC_CTL_BACKOFF=0")
	Expect(os.MkdirAll(r.ctl, 0o755)).To(Succeed())
	Expect(os.Symlink("out", filepath.Join(r.dir, "compare"))).To(Succeed())
	// The driver ends by itself, its phases finishing no unit.
	DeferCleanup(func() {
		r.waitFor("the driver to end", func() bool {
			return exec.Command("flock", "-n", filepath.Join(r.dir, "dlock"), "true").Run() == nil
		})
	})
	return r, func(env []string, task string, vars ...string) (string, error) {
		cmd := exec.Command("task", append([]string{"-d", repo(), task, "RUN=" + runName, "TEST_DIR=" + r.dir}, vars...)...)
		cmd.Env = append(append(os.Environ(), r.env...), env...)
		out, err := cmd.CombinedOutput()
		return string(out), err
	}
}

var _ = Describe("compare control tasks and FORCE", func() {
	// FORCE, as a task variable or exported, lets a resume go on over a
	// changed provenance and replace a recorded setting; given both ways,
	// the variable decides.
	DescribeTable("takes FORCE",
		func(task, exported, variable string, forced bool) {
			r, taskRun := controlTasks()
			keyRun(r.env, r.dir, func(v map[string]any) { v["common"].(map[string]any)["harness"] = "old" })
			record := filepath.Join(r.ctl, "settings")
			Expect(os.WriteFile(record, []byte("DATA_DIR=/mnt/a\n"), 0o644)).To(Succeed())
			vars := []string{"DATA_DIR=/mnt/b"}
			if variable != "" {
				vars = append(vars, "FORCE="+variable)
			}
			out, err := taskRun([]string{"FORCE=" + exported}, task, vars...)
			if forced {
				Expect(err).NotTo(HaveOccurred(), "%s", out)
				Expect(readFile(record)).To(Equal("DATA_DIR=/mnt/b\n"))
			} else {
				Expect(err).To(HaveOccurred(), "%s", out)
				Expect(out).To(ContainSubstring("provenance differs"))
				Expect(readFile(record)).To(Equal("DATA_DIR=/mnt/a\n"))
			}
		},
		Entry("resume, a variable", "compare:resume", "", "1", true),
		Entry("10k, a variable", "compare:10k", "", "1", true),
		Entry("full, a variable", "compare:full", "", "1", true),
		Entry("resume, exported", "compare:resume", "1", "", true),
		Entry("10k, exported", "compare:10k", "1", "", true),
		Entry("resume, a variable over an exported 0", "compare:resume", "0", "1", true),
		Entry("10k, a variable over an exported 0", "compare:10k", "0", "1", true),
		Entry("resume, a variable 0 over an exported 1", "compare:resume", "1", "0", false),
		Entry("resume, neither", "compare:resume", "", "", false),
	)

	// The same for the settings alone, the provenance unchanged.
	It("replaces a setting with FORCE as a task variable", func() {
		r, taskRun := controlTasks()
		record := filepath.Join(r.ctl, "settings")
		Expect(os.WriteFile(record, []byte("DATA_DIR=/mnt/a\n"), 0o644)).To(Succeed())
		out, err := taskRun([]string{"FORCE="}, "compare:resume", "DATA_DIR=/mnt/b")
		Expect(err).To(HaveOccurred(), "%s", out)
		Expect(out).To(ContainSubstring("FORCE=1"))
		out, err = taskRun([]string{"FORCE="}, "compare:resume", "DATA_DIR=/mnt/b", "FORCE=1")
		Expect(err).NotTo(HaveOccurred(), "%s", out)
		Expect(readFile(record)).To(Equal("DATA_DIR=/mnt/b\n"))
	})
})

var _ = Describe("scripts/compare-ctl.sh records settings", func() {
	// A resume that does not start the run leaves no trace of its settings,
	// so that a retry with others is not held to them.
	DescribeTable("only once the run starts",
		func(before string, env ...string) {
			r := newDriverRig()
			Expect(os.MkdirAll(r.ctl, 0o755)).To(Succeed())
			record := filepath.Join(r.ctl, "settings")
			if before != "" {
				Expect(os.WriteFile(record, []byte(before), 0o644)).To(Succeed())
			}
			release := holdLock(filepath.Join(r.dir, "dlock")) // another driver
			code, out := run(append(r.env, env...), "compare-ctl.sh", "resume", runName)
			Expect(code).To(Equal(75), "%q", out)
			if before == "" {
				Expect(record).NotTo(BeAnExistingFile())
			} else {
				Expect(readFile(record)).To(Equal(before))
			}
			release()
		},
		Entry("a first resume", "", "VXMC_SET_DATA_DIR=/mnt/a"),
		Entry("a forced one over a record", "DATA_DIR=/mnt/a\n", "VXMC_SET_DATA_DIR=/mnt/b", "FORCE=1"),
	)
})

// A backend compare.sh does not know would fail every phase, and the driver
// would try each again: the control script refuses it before it starts one.
var _ = Describe("scripts/compare-ctl.sh backends", func() {
	const valid = "vx-muro vx-muro-queued openvoxdb"

	DescribeTable("refuses", func(command, recorded string, env []string, want string) {
		r := newDriverRig()
		Expect(os.MkdirAll(r.ctl, 0o755)).To(Succeed())
		record := filepath.Join(r.ctl, "settings")
		if recorded != "" {
			Expect(os.WriteFile(record, []byte(recorded), 0o644)).To(Succeed())
		}
		code, out := run(append(r.env, env...), "compare-ctl.sh", command, runName)
		Expect(code).To(Equal(2), "%q", out)
		Expect(out).To(ContainSubstring(want))
		Expect(out).To(ContainSubstring("valid backends: " + valid))
		Expect(readFile(record)).To(Equal(recorded))
		Expect(filepath.Join(r.ctl, "driver.log")).NotTo(BeAnExistingFile(), "a driver was started")
	},
		Entry("one given to go10k", "go10k", "", []string{"VXMC_SET_BACKENDS=voxgraph openvoxdb"}, "unknown backend voxgraph"),
		Entry("one given to resume, FORCE=1 or not", "resume", "", []string{"VXMC_SET_BACKENDS=openvoxdb voxgraph", "FORCE=1"}, "unknown backend voxgraph"),
		Entry("a list with commas", "resume", "", []string{"VXMC_SET_BACKENDS=vx-muro,openvoxdb"}, "unknown backend vx-muro,openvoxdb"),
		Entry("a pattern, not expanded", "resume", "", []string{"VXMC_SET_BACKENDS=*"}, "unknown backend *"),
		Entry("a blank list", "resume", "", []string{"VXMC_SET_BACKENDS= "}, "no backend"),
		Entry("one the run has recorded", "resume", "BACKENDS=voxgraph openvoxdb\n", nil, "unknown backend voxgraph"),
		Entry("one given over another record", "resume", "BACKENDS=openvoxdb\n", []string{"VXMC_SET_BACKENDS=voxgraph"}, "unknown backend voxgraph"),
	)

	It("replaces a recorded unknown one with FORCE=1", func() {
		r := newDriverRig()
		Expect(os.MkdirAll(r.ctl, 0o755)).To(Succeed())
		record := filepath.Join(r.ctl, "settings")
		Expect(os.WriteFile(record, []byte("BACKENDS=voxgraph\n"), 0o644)).To(Succeed())
		code, out := run(append(r.env, "VXMC_SET_BACKENDS="+valid, "FORCE=1"), "compare-ctl.sh", "resume", runName)
		Expect(code).To(BeZero(), "%q", out)
		Expect(readFile(record)).To(Equal("BACKENDS=" + valid + "\n"))
	})

	It("knows the backends compare.sh does", func() {
		Expect(readFile(filepath.Join(repo(), "scripts", "compare.sh"))).To(
			ContainSubstring(`case "$b" in ` + strings.ReplaceAll(valid, " ", " | ") + `) ;;`))
	})
})

// The guard's limits reach a run through the environment its driver starts
// with. compare.sh refuses a bad one, but the driver takes that for a phase to
// retry, and keeps the environment: the control script refuses it first.
var _ = Describe("scripts/compare-ctl.sh guard limits", func() {
	DescribeTable("refuses one the guard cannot read",
		func(command, limit, flag string, env ...string) {
			r := newDriverRig()
			keyRun(r.env, r.dir, func(map[string]any) {}, rigUnits["small"])
			Expect(os.MkdirAll(r.ctl, 0o755)).To(Succeed())
			paused := filepath.Join(r.ctl, "paused")
			if command == "resume" {
				Expect(os.WriteFile(paused, nil, 0o644)).To(Succeed())
			}
			code, out := run(append(append(r.env, limit+"=12GB"), env...), "compare-ctl.sh", command, runName)
			Expect(code).To(Equal(2), "%q", out)
			Expect(out).To(And(ContainSubstring(limit), ContainSubstring(flag+`: byte count "12GB"`)))
			for _, f := range []string{"driver.pid", "driver.log", "settings", "go-10k", "force-supersede"} {
				Expect(filepath.Join(r.ctl, f)).NotTo(BeAnExistingFile())
			}
			if command == "resume" {
				Expect(paused).To(BeAnExistingFile(), "a refused resume ended the pause")
			}
			Expect(filepath.Join(r.dir, "out", runName, rigUnits["small"], "done")).To(BeAnExistingFile())
			Expect(filepath.Join(r.dir, "out", runName, "superseded")).NotTo(BeADirectory())
			Expect(r.order()).To(BeEmpty(), "want no phase started")
		},
		Entry("resume, free space", "resume", "VXMC_GUARD_MIN_FREE", "-min-free"),
		Entry("resume, available memory", "resume", "VXMC_GUARD_MIN_AVAILABLE", "-min-available"),
		Entry("resume, swap growth", "resume", "VXMC_GUARD_MAX_SWAP_GROWTH", "-max-swap-growth"),
		Entry("resume, forced", "resume", "VXMC_GUARD_MIN_FREE", "-min-free", "FORCE=1"),
		Entry("go10k", "go10k", "VXMC_GUARD_MIN_FREE", "-min-free"),
	)

	It("starts the run with limits the guard reads", func() {
		r := newDriverRig()
		r.env = append(r.env, "VXMC_GUARD_MIN_FREE=12G", "VXMC_GUARD_MIN_AVAILABLE=1g", "VXMC_GUARD_MAX_SWAP_GROWTH=0")
		r.go10k()
		r.waitFor("the run to complete", func() bool { return r.phase() == "complete" })
		Expect(r.order()).To(Equal("small,large,ceilings"))
	})

	// As the maintainer documentation says to do it.
	It("changes a live driver's limits only by a new driver", func() {
		r := newDriverRig()
		r.set("small", "hold", "")
		code, out := r.ctlCmd("resume", runName)
		Expect(code).To(BeZero(), "%q", out)
		r.waitFor("small to start", func() bool { return r.order() == "small" })
		pidFile := filepath.Join(r.ctl, "driver.pid")
		first := strings.TrimSpace(readFile(pidFile))
		limits := append(r.env, "VXMC_GUARD_MIN_FREE=12G")

		code, out = r.ctlCmd("pause", runName)
		Expect(code).To(BeZero(), "%q", out)
		r.release("small")
		r.waitFor("the driver to wait", func() bool { return strings.Contains(r.log(), "paused during phase small") })
		code, out = run(limits, "compare-ctl.sh", "resume", runName)
		Expect(code).To(BeZero(), "%q", out)
		Expect(out).To(ContainSubstring("continues the run"))
		Expect(readFile("/proc/" + first + "/environ")).NotTo(ContainSubstring("VXMC_GUARD_MIN_FREE"))

		r.waitFor("the gate", func() bool { return r.phase() == "waiting-10k" })
		code, out = r.ctlCmd("stop", runName)
		Expect(code).To(BeZero(), "%q", out)
		code, out = run(limits, "compare-ctl.sh", "resume", runName)
		Expect(code).To(BeZero(), "%q", out)
		Expect(out).To(ContainSubstring("driver started"))
		r.waitFor("the new driver", func() bool {
			pid := strings.TrimSpace(readFile(pidFile))
			return pid != first && strings.Contains(readFile("/proc/"+pid+"/environ"), "VXMC_GUARD_MIN_FREE=12G\x00")
		})
	})
})

// planStub puts a `task` on PATH whose --dry logs each call in dry.log and
// fails after the first `good` of them; its phases run onPhase.
func planStub(r *driverRig, good int, onPhase string) {
	bin := filepath.Join(r.dir, "planbin")
	Expect(os.MkdirAll(bin, 0o755)).To(Succeed())
	dry := filepath.Join(r.dir, "dry.log")
	Expect(os.WriteFile(filepath.Join(bin, "task"), []byte(`#!/bin/bash
case " $* " in
*" --dry "*)
	echo "$*" >>"`+dry+`"
	[ "$(wc -l <"`+dry+`")" -le `+strconv.Itoa(good)+` ] || exit 1
	case " $* " in
	*" compare:matrix "*) echo '`+dryLine("c:40:1")+`' >&2 ;;
	*) echo '`+dryLine("rate:10000")+`' >&2 ;;
	esac ;;
*) `+onPhase+` ;;
esac
`), 0o755)).To(Succeed())
	r.env = append(r.env, "VXMC_CTL_SCENARIOS=", "VXMC_CTL_PHASES=", "PATH="+bin+":"+os.Getenv("PATH"))
	for _, u := range []string{"c-h40", "rate-c-h10000"} {
		dir := filepath.Join(r.dir, "out", runName, u, "vx-muro", "r1")
		Expect(os.MkdirAll(dir, 0o755)).To(Succeed())
		Expect(os.WriteFile(filepath.Join(dir, "done"), nil, 0o644)).To(Succeed())
	}
	Expect(os.MkdirAll(r.ctl, 0o755)).To(Succeed())
	Expect(os.WriteFile(filepath.Join(r.ctl, "go-10k"), nil, 0o644)).To(Succeed())
}

var _ = Describe("scripts/compare-ctl.sh plan", func() {
	// The plan is the run's for its settings: a later `task --dry` failing
	// must not stop a run whose settings are the same.
	It("is read once while the settings are unchanged", func() {
		r := newDriverRig()
		planStub(r, 2, ":")
		code, out := r.ctlCmd("drive", runName)
		Expect(code).To(BeZero(), "drive: %q", out)
		Expect(strings.Count(readFile(filepath.Join(r.dir, "dry.log")), "\n")).To(Equal(2))
	})

	It("is read again when the settings change", func() {
		r := newDriverRig()
		planStub(r, 4, `echo BACKENDS=openvoxdb >"`+filepath.Join(r.ctl, "settings")+`"`)
		code, out := r.ctlCmd("drive", runName)
		Expect(code).To(BeZero(), "drive: %q", out)
		calls := strings.Split(strings.TrimSpace(readFile(filepath.Join(r.dir, "dry.log"))), "\n")
		Expect(calls).To(HaveLen(4))
		Expect(calls[2:]).To(HaveEach(ContainSubstring("BACKENDS=openvoxdb")))
	})

	DescribeTable("names a settings file it cannot use",
		func(write func(path string), says string) {
			r := newDriverRig()
			planStub(r, 2, ":")
			record := filepath.Join(r.ctl, "settings")
			write(record)
			code, out := r.ctlCmd("drive", runName)
			Expect(code).To(Equal(1), "drive: %q", out)
			Expect(readFile(filepath.Join(r.ctl, "failed"))).To(And(ContainSubstring(record+says), Not(ContainSubstring("--dry"))))
			_, out = r.ctlCmd("status", runName)
			Expect(out).To(ContainSubstring("WARNING: cannot list the run's units (" + record + says))
		},
		Entry("a line that is no setting", func(p string) {
			Expect(os.WriteFile(p, []byte("NOPE=1\n"), 0o644)).To(Succeed())
		}, ": not a setting"),
		Entry("not a readable file", func(p string) { Expect(os.Mkdir(p, 0o755)).To(Succeed()) }, ": cannot be read"),
	)
})

// splitCPUs are compare.sh's default backend and generator CPU lists.
func splitCPUs() (backend, client string) {
	out, err := exec.Command("bash", "-c",
		`set -euo pipefail; root=$1; . "$root/scripts/compare-fingerprint.sh"; default_cpus; echo "$backend_cpus $client_cpus"`,
		"bash", repo()).Output()
	Expect(err).NotTo(HaveOccurred())
	lists := strings.Fields(string(out))
	Expect(lists).To(HaveLen(2), "%q", out)
	return lists[0], lists[1]
}

// measuredRun is a driver rig whose run has no record of settings, only a
// finished unit and a versions.json of one measured with the defaults, as
// changed by measured.
func measuredRun(measured map[string]any) *driverRig {
	r := newDriverRig()
	backend, client := splitCPUs()
	keyRun(r.env, r.dir, func(v map[string]any) {
		common := v["common"].(map[string]any)
		for k, value := range map[string]any{
			"backend_cpus": backend, "client_cpus": client, "memory_budget_mb": 24576, "paced": "5m", "idle": "30s",
			"ceiling_rates": "5,10,20,40,80,160", "ceiling_step": "3m", "ceiling_sizes": "",
			"noise_max_cores": "1", "noise_max_swap_mib_per_sec": "1",
		} {
			common[k] = value
		}
		for k, value := range measured {
			common[k] = value
		}
	}, rigUnits["small"])
	Expect(os.MkdirAll(r.ctl, 0o755)).To(Succeed())
	return r
}

// A run's finished units count only while the settings stay what they were
// measured with, whether or not the run has a record of them.
var _ = Describe("scripts/compare-ctl.sh measured settings", func() {
	DescribeTable("refuses settings other than the run's measurements",
		func(command string, measured map[string]any, env []string, says ...string) {
			r := measuredRun(measured)
			if command == "resume" {
				Expect(os.WriteFile(filepath.Join(r.ctl, "paused"), nil, 0o644)).To(Succeed())
			}
			code, out := run(append(r.env, env...), "compare-ctl.sh", command, runName)
			Expect(code).To(Equal(1), "%q", out)
			for _, s := range says {
				Expect(out).To(ContainSubstring(s))
			}
			Expect(out).To(ContainSubstring("FORCE=1"))
			for _, f := range []string{"settings", "go-10k", "driver.pid", "force-supersede"} {
				Expect(filepath.Join(r.ctl, f)).NotTo(BeAnExistingFile())
			}
			if command == "resume" {
				Expect(filepath.Join(r.ctl, "paused")).To(BeAnExistingFile())
			}
		},
		Entry("a given value", "resume", nil, []string{"VXMC_SET_DURATION=1m"},
			"DURATION: measured with 5m, would now be 1m"),
		Entry("a default that differs", "resume", map[string]any{"paced": "10m"}, nil,
			"DURATION: measured with 10m, would now be 5m"),
		Entry("a default, through go10k", "go10k", map[string]any{"paced": "10m"}, nil,
			"DURATION: measured with 10m, would now be 5m"),
		Entry("every one that differs", "resume", map[string]any{"idle": "1m", "memory_budget_mb": 4096}, nil,
			"IDLE: measured with 1m, would now be 30s", "MEMORY_MB: measured with 4096, would now be 24576"),
		Entry("the CPU lists", "resume", map[string]any{"backend_cpus": "0", "client_cpus": "0"}, nil,
			"BACKEND_CPUS: measured with 0, would now be", "CLIENT_CPUS: measured with 0, would now be"),
		Entry("the ceilings' rates", "resume", map[string]any{"ceiling_rates": "1,2"}, nil,
			"VXMC_CEILING_RATES: measured with 1,2, would now be 5,10,20,40,80,160"),
		Entry("the noise limit, from the environment", "resume", nil, []string{"VXMC_NOISE_MAX_CORES=3"},
			"VXMC_NOISE_MAX_CORES: measured with 1, would now be 3"),
	)

	DescribeTable("resumes",
		func(measured map[string]any, env ...string) {
			r := measuredRun(measured)
			code, out := run(append(r.env, env...), "compare-ctl.sh", "resume", runName)
			Expect(code).To(BeZero(), "%q", out)
			Expect(out).To(ContainSubstring("driver started"))
		},
		Entry("with defaults that match", nil),
		Entry("given the measured value", map[string]any{"paced": "10m"}, "VXMC_SET_DURATION=10m"),
		Entry("given the measured ceiling rates", map[string]any{"ceiling_rates": "1,2"}, "VXMC_CEILING_RATES=1,2"),
		Entry("over a difference with FORCE=1", map[string]any{"paced": "10m"}, "FORCE=1"),
	)

	// Unchecked settings could move every finished unit aside.
	It("refuses to resume when the settings cannot be checked", func() {
		r := measuredRun(nil)
		Expect(os.WriteFile(filepath.Join(r.ctl, "paused"), nil, 0o644)).To(Succeed())
		code, out := run(append(r.env, brokenTask(r.dir)...), "compare-ctl.sh", "resume", runName)
		Expect(code).To(Equal(1), "%q", out)
		Expect(out).To(ContainSubstring("cannot check the settings"))
		for _, f := range []string{"settings", "driver.pid", "force-supersede"} {
			Expect(filepath.Join(r.ctl, f)).NotTo(BeAnExistingFile())
		}
		Expect(filepath.Join(r.ctl, "paused")).To(BeAnExistingFile())
	})

	// A running driver keeps its own environment: a resume's cannot change
	// what comes from it, so only its task variables are checked.
	It("does not hold a running driver to this shell's environment", func() {
		r := measuredRun(map[string]any{"ceiling_rates": "1,2"})
		liveDriver(r.ctl)
		code, out := run(append(r.env, "VXMC_SET_DURATION=1m"), "compare-ctl.sh", "resume", runName)
		Expect(code).To(Equal(1), "%q", out)
		Expect(out).NotTo(ContainSubstring("VXMC_CEILING_RATES"))
		code, out = r.ctlCmd("resume", runName)
		Expect(code).To(BeZero(), "%q", out)
		Expect(out).To(ContainSubstring("continues the run"))
	})

	// The 10,000-host part is allowed only by a go10k that goes through: a
	// later plain resume must not run it because a refused one was tried.
	DescribeTable("allows the 10,000-host part only once go10k goes through",
		func(refuse func(r *driverRig), status int) {
			r := newDriverRig()
			Expect(os.MkdirAll(r.ctl, 0o755)).To(Succeed())
			refuse(r)
			code, out := r.ctlCmd("go10k", runName)
			Expect(code).To(Equal(status), "%q", out)
			Expect(filepath.Join(r.ctl, "go-10k")).NotTo(BeAnExistingFile())
		},
		Entry("refused for a changed provenance", func(r *driverRig) {
			keyRun(r.env, r.dir, func(v map[string]any) { v["common"].(map[string]any)["harness"] = "old" }, rigUnits["small"])
		}, 1),
		Entry("refused for another driver", func(r *driverRig) {
			DeferCleanup(holdLock(filepath.Join(r.dir, "dlock")))
		}, 75),
	)
})
