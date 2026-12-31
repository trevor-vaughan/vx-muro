package verdict_test

import (
	"errors"
	"strings"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/voxpupuli/vx-muro/test/integration/parity/verdict"
)

// lines is a stand-in Norm: each line of the body is a row.
func lines(body []byte) (string, int, error) {
	if string(body) == "garbage" {
		return "", 0, errors.New("not rows")
	}
	return string(body), len(strings.Fields(string(body))), nil
}

func answer(status int, body string) verdict.Answer {
	return verdict.Answer{Status: status, Body: []byte(body)}
}

var _ = Describe("Judge", func() {
	DescribeTable("a case with no expected divergence",
		func(pdb, vxm verdict.Answer, minRows int, ok bool) {
			Expect(verdict.Judge(pdb, vxm, minRows, lines, nil).OK).To(Equal(ok))
		},
		Entry("same rows", answer(200, "a b"), answer(200, "a b"), 2, true),
		Entry("different rows", answer(200, "a b"), answer(200, "a c"), 2, false),
		Entry("too few rows on both", answer(200, "a"), answer(200, "a"), 2, false),
		Entry("a body that does not decode", answer(200, "garbage"), answer(200, "garbage"), 0, false),
		Entry("both refuse, which no divergence expects", answer(400, "x"), answer(400, "y"), 0, false),
		Entry("both refuse with different statuses", answer(400, "x"), answer(404, "y"), 0, false),
		Entry("only one refuses", answer(200, ""), answer(400, "y"), 0, false),
		Entry("both fail with a server error", answer(500, "x"), answer(500, "y"), 0, false),
	)

	DescribeTable("a case with an expected divergence",
		func(want verdict.Divergence, pdb, vxm verdict.Answer, ok bool) {
			r := verdict.Judge(pdb, vxm, 0, lines, &want)
			Expect(r.OK).To(Equal(ok))
			Expect(r.Note).To(Equal(want.Why))
			Expect(r.Detail).NotTo(BeEmpty())
		},
		Entry("exactly the expected statuses",
			verdict.Divergence{PDB: 200, VXM: 400, Why: "refused"}, answer(200, ""), answer(400, "y"), true),
		Entry("both refuse, as expected",
			verdict.Divergence{PDB: 400, VXM: 400, Why: "refused"}, answer(400, "x"), answer(400, "y"), true),
		Entry("an expected refusal that one backend answers",
			verdict.Divergence{PDB: 400, VXM: 400, Why: "refused"}, answer(200, ""), answer(400, "y"), false),
		Entry("vx-muro stops refusing and both answer no rows",
			verdict.Divergence{PDB: 200, VXM: 400, Why: "refused"}, answer(200, ""), answer(200, ""), false),
		Entry("vx-muro stops refusing and answers other rows",
			verdict.Divergence{PDB: 200, VXM: 400, Why: "refused"}, answer(200, ""), answer(200, "a"), false),
		Entry("another refusal status",
			verdict.Divergence{PDB: 500, VXM: 400, Why: "sql"}, answer(400, "x"), answer(400, "y"), false),
	)

	It("summarises both answers", func() {
		r := verdict.Judge(answer(200, ""), answer(200, ""), 0, lines,
			&verdict.Divergence{PDB: 200, VXM: 400, Why: "refused"})
		Expect(r.PDB).To(Equal("200"))
		Expect(r.VXM).To(Equal("200"))
	})
})

var _ = Describe("OneLine", func() {
	It("collapses whitespace", func() {
		Expect(verdict.OneLine([]byte(" {\n  \"a\": 1\n} "))).To(Equal(`{ "a": 1 }`))
	})

	It("truncates a long body", func() {
		Expect(verdict.OneLine([]byte(strings.Repeat("x", 500)))).To(Equal(strings.Repeat("x", 160) + "…"))
	})
})

var _ = Describe("SameJSON", func() {
	DescribeTable("passes only the same status with the same JSON body",
		func(pdb, vxm verdict.Answer, ok bool) {
			r := verdict.SameJSON(pdb, vxm)
			Expect(r.OK).To(Equal(ok), "%+v", r)
			if ok {
				Expect(r.Detail).To(BeEmpty())
			} else {
				Expect(r.Detail).To(ContainSubstring("vx-muro %d", vxm.Status))
			}
		},
		Entry("same despite spacing and key order", answer(404, "{\n  \"a\" : 1,\n  \"b\" : 2\n}"), answer(404, `{"b":2,"a":1}`), true),
		Entry("differing status", answer(200, `[]`), answer(404, `[]`), false),
		Entry("differing body", answer(200, `[]`), answer(200, `[{}]`), false),
		Entry("numbers written differently", answer(200, `[4]`), answer(200, `[4.0]`), false),
		Entry("openvoxdb's body does not decode", answer(200, `null`), answer(200, `<html>`), false),
		Entry("vx-muro's body does not decode", answer(200, `<html>`), answer(200, `null`), false),
		Entry("neither body decodes", answer(500, `<html>`), answer(500, `<html>`), false),
		Entry("openvoxdb's body has trailing data", answer(200, `[]`), answer(200, `[] []`), false),
		Entry("vx-muro's body has trailing data", answer(200, `[]x`), answer(200, `[]`), false),
		Entry("same despite a trailing newline", answer(200, `[]`), answer(200, "[]\n"), true),
	)

	It("summarises each answer with its status and body", func() {
		r := verdict.SameJSON(answer(404, "{ \"error\": \"x\" }"), answer(200, `[]`))
		Expect(r.PDB).To(Equal("404 `{\"error\":\"x\"}`"))
		Expect(r.VXM).To(Equal("200 `[]`"))
	})
})
