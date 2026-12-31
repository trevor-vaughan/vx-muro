package wire

import (
	"errors"
	"strings"
	"unicode/utf8"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

var _ = Describe("quoting client text", func() {
	It("keeps text of up to maxQuoted bytes, and marks what it cuts", func() {
		s := strings.Repeat("a", maxQuoted)
		Expect(Clip("")).To(Equal(""))
		Expect(Clip(s)).To(Equal(s))
		Expect(Clip(s + "b")).To(Equal(s + "... (1025 bytes)"))
	})

	DescribeTable("does not cut a character in two",
		func(char string) {
			for lead := range 4 {
				s := strings.Repeat("a", lead) + strings.Repeat(char, maxQuoted)
				got, _, cut := strings.Cut(Clip(s), "...")
				Expect(cut).To(BeTrue())
				Expect(utf8.ValidString(got)).To(BeTrue(), "valid")
				Expect(s).To(HavePrefix(got))
				Expect(len(got)).To(BeNumerically(">", maxQuoted-utf8.UTFMax))
			}
		},
		Entry("two bytes", "\u00e9"), Entry("three bytes", "\u2028"), Entry("four bytes", "\U0001f600"),
	)

	It("cuts invalid UTF-8 near the limit too", func() {
		Expect(len(Clip(strings.Repeat("\x80", 1<<20)))).To(BeNumerically("<", maxQuoted+32))
	})

	It("keeps a short error and replaces a long one by its text", func() {
		err := errors.New("short")
		Expect(ClipError(err)).To(BeIdenticalTo(err))
		Expect(ClipError(errors.New(strings.Repeat("a", 5000)))).To(MatchError(HaveSuffix("... (5000 bytes)")))
	})

	// Every text of the client's that a refusal repeats.
	long := strings.Repeat("\x7f", 1<<20)
	res := func(typ, line string) string {
		return `{"type":"` + typ + `","title":"t","tags":[],"exported":false,"parameters":{},"line":` + line + `}`
	}
	ref := func(typ string) string { return `{"type":"` + typ + `","title":"t"}` }
	DescribeTable("a refusal of a long string is short",
		func(decode func() error, message string) {
			err := decode()
			Expect(err).To(MatchError(ContainSubstring(message)))
			Expect(len(err.Error())).To(BeNumerically("<", 16<<10), "bytes of text")
		},
		Entry("unknown key", func() error { return catalogError(`{"` + long + `":0}`) }, "unknown key"),
		Entry("unknown key of a resource", func() error { return catalogError(catalogOf(`{"`+long+`":0}`, "")) }, "unknown key"),
		Entry("duplicate resource", func() error { return catalogError(catalogOf(res(long, "1")+","+res(long, "1"), "")) }, "duplicate resource"),
		Entry("line", func() error { return catalogError(catalogOf(res("A", strings.Repeat("1", 1<<20)), "")) }, "line"),
		Entry("absent resource", func() error {
			return catalogError(catalogOf(res("A", "1"), `{"source":`+ref(long)+`,"target":`+ref("A")+`,"relationship":"before"}`))
		}, "absent resource"),
		Entry("relationship", func() error {
			return catalogError(catalogOf(res("A", "1"), `{"source":`+ref("A")+`,"target":`+ref("A")+`,"relationship":"`+long+`"}`))
		}, "unknown relationship"),
		Entry("timestamp", func() error {
			_, err := DecodeFacts(strings.NewReader(`{"certname":"h","environment":"e","producer":"p","values":{},"producer_timestamp":"` + long + `"}`))
			return err
		}, "RFC 3339"),
		Entry("syntax error within a long name", func() error { return catalogError(`{"` + long + `":[}`) }, "invalid JSON"),
	)
})

func catalogError(doc string) error {
	_, err := DecodeCatalog(strings.NewReader(doc))
	return err
}
