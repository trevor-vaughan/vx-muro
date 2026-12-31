package testenv

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

// fenceKeys are every variable isolate writes. Specs that call isolate again
// snapshot them first so the suite-wide fence survives.
var fenceKeys = []string{
	"HOME", "XDG_CONFIG_HOME", "XDG_CACHE_HOME", "XDG_DATA_HOME", "XDG_STATE_HOME",
	"GNUPGHOME", "GIT_CONFIG_GLOBAL", "GIT_CONFIG_SYSTEM",
	"GIT_AUTHOR_NAME", "GIT_AUTHOR_EMAIL", "GIT_COMMITTER_NAME", "GIT_COMMITTER_EMAIL",
	"GOCACHE", "GOMODCACHE", "GOPATH",
}

// reisolate calls isolate a second time inside a spec and puts the suite-wide
// fence back afterwards. Environment is restored through GinkgoT().Setenv,
// which also restores variables that were unset.
func reisolate() (home string, restore func()) {
	GinkgoHelper()
	for _, k := range fenceKeys {
		GinkgoT().Setenv(k, os.Getenv(k))
	}
	suiteHome := RealHome
	DeferCleanup(func() { RealHome = suiteHome })
	restore, err := isolate()
	Expect(err).NotTo(HaveOccurred())
	DeferCleanup(restore)
	return os.Getenv("HOME"), restore
}

// These pin the fence every suite in the module hangs off, in the one place it
// is implemented. They compare against RealHome rather than os.UserHomeDir(),
// which resolves through $HOME and so reports the throwaway directory once the
// fence is up.
var _ = Describe("the test-environment fence", func() {
	It("captures the real home before redirecting HOME", func() {
		Expect(RealHome).NotTo(BeEmpty())
	})

	It("HOME is a fresh 0700 dir, not RealHome", func() {
		home := os.Getenv("HOME")
		Expect(home).NotTo(BeEmpty())
		Expect(home).NotTo(Equal(RealHome))
		info, err := os.Stat(home)
		Expect(err).NotTo(HaveOccurred())
		Expect(info.IsDir()).To(BeTrue())
		Expect(info.Mode().Perm()).To(Equal(os.FileMode(0o700)))
		entries, err := os.ReadDir(home)
		Expect(err).NotTo(HaveOccurred())
		Expect(entries).To(BeEmpty(), "the throwaway home must start empty")
	})

	DescribeTable("points every XDG base directory and GNUPGHOME inside the throwaway home",
		func(key string) {
			Expect(os.Getenv(key)).To(HavePrefix(os.Getenv("HOME") + string(os.PathSeparator)))
		},
		Entry("config", "XDG_CONFIG_HOME"),
		Entry("cache", "XDG_CACHE_HOME"),
		Entry("data", "XDG_DATA_HOME"),
		Entry("state", "XDG_STATE_HOME"),
		Entry("gpg keyring", "GNUPGHOME"),
	)

	It("exported XDG_CONFIG_HOME is overridden", func() {
		GinkgoT().Setenv("XDG_CONFIG_HOME", "/nonexistent-real")
		home, _ := reisolate()
		Expect(os.Getenv("XDG_CONFIG_HOME")).To(HavePrefix(home + string(os.PathSeparator)))
	})

	It("git config --global --get commit.gpgsign is empty even when the real ~/.gitconfig sets it", func() {
		realHome := GinkgoT().TempDir()
		Expect(os.WriteFile(filepath.Join(realHome, ".gitconfig"),
			[]byte("[commit]\n\tgpgsign = true\n"), 0o600)).To(Succeed())
		GinkgoT().Setenv("HOME", realHome)
		GinkgoT().Setenv("GIT_CONFIG_GLOBAL", filepath.Join(realHome, ".gitconfig"))
		reisolate()

		cmd := exec.Command("git", "config", "--global", "--get", "commit.gpgsign")
		out, err := cmd.Output()
		Expect(err).To(HaveOccurred(), "git exits 1 when the key is unset")
		Expect(err.(*exec.ExitError).ExitCode()).To(Equal(1))
		Expect(out).To(BeEmpty())
	})

	It("gives git an identity and no configuration of the user's or the system's", func() {
		for _, key := range []string{"GIT_AUTHOR_NAME", "GIT_AUTHOR_EMAIL", "GIT_COMMITTER_NAME", "GIT_COMMITTER_EMAIL"} {
			Expect(os.Getenv(key)).NotTo(BeEmpty(), key)
		}
		Expect(os.Getenv("GIT_CONFIG_GLOBAL")).To(Equal(os.DevNull))
		Expect(os.Getenv("GIT_CONFIG_SYSTEM")).To(Equal(os.DevNull))
	})

	// A git hook exports these: with them, git in a scratch directory would
	// write to the repository the hook runs in. The names come from git.
	It("drops the variables that tie git to a repository", func() {
		out, err := exec.Command("git", "rev-parse", "--local-env-vars").Output()
		Expect(err).NotTo(HaveOccurred())
		vars := strings.Fields(string(out))
		Expect(vars).To(ContainElements("GIT_DIR", "GIT_INDEX_FILE", "GIT_WORK_TREE"))
		for _, v := range vars {
			GinkgoT().Setenv(v, "/nonexistent")
		}
		reisolate()
		for _, v := range vars {
			_, set := os.LookupEnv(v)
			Expect(set).To(BeFalse(), v)
		}
	})

	It("GOCACHE still names the real cache", func() {
		Expect(os.Getenv("GOCACHE")).NotTo(BeEmpty())
		Expect(os.Getenv("GOCACHE")).NotTo(HavePrefix(os.Getenv("HOME")))
		Expect(os.Getenv("GOMODCACHE")).NotTo(HavePrefix(os.Getenv("HOME")))
		Expect(os.Getenv("GOPATH")).NotTo(HavePrefix(os.Getenv("HOME")))
	})

	It("derives the go caches from the real home when the go variables are unset", func() {
		realHome := GinkgoT().TempDir()
		GinkgoT().Setenv("HOME", realHome)
		GinkgoT().Setenv("XDG_CACHE_HOME", "")
		for _, k := range []string{"GOPATH", "GOMODCACHE", "GOCACHE"} {
			GinkgoT().Setenv(k, "") // empty == unset for go env semantics
		}
		reisolate()
		Expect(os.Getenv("GOPATH")).To(Equal(filepath.Join(realHome, "go")))
		Expect(os.Getenv("GOMODCACHE")).To(Equal(filepath.Join(realHome, "go", "pkg", "mod")))
		Expect(os.Getenv("GOCACHE")).To(Equal(filepath.Join(realHome, ".cache", "go-build")))
	})

	It("tree removed after run", func() {
		home, restore := reisolate()
		Expect(home).To(BeADirectory())
		Expect(os.WriteFile(filepath.Join(home, "marker"), []byte("x"), 0o600)).To(Succeed())
		restore()
		Expect(home).NotTo(BeAnExistingFile())
	})
})
