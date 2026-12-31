package artifactsh

// Specs for the other repository scripts and Taskfile bodies. Like the
// artifacts.sh ones, each runs a copy in a temporary root with stubs first on
// PATH, so nothing outside that root can be built, downloaded or deleted.

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"syscall"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

// runIn runs a command in dir with stubs (under dir/stubbin) first on PATH and
// returns its exit code and combined output. TEST_DIR and MODE are dropped
// from the inherited environment so that only env sets them.
func runIn(dir string, env []string, name string, args ...string) (int, string) {
	cmd := exec.Command(name, args...)
	cmd.Dir = dir
	for _, kv := range os.Environ() {
		if !strings.HasPrefix(kv, "TEST_DIR=") && !strings.HasPrefix(kv, "MODE=") {
			cmd.Env = append(cmd.Env, kv)
		}
	}
	cmd.Env = append(cmd.Env, "PATH="+filepath.Join(dir, "stubbin")+":"+os.Getenv("PATH"),
		"GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_SYSTEM=/dev/null")
	cmd.Env = append(cmd.Env, env...)
	var buf bytes.Buffer
	cmd.Stdout, cmd.Stderr = &buf, &buf
	err := cmd.Run()
	if ee, ok := err.(*exec.ExitError); ok {
		return ee.ExitCode(), buf.String()
	}
	Expect(err).NotTo(HaveOccurred())
	return 0, buf.String()
}

// copyRepo copies files of this repository, by repository-relative glob, to
// the same paths under root.
func copyRepo(root string, patterns ...string) {
	repo, err := filepath.Abs("../..")
	Expect(err).NotTo(HaveOccurred())
	for _, pattern := range patterns {
		files, err := filepath.Glob(filepath.Join(repo, pattern))
		Expect(err).NotTo(HaveOccurred())
		Expect(files).NotTo(BeEmpty(), "nothing matches %s", pattern)
		for _, f := range files {
			rel, err := filepath.Rel(repo, f)
			Expect(err).NotTo(HaveOccurred())
			copyFile(f, filepath.Join(root, rel))
		}
	}
}

func stubs(root string, scripts map[string]string) {
	for name, body := range scripts {
		copyBytes([]byte("#!/bin/sh\n"+body), filepath.Join(root, "stubbin", name))
	}
}

func read(path string) string {
	data, err := os.ReadFile(path)
	if os.IsNotExist(err) {
		return ""
	}
	Expect(err).NotTo(HaveOccurred())
	return string(data)
}

var _ = Describe("task clean", func() {
	var base, root string

	// Everything, the neighbour included, is under one scratch directory, so
	// even a clean that deletes too much can delete only scratch files. The
	// repository's path has a space.
	BeforeEach(func() {
		base = GinkgoT().TempDir()
		root = filepath.Join(base, "re po")
		copyRepo(root, "Taskfile.yml", ".taskfiles/*.yml")
		for _, f := range []string{
			"re po/bin/vx-muro", "re po/dist/x.tar.gz", "re po/.test-output/log", "re po/test/integration/bin/parity",
			"re po/.env", "re po/.tools/bin/x", "re po/notes/x", "re po/src/main.go", "outside/keep", "re", "po",
		} {
			copyBytes([]byte("x"), filepath.Join(base, f))
		}
	})

	exists := func(rel string) bool {
		_, err := os.Lstat(filepath.Join(base, rel))
		return err == nil
	}
	cleaned := func(env []string, args ...string) {
		code, out := runIn(root, env, "task", append([]string{"clean"}, args...)...)
		Expect(code).To(BeZero(), out)
		for _, f := range []string{"re po/bin", "re po/dist", "re po/.test-output", "re po/test/integration/bin"} {
			Expect(exists(f)).To(BeFalse(), "%s is still there", f)
		}
		for _, f := range []string{
			"re po/.env", "re po/.tools/bin/x", "re po/notes/x", "re po/src/main.go", "re po/Taskfile.yml",
			"outside/keep", "re", "po",
		} {
			Expect(exists(f)).To(BeTrue(), "%s was deleted", f)
		}
	}

	It("deletes bin, dist, .test-output and test/integration/bin", func() {
		cleaned(nil)
	})

	// TEST_DIR is a name other tools set too: clean does not read it.
	DescribeTable("deletes nothing else whatever TEST_DIR names",
		func(testDir string) {
			testDir = strings.ReplaceAll(testDir, "BASE", base)
			cleaned([]string{"TEST_DIR=" + testDir})
			cleaned(nil, "TEST_DIR="+testDir)
		},
		Entry("a directory in the repository", "notes"),
		Entry("the installed tools", ".tools"),
		Entry("an absolute path", "BASE/outside"),
		Entry("the parent", ".."),
		Entry("the repository", "."),
		Entry("nothing", ""),
	)

	It("removes a symlinked directory's link, not its target", func() {
		for _, name := range []string{"bin", "dist", ".test-output"} {
			Expect(os.RemoveAll(filepath.Join(root, name))).To(Succeed())
			Expect(os.Symlink(filepath.Join(base, "outside"), filepath.Join(root, name))).To(Succeed())
		}
		cleaned(nil)
	})
})

// goStub is a go that "builds" an empty script at -o and counts its builds in
// the file record; STUB_GOVERSION is the toolchain it reports.
const goStub = `case "$1" in
list) echo "example.invalid/venom v1.0.0" ;;
env) echo "$STUB_GOVERSION" ;;
build)
  [ -z "$STUB_BUILD_FAILS" ] || exit 1
  echo build >>record
  while [ "$1" != -o ]; do shift; done
  mkdir -p "$(dirname "$2")"
  printf '#!/bin/sh\n' >"$2"; chmod +x "$2" ;;
*) echo "unexpected go $*" >&2; exit 1 ;;
esac
`

var _ = Describe("task tools", func() {
	It("rebuilds a tool when its module files or the Go toolchain change", func() {
		root := GinkgoT().TempDir()
		copyRepo(root, "Taskfile.yml", ".taskfiles/*.yml", "tools/venom/go.*")
		stubs(root, map[string]string{"go": goStub})
		Expect(os.MkdirAll(filepath.Join(root, ".tools/bin"), 0o700)).To(Succeed())
		builds := func(goVersion string, extra ...string) (int, int) {
			env := append([]string{"STUB_GOVERSION=" + goVersion}, extra...)
			code, _ := runIn(root, env, "task", "tools:venom")
			return code, strings.Count(read(filepath.Join(root, "record")), "build")
		}
		expect := func(what string, goVersion string, want int) {
			code, got := builds(goVersion)
			Expect(code).To(BeZero(), what)
			Expect(got).To(Equal(want), "builds after %s", what)
		}
		expect("the first run", "go1.0", 1)
		expect("a run with nothing changed", "go1.0", 1)
		sum := filepath.Join(root, "tools/venom/go.sum")
		copyBytes([]byte(read(sum)+"example.invalid/dep v1.0.1 h1:x=\n"), sum)
		expect("an indirect dependency bump", "go1.0", 2)
		expect("a newer toolchain", "go1.1", 3)

		// A failed rebuild must not be recorded as done.
		code, _ := builds("go1.2", "STUB_BUILD_FAILS=1")
		Expect(code).NotTo(BeZero(), "a failing build passed")
		expect("the rebuild that failed", "go1.2", 4)
	})
})

