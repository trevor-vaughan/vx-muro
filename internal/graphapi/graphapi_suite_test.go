package graphapi

import (
	"testing"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/voxpupuli/vx-muro/internal/testenv"
)

func TestMain(m *testing.M) { testenv.Main(m) }

func TestGraphapi(t *testing.T) {
	RegisterFailHandler(Fail)
	RunSpecs(t, "graphapi suite")
}
