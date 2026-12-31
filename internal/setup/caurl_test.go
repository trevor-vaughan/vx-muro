package setup

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

var _ = Describe("ResolveCAURL", func() {
	var bin string

	BeforeEach(func() {
		bin = GinkgoT().TempDir()
		GinkgoT().Setenv("PATH", bin)
	})

	It("says to pass --ca-url when there is no puppet", func() {
		_, err := ResolveCAURL(context.Background())
		Expect(err).To(MatchError(exec.ErrNotFound))
		Expect(err).To(MatchError(ContainSubstring("pass --ca-url")))
	})

	It("reports what a failing puppet wrote to stderr", func() {
		script := "#!/bin/sh\necho 'no such setting' >&2\nexit 1\n"
		Expect(os.WriteFile(filepath.Join(bin, "puppet"), []byte(script), 0o700)).To(Succeed())
		_, err := ResolveCAURL(context.Background())
		var exit *exec.ExitError
		Expect(errors.As(err, &exit)).To(BeTrue(), "err = %v", err)
		Expect(err).To(MatchError(And(ContainSubstring("puppet config print"), ContainSubstring("no such setting"))))
	})
})

var _ = Describe("parseCAURL", func() {
	It("builds the CA URL from ca_server and ca_port", func() {
		got, err := parseCAURL([]byte("ca_server = puppet.example\nca_port = 8140\n"))
		Expect(err).NotTo(HaveOccurred())
		Expect(got).To(Equal("https://puppet.example:8140"))
	})

	It("fails when ca_port is missing", func() {
		_, err := parseCAURL([]byte("ca_server = x\n"))
		Expect(err).To(HaveOccurred())
	})
})