var _ = Describe("scripts/run-ginkgo.sh", func() {
	DescribeTable("fails when the tests or a rendering fail",
		func(goRC, leafRC string, want int) {
			root := GinkgoT().TempDir()
			copyRepo(root, "scripts/run-ginkgo.sh")
			stubs(root, map[string]string{
				"go": `for a in "$@"; do case "$a" in --ginkgo.json-report=*) echo '[]' >"${a#*=}" ;; esac; done
exit "$STUB_GO_RC"
`,
				"ginkgoleaf": "echo rendered \"$@\"\nexit \"$STUB_LEAF_RC\"\n",
			})
			code, out := runIn(root, []string{
				"GINKGOLEAF=" + filepath.Join(root, "stubbin/ginkgoleaf"), "OUT_DIR=out", "RENDER_QUIET=", "GINKGO_ARGS=",
				"STUB_GO_RC=" + goRC, "STUB_LEAF_RC=" + leafRC,
			}, "bash", "scripts/run-ginkgo.sh", "./...")
			Expect(code).To(Equal(want), out)
			Expect(out).To(ContainSubstring("rendered "), "the report was not rendered")
			Expect(filepath.Join(root, "out/reports/ginkgo-report.json")).To(BeAnExistingFile())
		},
		Entry("both pass", "0", "0", 0),
		Entry("go test fails", "1", "0", 1),
		Entry("the rendering reports failures", "0", "1", 1),
	)

	// Runs at the same time share the package directories.
	It("leaves another run's report alone when REPORT_NAME names its own", func() {
		root := GinkgoT().TempDir()
		copyRepo(root, "scripts/run-ginkgo.sh")
		copyBytes([]byte("[]"), filepath.Join(root, "pkg/ginkgo-report-other.json"))
		stubs(root, map[string]string{
			"go":         `for a in "$@"; do case "$a" in --ginkgo.json-report=*) echo '[]' >"pkg/${a#*=}" ;; esac; done` + "\n",
			"ginkgoleaf": "exit 0\n",
		})
		code, out := runIn(root, []string{
			"GINKGOLEAF=" + filepath.Join(root, "stubbin/ginkgoleaf"), "OUT_DIR=out", "RENDER_QUIET=", "GINKGO_ARGS=",
			"REPORT_NAME=ginkgo-report-mine.json",
		}, "bash", "scripts/run-ginkgo.sh", "./...")
		Expect(code).To(BeZero(), out)
		Expect(filepath.Join(root, "out/reports/pkg_ginkgo-report-mine.json")).To(BeAnExistingFile())
		Expect(filepath.Join(root, "pkg/ginkgo-report-other.json")).To(BeAnExistingFile())
	})
})

var _ = Describe("the pinned tool installers", func() {
	DescribeTable("install nothing from a download that misses the pinned checksum", func(tool, dirPrefix string) {
		script := "scripts/install-" + tool + ".sh"
		root := GinkgoT().TempDir()
		copyRepo(root, script)
		version := regexp.MustCompile(`(?m)^VERSION=(\S+)$`).FindStringSubmatch(read(filepath.Join(root, script)))
		Expect(version).NotTo(BeNil(), "no VERSION in the script")

		// Well formed, so only the checksum stands between it and dest.
		var archive bytes.Buffer
		zw := gzip.NewWriter(&archive)
		tw := tar.NewWriter(zw)
		body := []byte("#!/bin/sh\necho tampered\n")
		Expect(tw.WriteHeader(&tar.Header{Name: dirPrefix + version[1] + "/" + tool, Mode: 0o755, Size: int64(len(body))})).To(Succeed())
		_, err := tw.Write(body)
		Expect(err).NotTo(HaveOccurred())
		Expect(tw.Close()).To(Succeed())
		Expect(zw.Close()).To(Succeed())
		copyBytes(archive.Bytes(), filepath.Join(root, "tampered.tar.gz"))
		stubs(root, map[string]string{"curl": `while [ "$1" != -o ]; do shift; done
cp tampered.tar.gz "$2"
echo downloaded
`})

		code, out := runIn(root, nil, "bash", script, filepath.Join(root, "dest"))
		Expect(out).To(ContainSubstring("downloaded"), "the stub curl did not run")
		Expect(code).NotTo(BeZero(), out)
		Expect(filepath.Join(root, "dest", tool)).NotTo(BeAnExistingFile())
	},
		Entry("git-cliff", "git-cliff", "git-cliff-"),
		Entry("shellcheck", "shellcheck", "shellcheck-v"),
	)
})

var _ = Describe("scripts/unit-check.sh", func() {
	// check runs unit-check.sh with the threshold 1.2 against a systemd-analyze
	// whose verify prints and exits as given, and whose security report is the
	// line report.
	check := func(verifyOut, verifyRC, report string, env ...string) (int, string) {
		root := GinkgoT().TempDir()
		copyRepo(root, "scripts/unit-check.sh", "packaging/systemd/vx-muro.service")
		copyBytes([]byte("#!/bin/sh\n"), filepath.Join(root, "bin/vx-muro"))
		stubs(root, map[string]string{"systemd-analyze": `case "$1" in
--version) echo "systemd 257 (257)" ;;
verify) echo "$STUB_VERIFY_OUT"; exit "$STUB_VERIFY_RC" ;;
security) echo "$STUB_REPORT" ;;
esac
`})
		// A later entry wins, so env can replace the threshold.
		return runIn(root, append([]string{"VXM_UNIT_THRESHOLD=1.2", "STUB_VERIFY_OUT=" + verifyOut, "STUB_VERIFY_RC=" + verifyRC, "STUB_REPORT=" + report}, env...),
			"bash", "scripts/unit-check.sh", "out", "llm")
	}
	exposure := func(score string) string {
		return "-> Overall exposure level for vx-muro.service: " + score + " OK :-)"
	}

	DescribeTable("judges systemd-analyze verify by its output and its status",
		func(verifyOut, verifyRC string, want int) {
			code, out := check(verifyOut, verifyRC, exposure("1.1"))
			Expect(code).To(Equal(want), out)
			if want != 0 {
				Expect(out).To(ContainSubstring(verifyOut))
			}
		},
		Entry("clean", "", "0", 0),
		Entry("warnings about other units", "other.service: odd", "0", 0),
		Entry("a warning about ours", "vx-muro.service: odd", "0", 1),
		Entry("verify fails without naming our unit", "Failed to initialize manager", "1", 1),
	)

	DescribeTable("fails when the exposure level is above the threshold or unreadable",
		func(report string, want int, says string) {
			code, out := check("", "0", report)
			Expect(code).To(Equal(want), out)
			if says == "" {
				Expect(out).To(BeEmpty())
			} else {
				Expect(out).To(ContainSubstring(says))
			}
		},
		Entry("above", exposure("1.3"), 1, "exposure level 1.3 exceeds VXM_UNIT_THRESHOLD 1.2"),
		Entry("equal", exposure("1.2"), 0, ""),
		Entry("unreadable", "no score here", 1, "could not read the exposure level"),
	)

	// awk compares a non-numeric threshold as a string, which every score would
	// sort below.
	DescribeTable("refuses a threshold that is not a decimal",
		func(threshold string) {
			code, out := check("", "0", exposure("9.9"), "VXM_UNIT_THRESHOLD="+threshold)
			Expect(code).To(Equal(2), out)
			Expect(out).To(ContainSubstring("VXM_UNIT_THRESHOLD must be a decimal, not '" + threshold + "'"))
		},
		Entry("a version", "v1.2"),
		Entry("a word", "abc"),
		Entry("a comma", "1,2"),
		Entry("trailing text", "1.2x"),
	)
})

// minikube stands in for minikube on a profile that is already up, with the
// stock kube-proxy configuration and a healthy stack. It records every call.
const minikube = `echo "$*" >>record
case "$*" in
*"get configmap kube-proxy -o json") printf '%s\n' '{"data":{"config.conf":"localhostNodePorts: null\n"}}' ;;
*"apply -f -") cat >applied ;;
*"get configmap kube-proxy -o jsonpath"*) grep -o 'localhostNodePorts: [a-z]*' applied ;;
esac
`

