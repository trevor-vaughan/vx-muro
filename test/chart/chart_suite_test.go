//go:build chart

package chart

import (
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/voxpupuli/vx-muro/internal/testenv"
)

func TestMain(m *testing.M) { testenv.Main(m) }

func TestChart(t *testing.T) {
	RegisterFailHandler(Fail)
	RunSpecs(t, "chart suite")
}

// The suite builds vx-muro once, to run `vx-muro config check` on the
// rendered configuration, and needs the pinned helm from `task tools`.
var _ = BeforeSuite(func() {
	root, err := filepath.Abs("../..")
	Expect(err).NotTo(HaveOccurred())
	chartDir = filepath.Join(root, "charts", "vx-muro")
	helmBin = filepath.Join(root, ".tools", "bin", "helm")
	_, err = os.Stat(helmBin)
	Expect(err).NotTo(HaveOccurred(), "run task tools first")
	vxMuroBin = filepath.Join(GinkgoT().TempDir(), "vx-muro")
	build := exec.Command("go", "build", "-o", vxMuroBin, "./cmd/vx-muro")
	build.Dir = root
	build.Env = append(os.Environ(), "CGO_ENABLED=0", "GOFIPS140=off")
	out, err := build.CombinedOutput()
	Expect(err).NotTo(HaveOccurred(), "building vx-muro:\n%s", out)
})
