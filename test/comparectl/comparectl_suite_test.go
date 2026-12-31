package comparectl

import (
	"os"
	"path/filepath"
	"testing"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/voxpupuli/vx-muro/internal/testenv"
)

func TestMain(m *testing.M) { testenv.Main(m) }

// stubPodman answers what the specs' scripts ask of podman, so that no spec
// depends on, or changes, the host's containers and images.
const stubPodman = `#!/bin/bash
case "$1 $2" in
"--version ") echo "podman version 0.0.0-stub" ;;
"image inspect")
	case "${!#}" in
	*postgres*) role=postgres ;;
	*openvoxdb*) role=openvoxdb ;;
	*) role=vx-muro ;;
	esac
	cat "${FAKE_IMAGE_IDS:-/nonexistent}/$role" 2>/dev/null || echo "$role-1"
	;;
"container exists") exit 1 ;;
*) echo "stub podman: unexpected: $*" >&2; exit 97 ;;
esac
`

// The whole suite runs with the stub podman first on PATH, and with both
// machine-wide locks in a temporary directory (specs that care name their
// own), so that no spec touches the host's.
var _ = BeforeSuite(func() {
	dir := GinkgoT().TempDir()
	Expect(os.WriteFile(filepath.Join(dir, "podman"), []byte(stubPodman), 0o755)).To(Succeed())
	GinkgoT().Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	GinkgoT().Setenv("VXMC_COMPARE_LOCK", filepath.Join(dir, "compare.lock"))
	GinkgoT().Setenv("VXMC_CTL_LOCK", filepath.Join(dir, "driver.lock"))
})

func TestComparectl(t *testing.T) {
	RegisterFailHandler(Fail)
	RunSpecs(t, "comparectl suite")
}