// Every run here has a stub podman, or a PATH with none, so no real image can
// be removed.
var _ = Describe("task clean:all", func() {
	// The names the integration scripts build.
	images := []string{
		"localhost/vxmi-server:latest", "localhost/vxmi-openvoxdb:latest", "localhost/vxmi-agent:latest",
		"localhost/vxmk-server:test", "localhost/vxmk-server-base:test", "localhost/vxmk-agent:test",
		"localhost/vxmk-pause-root:latest",
	}
	var base, root, record string

	BeforeEach(func() {
		base = GinkgoT().TempDir()
		root = filepath.Join(base, "re po")
		record = filepath.Join(root, "record")
		copyRepo(root, "Taskfile.yml", ".taskfiles/*.yml", "scripts/clean-all.sh", "scripts/integration-images.sh",
			"scripts/integration-lock.sh")
		for _, f := range []string{"re po/dist/x", "re po/test/integration/bin/parity", "outside/keep"} {
			copyBytes([]byte("x"), filepath.Join(base, f))
		}
		stubs(root, map[string]string{
			"podman": `echo "$*" >>record` + "\n",
			"docker": `echo "docker $*" >>record` + "\n",
		})
	})

	// readOnlyTree makes dir hold what a Go module cache does, a read-only
	// directory and file, and a link out of the tree.
	readOnlyTree := func(dir string) {
		mod := filepath.Join(dir, "mod")
		copyBytes([]byte("x"), filepath.Join(mod, "go.mod"))
		Expect(os.Symlink(filepath.Join(base, "outside"), filepath.Join(mod, "out"))).To(Succeed())
		Expect(os.Chmod(filepath.Join(mod, "go.mod"), 0o400)).To(Succeed())
		Expect(os.Chmod(mod, 0o500)).To(Succeed())
		Expect(os.Chmod(filepath.Join(base, "outside"), 0o500)).To(Succeed())
		DeferCleanup(func() {
			for _, d := range []string{mod, filepath.Join(base, "outside")} {
				if _, err := os.Stat(d); err == nil {
					Expect(os.Chmod(d, 0o700)).To(Succeed())
				}
			}
		})
	}
	gone := func(path string) {
		_, err := os.Lstat(path)
		Expect(os.IsNotExist(err)).To(BeTrue(), "%s is still there", path)
	}
	outsideUntouched := func() {
		Expect(read(filepath.Join(base, "outside/keep"))).To(Equal("x"))
		info, err := os.Stat(filepath.Join(base, "outside"))
		Expect(err).NotTo(HaveOccurred())
		Expect(info.Mode().Perm()).To(Equal(os.FileMode(0o500)), "a link was followed")
	}
	// The locks are under the spec's own directory, so no real run is waited for.
	cleanAll := func(env ...string) (int, string) {
		return runIn(root, append(env, "VXM_INTEGRATION_LOCK_DIR="+base, "VXM_CLEAN_LOCKED="), "task", "clean:all")
	}

	It("removes .tools, what clean removes and each image by name, and can run again", func() {
		readOnlyTree(filepath.Join(root, ".tools"))
		for range 2 {
			code, out := cleanAll()
			Expect(code).To(BeZero(), out)
		}
		for _, f := range []string{".tools", "dist", "test/integration/bin"} {
			gone(filepath.Join(root, f))
		}
		outsideUntouched()
		var want strings.Builder
		for range 2 {
			for _, image := range images {
				want.WriteString("rmi --ignore " + image + "\n")
			}
		}
		Expect(read(record)).To(Equal(want.String()))
	})

	// A run in this checkout uses what task clean removes, so that waits too.
	DescribeTable("cleans nothing while a run holds a lock",
		func(name string) {
			lock := filepath.Join(base, fmt.Sprintf("vx-muro-%s-%d.lock", name, os.Getuid()))
			f, err := os.OpenFile(lock, os.O_CREATE|os.O_WRONLY, 0o600)
			Expect(err).NotTo(HaveOccurred())
			DeferCleanup(f.Close)
			Expect(syscall.Flock(int(f.Fd()), syscall.LOCK_EX)).To(Succeed())
			code, out := cleanAll("VXM_INTEGRATION_LOCK_TIMEOUT=1")
			Expect(code).NotTo(BeZero(), out)
			Expect(out).To(ContainSubstring("gave up after 1s"))
			Expect(filepath.Join(root, "dist/x")).To(BeAnExistingFile())
			Expect(filepath.Join(root, "test/integration/bin/parity")).To(BeAnExistingFile())
			Expect(read(record)).To(BeEmpty(), "an image was removed")
		},
		Entry("the integration lock", "integration"),
		Entry("the cluster lock", "k8s"),
	)

	// Task hands the script the path it was started by, which may be relative
	// to where the user stood: a directory that clean then removes, here.
	It("works when task is started by a relative path below the root", func() {
		path, err := exec.LookPath("task")
		Expect(err).NotTo(HaveOccurred())
		Expect(os.Symlink(path, filepath.Join(base, "task"))).To(Succeed())
		stubs(root, map[string]string{"podman": `pwd -P >/dev/null && env pwd -P >>cwds || exit 1` + "\n"})
		sub := filepath.Join(root, "dist/sub")
		Expect(os.MkdirAll(sub, 0o700)).To(Succeed())
		code, out := runIn(sub, []string{"PATH=" + filepath.Join(root, "stubbin") + ":" + os.Getenv("PATH"),
			"VXM_INTEGRATION_LOCK_DIR=" + base, "VXM_CLEAN_LOCKED="}, "../../../task", "clean:all")
		Expect(code).To(BeZero(), out)
		gone(filepath.Join(root, "dist"))
		Expect(read(filepath.Join(root, "cwds"))).To(Equal(strings.Repeat(root+"\n", len(images))))
	})

	It("removes a symlinked .tools' link, not its target", func() {
		target := filepath.Join(base, "shared tools")
		readOnlyTree(target)
		Expect(os.Symlink(target, filepath.Join(root, ".tools"))).To(Succeed())
		code, out := cleanAll()
		Expect(code).To(BeZero(), out)
		gone(filepath.Join(root, ".tools"))
		info, err := os.Stat(filepath.Join(target, "mod"))
		Expect(err).NotTo(HaveOccurred())
		Expect(info.Mode().Perm()).To(Equal(os.FileMode(0o500)), "the target was changed")
		Expect(read(filepath.Join(target, "mod/go.mod"))).To(Equal("x"))
	})

	It("fails, saying why, for an image podman will not remove, after trying the rest", func() {
		stubs(root, map[string]string{"podman": `echo "$*" >>record
case "$*" in *vxmi-server*) echo 'image used by 0123: image is in use by a container' >&2; exit 2 ;; esac
`})
		code, out := cleanAll()
		Expect(code).NotTo(BeZero(), out)
		Expect(out).To(ContainSubstring("image is in use by a container"))
		Expect(out).To(ContainSubstring("could not remove localhost/vxmi-server:latest"))
		Expect(strings.Count(read(record), "rmi --ignore ")).To(Equal(len(images)))
	})

	It("succeeds without podman", func() {
		bin := filepath.Join(base, "bin")
		Expect(os.MkdirAll(bin, 0o700)).To(Succeed())
		for _, tool := range []string{"bash", "rm", "find", "chmod", "dirname", "env", "flock", "id", "cat", "task"} {
			path, err := exec.LookPath(tool)
			Expect(err).NotTo(HaveOccurred())
			Expect(os.Symlink(path, filepath.Join(bin, tool))).To(Succeed())
		}
		code, out := cleanAll("PATH=" + bin)
		Expect(code).To(BeZero(), out)
		Expect(out).To(ContainSubstring("podman not found"))
		gone(filepath.Join(root, "dist"))
	})
})

var _ = Describe("k8s/minikube-deploy.sh on a profile that is already up", func() {
	// A first start that failed after `minikube start` leaves a running
	// profile whose kube-proxy was never patched.
	DescribeTable("patches kube-proxy when nested",
		func(nested string, patched bool) {
			root := GinkgoT().TempDir()
			copyRepo(root, "k8s/minikube-deploy.sh", "scripts/integration-images.sh")
			copyBytes([]byte("enter_delegated_cgroup() { :; }\n"), filepath.Join(root, "scripts/delegated-cgroup.sh"))
			stubs(root, map[string]string{"minikube": minikube, "podman": "exit 0\n"})
			code, out := runIn(root, []string{"VXM_K8S_NESTED=" + nested}, "bash", "k8s/minikube-deploy.sh")
			Expect(code).To(BeZero(), out)
			Expect(out).To(ContainSubstring("stack is already healthy"))
			calls := read(filepath.Join(root, "record"))
			Expect(calls).NotTo(ContainSubstring(" start "))
			if patched {
				Expect(read(filepath.Join(root, "applied"))).To(ContainSubstring("localhostNodePorts: false"))
				Expect(calls).To(ContainSubstring("patch daemonset kube-proxy"))
				Expect(calls).To(ContainSubstring("rollout status daemonset/kube-proxy"))
			} else {
				Expect(calls).NotTo(ContainSubstring("kube-proxy"))
			}
		},
		Entry("nested", "1", true),
		Entry("on a host", "0", false),
	)
})

// The suites run Venom from .tools/bin, so a fresh checkout must get it there
// without a separate `task tools`.
var _ = Describe("task integration", func() {
	It("installs Venom before the script that runs the suites", func() {
		root := GinkgoT().TempDir()
		copyRepo(root, "Taskfile.yml", ".taskfiles/*.yml", "tools/venom/go.*")
		copyBytes([]byte("test -x \"$(dirname \"$0\")/../.tools/bin/venom\" || { echo 'no .tools/bin/venom'; exit 1; }\necho suites >>record\n"),
			filepath.Join(root, "scripts/integration.sh"))
		stubs(root, map[string]string{"go": goStub})
		Expect(os.MkdirAll(filepath.Join(root, ".tools/bin"), 0o700)).To(Succeed())
		code, out := runIn(root, nil, "task", "integration")
		Expect(code).To(BeZero(), out)
		Expect(read(filepath.Join(root, "record"))).To(ContainSubstring("suites"), "integration.sh did not run")
	})
})

