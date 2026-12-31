package config

import (
	"crypto/fips140"
	"crypto/tls"
	"slices"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

var allGroupNames = []string{"X25519MLKEM768", "SecP256r1MLKEM768", "SecP384r1MLKEM1024", "MLKEM1024",
	"X25519", "secp256r1", "secp384r1", "secp521r1"}

var _ = Describe("tls_groups", func() {
	It("defaults to DefaultTLSGroups", func() {
		c, warns, err := load("")
		Expect(err).NotTo(HaveOccurred())
		Expect(warns).To(BeEmpty(), "default groups warned")
		Expect(c.TLSGroups).To(Equal(DefaultTLSGroups()))
		if fips140.Enabled() {
			Skip("standard-mode default; FIPS mode drops X25519")
		}
		want := []tls.CurveID{tls.X25519MLKEM768, tls.SecP256r1MLKEM768, tls.SecP384r1MLKEM1024,
			tls.X25519, tls.CurveP256, tls.CurveP384, tls.CurveP521}
		Expect(DefaultTLSGroups()).To(Equal(want))
	})

	It("defaults without X25519 in FIPS mode", func() {
		if !fips140.Enabled() {
			Skip("FIPS-mode default; run with GODEBUG=fips140=on")
		}
		want := []tls.CurveID{tls.X25519MLKEM768, tls.SecP256r1MLKEM768, tls.SecP384r1MLKEM1024,
			tls.CurveP256, tls.CurveP384, tls.CurveP521}
		Expect(DefaultTLSGroups()).To(Equal(want))
	})

	It("parses YAML lists, comma-separated scalars and flags", func() {
		want := []tls.CurveID{tls.CurveP256, tls.X25519MLKEM768}
		c, _, err := load("tls_groups: [secp256r1, X25519MLKEM768]\n")
		Expect(err).NotTo(HaveOccurred(), "YAML sequence")
		Expect(c.TLSGroups).To(Equal(want), "YAML sequence")
		c, _, err = load("", "--tls-groups", "secp256r1, X25519MLKEM768")
		Expect(err).NotTo(HaveOccurred(), "comma-separated flag")
		Expect(c.TLSGroups).To(Equal(want), "comma-separated flag")
		c, _, err = load("tls_groups: [X25519, secp256r1]\n", "--tls-groups", "X25519MLKEM768")
		Expect(err).NotTo(HaveOccurred(), "flag over file")
		Expect(c.TLSGroups).To(Equal([]tls.CurveID{tls.X25519MLKEM768}), "flag over file")
		c, _, err = load("tls_groups: secp256r1,X25519MLKEM768\n")
		Expect(err).NotTo(HaveOccurred(), "comma-separated YAML scalar")
		Expect(c.TLSGroups).To(Equal(want), "comma-separated YAML scalar")
		c, _, err = load("tls_groups: [MLKEM1024]\n")
		Expect(err).NotTo(HaveOccurred(), "MLKEM1024")
		Expect(c.TLSGroups).To(Equal([]tls.CurveID{tls.MLKEM1024}), "MLKEM1024")
	})

	DescribeTable("refuses",
		func(yaml string, args []string, want []string) {
			_, _, err := load(yaml, args...)
			Expect(err).To(HaveOccurred(), "accepted")
			for _, w := range want {
				Expect(err.Error()).To(ContainSubstring(w))
			}
		},
		Entry("unknown name", "tls_groups: [secp255r1]\n", nil, append([]string{"tls_groups", `"secp255r1"`}, allGroupNames...)),
		Entry("lower-case spelling", "tls_groups: [x25519]\n", nil, []string{"tls_groups", `"x25519"`}),
		Entry("empty list", "tls_groups: []\n", nil, []string{"tls_groups", "at least one"}),
		Entry("empty flag", "", []string{"--tls-groups", ""}, []string{"tls_groups", "at least one"}),
		Entry("empty flag item", "", []string{"--tls-groups", "secp384r1,,secp256r1"}, []string{"tls_groups", `""`}),
		Entry("duplicate", "tls_groups: [secp256r1, secp256r1]\n", nil, []string{"tls_groups", "duplicate", "secp256r1"}),
		Entry("mapping", "tls_groups: {X25519: yes}\n", nil, []string{"tls_groups", "list"}),
		Entry("nested list", "tls_groups: [[X25519]]\n", nil, []string{"tls_groups"}),
		Entry("post-quantum only below TLS 1.3", "tls_groups: [X25519MLKEM768]\ntls_min_version: \"1.2\"\n", nil,
			[]string{"tls_groups", "tls_min_version: 1.3"}),
	)

	DescribeTable("accepts",
		func(body string) {
			_, _, err := load(body)
			Expect(err).NotTo(HaveOccurred())
		},
		Entry("post-quantum only at TLS 1.3", "tls_groups: [X25519MLKEM768]\ntls_min_version: \"1.3\"\n"),
		Entry("three hybrids", "tls_groups: [X25519MLKEM768, SecP256r1MLKEM768, SecP384r1MLKEM1024]\n"),
		Entry("a classical group alongside at TLS 1.2", "tls_groups: [X25519MLKEM768, secp256r1]\ntls_min_version: \"1.2\"\n"),
	)

	It("flags a classical-only list as insecure", func() {
		s := settingByKey("tls_groups")
		c, warns, err := load("tls_groups: [secp256r1, secp384r1]\n")
		Expect(err).NotTo(HaveOccurred())
		Expect(s.Insecure(c)).To(BeTrue(), "classical-only")
		Expect(warns).To(HaveLen(1))
		Expect(warns[0]).To(ContainSubstring("tls_groups"))
		if !fips140.Enabled() { // FIPS mode refuses X25519 (FIPS refusals)
			c, warns, err := load("tls_groups: [X25519]\n")
			Expect(err).NotTo(HaveOccurred(), "X25519 only")
			Expect(s.Insecure(c)).To(BeTrue(), "X25519 only: want it counted as classical")
			Expect(warns).To(HaveLen(1), "X25519 only")
		}
		def, _, err := load("")
		Expect(err).NotTo(HaveOccurred())
		Expect(s.Insecure(def)).To(BeFalse(), "the default is flagged insecure")
		for _, g := range []string{"MLKEM1024", "SecP384r1MLKEM1024"} {
			c, _, err := load("tls_groups: [secp384r1, " + g + "]\n")
			Expect(err).NotTo(HaveOccurred(), g)
			Expect(s.Insecure(c)).To(BeFalse(), "[secp384r1, %s]", g)
		}
	})

	DescribeTable("TLSGroupName",
		func(id tls.CurveID, want string) { Expect(TLSGroupName(id)).To(Equal(want)) },
		Entry("X25519MLKEM768", tls.X25519MLKEM768, "X25519MLKEM768"),
		Entry("SecP256r1MLKEM768", tls.SecP256r1MLKEM768, "SecP256r1MLKEM768"),
		Entry("SecP384r1MLKEM1024", tls.SecP384r1MLKEM1024, "SecP384r1MLKEM1024"),
		Entry("MLKEM1024", tls.MLKEM1024, "MLKEM1024"),
		Entry("X25519", tls.X25519, "X25519"),
		Entry("P-256", tls.CurveP256, "secp256r1"),
		Entry("P-384", tls.CurveP384, "secp384r1"),
		Entry("P-521", tls.CurveP521, "secp521r1"),
		Entry("zero", tls.CurveID(0), "none"),
		Entry("unknown", tls.CurveID(0x1234), "other"),
	)

	It("renders its value for display", func() {
		c, _, err := load("tls_groups: [secp256r1, X25519MLKEM768]\n")
		Expect(err).NotTo(HaveOccurred())
		Expect(settingByKey("tls_groups").Value(c)).To(Equal("secp256r1,X25519MLKEM768"))
	})
})

// In FIPS 140-3 mode Go silently drops X25519 and versions below TLS 1.2, so
// Load refuses them instead; outside it they load (TLS 1.1 as an insecure
// setting).
var _ = Describe("FIPS refusals", func() {
	DescribeTable("a non-approved setting",
		func(yaml string, args []string, want []string) {
			_, _, err := load(yaml, args...)
			if !fips140.Enabled() {
				Expect(err).NotTo(HaveOccurred(), "refused outside FIPS mode")
				return
			}
			Expect(err).To(HaveOccurred(), "accepted in FIPS mode")
			for _, w := range want {
				Expect(err.Error()).To(ContainSubstring(w))
			}
		},
		Entry("X25519", "tls_groups: [X25519, secp256r1]\n", nil, []string{"tls_groups", `"X25519"`, "not FIPS-approved"}),
		Entry("X25519 flag", "", []string{"--tls-groups", "X25519MLKEM768,X25519"}, []string{"tls_groups", `"X25519"`, "not FIPS-approved"}),
		// Without X25519, the TLS 1.2 handshakes this list allows would
		// all fail: no group left that TLS 1.2 can use.
		Entry("X25519 as the only classical group at TLS 1.2", "tls_groups: [X25519MLKEM768, X25519]\ntls_min_version: \"1.2\"\n", nil,
			[]string{"tls_groups", `"X25519"`, "not FIPS-approved"}),
		Entry("TLS 1.1", "tls_min_version: \"1.1\"\n", nil, []string{"tls_min_version", "1.1", "FIPS"}),
		Entry("TLS 1.0", "", []string{"--tls-min-version", "1.0"}, []string{"tls_min_version", "1.0", "FIPS"}),
	)

	It("loads approved settings in either mode", func() {
		for _, body := range []string{
			"tls_groups: [X25519MLKEM768, SecP256r1MLKEM768, secp256r1, secp384r1, secp521r1]\ntls_min_version: \"1.2\"\n",
			"tls_groups: [MLKEM1024]\n",
		} {
			_, _, err := load(body)
			Expect(err).NotTo(HaveOccurred(), body)
		}
		c, _, err := load("")
		Expect(err).NotTo(HaveOccurred())
		hasX := slices.Contains(c.TLSGroups, tls.X25519)
		Expect(hasX).NotTo(Equal(fips140.Enabled()), "default groups %v: X25519 present %t in FIPS mode %t", c.TLSGroups, hasX, fips140.Enabled())
	})
})
