// Package artifactsh tests the repository's shell: scripts/artifacts.sh's
// suite selection here, the other scripts and Taskfile bodies in repo_test.go.
// For artifacts.sh: the Docker Engine probe sees the same suites the run does,
// a variant filter that leaves nothing to run fails instead of passing, and
// the run hands Venom exactly the selected suites and variants.
//
// The script runs from a copy in a temporary root (so its own .tools/bin, put
// first on PATH, is empty) with the suite files copied beside it, and every
// tool it calls (docker, venom, jq), and the ones a regression could reach
// for (podman, sudo, systemctl), is a stub that records its arguments: no
// test can start a real suite or container, and an unexpected call fails.
package artifactsh

import (
	"bytes"
	"os"
	"os/exec"
	"path/filepath"
	"strings"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

// stub records "<tool> <args>", prints lines as a failing venom would (one of
// them noise llm mode filters out), and fails,
// so every suite run counts as failed; a call whose arguments match the shell
// pattern VXM_STUB_PASS prints the same and succeeds. docker fails too,
// reporting no Engine, unless VXM_STUB_ENGINE names the server component it
// then prints. Arguments go through printf: dash's echo expands \n in them.
const stub = `#!/bin/sh
name=$(basename "$0")
printf '%s\n' "$name $*" >>"$VXM_STUB_RECORD"
if [ "$name" = docker ] && [ -n "$VXM_STUB_ENGINE" ]; then echo "$VXM_STUB_ENGINE"; exit 0; fi
printf '[trac] noise\nstub failed\n'
case "$*" in $VXM_STUB_PASS) exit 0 ;; esac
exit 1
`

// run runs the copied artifacts.sh with the stubs and returns its exit code,
// its output, the temporary root and the recorded tool calls.
// mode is the script's MODE; engine is the component docker reports.
func run(mode, engine, variants string, requireDocker bool, suites ...string) (code int, out, root string, calls []string) {
	repo, err := filepath.Abs("../..")
	Expect(err).NotTo(HaveOccurred())
	root = GinkgoT().TempDir()
	copyRepo(root, "scripts/artifacts.sh", "scripts/venom-quiet.sh")
	// Inside a container the script sources this to move into a cgroup with sudo.
	copyBytes([]byte("enter_delegated_cgroup() { :; }\n"), filepath.Join(root, "scripts/delegated-cgroup.sh"))
	files, err := filepath.Glob(filepath.Join(repo, "test/artifact/suites/*.venom.yml"))
	Expect(err).NotTo(HaveOccurred())
	Expect(files).NotTo(BeEmpty(), "no suites found")
	for _, f := range files {
		copyFile(f, filepath.Join(root, "test/artifact/suites", filepath.Base(f)))
	}
	bin := filepath.Join(root, "stubbin")
	for _, tool := range []string{"docker", "venom", "jq", "podman", "sudo", "systemctl"} {
		copyBytes([]byte(stub), filepath.Join(bin, tool))
	}
	record := filepath.Join(root, "record")
	outDir := filepath.Join(root, "out")
	cmd := exec.Command("bash", append([]string{filepath.Join(root, "scripts/artifacts.sh"), "run", outDir, mode}, suites...)...)
	cmd.Env = append(os.Environ(), "PATH="+bin+":"+os.Getenv("PATH"), "VXM_RELEASE_DIR="+outDir,
		"VXM_FIPS_MODULE=v1.26.0", "VXM_VARIANTS="+variants, "VXM_REQUIRE_DOCKER=", "VXM_STUB_RECORD="+record, "VXM_STUB_ENGINE="+engine)
	if requireDocker {
		cmd.Env = append(cmd.Env, "VXM_REQUIRE_DOCKER=1")
	}
	var buf bytes.Buffer
	cmd.Stdout, cmd.Stderr = &buf, &buf
	err = cmd.Run()
	if ee, ok := err.(*exec.ExitError); ok {
		code = ee.ExitCode()
	} else {
		Expect(err).NotTo(HaveOccurred())
	}
	data, err := os.ReadFile(record)
	if err != nil {
		Expect(os.IsNotExist(err)).To(BeTrue(), "reading record: %v", err)
	}
	if s := strings.TrimSpace(string(data)); s != "" {
		calls = strings.Split(s, "\n")
	}
	return code, buf.String(), root, calls
}

func copyFile(from, to string) {
	data, err := os.ReadFile(from)
	Expect(err).NotTo(HaveOccurred())
	copyBytes(data, to)
}

func copyBytes(data []byte, to string) {
	Expect(os.MkdirAll(filepath.Dir(to), 0o700)).To(Succeed())
	Expect(os.WriteFile(to, data, 0o700)).To(Succeed())
}

const (
	noDocker    = "VXM_REQUIRE_DOCKER=1 but no Docker Engine"
	dockerProbe = "docker version --format {{range .Server.Components}}{{.Name}}{{\"\\n\"}}{{end}}"
)

// venomSuites returns the suite file each recorded venom call runs, with
// "+fips" appended when it gets the fips variant's vars. It fails on any
// recorded call that is neither the Docker probe nor a venom run.
func venomSuites(root string, calls []string) []string {
	var got []string
	for _, c := range calls {
		if c == dockerProbe {
			continue
		}
		args := strings.Fields(c)
		Expect(len(args) >= 3 && args[0] == "venom" && args[1] == "run").To(BeTrue(), "unexpected tool call %q", c)
		suite, ok := strings.CutPrefix(args[2], filepath.Join(root, "test/artifact/suites")+"/")
		Expect(ok).To(BeTrue(), "venom ran %s, not a suite of the temporary root %s", args[2], root)
		if strings.Contains(c, "--var-from-file "+filepath.Join(root, "test/artifact/variants/fips.yml")) {
			suite += "+fips"
		}
		got = append(got, suite)
	}
	return got
}

var _ = Describe("scripts/artifacts.sh suite selection", func() {
	// Suite 03 is selected by the same prefix rule as the run, so every argument
	// that runs suite 03 also makes VXM_REQUIRE_DOCKER=1 fail without Docker.
	DescribeTable("the Docker probe uses the run's selection",
		func(suites ...string) {
			code, out, _, calls := run("llm", "", "standard fips", true, suites...)
			Expect(code).To(Equal(1), "want 1 naming the missing Docker Engine:\n%s", out)
			Expect(out).To(ContainSubstring(noDocker))
			Expect(strings.Join(calls, "\n")).To(Equal(dockerProbe), "want only the Docker probe")
		},
		Entry("SUITES=[03]", "03"),
		Entry("SUITES=[0]", "0"),
		Entry("SUITES=[03-image]", "03-image"),
		Entry("SUITES=[01 03-]", "01", "03-"),
	)

	// A variant filter that leaves no suite to run is an error, not a pass.
	DescribeTable("a variant filter selecting nothing fails",
		func(suites ...string) {
			code, out, root, calls := run("llm", "", "fips", true, suites...)
			Expect(code).To(Equal(2), "want 2 saying no suite runs:\n%s", out)
			Expect(out).To(ContainSubstring("no suite to run"))
			Expect(out).NotTo(ContainSubstring(noDocker), "suite 03 is not selected but the Docker probe ran")
			Expect(venomSuites(root, calls)).To(BeEmpty(), "venom ran, want nothing")
		},
		Entry("VARIANTS=fips SUITES=[06]", "06"),
		Entry("VARIANTS=fips SUITES=[04]", "04"),
		Entry("VARIANTS=fips SUITES=[00 04 06]", "00", "04", "06"),
	)

	// Only moby's "Engine" component is Docker; suite 03 runs its Docker
	// testcase on the var this becomes.
	DescribeTable("tells Venom whether Docker Engine answered",
		func(engine string, requireDocker bool, hostDocker string) {
			_, out, root, calls := run("llm", engine, "standard", requireDocker, "03")
			Expect(venomSuites(root, calls)).To(Equal([]string{"03-image.venom.yml"}), out)
			Expect(calls[len(calls)-1]).To(HaveSuffix("--var host_docker=" + hostDocker))
		},
		Entry("Docker Engine", "Engine", true, "1"),
		Entry("podman-docker", "Podman Engine", false, "0"),
	)
	It("does not count podman-docker when Docker is required", func() {
		code, out, _, calls := run("llm", "Podman Engine", "standard", true, "03")
		Expect(code).To(Equal(1), out)
		Expect(out).To(ContainSubstring(noDocker))
		Expect(calls).To(Equal([]string{dockerProbe}))
	})

	// A misspelled choice must not narrow the run to what is left and pass.
	DescribeTable("refuses a selection it does not understand before running anything",
		func(mode, variants, says string, suites ...string) {
			code, out, _, calls := run(mode, "", variants, false, suites...)
			Expect(code).To(Equal(2), out)
			Expect(out).To(ContainSubstring(says))
			Expect(calls).To(BeEmpty(), "tools ran, want nothing")
		},
		Entry("a bad variant beside a good one", "llm", "standard fip", "unknown variant 'fip'", "01"),
		Entry("a bad mode", "lm", "standard", "unknown mode 'lm'", "01"),
		Entry("a suite prefix that matches nothing beside one that does", "llm", "standard", "no suite matches 99", "01", "99"),
	)

	// The suites put these paths into shell commands, rm -rf among them, unquoted.
	DescribeTable("refuses a path the shell would split or expand before running anything",
		func(root, out, release, named string) {
			base := GinkgoT().TempDir()
			copyRepo(filepath.Join(base, root), "scripts/artifacts.sh", "scripts/venom-quiet.sh", "test/artifact/suites/*.venom.yml")
			tools := map[string]string{}
			for _, tool := range []string{"docker", "venom", "jq", "podman", "sudo", "systemctl"} {
				tools[tool] = "echo called >>\"$VXM_STUB_RECORD\"\nexit 1\n"
			}
			stubs(base, tools)
			record := filepath.Join(base, "record")
			code, output := runIn(base, []string{"VXM_RELEASE_DIR=" + release, "VXM_FIPS_MODULE=v1.26.0", "VXM_VARIANTS=standard", "VXM_STUB_RECORD=" + record},
				"bash", filepath.Join(root, "scripts/artifacts.sh"), "run", out, "llm", "01")
			Expect(code).To(Equal(2), output)
			Expect(output).To(ContainSubstring("'" + filepath.Join(base, named) + "'"))
			Expect(read(record)).To(BeEmpty(), "tools ran, want nothing")
		},
		Entry("the repository, a space", "re po", "out", "release", "re po"),
		Entry("the output, a space", "repo", "o ut", "release", "o ut"),
		Entry("the output, a glob", "repo", "out*", "release", "out*"),
		Entry("the output, a command separator", "repo", "out;x", "release", "out;x"),
		Entry("the output, an expansion", "repo", "$HOME", "release", "$HOME"),
		Entry("the release directory, a space", "repo", "out", "rel ease", "rel ease"),
	)

	// The run fails when any suite fails, whatever runs after it, and a run
	// whose suites all pass prints nothing in llm mode. The line about dist is
	// the one thing a run without a built dist/ says.
	DescribeTable("exits by the outcome of every suite",
		func(mode, pass string, want int, failed []string) {
			GinkgoT().Setenv("VXM_STUB_PASS", pass)
			code, out, root, calls := run(mode, "", "standard", false, "01", "04")
			Expect(code).To(Equal(want), out)
			Expect(venomSuites(root, calls)).To(Equal([]string{"01-archive.venom.yml", "04-chart.venom.yml"}))
			// Human mode shows Venom's own output and adds no summary.
			if mode == "human" {
				return
			}
			if len(failed) == 0 {
				Expect(out).To(Equal("no " + root + "/dist/metadata.json; run task release:snapshot first\n"))
			}
			Expect(strings.Count(out, "FAILED suite ")).To(Equal(len(failed)), out)
			for _, name := range failed {
				Expect(out).To(ContainSubstring("FAILED suite " + name))
			}
		},
		Entry("llm: all pass", "llm", "*", 0, nil),
		Entry("llm: the first fails, a later one passes", "llm", "*04-chart.venom.yml*", 1, []string{"01-archive"}),
		Entry("llm: the first passes, the last fails", "llm", "*01-archive.venom.yml*", 1, []string{"04-chart"}),
		Entry("human: all pass", "human", "*", 0, nil),
		Entry("human: the first fails, a later one passes", "human", "*04-chart.venom.yml*", 1, nil),
		Entry("human: the first passes, the last fails", "human", "*01-archive.venom.yml*", 1, nil),
	)

	// The run hands Venom the selected suites once per variant they have, and
	// leaves out suite 05, marked "# requires: systemd containers", unless
	// named.
	DescribeTable("the run hands Venom the selection",
		func(variants string, suites []string, want string) {
			code, out, root, calls := run("llm", "", variants, false, suites...)
			Expect(code).To(Equal(1), "every stub venom run fails:\n%s", out)
			Expect(out).To(ContainSubstring("FAILED suite "))
			Expect(out).To(ContainSubstring("stub failed"))
			Expect(out).NotTo(ContainSubstring("noise"), "llm mode shows Venom's trace lines")
			Expect(strings.Join(venomSuites(root, calls), " ")).To(Equal(want))
		},
		Entry("VARIANTS=standard fips SUITES=[01]", "standard fips", []string{"01"}, "01-archive.venom.yml 01-archive.venom.yml+fips"),
		Entry("VARIANTS=standard SUITES=[04 06]", "standard", []string{"04", "06"}, "04-chart.venom.yml 06-fips.venom.yml"),
		Entry("VARIANTS=fips SUITES=[05]", "fips", []string{"05"}, "05-systemd.venom.yml+fips"),
		Entry("VARIANTS=standard SUITES=[]", "standard", nil, "00-source-build.venom.yml 01-archive.venom.yml 02-packages.venom.yml 03-image.venom.yml 04-chart.venom.yml 06-fips.venom.yml"),
	)
})