// Task test's FIPS leg is only this environment: the specs it runs pass on a
// standard build too, so losing it would not fail them.
var _ = Describe("task test", func() {
	DescribeTable("hands each run its leg's GOFIPS140 and GODEBUG, not the caller's",
		func(want string, args ...string) {
			root := GinkgoT().TempDir()
			copyRepo(root, "Taskfile.yml", ".taskfiles/*.yml", "tools/ginkgoleaf/go.*")
			module := regexp.MustCompile(`(?m)^  FIPS_MODULE: (\S+)$`).FindStringSubmatch(read(filepath.Join(root, "Taskfile.yml")))
			Expect(module).NotTo(BeNil(), "no FIPS_MODULE in Taskfile.yml")
			copyBytes([]byte("echo \"$GOFIPS140 ${GODEBUG-unset}\" >>legs\n"), filepath.Join(root, "scripts/test.sh"))
			stubs(root, map[string]string{"go": goStub})
			Expect(os.MkdirAll(filepath.Join(root, ".tools/bin"), 0o700)).To(Succeed())
			code, out := runIn(root, []string{"GOFIPS140=v0.0.0", "GODEBUG=fips140=on", "STUB_GOVERSION=go1.0"}, "task", args...)
			Expect(code).To(BeZero(), out)
			leg := strings.Replace(want, "MODULE", module[1], 1) + "\n"
			Expect(read(filepath.Join(root, "legs"))).To(Equal(leg+leg), "the two test runs")
		},
		Entry("standard", "off unset", "test", "FIPS=0"),
		Entry("FIPS", "MODULE fips140=only", "test", "FIPS=1"),
		Entry("test:fips, as CI runs it", "MODULE fips140=only", "test:fips"),
	)
})

var _ = Describe("task test:drivers", func() {
	It("hands the script the mode, on the standard build", func() {
		root := GinkgoT().TempDir()
		copyRepo(root, "Taskfile.yml", ".taskfiles/*.yml", "tools/ginkgoleaf/go.*")
		copyBytes([]byte(`echo "$1 $2 $GOFIPS140 ${GODEBUG-unset}" >>legs`+"\n"), filepath.Join(root, "scripts/test-drivers.sh"))
		stubs(root, map[string]string{"go": goStub})
		Expect(os.MkdirAll(filepath.Join(root, ".tools/bin"), 0o700)).To(Succeed())
		code, out := runIn(root, []string{"GOFIPS140=v0.0.0", "GODEBUG=fips140=on", "STUB_GOVERSION=go1.0"}, "task", "test:drivers", "MODE=llm")
		Expect(code).To(BeZero(), out)
		Expect(read(filepath.Join(root, "legs"))).To(Equal(".test-output/drivers llm off unset\n"))
	})
})

// These gates run their tool once per mode or tag set and carry a failure to
// the end, so one that only an early run reports must still fail the task.
var _ = Describe("task lint:secrets and go:lint", func() {
	DescribeTable("fails, showing the log, when one run of several fails",
		func(task, tool, mode string, runs, failing int) {
			root := GinkgoT().TempDir()
			copyRepo(root, "Taskfile.yml", ".taskfiles/*.yml", "tools/"+tool+"/go.*")
			// What the go stub "builds": the tool, failing on its run number STUB_FAIL_ON.
			copyBytes([]byte(`#!/bin/sh
echo run >>"$STUB_RECORD"
[ "$(wc -l <"$STUB_RECORD")" -ne "$STUB_FAIL_ON" ] || { echo "a finding"; exit 1; }
`), filepath.Join(root, "faketool"))
			stubs(root, map[string]string{"go": `case "$1" in
list) echo "example.invalid/tool v1.0.0" ;;
env) echo go1.0 ;;
build) while [ "$1" != -o ]; do shift; done; cp faketool "$2" ;;
esac
`})
			Expect(os.MkdirAll(filepath.Join(root, ".tools/bin"), 0o700)).To(Succeed())
			code, out := runIn(root, []string{"STUB_RECORD=" + filepath.Join(root, "record"), "STUB_FAIL_ON=" + strconv.Itoa(failing)},
				"task", task, "MODE="+mode)
			Expect(strings.Count(read(filepath.Join(root, "record")), "run")).To(Equal(runs), out)
			if failing == 0 {
				Expect(code).To(BeZero(), out)
				return
			}
			Expect(code).NotTo(BeZero(), out)
			Expect(out).To(ContainSubstring("a finding"))
		},
		Entry("secrets, llm, the tree scan", "lint:secrets", "betterleaks", "llm", 2, 1),
		Entry("secrets, human, the tree scan", "lint:secrets", "betterleaks", "human", 2, 1),
		Entry("secrets, llm, the history scan", "lint:secrets", "betterleaks", "llm", 2, 2),
		Entry("secrets, clean", "lint:secrets", "betterleaks", "llm", 2, 0),
		Entry("golangci-lint, llm, the first tag set", "go:lint", "golangci-lint", "llm", 3, 1),
		Entry("golangci-lint, human, the first tag set", "go:lint", "golangci-lint", "human", 3, 1),
		Entry("golangci-lint, llm, the last tag set", "go:lint", "golangci-lint", "llm", 3, 3),
		Entry("golangci-lint, clean", "go:lint", "golangci-lint", "llm", 3, 0),
	)
})

// CI installs podman-compose only through this task.
var _ = Describe("task tools:podman-compose", func() {
	// install runs the task against a python3 whose venv holds a pip that
	// records its arguments and exits rc.
	install := func(rc string) (code int, out, args, root string) {
		root = GinkgoT().TempDir()
		copyRepo(root, "Taskfile.yml", ".taskfiles/*.yml", ".taskfiles/podman-compose-requirements.txt")
		stubs(root, map[string]string{"python3": `[ "$1 $2 $3" = "-m venv --clear" ] || { echo "unexpected python3 $*" >&2; exit 1; }
mkdir -p "$4/bin"
cat >"$4/bin/pip" <<'PIP'
#!/bin/sh
echo "$*" >>"$STUB_RECORD"
[ "$STUB_PIP_RC" = 0 ] || { echo "hashes do not match"; exit "$STUB_PIP_RC"; }
: >"$(dirname "$0")/podman-compose"
PIP
chmod +x "$4/bin/pip"
`})
		code, out = runIn(root, []string{"STUB_RECORD=" + filepath.Join(root, "record"), "STUB_PIP_RC=" + rc},
			"task", "tools:podman-compose", "MODE=llm")
		return code, out, read(filepath.Join(root, "record")), root
	}

	It("installs by hash, wheels only, and links podman-compose into .tools/bin", func() {
		code, out, args, root := install("0")
		Expect(code).To(BeZero(), out)
		requirements := filepath.Join(root, ".taskfiles/podman-compose-requirements.txt")
		Expect(args).To(Equal("install --require-hashes --only-binary=:all: -r " + requirements + "\n"))
		linked, err := filepath.EvalSymlinks(filepath.Join(root, ".tools/bin/podman-compose"))
		Expect(err).NotTo(HaveOccurred())
		installed, err := filepath.EvalSymlinks(filepath.Join(root, ".tools/podman-compose/bin/podman-compose"))
		Expect(err).NotTo(HaveOccurred())
		Expect(linked).To(Equal(installed))
	})

	It("fails, showing pip's error, and links nothing when pip fails", func() {
		code, out, _, root := install("1")
		Expect(code).NotTo(BeZero(), out)
		Expect(out).To(ContainSubstring("hashes do not match"))
		_, err := os.Lstat(filepath.Join(root, ".tools/bin/podman-compose"))
		Expect(err).To(MatchError(os.ErrNotExist))
	})
})

// test.sh decides whether task test passed, so its status must be the runner's.
var _ = Describe("scripts/test.sh", func() {
	DescribeTable("exits with run-ginkgo.sh's status",
		func(mode string, rc int) {
			root := GinkgoT().TempDir()
			copyRepo(root, "scripts/test.sh")
			copyBytes([]byte("echo ran\nexit \"$STUB_RC\"\n"), filepath.Join(root, "scripts/run-ginkgo.sh"))
			code, out := runIn(root, []string{"STUB_RC=" + strconv.Itoa(rc)}, "bash", "scripts/test.sh", "out", mode)
			Expect(code).To(Equal(rc), out)
			Expect(read(filepath.Join(root, "out/test.log"))).To(Equal("ran\n"), "the runner did not run")
		},
		Entry("human, passing", "human", 0),
		Entry("human, failing", "human", 1),
		Entry("llm, passing", "llm", 0),
		Entry("llm, failing", "llm", 1),
	)

	// EXTRA comes after, so that a caller's -gcflags for the same packages wins.
	It("compiles modernc's translated SQLite without race checks, before EXTRA's flags", func() {
		root := GinkgoT().TempDir()
		copyRepo(root, "scripts/test.sh")
		copyBytes([]byte(`printf '%s\n' "$@"`+"\n"), filepath.Join(root, "scripts/run-ginkgo.sh"))
		code, out := runIn(root, []string{"EXTRA=-shuffle=on -v"}, "bash", "scripts/test.sh", "out", "human", "./x")
		Expect(code).To(BeZero(), out)
		Expect(strings.Fields(out)).To(Equal([]string{
			"-race", "-gcflags=modernc.org/sqlite/lib=-race=false", "-timeout", "30m",
			"-coverprofile=out/coverage.out", "-shuffle=on", "-v", "./x",
		}))
	})
})

