package main

import (
	"os"
	"testing"

	"github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/voxpupuli/vx-muro/internal/testenv"
)

// TestMain runs `load probe` when asked to: the paced phase starts its
// separate prober from this binary.
func TestMain(m *testing.M) {
	if len(os.Args) > 1 && os.Args[1] == "probe" {
		main() // exits non-zero on failure
		os.Exit(0)
	}
	testenv.Main(m)
}

func TestLoad(t *testing.T) {
	RegisterFailHandler(ginkgo.Fail)
	ginkgo.RunSpecs(t, "load suite")
}
