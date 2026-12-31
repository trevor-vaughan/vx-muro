package pdbapi

import (
	"testing"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/voxpupuli/vx-muro/internal/testenv"
)

func TestMain(m *testing.M) { testenv.Main(m) }

func TestPdbapi(t *testing.T) {
	RegisterFailHandler(Fail)
	RunSpecs(t, "pdbapi suite")
}