var _ = Describe("scripts/test-drivers.sh", func() {
	var root string
	// Each stubbed test.sh says it started, waits for the other one (so a run
	// of one driver after the other fails), records its call and exits with
	// its driver's status.
	const testStub = `tag=${EXTRA#-tags }
tag=${tag%% *}
: >"started-$tag"
for _ in $(seq 100); do [ -e started-ncruces ] && [ -e started-mattn ] && break; sleep 0.1; done
[ -e started-ncruces ] && [ -e started-mattn ] || { echo "the drivers did not run at the same time"; exit 9; }
echo "$1 $2 EXTRA=$EXTRA CGO_ENABLED=$CGO_ENABLED CGO_CFLAGS=${CGO_CFLAGS-unset} REPORT_NAME=$REPORT_NAME ${*:3}" >>record
rc=STUB_RC_$tag
[ "${!rc:-0}" = 0 ] || echo "$tag broke"
exit "${!rc:-0}"
`
	// go list prints a test binary's name and each of its dependencies.
	const listStub = `[ "$1" = list ] || { echo "unexpected go $*" >&2; exit 1; }
[ "$2" != -m ] || { echo example.invalid/m; exit 0; }
[ -z "$STUB_LIST_FAILS" ] || { echo "list broke" >&2; exit 1; }
cat <<'END'
example.invalid/m/a.test example.invalid/m/internal/store
example.invalid/m/a.test fmt
example.invalid/m/b.test example.invalid/m/internal/storeother
example.invalid/m/internal/store.test example.invalid/m/internal/store
example.invalid/m/c example.invalid/m/internal/store
END
`
	BeforeEach(func() {
		root = GinkgoT().TempDir()
		copyRepo(root, "scripts/test-drivers.sh")
		copyBytes([]byte(testStub), filepath.Join(root, "scripts/test.sh"))
		stubs(root, map[string]string{"go": listStub})
	})
	drivers := func(mode string, env ...string) (int, string) {
		return runIn(root, append(env, "CGO_CFLAGS=-DCALLERS", "EXTRA=-shuffle=on"), "bash", "scripts/test-drivers.sh", "out", mode)
	}

	It("tests the packages that open a store with each driver at once, silent in llm mode", func() {
		code, out := drivers("llm")
		Expect(code).To(BeZero(), out)
		Expect(out).To(BeEmpty())
		packages := " example.invalid/m/a example.invalid/m/internal/store"
		Expect(strings.Split(strings.TrimSpace(read(filepath.Join(root, "record"))), "\n")).To(ConsistOf(
			"out/ncruces llm EXTRA=-tags ncruces -shuffle=on CGO_ENABLED=1 CGO_CFLAGS=-DCALLERS REPORT_NAME=ginkgo-report-ncruces.json"+packages,
			"out/mattn llm EXTRA=-tags mattn -shuffle=on CGO_ENABLED=1 CGO_CFLAGS=-O2 -g -DSQLITE_DEFAULT_MEMSTATUS=0 REPORT_NAME=ginkgo-report-mattn.json"+packages,
		))
	})

	DescribeTable("fails, naming the driver, after both have run",
		func(tag string) {
			code, out := drivers("llm", "STUB_RC_"+tag+"=1")
			Expect(code).To(Equal(1), out)
			Expect(out).To(Equal("== -tags " + tag + "\n" + tag + " broke\n"))
			Expect(strings.Count(read(filepath.Join(root, "record")), "\n")).To(Equal(2))
		},
		Entry("ncruces fails", "ncruces"),
		Entry("mattn fails", "mattn"),
	)

	It("shows each driver's output under its name in human mode", func() {
		code, out := drivers("human")
		Expect(code).To(BeZero(), out)
		Expect(out).To(Equal("== -tags ncruces\n== -tags mattn\n"))
	})

	It("fails, testing nothing, when the packages cannot be listed", func() {
		code, out := drivers("llm", "STUB_LIST_FAILS=1")
		Expect(code).NotTo(BeZero(), out)
		Expect(out).To(ContainSubstring("list broke"))
		Expect(filepath.Join(root, "record")).NotTo(BeAnExistingFile())
	})

	// A -tags of the caller's would replace the driver's.
	DescribeTable("refuses build tags in EXTRA, testing nothing",
		func(extra string) {
			code, out := runIn(root, []string{"EXTRA=" + extra}, "bash", "scripts/test-drivers.sh", "out", "llm")
			Expect(code).To(Equal(2), out)
			Expect(out).To(Equal("test-drivers.sh: EXTRA may not set -tags: it would replace the driver's\n"))
			Expect(filepath.Join(root, "record")).NotTo(BeAnExistingFile())
		},
		Entry("-tags x", "-tags x"),
		Entry("-tags=x", "-tags=x"),
		Entry("--tags x", "--tags x"),
		Entry("--tags=x, after another flag", "-v --tags=x"),
	)

	It("takes other flags that mention tags", func() {
		code, out := runIn(root, []string{"EXTRA=-run=-tags -tagsx"}, "bash", "scripts/test-drivers.sh", "out", "llm")
		Expect(code).To(BeZero(), out)
	})

	// The runs have process groups of their own, which Ctrl-C and a closed
	// terminal do not reach.
	DescribeTable("stops both runs when it is stopped", func(signal string, status int) {
		copyBytes([]byte(`sleep 600 & echo $! >>pids; : >"ready-$$"; wait`+"\n"), filepath.Join(root, "scripts/test.sh"))
		code, out := runIn(root, nil, "bash", "-c", `bash scripts/test-drivers.sh out llm & script=$!
for _ in $(seq 100); do [ "$(ls ready-* 2>/dev/null | wc -l)" = 2 ] && break; sleep 0.1; done
kill -`+signal+` "$script"; wait "$script"`)
		Expect(code).To(Equal(status), out)
		pids := strings.Fields(read(filepath.Join(root, "pids")))
		Expect(pids).To(HaveLen(2))
		for _, p := range pids {
			pid, err := strconv.Atoi(p)
			Expect(err).NotTo(HaveOccurred())
			// Gone, or a zombie no one has reaped yet.
			Eventually(func() string { return read(fmt.Sprintf("/proc/%d/cmdline", pid)) }).Should(BeEmpty())
		}
	},
		Entry("by TERM", "TERM", 143),
		Entry("by a closed terminal", "HUP", 129),
	)
})

// A save that fails (a full /tmp, say) must say why: the deploy exits with it.
var _ = Describe("k8s/minikube-deploy.sh on a failed image save", func() {
	It("shows podman's error", func() {
		root := GinkgoT().TempDir()
		copyRepo(root, "k8s/minikube-deploy.sh", "scripts/integration-images.sh")
		copyBytes([]byte("enter_delegated_cgroup() { :; }\n"), filepath.Join(root, "scripts/delegated-cgroup.sh"))
		copyBytes([]byte("x"), filepath.Join(root, "bin/vx-muro"))
		Expect(os.MkdirAll(filepath.Join(root, "test/integration"), 0o700)).To(Succeed())
		// The snapshot image tarball, as far as the deploy reads it.
		var image bytes.Buffer
		tw := tar.NewWriter(&image)
		manifest := []byte(`[{"RepoTags":["example.invalid/vx-muro:1"]}]`)
		Expect(tw.WriteHeader(&tar.Header{Name: "manifest.json", Mode: 0o600, Size: int64(len(manifest))})).To(Succeed())
		_, err := tw.Write(manifest)
		Expect(err).NotTo(HaveOccurred())
		Expect(tw.Close()).To(Succeed())
		for _, arch := range []string{"amd64", "arm64"} {
			copyBytes(image.Bytes(), filepath.Join(root, "dist/vx-muro_1_image_linux_"+arch+".tar"))
		}
		stubs(root, map[string]string{
			"minikube": "exit 0\n",
			"go":       "echo CGO_ENABLED=0\n",
			"podman":   "case \"$*\" in *save*) echo 'no space left on device' >&2; exit 125 ;; esac\n",
		})
		code, out := runIn(root, []string{"VXM_K8S_NESTED=0"}, "bash", "k8s/minikube-deploy.sh", "--force")
		Expect(code).To(Equal(125), out)
		Expect(out).To(ContainSubstring("no space left on device"))
	})
})

