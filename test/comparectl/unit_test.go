package comparectl

// These specs run scripts/compare.sh's units to their end against stubs of
// everything that would touch the machine: podman, go, curl, git, sqlite3,
// taskset and the run's generator (bin/load), which the stub go "builds".

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

// unitStubs are the commands put first on PATH. $FAKE is the spec's
// directory: they log to it and read from it how to behave.
var unitStubs = map[string]string{
	// podman logs every invocation, and for `run` the environment the
	// container would get (-e NAME=VALUE, or -e NAME from this process's).
	"podman": `#!/bin/bash
echo "$*" >>"$FAKE/podman.log"
case "$1" in
--version) echo "podman version 0.0.0-stub" ;;
image) [ "$2" = inspect ] && echo "id-stub" || exit 1 ;;
container) exit 1 ;;
pull | tag | build | stop | logs | top) ;;
rm) while [ -e "$FAKE/slowrm" ]; do : >"$FAKE/removing"; sleep 0.05; done ;;
exec) # $2 the container, then the command in it
	case "$*" in
	*"ls -d"*) echo /etc/stub.conf ;;
	# pg_pinned's waiting shell and the touch that releases it run here, on
	# the host's /tmp: the script takes the waiting process by its name, sh.
	*'while [ ! -e'* | *" touch /tmp/"*) shift 2; exec "$@" ;;
	*pg_database_size*) echo 1234 ;;
	*pg_total_relation_size*) printf 'catalogs,100\nfacts,50\n' ;;
	*"Scheduling retry"*) echo 3 ;;
	esac ;;
unshare) shift; exec "$@" ;;
inspect) # $FAKE/stopped names a container that has exited
	case "$3" in
	*State.Running*) [ "$4" != "$(cat "$FAKE/stopped" 2>/dev/null)" ] && echo true || echo false ;;
	*) echo 999999999 ;; # no such process
	esac ;;
run)
	if [ "$2" = --rm ]; then echo stub-version; exit; fi
	while [ $# -gt 0 ]; do
		case "$1" in
		*:/var/lib/postgresql/data:Z) # the unit's PostgreSQL data, as initdb leaves it
			echo "${1%%:*}" >"$FAKE/pgdir"
			mkdir -p "${1%%:*}/pgdata"
			echo 16 >"${1%%:*}/pgdata/PG_VERSION" ;;
		*:/opt/puppetlabs/server/data/puppetdb:Z) echo queued >"${1%%:*}/queue" ;;
		esac
		if [ "$1" = -e ]; then
			shift
			case "$1" in
			*=*) echo "$1" >>"$FAKE/env.log" ;;
			*) echo "$1=${!1}" >>"$FAKE/env.log" ;;
			esac
			case "$1" in VXMC_PG_PASSWORD*) printf %s "${VXMC_PG_PASSWORD}" >"$FAKE/pdbpass" ;; esac
		fi
		shift
	done ;;
cp)
	case "$2" in
	*:/etc/puppetlabs/puppetdb/.) # as the entrypoint leaves it
		mkdir -p "$3/conf.d"
		printf '[database]\nusername = openvoxdb\npassword = %s\n' "$(cat "$FAKE/pdbpass")" >"$3/conf.d/database.ini" ;;
	*) echo stub >"$3" ;;
	esac ;;
*) echo "stub podman: unexpected: $*" >&2; exit 97 ;;
esac
`,
	"go": `#!/bin/bash
case "$1" in
version) echo "go version stub" ;;
list) ;;
build)
	case "$3" in
	*/load) cp "$FAKE/load" "$3" ;;
	*) echo stub >"$3" ;;
	esac ;;
*) echo "stub go: unexpected: $*" >&2; exit 97 ;;
esac
`,
	// With $FAKE/listen, the first wait for a started backend says so
	// (waiting) and holds until the spec has opened a port (listening).
	"curl": `#!/bin/bash
[ ! -e "$FAKE/stopped" ] || { printf 000; exit 7; } # nothing answers
if [ -e "$FAKE/listen" ]; then
	: >"$FAKE/waiting"
	while [ ! -e "$FAKE/listening" ]; do sleep 0.05; done
fi
case "${!#}" in
*/puppetdb-status) echo '{"status":{"queue_depth":0}}' ;;
*/pdb/query/v4/nodes) # what a restored OpenVoxDB holds: $FAKE/restored hosts
	jq -nc --argjson n "$(cat "$FAKE/restored" 2>/dev/null || echo 40)" '[range($n) | {catalog_timestamp: "t"}]' ;;
*/nodes/host00000*) printf 200 ;;
*) printf 404 ;;
esac
`,
	"git": `#!/bin/sh
case "$3" in rev-parse) echo abc1234 ;; esac
`,
	"sqlite3": `#!/bin/sh
case "$*" in *-json*) echo '[]' ;; esac
`,
	// Nothing stays cached. Not every host has the real one: Ubuntu's is in
	// util-linux-extra.
	"fincore": "#!/bin/sh\necho 0\n",
	"pg_dump": `#!/bin/sh
echo dump >"$(cat "$FAKE/pgdir")/backup.dump"
`,
	"pg_restore": "#!/bin/sh\n",
	// The user compare.sh finds, $FAKE/uid: not root, whoever runs the specs.
	"id": `#!/bin/sh
cat "$FAKE/uid" 2>/dev/null || echo 1000
`,
	// The backend CPUs' count, $FAKE/ncpu.
	"nproc": `#!/bin/sh
cat "$FAKE/ncpu" 2>/dev/null || echo 8
`,
	"taskset": `#!/bin/bash
[ "$1" = -c ] || exit 0
shift 2
exec "$@"
`,
}

// fakeLoad is the generator. Files in $FAKE: need (diskplan's estimate),
// guard (stop: the guard crosses a limit; broken: it fails; real: realload
// guards, its pid in guard.pid), exit (the
// measuring run's exit code), realload (the real generator, which then checks
// the guard's limits), noisy (how many more runs the host's noise
// contaminates), outliers (repeats to name, once), stale (units to name as
// built differently, once) and block (the measuring run never ends). It logs
// each measuring run in runs.log, a ceiling's sizes in sizes.log and every
// call's arguments in argv.log.
const fakeLoad = `#!/bin/bash
{ printf '%s\x1f' "$@"; echo; } >>"$FAKE/argv.log"
args=("$@")
cmd=$1
shift
declare -A opt
while [ $# -gt 1 ]; do opt[$1]=$2; shift 2; done
case "$cmd" in
diskplan) cat "$FAKE/need" 2>/dev/null || echo 0 ;;
setup)
	mkdir -p "${opt[-dir]}/data" "${opt[-dir]}/pki"
	echo 'log_level: error' >"${opt[-dir]}/vx-muro.yaml"
	: >"${opt[-dir]}/data/vx-muro.db" ;;
guard)
	if [ "$1" = -check ]; then
		[ ! -e "$FAKE/realload" ] || exec "$FAKE/realload" "${args[@]}"
		exit 0
	fi
	report=${opt[-report]}
	trap 'exit 0' TERM
	: >"${report%/*}/guard.ready"
	case "$(cat "$FAKE/guard" 2>/dev/null)" in
	stop) echo '{"stopped":"low disk"}' >"$report"; exit 3 ;;
	broken) exit 4 ;;
	real)
		echo $$ >"$FAKE/guard.pid"
		exec "$FAKE/realload" "${args[@]}" -every 10ms ;;
	esac
	while :; do sleep 0.05; done ;;
compare | ceiling)
	out=${opt[-out]}
	echo "$out" >>"$FAKE/runs.log"
	[ -z "${opt[-sizes]}" ] || echo "${opt[-sizes]}" >>"$FAKE/sizes.log"
	[ ! -e "$FAKE/block" ] || { : >"$FAKE/blocked"; exec sleep 600; }
	# A guard that is going to stop the unit finds it still running.
	[ ! -e "$FAKE/guard" ] || exec sleep 60
	while [ ! -e "${out%/*}/guard.ready" ]; do sleep 0.05; done
	noisy=$(cat "$FAKE/noisy" 2>/dev/null || echo 0)
	if [ "$noisy" -gt 0 ]; then
		echo '{"contaminated":"cpu"}' >"$out"
		echo $((noisy - 1)) >"$FAKE/noisy"
	else
		echo '{}' >"$out"
	fi
	exit "$(cat "$FAKE/exit" 2>/dev/null || echo 0)" ;;
outliers)
	cat "$FAKE/outliers" 2>/dev/null
	rm -f "$FAKE/outliers" ;;
quiet) sleep 1 ;; # as the real wait, long enough that set-aside names (to the second) differ
stale)
	cat "$FAKE/stale" 2>/dev/null
	rm -f "$FAKE/stale" ;;
summarize) ;;
*) echo "fake load: unexpected: $cmd" >&2; exit 97 ;;
esac
`

// buildLoad builds the real generator in dir and returns its path.
func buildLoad(dir string) string {
	bin := filepath.Join(dir, "realload")
	build := exec.Command("go", "build", "-o", bin, "./test/load")
	build.Dir = repo()
	out, err := build.CombinedOutput()
	Expect(err).NotTo(HaveOccurred(), "build: %s", out)
	return bin
}

// unitRig runs compare.sh's units for the run against the stubs.
type unitRig struct {
	dir, fake string
	limits    []string // VXMC_GUARD_* settings other than env's
}

func newUnitRig() *unitRig {
	dir := GinkgoT().TempDir()
	r := &unitRig{dir: dir, fake: filepath.Join(dir, "fake")}
	Expect(os.MkdirAll(filepath.Join(r.fake, "bin"), 0o755)).To(Succeed())
	for name, body := range unitStubs {
		Expect(os.WriteFile(filepath.Join(r.fake, "bin", name), []byte(body), 0o755)).To(Succeed())
	}
	Expect(os.WriteFile(filepath.Join(r.fake, "load"), []byte(fakeLoad), 0o755)).To(Succeed())
	return r
}

func (r *unitRig) set(name, value string) {
	Expect(os.WriteFile(filepath.Join(r.fake, name), []byte(value), 0o644)).To(Succeed())
}

// env points compare.sh at the stubs.
func (r *unitRig) env() []string {
	return append([]string{
		"FAKE=" + r.fake, "PATH=" + filepath.Join(r.fake, "bin") + ":" + os.Getenv("PATH"),
		"VXMC_COMPARE_LOCK=" + filepath.Join(r.dir, "lock"), "VXMC_GUARD_MIN_FREE=1",
	}, r.limits...)
}

// args are compare.sh's arguments for the rig's run.
func (r *unitRig) args(scenarios, backend string) []string {
	args := compareArgs(filepath.Join(r.dir, "out"), runName, scenarios, filepath.Join(r.dir, "data"))
	args[4] = backend
	return args
}

// compare runs compare.sh on scenarios with one backend and expects it to
// get through them.
func (r *unitRig) compare(scenarios, backend string) {
	code, out := run(r.env(), "compare.sh", r.args(scenarios, backend)...)
	Expect(code).To(BeZero(), "compare.sh:\n%s", out)
}

// path is a path in the run's directory.
func (r *unitRig) path(rel string) string { return filepath.Join(r.dir, "out", runName, rel) }

// log is the lines of a stub's log.
func (r *unitRig) log(name string) []string {
	b, _ := os.ReadFile(filepath.Join(r.fake, name))
	return strings.Split(strings.TrimSuffix(string(b), "\n"), "\n")
}

// estimate is what the status estimator (test/compareeta) says of the run.
func (r *unitRig) estimate(scenarios, backends string) string {
	bin := filepath.Join(r.dir, "compareeta")
	build := exec.Command("go", "build", "-o", bin, "./test/compareeta")
	build.Dir = repo()
	out, err := build.CombinedOutput()
	Expect(err).NotTo(HaveOccurred(), "build: %s", out)
	out, err = exec.Command(bin, "-run", r.path(""), "-scenarios", scenarios, "-backends", backends,
		"-paced", "5m", "-rates", "5", "-step", "3m", "-sizes", "60,120").CombinedOutput()
	Expect(err).NotTo(HaveOccurred(), "compareeta: %s", out)
	return string(out)
}

// marks are the end markers the unit directory has.
func (r *unitRig) marks(unit string) []string {
	var got []string
	for _, m := range []string{"done", "failed", "guarded", "skipped"} {
		if _, err := os.Stat(r.path(filepath.Join(unit, m))); err == nil {
			got = append(got, m)
		}
	}
	return got
}

// setAside are the reasons the unit's attempts were set aside for.
func (r *unitRig) setAside(unit string) []string {
	files, err := filepath.Glob(r.path(filepath.Join("noisy", unit, "*", "why")))
	Expect(err).NotTo(HaveOccurred())
	var whys []string
	for _, f := range files {
		b, err := os.ReadFile(f)
		Expect(err).NotTo(HaveOccurred())
		why, _, _ := strings.Cut(string(b), ":")
		whys = append(whys, why)
	}
	return whys
}