// config-docs.sh --check is the lint gate that keeps the settings table
// current, so it must be able to fail, and the rewrite must touch only the
// table.
var _ = Describe("scripts/config-docs.sh", func() {
	const (
		head = "# Settings\n\nbefore | the table\n\n<!-- config-table:start -->\n"
		tail = "<!-- config-table:end -->\n\nafter the table\n  indented, trailing spaces  \n"
		rows = "| Key | Flag | Default | Description |\n|---|---|---|---|\n" +
			"| `listen` | `--listen` | `127.0.0.1:8081` | The listener. |\n" +
			"| `node_ttl` | `--node-ttl` | `0s` | Age at which a node expires. |\n"
		current = head + rows + tail
		stale   = head + "| an old row |\n" + tail
	)
	// configDocs runs the script on a file holding doc and returns its exit
	// code, its output and what the file then holds.
	configDocs := func(doc string, flags ...string) (int, string, string) {
		root := GinkgoT().TempDir()
		copyRepo(root, "scripts/config-docs.sh")
		stubs(root, map[string]string{"vx-muro": `[ "$*" = "config defaults" ] || exit 1
printf 'listen: 127.0.0.1:8081\n    The listener.\nnode_ttl: 0s\n    Age at which a node expires.\n'
`})
		file := filepath.Join(root, "doc.md")
		copyBytes([]byte(doc), file)
		args := append([]string{"scripts/config-docs.sh"}, flags...)
		code, out := runIn(root, nil, "bash", append(args, filepath.Join(root, "stubbin/vx-muro"), file)...)
		return code, out, read(file)
	}

	It("passes a current table", func() {
		code, out, doc := configDocs(current, "--check")
		Expect(code).To(BeZero(), out)
		Expect(doc).To(Equal(current))
	})

	It("fails a stale table, showing the diff and leaving the file alone", func() {
		code, out, doc := configDocs(stale, "--check")
		Expect(code).To(Equal(1), out)
		Expect(out).To(ContainSubstring("stale"))
		Expect(out).To(ContainSubstring("-| an old row |"))
		Expect(doc).To(Equal(stale))
	})

	It("rewrites the table and keeps the text around it", func() {
		code, out, doc := configDocs(stale)
		Expect(code).To(BeZero(), out)
		Expect(doc).To(Equal(current))
	})

	DescribeTable("fails a file that lacks a marker, leaving it alone",
		func(doc string, flags ...string) {
			code, out, after := configDocs(doc, flags...)
			Expect(code).To(Equal(1), out)
			Expect(out).To(ContainSubstring("markers"))
			Expect(after).To(Equal(doc))
		},
		Entry("check, neither", "text\n", "--check"),
		Entry("check, no end", head+"text\n", "--check"),
		Entry("rewrite, no end", head+"text\n"),
		Entry("rewrite, no start", "text\n"+tail),
	)
})

// CI's setup-go reads vx-muro's go line, so an upgrade must not raise any
// go.mod above it unnoticed.
var _ = Describe("scripts/deps.sh upgrade", func() {
	// upgrade runs the script with a go whose get sets vx-muro's go line to
	// rootGo and the tool module's to toolGo.
	upgrade := func(mode, rootGo, toolGo string) (int, string) {
		root := GinkgoT().TempDir()
		copyRepo(root, "scripts/deps.sh")
		copyBytes([]byte("module example.invalid/m\n\ngo 1.25.9\n"), filepath.Join(root, "go.mod"))
		copyBytes([]byte("module example.invalid/a\n\ngo 1.25.0\n"), filepath.Join(root, "tools/a/go.mod"))
		stubs(root, map[string]string{"go": `case "$*" in
"get -u ./...") sed -i "s/^go .*/go $STUB_ROOT_GO/" go.mod ;;
"get -modfile="*) sed -i "s/^go .*/go $STUB_TOOL_GO/" "${2#-modfile=}" ;;
"list -modfile="*) echo example.invalid/a/cmd ;;
"mod tidy"|"list -mod=mod -m all"|"mod verify") ;;
*) echo "unexpected go $*" >&2; exit 1 ;;
esac
`})
		return runIn(root, []string{"STUB_ROOT_GO=" + rootGo, "STUB_TOOL_GO=" + toolGo},
			"bash", "scripts/deps.sh", "upgrade", "out", mode)
	}

	DescribeTable("fails, naming both versions, when a go line rises",
		func(mode, rootGo, toolGo, says string) {
			code, out := upgrade(mode, rootGo, toolGo)
			Expect(code).To(Equal(1), out)
			Expect(out).To(ContainSubstring(says))
			Expect(out).NotTo(ContainSubstring("unexpected go"))
		},
		// 1.25.10 sorts below 1.25.9 as text.
		Entry("llm, vx-muro's own", "llm", "1.25.10", "1.25.0",
			"go.mod go line is 1.25.10, above vx-muro's go.mod go line 1.25.9"),
		Entry("llm, a tool's", "llm", "1.25.9", "1.26.0",
			"tools/a/go.mod go line is 1.26.0, above vx-muro's go.mod go line 1.25.9"),
		Entry("human, vx-muro's own", "human", "1.26.0", "1.25.0",
			"go.mod go line is 1.26.0, above vx-muro's go.mod go line 1.25.9"),
		Entry("human, a tool's", "human", "1.25.9", "1.25.10",
			"tools/a/go.mod go line is 1.25.10, above vx-muro's go.mod go line 1.25.9"),
	)

	DescribeTable("passes when no go line rises above vx-muro's",
		func(mode string) {
			code, out := upgrade(mode, "1.25.9", "1.25.9")
			Expect(code).To(BeZero(), out)
			if mode == "llm" {
				Expect(out).To(BeEmpty())
			}
		},
		Entry("llm", "llm"),
		Entry("human", "human"),
	)
})

// deps:verify and deps:upgrade are the supply-chain check: a module that fails
// go mod verify must fail them, whatever the modules checked after it say.
var _ = Describe("scripts/deps.sh on a module that fails go mod verify", func() {
	DescribeTable("checks every module and fails",
		func(action, mode, bad string) {
			root := GinkgoT().TempDir()
			copyRepo(root, "scripts/deps.sh")
			for _, module := range []string{".", "tools/a", "tools/b"} {
				copyBytes([]byte("module example.invalid/m\n\ngo 1.25.0\n"), filepath.Join(root, module, "go.mod"))
			}
			copyBytes([]byte("x"), filepath.Join(root, bad, "tampered"))
			stubs(root, map[string]string{"go": `case "$*" in
"mod verify") echo verified >>"$STUB_RECORD"; [ ! -e tampered ] || { echo "checksum mismatch"; exit 1; } ;;
"list -modfile="*) echo example.invalid/m/cmd ;;
esac
`})
			code, out := runIn(root, []string{"STUB_RECORD=" + filepath.Join(root, "record")},
				"bash", "scripts/deps.sh", action, "out", mode)
			Expect(code).To(Equal(1), out)
			Expect(out).To(ContainSubstring("checksum mismatch"))
			Expect(strings.Count(read(filepath.Join(root, "record")), "verified")).To(Equal(3), "modules verified")
		},
		Entry("verify, llm, vx-muro's module", "verify", "llm", "."),
		Entry("verify, llm, a tool's module", "verify", "llm", "tools/a"),
		Entry("verify, human, vx-muro's module", "verify", "human", "."),
		Entry("verify, human, a tool's module", "verify", "human", "tools/a"),
		Entry("upgrade, a tool's module", "upgrade", "llm", "tools/a"),
	)
})