var _ = Describe("scripts/compare.sh units", func() {
	const unit = "c-h40/vx-muro/r1"

	// The stub generator takes any flag; the real one ends the run on a flag
	// it does not have, or a value it cannot parse. -h after the script's own
	// arguments makes the real command's FlagSet parse them and stop there.
	It("gives every generator subcommand flags the real one takes", func() {
		r := newUnitRig()
		r.set("noisy", "1")
		r.set("outliers", "r1\n")
		r.compare("c:40:1", "vx-muro")
		r.compare("rate:40 size:40", "openvoxdb")

		bin := buildLoad(r.dir)
		checked := map[string]bool{}
		for _, line := range r.log("argv.log") {
			args := strings.Split(strings.TrimSuffix(line, "\x1f"), "\x1f")
			checked[args[0]] = true
			out, err := exec.Command(bin, append(args, "-h")...).CombinedOutput()
			Expect(err).NotTo(HaveOccurred(), "load %q: %s", args, out)
			Expect(string(out)).To(HavePrefix("Usage of "+args[0]+":"), "load %q", args)
		}
		for _, cmd := range []string{"setup", "diskplan", "guard", "compare", "ceiling", "quiet", "outliers", "stale", "summarize"} {
			Expect(checked).To(HaveKey(cmd))
		}
	})

	// How a unit ended decides whether its figures are published, so each
	// way of ending leaves its own marker, and a resume does not rerun it.
	DescribeTable("marks how a unit ended",
		func(file, value, mark, says string, limits ...string) {
			r := newUnitRig()
			r.limits = limits
			if file != "" {
				r.set(file, value)
			}
			r.compare("c:40:1", "vx-muro")
			Expect(r.marks(unit)).To(Equal([]string{mark}))
			b, err := os.ReadFile(r.path(unit + "/" + mark))
			Expect(err).NotTo(HaveOccurred())
			Expect(string(b)).To(HavePrefix(says))
			runs := r.log("runs.log")
			r.compare("c:40:1", "vx-muro")
			Expect(r.log("runs.log")).To(Equal(runs), "a finished unit ran again")
			Expect(r.estimate("c:40:1", "vx-muro")).To(ContainSubstring("1 of 1 units done, 0 to go"))
		},
		Entry("succeeded", "", "", "done", ""),
		Entry("failed", "exit", "7", "failed", "exit 7"),
		Entry("stopped by the guard", "guard", "stop", "guarded", "stopped by guard: low disk"),
		Entry("too big for the disk", "need", "9000000000000000000", "skipped", "skipped by guard: estimated disk need"),
		Entry("too big for the disk, the limit with a lower-case suffix", "need", "9000000000000000000", "skipped",
			"skipped by guard: estimated disk need", "VXMC_GUARD_MIN_FREE=8g"),
	)

	// A guard that fails for any other reason than a limit would fail beside
	// every unit: the run stops, and what it left unfinished runs on a resume.
	It("stops the run when the guard itself fails, and a resume runs the unit", func() {
		r := newUnitRig()
		r.set("guard", "broken")
		code, out := run(r.env(), "compare.sh", r.args("c:40:2", "vx-muro")...)
		Expect(code).To(Equal(1), "compare.sh:\n%s", out)
		Expect(out).To(ContainSubstring("the guard itself failed (exit 4"))
		Expect(r.path(unit)).To(BeADirectory(), "the unit's logs are kept")
		Expect(r.marks(unit)).To(BeEmpty())
		Expect(r.path("c-h40/vx-muro/r2")).NotTo(BeADirectory(), "a unit started after the guard failed")
		Expect(filepath.Join(r.dir, "data", "c-h40-vx-muro-r1")).NotTo(BeAnExistingFile())

		Expect(os.Remove(filepath.Join(r.fake, "guard"))).To(Succeed())
		r.compare("c:40:2", "vx-muro")
		Expect(r.marks(unit)).To(Equal([]string{"done"}))
		Expect(r.marks("c-h40/vx-muro/r2")).To(Equal([]string{"done"}))
	})

	// The same when the guard has watched the unit for a while: the real guard,
	// whose data root goes away under it.
	It("stops the run when the guard can no longer sample, and a resume runs the unit", func() {
		r := newUnitRig()
		// No limit this machine could cross meanwhile.
		r.limits = []string{"VXMC_GUARD_MIN_FREE=0", "VXMC_GUARD_MIN_AVAILABLE=0", "VXMC_GUARD_MAX_SWAP_GROWTH=17179869183G"}
		Expect(os.Rename(buildLoad(r.dir), filepath.Join(r.fake, "realload"))).To(Succeed())
		r.set("guard", "real")
		var code int
		var out string
		done := make(chan struct{})
		// Whatever fails here, the run ends with its guard and leaves nothing.
		DeferCleanup(func() {
			_ = os.Remove(filepath.Join(r.fake, "guard"))
			_ = os.Rename(filepath.Join(r.dir, "data"), filepath.Join(r.dir, "data-end"))
			Eventually(done).Should(BeClosed())
		})
		go func() {
			defer GinkgoRecover()
			defer close(done)
			code, out = run(r.env(), "compare.sh", r.args("c:40:2", "vx-muro")...)
		}()
		Eventually(statErr(filepath.Join(r.fake, "runs.log"))).WithPolling(20 * time.Millisecond).Should(Succeed())
		// Past its first reading, which takes a few read calls a process.
		procs, err := filepath.Glob("/proc/[0-9]*")
		Expect(err).NotTo(HaveOccurred())
		Eventually(func() int {
			var read, written, calls int // bytes, bytes and read calls
			pid := strings.TrimSpace(readFile(filepath.Join(r.fake, "guard.pid")))
			_, _ = fmt.Sscanf(readFile("/proc/"+pid+"/io"), "rchar: %d\nwchar: %d\nsyscr: %d", &read, &written, &calls)
			return calls
		}).WithPolling(20*time.Millisecond).Should(BeNumerically(">", 20*len(procs)), "the guard never sampled")
		data := filepath.Join(r.dir, "data")
		Expect(os.Rename(data, data+"-gone")).To(Succeed())
		Eventually(done).Should(BeClosed())
		Expect(code).To(Equal(1), "compare.sh:\n%s", out)
		Expect(out).To(ContainSubstring("the guard itself failed (exit 1"))
		Expect(readFile(r.path(unit + "/guard.json"))).To(ContainSubstring("statfs " + data))
		Expect(r.marks(unit)).To(BeEmpty())
		Expect(r.path("c-h40/vx-muro/r2")).NotTo(BeADirectory(), "a unit started after the guard failed")

		Expect(os.Rename(data+"-gone", data)).To(Succeed())
		Expect(os.Remove(filepath.Join(r.fake, "guard"))).To(Succeed())
		r.compare("c:40:2", "vx-muro")
		Expect(r.marks(unit)).To(Equal([]string{"done"}))
		Expect(r.marks("c-h40/vx-muro/r2")).To(Equal([]string{"done"}))
	})

	// The guard's own parser decides, before a unit or a finished one's place
	// depends on it.
	DescribeTable("refuses a guard limit the guard cannot read",
		func(name, flag string) {
			r := newUnitRig()
			r.compare("c:40:1", "vx-muro")
			Expect(os.Rename(buildLoad(r.dir), filepath.Join(r.fake, "realload"))).To(Succeed())
			r.set("stale", unit+"\n")
			code, out := run(append(r.env(), name+"=12GB"), "compare.sh", r.args("c:40:2", "vx-muro")...)
			Expect(code).To(Equal(2), "compare.sh:\n%s", out)
			Expect(out).To(And(ContainSubstring(name), ContainSubstring(flag+`: byte count "12GB"`)))
			Expect(r.marks(unit)).To(Equal([]string{"done"}), "a refused run set a finished unit aside")
			Expect(r.path("c-h40/vx-muro/r2")).NotTo(BeADirectory(), "a refused run started a unit")

			r.compare("c:40:2", "vx-muro")
			Expect(r.marks("c-h40/vx-muro/r2")).To(Equal([]string{"done"}), "the defaults were refused")
		},
		Entry("free space", "VXMC_GUARD_MIN_FREE", "-min-free"),
		Entry("available memory", "VXMC_GUARD_MIN_AVAILABLE", "-min-available"),
		Entry("swap growth", "VXMC_GUARD_MAX_SWAP_GROWTH", "-max-swap-growth"),
	)

	DescribeTable("sets a contaminated unit aside and runs it again, at most twice",
		func(noisy string, aside int) {
			r := newUnitRig()
			r.set("noisy", noisy)
			r.compare("c:40:1", "vx-muro")
			Expect(r.marks(unit)).To(Equal([]string{"done"}))
			Expect(r.log("runs.log")).To(HaveLen(aside + 1))
			Expect(r.setAside(unit)).To(HaveLen(aside))
			Expect(r.setAside(unit)).To(HaveEach("contaminated"))
		},
		Entry("quiet the second time", "1", 1),
		Entry("never quiet: the third is kept", "9", 2),
	)

	It("runs an outlier repeat once more", func() {
		r := newUnitRig()
		r.set("outliers", "r1\n")
		r.compare("c:40:1", "vx-muro")
		Expect(r.marks(unit)).To(Equal([]string{"done"}))
		Expect(r.setAside(unit)).To(Equal([]string{"outlier"}))
		Expect(r.path(unit + "/outlier-rerun")).To(BeAnExistingFile())
	})

	// The driver calls a phase finished when every unit it lists for the
	// phase's scenarios has ended: a unit directory only one of the scripts
	// knows would leave a finished run failed, or an unfinished one complete.
	// The status estimator counts them too.
	It("runs exactly the units the control script lists", func() {
		const scenarios, backends = "c:40:2 a:60:1 rate:40 size:60", "vx-muro vx-muro-queued"
		r := newUnitRig()
		r.compare(scenarios, backends)
		var ran []string
		Expect(filepath.WalkDir(r.path(""), func(p string, d fs.DirEntry, err error) error {
			if err != nil || d.Name() != "done" {
				return err
			}
			rel, err := filepath.Rel(r.path(""), filepath.Dir(p))
			ran = append(ran, rel)
			return err
		})).To(Succeed())

		// units() alone: compare-ctl.sh has no command that prints it.
		list := exec.Command("bash", "-c", `set -euo pipefail; eval "$(sed -n '/^units() {$/,/^}$/p' "$1")"; units "$2" "$3"`,
			"bash", filepath.Join(repo(), "scripts", "compare-ctl.sh"), scenarios, backends)
		out, err := list.CombinedOutput()
		Expect(err).NotTo(HaveOccurred(), "units: %s", out)
		Expect(ran).To(ConsistOf(strings.Fields(string(out))))
		Expect(r.estimate(scenarios, backends)).To(ContainSubstring(fmt.Sprintf("%[1]d of %[1]d units done, 0 to go", len(ran))))
	})

	// What a run starts is named by content, not by a tag that can move.
	It("pulls every base image by digest", func() {
		r := newUnitRig()
		r.compare("c:40:1", "vx-muro")
		var pulled []string
		for _, l := range r.log("podman.log") {
			if ref, ok := strings.CutPrefix(l, "pull -q "); ok {
				pulled = append(pulled, ref)
			}
		}
		Expect(pulled).To(HaveLen(2), "postgres and the base image")
		Expect(pulled).To(HaveEach(MatchRegexp(`@sha256:[0-9a-f]{64}$`)))
	})

	// versions.json is the record of what vx-muro ran with: it must name
	// every setting the run adds to the configuration or changes in it.
	DescribeTable("records every vx-muro setting it applies",
		func(backend string) {
			r := newUnitRig()
			r.compare("c:40:1", backend)
			yaml, err := os.ReadFile(r.path("c-h40/" + backend + "/r1/config/vx-muro.yaml"))
			Expect(err).NotTo(HaveOccurred())
			var versions map[string]map[string]any
			b, err := os.ReadFile(r.path("versions.json"))
			Expect(err).NotTo(HaveOccurred())
			Expect(json.Unmarshal(b, &versions)).To(Succeed())
			settings := versions[backend]["settings"]
			lines := strings.Split(strings.TrimSpace(string(yaml)), "\n")
			Expect(len(lines)).To(BeNumerically(">=", 2), "vx-muro.yaml: %s", yaml)
			for _, l := range lines {
				key, _, _ := strings.Cut(l, ":")
				Expect(settings).To(ContainSubstring(key), "applied: %s", l)
			}
		},
		Entry("vx-muro", "vx-muro"),
		Entry("vx-muro-queued", "vx-muro-queued"),
	)

	// The driver compares the machine it finds with the one the run recorded.
	It("records the machine as the control script reads it", func() {
		r := newUnitRig()
		// Both tools translate what the scripts look for.
		for _, tool := range []string{"lscpu", "free"} {
			path, err := exec.LookPath(tool)
			Expect(err).NotTo(HaveOccurred())
			Expect(os.WriteFile(filepath.Join(r.fake, "bin", tool), []byte("#!/bin/sh\n[ \"$LC_ALL\" = C ] || { echo translated; exit; }\nexec "+path+" \"$@\"\n"), 0o755)).To(Succeed())
		}
		r.compare("c:40:1", "vx-muro")
		var versions struct{ Common map[string]any }
		Expect(json.Unmarshal([]byte(readFile(r.path("versions.json"))), &versions)).To(Succeed())
		code, out := run(append(r.env(), "VXMC_CTL_OUT="+filepath.Join(r.dir, "out")), "compare-ctl.sh", "key", runName)
		Expect(code).To(BeZero(), "key: %q", out)
		var key map[string]any
		Expect(json.Unmarshal([]byte(out), &key)).To(Succeed(), "key output %q", out)
		for _, field := range []string{"cpu", "memory"} {
			Expect(versions.Common).To(HaveKeyWithValue(field, Not(BeEmpty())))
			Expect(key).To(HaveKeyWithValue(field, versions.Common[field]))
		}
	})

	// The database listens on the host's loopback while a unit runs, so its
	// password is each unit's own and is neither on a command line nor kept.
	// A report nobody can repeat is worth little: the commands, the settings
	// they left at their defaults included, and the stores' filesystem.
	It("records the commands that made the run", func() {
		r := newUnitRig()
		r.limits = []string{"VXMC_CEILING_RATES=5,10"}
		r.compare("c:40:1", "vx-muro openvoxdb")
		r.compare("c:40:1", "vx-muro openvoxdb") // a resume: the same command
		data := filepath.Join(r.dir, "data")
		args := r.args("c:40:1", "")
		command := func(scenarios, backends string) string {
			return fmt.Sprintf("VXMC_CEILING_RATES='5,10' VXMC_GUARD_MIN_FREE='1' task compare RUN='%s' SCENARIOS='%s' BACKENDS='%s' DURATION='%s' IDLE='%s' MEMORY_MB='%s' BACKEND_CPUS='%s' CLIENT_CPUS='%s' DATA_DIR='%s'\n",
				runName, scenarios, backends, args[5], args[6], args[7], args[8], args[9], data)
		}
		want := command("c:40:1", "vx-muro openvoxdb")
		Expect(readFile(r.path("commands.txt"))).To(Equal(want))

		// Under the driver, first the command that started it, with the
		// settings it was given.
		Expect(os.MkdirAll(r.path("ctl"), 0o755)).To(Succeed())
		Expect(os.WriteFile(r.path("ctl/settings"), []byte("BACKENDS=vx-muro openvoxdb\nDATA_DIR=/a b\n"), 0o644)).To(Succeed())
		Expect(os.WriteFile(r.path("ctl/go-10k"), nil, 0o644)).To(Succeed())
		r.compare("rate:10000", "vx-muro")
		Expect(readFile(r.path("commands.txt"))).To(Equal(want +
			"task compare:full RUN='" + runName + "' BACKENDS='vx-muro openvoxdb' DATA_DIR='/a b'\n" +
			"VXMC_ALLOW_10K=1 " + command("rate:10000", "vx-muro")))

		var v struct {
			Info map[string]string `json:"info"`
		}
		Expect(json.Unmarshal([]byte(readFile(r.path("versions.json"))), &v)).To(Succeed())
		fs, err := exec.Command("df", "--output=fstype", data).Output()
		Expect(err).NotTo(HaveOccurred())
		Expect(v.Info).To(HaveKeyWithValue("data_dir", data))
		Expect(v.Info).To(HaveKeyWithValue("data_fs", strings.Fields(string(fs))[1]))
	})

	It("records each unit's containers as they were started, without the password", func() {
		r := newUnitRig()
		r.compare("c:40:1", "vx-muro openvoxdb")
		vxm := readFile(r.path("c-h40/vx-muro/r1/containers.txt"))
		Expect(vxm).To(HavePrefix("podman run -d --name vxmc-vx-muro "))
		Expect(vxm).To(ContainSubstring("/usr/local/bin/vx-muro serve --config "))
		pdb := readFile(r.path("c-h40/openvoxdb/r1/containers.txt"))
		Expect(pdb).To(ContainSubstring("podman run -d --name vxmc-postgres "))
		Expect(pdb).To(ContainSubstring(" -c shared_buffers="))
		Expect(pdb).To(ContainSubstring("podman run -d --name vxmc-openvoxdb "))
		password := readFile(filepath.Join(r.fake, "pdbpass"))
		Expect(password).To(HaveLen(32))
		Expect(vxm + pdb).NotTo(ContainSubstring(password))
	})

	It("gives each OpenVoxDB unit its own database password", func() {
		r := newUnitRig()
		r.compare("rate:40 rate:60", "openvoxdb")
		var server, client, initdb []string
		for _, l := range r.log("env.log") {
			name, value, _ := strings.Cut(l, "=")
			switch name {
			case "POSTGRES_PASSWORD":
				server = append(server, value)
			case "VXMC_PG_PASSWORD":
				client = append(client, value)
			case "POSTGRES_INITDB_ARGS":
				initdb = append(initdb, value)
			}
		}
		Expect(server).To(HaveLen(2))
		// Without it initdb trusts every connection over TCP, and no
		// password is asked for.
		Expect(initdb).To(Equal([]string{"--auth-host=scram-sha-256", "--auth-host=scram-sha-256"}))
		Expect(client).To(Equal(server), "OpenVoxDB must get PostgreSQL's password")
		Expect(server[0]).NotTo(Equal(server[1]))
		for _, pw := range server {
			Expect(pw).To(MatchRegexp(`^[0-9a-f]{32}$`))
			Expect(strings.Join(r.log("podman.log"), "\n")).NotTo(ContainSubstring(pw), "on a command line")
			Expect(filepath.WalkDir(filepath.Join(r.dir, "out"), func(p string, d fs.DirEntry, err error) error {
				if err != nil || !d.Type().IsRegular() {
					return err
				}
				b, err := os.ReadFile(p)
				Expect(string(b)).NotTo(ContainSubstring(pw), "recorded in %s", p)
				return err
			})).To(Succeed())
		}
		Expect(r.path("rate-c-h40/openvoxdb/r1/config/openvoxdb/conf.d/database.ini")).To(BeAnExistingFile())
	})

	// The comparison is only fair while the memory budget is split as
	// documented (docs/maintainer/performance.md, "Fairness and settings"):
	// a wrong split still ends every unit done.
	DescribeTable("sizes OpenVoxDB and PostgreSQL from the memory budget",
		func(hosts, memory, cpus, heap int, settings ...string) {
			r := newUnitRig()
			r.set("ncpu", strconv.Itoa(cpus))
			args := r.args(fmt.Sprintf("rate:%d", hosts), "openvoxdb")
			args[7] = strconv.Itoa(memory)
			code, out := run(r.env(), "compare.sh", args...)
			Expect(code).To(BeZero(), "compare.sh:\n%s", out)
			Expect(r.log("env.log")).To(ContainElement(fmt.Sprintf("VXMC_HEAP=%dm", heap)))
			var postgres []string
			for _, l := range r.log("podman.log") {
				if strings.HasPrefix(l, "run -d --name vxmc-postgres ") {
					postgres = append(postgres, l+" ")
				}
			}
			Expect(postgres).To(HaveLen(1))
			for _, s := range settings {
				Expect(postgres[0]).To(ContainSubstring(" -c " + s + " "))
			}
		},
		Entry("within every limit", 1000, 24576, 16, 1128,
			"shared_buffers=5862MB", "effective_cache_size=17586MB", "maintenance_work_mem=1465MB", "work_mem=58MB",
			"max_worker_processes=16", "max_parallel_workers=16",
			"max_parallel_workers_per_gather=4", "max_parallel_maintenance_workers=4"),
		Entry("the heap at half the budget, work_mem at its floor, few CPUs", 5000, 2048, 4, 1024,
			"shared_buffers=256MB", "effective_cache_size=768MB", "maintenance_work_mem=64MB", "work_mem=4MB",
			"max_worker_processes=4", "max_parallel_workers_per_gather=2", "max_parallel_maintenance_workers=2"),
		Entry("maintenance_work_mem at its cap", 40, 65536, 8, 168,
			"shared_buffers=16342MB", "maintenance_work_mem=2048MB", "work_mem=163MB"),
	)

	// What follows OpenVoxDB's load phases: storage, backup, cold start and
	// recovery, which the published comparison takes from ops.json.
	It("records an OpenVoxDB unit's storage, cold start and recovery", func() {
		r := newUnitRig()
		r.compare("c:40:1", "openvoxdb")
		Expect(r.marks("c-h40/openvoxdb/r1")).To(Equal([]string{"done"}))
		type object = map[string]any
		var ops struct {
			Storage, Recovery, Footprint, Settings object
			ColdStart                              *float64 `json:"cold_start_seconds"`
			Cached                                 *float64 `json:"cold_start_page_cache_bytes"`
			Retries                                float64  `json:"openvoxdb_retries"`
		}
		Expect(json.Unmarshal([]byte(readFile(r.path("c-h40/openvoxdb/r1/ops.json"))), &ops)).To(Succeed())
		Expect(ops.Storage).To(HaveKeyWithValue("database_bytes", BeNumerically("==", 1234)))
		Expect(ops.Storage).To(HaveKeyWithValue("tables", Equal([]any{
			object{"name": "catalogs", "bytes": float64(100)}, object{"name": "facts", "bytes": float64(50)}})))
		// The vardir's one file, and PostgreSQL's besides in the total.
		Expect(ops.Storage["queue_dir_bytes"]).To(BeNumerically(">=", len("queued\n")))
		Expect(ops.Storage["total_bytes"]).To(BeNumerically(">", ops.Storage["queue_dir_bytes"]))
		Expect(ops.ColdStart).NotTo(BeNil())
		Expect(ops.Cached).NotTo(BeNil())
		Expect(ops.Recovery).To(HaveKeyWithValue("backup_bytes", BeNumerically(">=", len("dump\n"))))
		for _, seconds := range []string{"backup_seconds", "restore_seconds", "start_seconds"} {
			Expect(ops.Recovery).To(HaveKeyWithValue(seconds, BeNumerically(">=", 0)))
		}
		Expect(ops.Footprint).To(HaveKeyWithValue("config_files", Equal([]any{"/etc/stub.conf", "/etc/stub.conf"})))
		Expect(ops.Settings).To(HaveKeyWithValue("jvm_heap_mb", BeNumerically("==", 168)))
		Expect(ops.Settings).To(HaveKeyWithValue("postgres", ContainSubstring("shared_buffers=")))
		Expect(ops.Retries).To(Equal(float64(3)))
		var restore []string
		for _, l := range r.log("podman.log") {
			for _, step := range []string{"DROP DATABASE", "CREATE DATABASE", "pg_dump ", "pg_restore "} {
				if strings.Contains(l, step) {
					restore = append(restore, strings.TrimSpace(step))
				}
			}
		}
		Expect(restore).To(Equal([]string{"pg_dump", "DROP DATABASE", "CREATE DATABASE", "pg_restore"}))
	})

	It("fails an OpenVoxDB unit whose restore lost hosts", func() {
		r := newUnitRig()
		r.set("restored", "39")
		r.compare("c:40:1", "openvoxdb")
		Expect(r.marks("c-h40/openvoxdb/r1")).To(Equal([]string{"failed"}))
		Expect(readFile(r.path("c-h40/openvoxdb/r1/failed"))).To(ContainSubstring("restored OpenVoxDB has 39 hosts with a catalog, want 40"))
		Expect(r.path("c-h40/openvoxdb/r1/ops.json")).NotTo(BeAnExistingFile())
	})

	// status and resume read the run's record while compare.sh may be writing
	// it: it must go from the old record to the new one.
	It("replaces the run's versions.json whole", func() {
		r := newUnitRig()
		Expect(os.MkdirAll(r.path(""), 0o755)).To(Succeed())
		writes := watchWrites(r.path(""))
		r.compare("c:40:1", "vx-muro")
		Expect(writes()).To(HaveKeyWithValue("versions.json", uint32(syscall.IN_MOVED_TO)))
	})

	// The postgres image declares a volume, so every container of it gets an
	// anonymous one, which stays behind unless removed with the container.
	It("removes a unit's containers with their anonymous volumes", func() {
		r := newUnitRig()
		r.compare("rate:40", "openvoxdb")
		var graceful, forced int
		for _, l := range r.log("podman.log") {
			args := strings.Fields(l)
			if args[0] != "rm" {
				continue
			}
			Expect(args).To(ContainElement("-v"), "podman %s", l)
			if slices.Contains(args, "-f") {
				forced++
			} else {
				graceful++
			}
		}
		Expect(graceful).To(BeNumerically(">", 0), "no removal after a graceful stop")
		Expect(forced).To(BeNumerically(">", 0), "no forced removal")
	})

	// A finished unit built differently from now is kept aside and measured
	// again.
	It("supersedes a stale unit and runs it again", func() {
		r := newUnitRig()
		r.compare("c:40:1", "vx-muro")
		Expect(os.WriteFile(r.path(unit+"/kept"), nil, 0o644)).To(Succeed())
		r.set("stale", unit+"\n")
		r.compare("c:40:1", "vx-muro")
		moved, err := filepath.Glob(r.path("superseded/*/" + unit))
		Expect(err).NotTo(HaveOccurred())
		Expect(moved).To(HaveLen(1))
		for _, f := range []string{"kept", "done"} {
			Expect(filepath.Join(moved[0], f)).To(BeAnExistingFile())
		}
		Expect(r.log("runs.log")).To(HaveLen(2))
		Expect(r.marks(unit)).To(Equal([]string{"done"}))
		Expect(r.path(unit + "/kept")).NotTo(BeAnExistingFile())
	})

	// pause relies on compare.sh's own trap: a stopped unit leaves no
	// container, no data and no end marker, so that a resume runs it again. A
	// second signal (a stop after a pause or Ctrl-C) does not cut that short.
	DescribeTable("cleans up the unit under way on SIGTERM", func(again bool) {
		r := newUnitRig()
		r.set("block", "")
		cmd := exec.Command("bash", append([]string{filepath.Join(repo(), "scripts", "compare.sh")}, r.args("c:40:1", "vx-muro")...)...)
		cmd.Env = append(os.Environ(), r.env()...)
		var out bytes.Buffer
		cmd.Stdout, cmd.Stderr = &out, &out
		cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
		Expect(cmd.Start()).To(Succeed())
		done := make(chan error, 1)
		go func() { done <- cmd.Wait() }()
		// The session is the whole run: a spec that fails leaves nothing.
		DeferCleanup(func() { _ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL) })
		Eventually(statErr(filepath.Join(r.fake, "blocked"))).WithPolling(20 * time.Millisecond).Should(Succeed())
		data := filepath.Join(r.dir, "data", "c-h40-vx-muro-r1")
		Expect(data).To(BeADirectory())
		removals := func() (n int) {
			for _, l := range r.log("podman.log") {
				if strings.HasPrefix(l, "rm -f -v ") {
					n++
				}
			}
			return n
		}
		before := removals()
		// As compare-ctl.sh pause does: the script itself, not flock(1), which
		// runs it and whose pid cmd has.
		owner, err := os.ReadFile(filepath.Join(r.dir, "lock.owner"))
		Expect(err).NotTo(HaveOccurred())
		pid, err := strconv.Atoi(strings.TrimSuffix(strings.Fields(string(owner))[1], ","))
		Expect(err).NotTo(HaveOccurred())
		if again {
			r.set("slowrm", "")
		}
		Expect(syscall.Kill(pid, syscall.SIGTERM)).To(Succeed())
		if again {
			Eventually(statErr(filepath.Join(r.fake, "removing"))).WithPolling(20 * time.Millisecond).Should(Succeed())
			Expect(syscall.Kill(pid, syscall.SIGTERM)).To(Succeed())
			Expect(os.Remove(filepath.Join(r.fake, "slowrm"))).To(Succeed())
		}
		var waited error
		Eventually(done).Should(Receive(&waited))
		var ee *exec.ExitError
		Expect(errors.As(waited, &ee)).To(BeTrue(), "compare.sh:\n%s", out.String())
		Expect(ee.ExitCode()).To(Equal(143), "compare.sh:\n%s", out.String())
		Expect(out.String()).To(ContainSubstring("left unfinished"))
		Expect(r.path(unit)).To(BeADirectory(), "the unit's logs are kept")
		Expect(r.marks(unit)).To(BeEmpty())
		Expect(removals()).To(BeNumerically(">", before), "no forced removal after the signal")
		Expect(data).NotTo(BeAnExistingFile())
	},
		Entry("sent once", false),
		Entry("sent again during the cleanup", true),
	)

	// The ports a backend opens are read from /proc/net, with any POSIX awk:
	// -W posix takes gawk's extensions away.
	It("records the ports a backend listens on, with a POSIX awk", func() {
		r := newUnitRig()
		awk, err := exec.LookPath("awk")
		Expect(err).NotTo(HaveOccurred())
		Expect(os.WriteFile(filepath.Join(r.fake, "bin", "awk"), []byte("#!/bin/sh\nexec "+awk+" -W posix \"$@\"\n"), 0o755)).To(Succeed())
		r.set("listen", "")
		done := make(chan struct{})
		go func() {
			defer GinkgoRecover()
			defer close(done)
			r.compare("c:40:1", "vx-muro")
		}()
		Eventually(statErr(filepath.Join(r.fake, "waiting"))).WithPolling(20 * time.Millisecond).Should(Succeed())
		l, err := net.Listen("tcp", "127.0.0.1:0")
		Expect(err).NotTo(HaveOccurred())
		defer func() { Expect(l.Close()).To(Succeed()) }()
		r.set("listening", "")
		Eventually(done).Should(BeClosed())
		Expect(r.marks(unit)).To(Equal([]string{"done"}))
		b, err := os.ReadFile(r.path(unit + "/ops.json"))
		Expect(err).NotTo(HaveOccurred())
		var ops struct {
			Footprint struct {
				ListenPorts []int `json:"listen_ports"`
			} `json:"footprint"`
		}
		Expect(json.Unmarshal(b, &ops)).To(Succeed())
		Expect(ops.Footprint.ListenPorts).To(ContainElement(l.Addr().(*net.TCPAddr).Port))
	})

	// comm compares lines as text, so ports of different lengths must reach it
	// in text order; the record keeps them in numeric order.
	It("records new ports of other lengths than the ones already open", func() {
		r := newUnitRig()
		awk, err := exec.LookPath("awk")
		Expect(err).NotTo(HaveOccurred())
		// /proc/net/tcp's ports as the script's awk prints them, in
		// hexadecimal: before the backend starts, then once it listens.
		hex := func(ports ...int) string {
			var b strings.Builder
			for _, p := range ports {
				fmt.Fprintf(&b, "%04X\n", p)
			}
			return b.String()
		}
		r.set("ports-before", hex(999, 5000))
		r.set("ports-after", hex(80, 999, 5000, 10000))
		Expect(os.WriteFile(filepath.Join(r.fake, "bin", "awk"), []byte(`#!/bin/sh
case " $* " in
*" /proc/net/tcp "*)
	if [ -e "$FAKE/listening" ]; then exec cat "$FAKE/ports-after"; fi
	exec cat "$FAKE/ports-before" ;;
esac
exec `+awk+` "$@"
`), 0o755)).To(Succeed())
		// The stub podman opens no port: the wait for the backend to start
		// is where it would.
		r.set("listen", "")
		done := make(chan struct{})
		go func() {
			defer GinkgoRecover()
			defer close(done)
			r.compare("c:40:1", "vx-muro")
		}()
		Eventually(statErr(filepath.Join(r.fake, "waiting"))).WithPolling(20 * time.Millisecond).Should(Succeed())
		r.set("listening", "")
		Eventually(done).Should(BeClosed())
		Expect(r.marks(unit)).To(Equal([]string{"done"}))
		b, err := os.ReadFile(r.path(unit + "/ops.json"))
		Expect(err).NotTo(HaveOccurred())
		var ops struct {
			Footprint struct {
				ListenPorts []int `json:"listen_ports"`
			} `json:"footprint"`
		}
		Expect(json.Unmarshal(b, &ops)).To(Succeed())
		Expect(ops.Footprint.ListenPorts).To(Equal([]int{80, 10000}))
	})

	// The default size list is one definition: what compare.sh gives the
	// generator is what status gives the estimator.
	It("gives the estimator the size ceiling's sizes it runs", func() {
		r := newUnitRig()
		r.compare("size:40", "vx-muro")
		sizes := r.log("sizes.log")
		Expect(sizes).To(Equal([]string{"40,80,160,320,640,1280,2560"}))
		Expect(statusFlags("", "size:40", "VXMC_CEILING_SIZES=")).To(MatchRegexp(`(?m) -sizes ` + sizes[0] + `( |$)`))
	})

	// The data root holds the stores, which the run deletes and bind-mounts:
	// in /tmp, another user can have made the name first.
	Describe("the data root", func() {
		refused := func(r *unitRig, data string) {
			args := r.args("c:40:1", "vx-muro")
			args[10] = data
			code, out := run(r.env(), "compare.sh", args...)
			Expect(code).To(Equal(1), "compare.sh:\n%s", out)
			Expect(out).To(ContainSubstring("refusing data root " + strings.TrimSuffix(data, "/") + ":"))
			Expect(r.path("")).NotTo(BeADirectory(), "a refused run created its run directory")
		}

		It("is created private", func() {
			r := newUnitRig()
			r.compare("c:40:1", "vx-muro")
			info, err := os.Stat(filepath.Join(r.dir, "data"))
			Expect(err).NotTo(HaveOccurred())
			Expect(info.Mode().Perm()).To(Equal(fs.FileMode(0o700)))
		})

		It("may be readable by others", func() {
			r := newUnitRig()
			data := filepath.Join(r.dir, "data")
			Expect(os.Mkdir(data, 0o700)).To(Succeed())
			Expect(os.Chmod(data, 0o755)).To(Succeed())
			r.compare("c:40:1", "vx-muro")
			Expect(r.marks(unit)).To(Equal([]string{"done"}))
		})

		DescribeTable("is refused when others can write to it",
			func(perm fs.FileMode) {
				r := newUnitRig()
				data := filepath.Join(r.dir, "data")
				Expect(os.Mkdir(data, 0o700)).To(Succeed())
				Expect(os.Chmod(data, perm)).To(Succeed())
				refused(r, data)
			},
			Entry("the group", fs.FileMode(0o770)),
			Entry("everyone", fs.FileMode(0o707)),
			Entry("everyone, sticky", fs.ModeSticky|0o777),
		)

		DescribeTable("is refused when it is a symlink",
			func(suffix string, exists bool) {
				r := newUnitRig()
				target := filepath.Join(r.dir, "target")
				if exists {
					Expect(os.Mkdir(target, 0o700)).To(Succeed())
				}
				data := filepath.Join(r.dir, "data")
				Expect(os.Symlink(target, data)).To(Succeed())
				refused(r, data+suffix)
				if exists {
					Expect(os.ReadDir(target)).To(BeEmpty())
				} else {
					Expect(target).NotTo(BeAnExistingFile())
				}
			},
			Entry("to a directory", "", true),
			Entry("to a directory, named with a slash", "/", true),
			Entry("to nothing", "", false),
		)

		It("is refused when it is another user's", func() {
			r := newUnitRig()
			data := "/etc" // root's
			if os.Getuid() == 0 {
				data = filepath.Join(r.dir, "data")
				Expect(os.Mkdir(data, 0o755)).To(Succeed())
				Expect(os.Chown(data, 65534, 65534)).To(Succeed())
			}
			refused(r, data)
		})
	})

	// podman unshare, which the stores are measured and deleted with, is
	// rootless podman's alone.
	It("refuses to run as root before the first unit", func() {
		r := newUnitRig()
		r.set("uid", "0")
		code, out := run(r.env(), "compare.sh", r.args("c:40:1", "vx-muro")...)
		Expect(code).To(Equal(2), "compare.sh:\n%s", out)
		Expect(out).To(ContainSubstring("rootless podman"))
		Expect(r.path("")).NotTo(BeADirectory(), "a refused run created its run directory")
	})

	// Stores in memory give storage, cold start and recovery figures that say
	// nothing of a disk.
	DescribeTable("warns when the data root is in memory",
		func(fstype string, warns bool) {
			r := newUnitRig()
			stat, err := exec.LookPath("stat")
			Expect(err).NotTo(HaveOccurred())
			Expect(os.WriteFile(filepath.Join(r.fake, "bin", "stat"), []byte(`#!/bin/sh
[ "$1" != -f ] || { echo `+fstype+`; exit; }
exec `+stat+` "$@"
`), 0o755)).To(Succeed())
			code, out := run(r.env(), "compare.sh", r.args("c:40:1", "vx-muro")...)
			Expect(code).To(BeZero(), "compare.sh:\n%s", out)
			warning := "WARNING: data root " + filepath.Join(r.dir, "data") + " is on " + fstype
			if warns {
				Expect(out).To(ContainSubstring(warning))
			} else {
				Expect(out).NotTo(ContainSubstring("WARNING"))
			}
			Expect(r.marks(unit)).To(Equal([]string{"done"}))
		},
		Entry("tmpfs", "tmpfs", true),
		Entry("ramfs", "ramfs", true),
		Entry("a disk", "xfs", false),
	)

	// A backend that exited answers nothing: waiting out the deadline would
	// cost 30 minutes in every unit of it.
	DescribeTable("fails a unit at once when a backend's container has stopped",
		func(backend, container string) {
			r := newUnitRig()
			r.set("stopped", container)
			cmd := exec.Command("bash", append([]string{filepath.Join(repo(), "scripts", "compare.sh")}, r.args("c:40:1", backend)...)...)
			cmd.Env = append(os.Environ(), r.env()...)
			var out bytes.Buffer
			cmd.Stdout, cmd.Stderr = &out, &out
			cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
			Expect(cmd.Start()).To(Succeed())
			done := make(chan error, 1)
			go func() { done <- cmd.Wait() }()
			// The session is the whole run: a spec that fails leaves nothing.
			DeferCleanup(func() { _ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL) })
			var waited error
			Eventually(done).WithTimeout(time.Minute).Should(Receive(&waited), "still waiting for a stopped container")
			Expect(waited).NotTo(HaveOccurred(), "compare.sh:\n%s", out.String())
			unit := "c-h40/" + backend + "/r1"
			Expect(r.marks(unit)).To(Equal([]string{"failed"}))
			Expect(readFile(r.path(unit + "/failed"))).To(ContainSubstring(container + " stopped"))
			Expect(readFile(r.path(unit + "/failed"))).To(ContainSubstring(unit + "/" + container + "-final.log"))
		},
		Entry("vx-muro", "vx-muro", "vxmc-vx-muro"),
		Entry("OpenVoxDB", "openvoxdb", "vxmc-openvoxdb"),
		Entry("PostgreSQL", "openvoxdb", "vxmc-postgres"),
	)

	DescribeTable("refuses bad scenarios and backends",
		func(scenarios, backends, says string) {
			r := newUnitRig()
			code, out := run(r.env(), "compare.sh", r.args(scenarios, backends)...)
			Expect(code).To(Equal(2), "compare.sh:\n%s", out)
			Expect(out).To(ContainSubstring(says))
			Expect(filepath.Join(r.dir, "out")).NotTo(BeADirectory())
		},
		Entry("unknown profile", "d:40:1", "vx-muro", "SCENARIOS: d:40:1: want"),
		Entry("no repeats", "c:40", "vx-muro", "SCENARIOS: c:40: want"),
		Entry("too many repeats", "c:40:100", "vx-muro", "SCENARIOS: c:40:100: want"),
		Entry("a path in place of hosts", "c:../x:1", "vx-muro", "SCENARIOS: c:../x:1: want"),
		Entry("too few hosts", "c:19:1", "vx-muro", "SCENARIOS: c:19:1: want"),
		Entry("too few hosts for a ceiling", "rate:19", "vx-muro", "SCENARIOS: rate:19: want"),
		Entry("a bad scenario after a good one", "c:40:1 nope", "vx-muro", "SCENARIOS: nope: want"),
		Entry("no scenarios", "", "vx-muro", "SCENARIOS: empty"),
		Entry("only spaces", "  ", "vx-muro", "SCENARIOS: empty"),
		Entry("no backends", "c:40:1", "", "BACKENDS: empty"),
		Entry("unknown backend", "c:40:1", "vx-muro mysql", "BACKENDS: unknown backend mysql; valid backends: vx-muro vx-muro-queued openvoxdb"),
	)

	It("does not start OpenVoxDB without the database password", func() {
		env := []string{"VXMC_CPUS=0", "VXMC_HEAP=1m", "VXMC_PDB_PORT=1", "VXMC_PDB_HTTP_PORT=2", "VXMC_PG_PORT=3", "VXMC_PG_PASSWORD="}
		code, out := run(env, "../test/compare/openvoxdb-entrypoint.sh")
		Expect(code).NotTo(BeZero())
		Expect(out).To(ContainSubstring("VXMC_PG_PASSWORD"))
	})
})