// The release archives, packages and images ship this script's output.
var _ = Describe("scripts/third-party-licenses.sh", func() {
	// run lists module m@v1 with the package m/inner/p for both platforms,
	// module arm for arm64 only, and leaves out the licences under the
	// directories named bare. distro is where a distribution's Go has its own.
	run := func(bare ...string) (int, string, string) {
		root := GinkgoT().TempDir()
		copyRepo(root, "scripts/third-party-licenses.sh")
		for path, text := range map[string]string{
			"goroot/LICENSE":        "text of go",
			"goroot/PATENTS":        "go patents",
			"distro/LICENSE":        "text of the distribution's go",
			"mod/m/LICENSE.txt":     "licence of m",
			"mod/m/NOTICE":          "notice of m",
			"mod/m/license_test.go": "not a licence",
			"mod/m/inner/COPYING":   "licence of inner",
			"mod/m/inner/p/p.go":    "package p",
			"mod/m/unused/LICENSE":  "licence of a package not linked",
			"mod/arm/Licence.md":    "licence of arm",
			"mod/arm/a.go":          "package arm",
		} {
			if !slices.ContainsFunc(bare, func(m string) bool {
				return strings.HasPrefix(path, m+"/") && !strings.HasSuffix(path, ".go")
			}) {
				copyBytes([]byte(text+"\n"), filepath.Join(root, path))
			}
		}
		stubs(root, map[string]string{"go": `case "$1" in
env) echo "$PWD/goroot" ;;
list)
  [ "$GOOS $CGO_ENABLED" = "linux 0" ] || { echo "GOOS=$GOOS CGO_ENABLED=$CGO_ENABLED" >&2; exit 1; }
  [ "$GOARCH" != "${STUB_FAIL:-}" ] || { echo "go list broke" >&2; exit 1; }
  printf 'm\tv1\t%s\t%s\n' "$PWD/mod/m" "$PWD/mod/m/inner/p"
  [ "$GOARCH" != arm64 ] || printf 'arm\tv2\t%s\t%s\n' "$PWD/mod/arm" "$PWD/mod/arm" ;;
*) echo "unexpected go $*" >&2; exit 1 ;;
esac
`})
		out := filepath.Join(root, "bin/THIRD_PARTY_LICENSES")
		copyBytes([]byte("stale\n"), out)
		fail := ""
		if slices.Contains(bare, "list fails") {
			fail = "arm64"
		}
		code, said := runIn(root, []string{"STUB_FAIL=" + fail, "VXM_GO_LICENSE_DIR=" + filepath.Join(root, "distro")}, "bash", "scripts/third-party-licenses.sh", "bin/THIRD_PARTY_LICENSES")
		b, err := os.ReadFile(out)
		if err != nil {
			Expect(err).To(MatchError(os.ErrNotExist))
		}
		return code, said, string(b)
	}

	It("writes the texts of Go and of every module linked on either platform", func() {
		code, said, got := run()
		Expect(code).To(BeZero(), said)
		for _, text := range []string{"text of go", "go patents", "\nm v1", "licence of m", "notice of m", "licence of inner", "\narm v2", "licence of arm"} {
			Expect(strings.Count(got, text+"\n")).To(Equal(1), "%q in:\n%s", text, got)
		}
		Expect(got).NotTo(ContainSubstring("not a licence"))
		Expect(got).NotTo(ContainSubstring("not linked"))
		Expect(got).NotTo(ContainSubstring("stale"))
		Expect(got).NotTo(ContainSubstring("distribution's"))
	})

	// EL's golang package keeps LICENSE out of GOROOT.
	It("takes Go's licence from the distribution's directory when GOROOT has none", func() {
		code, said, got := run("goroot")
		Expect(code).To(BeZero(), said)
		Expect(got).To(ContainSubstring("The Go standard library\n\n--- LICENSE\n\ntext of the distribution's go\n"))
	})

	DescribeTable("fails and leaves no file to ship",
		func(says string, bare ...string) {
			code, said, got := run(bare...)
			Expect(code).NotTo(BeZero())
			Expect(said).To(ContainSubstring(says))
			Expect(got).To(BeEmpty())
		},
		Entry("a module without a licence", "arm v2: no licence file", "mod/arm"),
		Entry("Go without a licence", "no licence file for Go", "goroot", "distro"),
		Entry("go list fails for one platform", "go list broke", "list fails"),
	)

	It("wants exactly one argument", func() {
		root := GinkgoT().TempDir()
		copyRepo(root, "scripts/third-party-licenses.sh")
		code, said := runIn(root, nil, "bash", "scripts/third-party-licenses.sh")
		Expect(code).To(Equal(2))
		Expect(said).To(ContainSubstring("Usage:"))
	})
})

var _ = Describe("scripts/lint-shell.sh", func() {
	// lint runs the script in a repository where the files in tracked are in
	// the index, against a shellcheck that prints "a finding" and exits rc.
	// It returns what shellcheck was given.
	lint := func(mode, rc string, prepare func(root string), tracked ...string) (code int, out string, args []string) {
		root := GinkgoT().TempDir()
		copyRepo(root, "scripts/lint-shell.sh")
		stubs(root, map[string]string{"shellcheck": `printf '%s\n' "$@" >args
[ "$STUB_RC" = 0 ] || echo "a finding"
exit "$STUB_RC"
`})
		prepare(root)
		for _, git := range [][]string{{"init", "-q"}, append([]string{"add", "--"}, tracked...)} {
			code, out := runIn(root, nil, "git", git...)
			Expect(code).To(BeZero(), out)
		}
		// Tracked, and gone from the working tree.
		Expect(os.RemoveAll(filepath.Join(root, "deleted.sh"))).To(Succeed())
		code, out = runIn(root, []string{"STUB_RC=" + rc}, "bash", "scripts/lint-shell.sh", "out/lint.log", mode)
		Expect(read(filepath.Join(root, "out/lint.log"))).To(Equal(map[bool]string{true: "", false: "a finding\n"}[rc == "0"]))
		return code, out, strings.Split(strings.TrimSpace(read(filepath.Join(root, "args"))), "\n")
	}

	It("checks every tracked shell script, by name or shebang, and nothing else", func() {
		files := map[string]string{
			"by-name.sh":    "echo no shebang\n",
			"deleted.sh":    "#!/bin/sh\n",
			"env-bash":      "#!/usr/bin/env bash\n",
			"flags":         "#!/bin/sh -e\n",
			"in dir/spaced": "#! /bin/bash\n",
			"plain-sh":      "#!/bin/sh\n",
			// Not shell, or not for shellcheck.
			"fish":        "#!/usr/bin/env fish\n",
			"python":      "#!/usr/bin/env python3\n",
			"zsh":         "#!/bin/zsh\n",
			"second-line": "text\n#!/bin/sh\n",
			"mention":     "see #!/bin/sh\n",
			"binary":      "\x00\x01\xff\n",
			"empty":       "",
		}
		tracked := []string{"link.sh"}
		for f := range files {
			tracked = append(tracked, f)
		}
		code, out, args := lint("human", "0", func(root string) {
			for f, body := range files {
				copyBytes([]byte(body), filepath.Join(root, f))
			}
			copyBytes([]byte("#!/bin/sh\n"), filepath.Join(root, "untracked.sh"))
			Expect(os.Symlink("by-name.sh", filepath.Join(root, "link.sh"))).To(Succeed())
		}, tracked...)
		Expect(code).To(BeZero(), out)
		Expect(args).To(Equal([]string{"-S", "info", "-o", "all", "-x", "-e", "SC1090", "-e", "SC1091",
			"by-name.sh", "env-bash", "flags", "in dir/spaced", "plain-sh"}))
		Expect(out).To(Equal("shellcheck: 5 files clean\n"))
	})

	DescribeTable("fails and shows the findings when shellcheck does",
		func(mode, rc string, want int, says string) {
			code, out, _ := lint(mode, rc, func(root string) {
				copyBytes([]byte("#!/bin/sh\n"), filepath.Join(root, "a.sh"))
			}, "a.sh")
			Expect(code).To(Equal(want), out)
			Expect(out).To(Equal(says))
		},
		Entry("findings, llm", "llm", "1", 1, "a finding\n"),
		Entry("findings, human", "human", "1", 1, "a finding\n"),
		Entry("shellcheck cannot run a check", "llm", "2", 1, "a finding\n"),
		Entry("clean, llm", "llm", "0", 0, ""),
	)
})

var _ = Describe("scripts/bench.sh", func() {
	// bench runs the script against a go that prints result and exits rc, and
	// returns the arguments go got too.
	bench := func(mode, count, result, rc string) (code int, out, args, root string) {
		root = GinkgoT().TempDir()
		copyRepo(root, "scripts/bench.sh")
		copyBytes([]byte(result), filepath.Join(root, "result"))
		stubs(root, map[string]string{"go": "echo \"$*\" >args\ncat result\nexit \"$STUB_RC\"\n"})
		code, out = runIn(root, []string{"STUB_RC=" + rc}, "bash", "scripts/bench.sh", "out", mode, "./internal/collect/", "Coll", count)
		return code, out, read(filepath.Join(root, "args")), root
	}
	// Medians that sorting as text, or taking the mean, first or last run, gets
	// wrong; an even number of runs; and a metric of the benchmark's own.
	const (
		results = `goos: linux
BenchmarkOdd-8     100   300 ns/op   30 B/op   3 allocs/op
BenchmarkOdd-8     100   1000 ns/op  100 B/op  10 allocs/op
BenchmarkOdd-8     100   20 ns/op    2 B/op    1 allocs/op
BenchmarkEven/n=1-8  10  4.5 ns/op  80 MB/s  48 B/op  4 allocs/op
BenchmarkEven/n=1-8  10  2.5 ns/op  82 MB/s  16 B/op  2 allocs/op
PASS
`
		table = `BenchmarkOdd-8 300 ns/op [20-1000] 30 B/op 3 allocs/op
BenchmarkEven/n=1-8 3.5 ns/op [2.5-4.5] 32 B/op 3 allocs/op
`
	)

	It("prints the medians", func() {
		code, out, args, root := bench("llm", "3", results, "0")
		Expect(code).To(BeZero(), out)
		Expect(out).To(Equal(table))
		Expect(args).To(Equal("test -run ^$ -bench Coll -benchmem -count 3 ./internal/collect/\n"))
		Expect(filepath.Join(root, "out")).NotTo(BeAnExistingFile())
	})

	It("keeps the raw output and the medians in human mode", func() {
		code, out, _, root := bench("human", "3", results, "0")
		Expect(code).To(BeZero(), out)
		Expect(out).To(ContainSubstring(table))
		files, err := filepath.Glob(filepath.Join(root, "out/bench/collect-*.txt"))
		Expect(err).NotTo(HaveOccurred())
		Expect(files).To(HaveLen(1))
		Expect(out).To(ContainSubstring("wrote " + files[0]))
		Expect(read(files[0])).To(And(ContainSubstring("bench Coll count 3 rc 0\n"), ContainSubstring(results), ContainSubstring(table)))
	})

	DescribeTable("fails when there is nothing to report",
		func(result, rc string, want int, says string) {
			code, out, _, _ := bench("llm", "3", result, rc)
			Expect(code).To(Equal(want), out)
			Expect(out).To(And(ContainSubstring(says), ContainSubstring(result)))
			Expect(out).NotTo(ContainSubstring("ns/op ["), "medians of a failed run")
		},
		Entry("go test fails after some results", results+"FAIL\n", "2", 2, "FAIL"),
		Entry("no benchmark matches", "PASS\n", "0", 1, "no benchmark matched Coll in ./internal/collect/"),
	)

	DescribeTable("refuses a COUNT that is not a positive integer",
		func(count string) {
			code, out, args, _ := bench("llm", count, results, "0")
			Expect(code).To(Equal(2), out)
			Expect(out).To(Equal("COUNT must be a positive integer, not " + count + "\n"))
			Expect(args).To(BeEmpty(), "go ran")
		},
		Entry("zero", "0"), Entry("negative", "-1"), Entry("a word", "ten"), Entry("a fraction", "1.5"),
	)
})

var _ = Describe("scripts/load.sh", func() {
	var root string // the last load's
	// load runs the script against a go whose programs record their arguments;
	// the generator exits rc, and never sees a quiet window of 1000h. args
	// follow the step argument. It returns
	// the builds and generator calls in order; vx-muro runs beside them.
	load := func(driver, rc string, args ...string) (code int, out string, calls []string) {
		root = GinkgoT().TempDir()
		copyRepo(root, "scripts/load.sh")
		stubs(root, map[string]string{"go": `echo "cgo=$CGO_ENABLED fips=$GOFIPS140 ${CGO_CFLAGS:+cflags=($CGO_CFLAGS) }$*" >>record
while [ "$1" != -o ]; do shift; done
case "$2" in
*/load) printf '#!/bin/sh\necho "load $*" >>record\n[ "$1 $3" != "quiet 1000h" ] || exit 1\n[ "$1" != run ] || exit "$STUB_RC"\n' >"$2" ;;
*) printf '#!/bin/sh\n' >"$2" ;;
esac
chmod +x "$2"
`})
		code, out = runIn(root, []string{"STUB_RC=" + rc, "GOFIPS140=", "CGO_CFLAGS="}, "bash",
			append([]string{"scripts/load.sh", "out", "llm", driver, "10", "5", "1", "2m", "30s"}, args...)...)
		record := strings.TrimSpace(strings.ReplaceAll(read(filepath.Join(root, "record")), root+"/", ""))
		if record != "" {
			calls = strings.Split(record, "\n")
		}
		return code, out, calls
	}

	DescribeTable("builds vx-muro with the driver's tags and cgo setting",
		func(driver, trace, want string) {
			code, out, calls := load(driver, "0", "0", "2m", "0", trace)
			Expect(code).To(BeZero(), out)
			Expect(calls).To(HaveLen(4))
			Expect(calls[:3]).To(Equal([]string{
				want + " -o out/bin/vx-muro cmd/vx-muro",
				"cgo=0 fips= build -o out/bin/load test/load",
				"load setup -dir out",
			}))
			Expect(calls[3]).To(HavePrefix("load run -dir out -label " + driver + " -mode llm -hosts 10 -resources 5 -change-pct 1 -duration 2m -step 30s "))
			Expect(strings.HasSuffix(calls[3], " -trace")).To(Equal(trace == "1"), calls[3])
		},
		Entry("modernc, the default build", "modernc", "0", "cgo=0 fips=off build"),
		Entry("ncruces", "ncruces", "0", "cgo=0 fips=off build -tags ncruces"),
		// SQLite's memory counter is one lock for the whole process.
		Entry("mattn", "mattn", "0", "cgo=1 fips=off cflags=(-O2 -g -DSQLITE_DEFAULT_MEMSTATUS=0) build -tags mattn"),
		Entry("modernc, traced", "modernc", "1", "cgo=0 fips=off build -tags loadtrace"),
		Entry("ncruces, traced", "ncruces", "1", "cgo=0 fips=off build -tags ncruces,loadtrace"),
		Entry("mattn, traced", "mattn", "1", "cgo=1 fips=off cflags=(-O2 -g -DSQLITE_DEFAULT_MEMSTATUS=0) build -tags mattn,loadtrace"),
	)

	It("hands the generator the purge phase, and the trace's length", func() {
		_, out, calls := load("modernc", "0", "20", "3m")
		Expect(calls).To(HaveLen(4), out)
		Expect(calls[2]).To(Equal("load setup -dir out -node-ttl 3m"))
		Expect(calls[3]).To(HaveSuffix(" -purge 20 -node-ttl 3m"))
		_, out, calls = load("modernc", "0", "0", "2m", "0", "1", "15")
		Expect(calls).To(HaveLen(4), out)
		Expect(calls[3]).To(HaveSuffix(" -trace -trace-for 15s"))
	})

	It("waits for the quiet window before the run", func() {
		code, out, calls := load("modernc", "0", "0", "2m", "15m")
		Expect(code).To(BeZero(), out)
		Expect(calls).To(HaveLen(5), out)
		Expect(calls[3]).To(Equal("load quiet -window 15m -sample 30s"))
		Expect(calls[4]).To(HavePrefix("load run "))
	})

	It("stops before starting vx-muro when the host never goes quiet", func() {
		code, out, calls := load("modernc", "0", "0", "2m", "1000h")
		Expect(code).To(Equal(1), out)
		Expect(calls).To(HaveLen(4), out)
		Expect(calls[3]).To(HavePrefix("load quiet "))
		// The redirect of vx-muro's start creates its log.
		Expect(filepath.Join(root, "out/vx-muro.log")).NotTo(BeAnExistingFile())
	})

	It("exits with the generator's status", func() {
		code, out, _ := load("modernc", "3")
		Expect(code).To(Equal(3), out)
	})

	DescribeTable("refuses what it cannot run, before building anything",
		func(says, driver string, args ...string) {
			code, out, calls := load(driver, "0", args...)
			Expect(code).To(Equal(2), out)
			Expect(out).To(Equal(says + "\n"))
			Expect(calls).To(BeEmpty())
		},
		Entry("an unknown driver", "DRIVER must be modernc, ncruces or mattn, not sqlite", "sqlite"),
		Entry("a TRACE that is not 0 or 1", "TRACE must be 0 or 1, not yes", "modernc", "0", "2m", "0", "yes"),
		Entry("TRACE with PURGE_PCT", "TRACE traces the paced phase, which PURGE_PCT replaces", "modernc", "20", "2m", "0", "1"),
		Entry("TRACE_SECONDS with a unit", "TRACE_SECONDS must be a whole number of seconds, not 15s", "modernc", "0", "2m", "0", "1", "15s"),
		Entry("TRACE_SECONDS without TRACE", "TRACE_SECONDS needs TRACE=1", "modernc", "0", "2m", "0", "0", "15"),
	)
})
