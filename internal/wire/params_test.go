package wire

import (
	"bytes"
	"encoding/json"
	"encoding/json/jsontext"
	"fmt"
	"math"
	"math/rand/v2"
	"strings"
	"testing"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

// referenceValue is the decoder's value method before parameters were read
// into Params, kept verbatim as the reference: a generic tree (objects as
// maps, numbers as json.Number) that Canonical then renders.
func referenceValue(dec *jsontext.Decoder) (any, error) {
	tok, err := dec.ReadToken()
	if err != nil {
		return nil, err
	}
	switch tok.Kind() {
	case 'n':
		return nil, nil
	case 't':
		return true, nil
	case 'f':
		return false, nil
	case '"':
		return tok.String(), nil
	case '0':
		return json.Number(tok.String()), nil
	case '{':
		m := map[string]any{}
		for dec.PeekKind() != '}' {
			raw, err := dec.ReadValue()
			if err != nil {
				return nil, err
			}
			b, _ := jsontext.AppendUnquote(nil, raw)
			v, err := referenceValue(dec)
			if err != nil {
				return nil, err
			}
			m[string(b)] = v
		}
		_, err := dec.ReadToken()
		return m, err
	case '[':
		a := []any{}
		for dec.PeekKind() != ']' {
			v, err := referenceValue(dec)
			if err != nil {
				return nil, err
			}
			a = append(a, v)
		}
		_, err := dec.ReadToken()
		return a, err
	}
	return nil, fmt.Errorf("unexpected token %v", tok)
}

// referenceParams is the canonical text the previous decoder's parameters
// tree gave for the JSON object text.
func referenceParams(text string) string {
	GinkgoHelper()
	tree, err := referenceValue(newJSONDecoder(strings.NewReader(text)))
	Expect(err).NotTo(HaveOccurred())
	c, err := Canonical(tree)
	Expect(err).NotTo(HaveOccurred())
	return string(c)
}

// decodeParams decodes text as the "parameters" of a catalog resource.
func decodeParams(text string) Params {
	GinkgoHelper()
	body := `{"type":"File","title":"/x","exported":false,"tags":[],"parameters":` + text + `}`
	r, err := DecodeResourceBody([]byte(body))
	Expect(err).NotTo(HaveOccurred())
	return r.Parameters
}

var _ = Describe("Params", func() {
	// The cases the canonical form is most likely to get wrong, as JSON text.
	DescribeTable("decoded parameters render as the previous decoder's tree did",
		func(text string) {
			Expect(string(decodeParams(text).AppendCanonical(nil))).To(Equal(referenceParams(text)))
		},
		Entry("empty", `{}`),
		Entry("nested object in array", `{"a":[{"z":1,"b":{"y":[],"x":{}}},[[],{}]]}`),
		Entry("negative zero", `{"n":-0}`),
		Entry("exponent", `{"n":1e3,"m":1E-7}`),
		Entry("trailing zero", `{"n":1.0,"m":2.50,"o":0.0}`),
		Entry("huge integer", `{"n":123456789012345678901234567890}`),
		Entry("space", `{"s":" "}`),
		Entry("invalid UTF-8 value", "{\"s\":\"bad\xff\xfeutf8\"}"),
		Entry("invalid UTF-8 names", "{\"a\xff\":1,\"a\xfe\":2,\"a\":3}"),
		Entry("escaped names", `{"a\"b":1,"A":2,"tab\t":3,"b\\":4,"é":5}`),
		Entry("escape spellings of one name", `{"a":1,"a":2,"\/":3,"/":4}`),
		Entry("duplicate names keep the last", `{"a":1,"b":2,"a":{"k":1,"k":2,"j":3},"b":3}`),
		Entry("HTML and line separators", "{\"<>&\":\"<b>&  \"}"),
		Entry("control characters", `{"c":"\u0000\u001f\b\f\n\r\t\u007f"}`),
		Entry("non-ASCII names sort bytewise", `{"é":1,"z":2,"😀":3,"￿":4,"Z":5,"":6}`),
		Entry("scalars of every kind", `{"n":null,"t":true,"f":false,"i":-17,"s":"x"}`),
		Entry("whitespace", " {\n \"b\" : [ 1 , 2 ] ,\t\"a\" : { } } "),
	)

	DescribeTable("ParamsOf renders what Canonical renders",
		func(m map[string]any) {
			p, err := ParamsOf(m)
			Expect(err).NotTo(HaveOccurred())
			want, err := Canonical(m)
			Expect(err).NotTo(HaveOccurred())
			Expect(string(p.AppendCanonical(nil))).To(Equal(string(want)))
			Expect(p.Len()).To(Equal(len(m)))
		},
		Entry("nil map", map[string]any(nil)),
		Entry("empty map", map[string]any{}),
		Entry("numbers", map[string]any{"a": json.Number("-0"), "b": json.Number("1e3"), "c": json.Number("1.0")}),
		Entry("space", map[string]any{"s": " "}),
		Entry("invalid UTF-8", map[string]any{"s": "bad\xff", "bad\xff": 1, "bad\xfe": 2}),
		Entry("nested", map[string]any{"a": []any{map[string]any{"z": nil, "b": []any{}}, true}, "A": map[string]any{}}),
		Entry("Go kinds Canonical supports", map[string]any{"i": 1, "j": int64(-2), "f": 1.5, "s": []string{"x", "y"}}),
		Entry("escaped names and HTML", map[string]any{"a\"b": "<>& ", "\n": 1}),
	)

	DescribeTable("ParamsOf errors exactly when Canonical does",
		func(m map[string]any) {
			_, wantErr := Canonical(m)
			Expect(wantErr).To(HaveOccurred())
			_, err := ParamsOf(m)
			Expect(err).To(MatchError(wantErr.Error()))
		},
		Entry("unsupported type", map[string]any{"p": make(chan int)}),
		Entry("invalid number", map[string]any{"p": json.Number("01")}),
		Entry("unsupported type nested", map[string]any{"p": []any{map[string]any{"q": func() {}}}}),
		Entry("NaN", map[string]any{"p": math.NaN()}),
	)

	It("renders the previous decoder's canonical text for random parameters", func() {
		r := rand.New(rand.NewPCG(7, 8))
		for i := range 3000 {
			var b strings.Builder
			randomValue(r, &b, 0)
			text := b.String()
			if !strings.HasPrefix(text, "{") {
				text = "{" + randomString(r) + ":" + text + "}"
			}
			Expect(string(decodeParams(text).AppendCanonical(nil))).To(Equal(referenceParams(text)), "case %d: %s", i, text)
		}
	})

	It("renders the previous decoder's canonical text for the whole catalog corpus", func() {
		checked := 0
		for _, c := range goldenCorpus(GinkgoTB()) {
			cat, err := DecodeCatalog(bytes.NewReader(c.doc))
			if err != nil {
				continue
			}
			doc, err := referenceValue(newJSONDecoder(bytes.NewReader(c.doc)))
			Expect(err).NotTo(HaveOccurred(), c.name)
			resources := doc.(map[string]any)["resources"].([]any)
			Expect(resources).To(HaveLen(len(cat.Resources)), c.name)
			for i, res := range cat.Resources {
				want, err := Canonical(resources[i].(map[string]any)["parameters"])
				Expect(err).NotTo(HaveOccurred())
				Expect(string(res.Parameters.AppendCanonical(nil))).To(Equal(string(want)), "%s resources[%d]", c.name, i)
				checked++
			}
		}
		Expect(checked).To(BeNumerically(">", 1000))
	})

	It("keeps what a decode returned when the next decode reuses its buffers", func() {
		first := decodeParams(`{"a":{"x":"one","y":[1,2]},"b":"two"}`)
		want := string(first.AppendCanonical(nil))
		for range 5 {
			decodeParams(`{"a":{"x":"ONE","y":[9,9]},"b":"TWO","c":"filler filler filler filler"}`)
		}
		Expect(string(first.AppendCanonical(nil))).To(Equal(want))
	})

	Describe("accessors", func() {
		var p Params
		BeforeEach(func() {
			p = decodeParams(`{"b":{"z":1,"a":[true]},"a":"x","c":null,"a\"":2.0,"b":3}`)
		})

		It("counts the names once each", func() {
			Expect(p.Len()).To(Equal(4))
			Expect(Params{}.Len()).To(BeZero())
		})

		It("yields names in bytewise order with each value's canonical JSON", func() {
			var names, values []string
			for name, v := range p.All() {
				names = append(names, name)
				values = append(values, string(v))
			}
			Expect(names).To(Equal([]string{"a", `a"`, "b", "c"}))
			Expect(values).To(Equal([]string{`"x"`, `2.0`, `3`, `null`}))
		})

		It("stops yielding when the loop breaks", func() {
			n := 0
			for range p.All() {
				n++
				break
			}
			Expect(n).To(Equal(1))
		})

		DescribeTable("Get",
			func(name, want string, ok bool) {
				got, found := p.Get(name)
				Expect(found).To(Equal(ok))
				Expect(string(got)).To(Equal(want))
			},
			Entry("first", "a", `"x"`, true),
			Entry("escaped name", `a"`, `2.0`, true),
			Entry("duplicate keeps the last", "b", `3`, true),
			Entry("last", "c", `null`, true),
			Entry("missing", "d", "", false),
			Entry("prefix of a name", "", "", false),
			Entry("longer than a name", "aa", "", false),
		)

		It("finds a value without allocating", func() {
			Expect(testing.AllocsPerRun(100, func() { p.Get("c") })).To(BeZero())
		})

		It("is empty and has no values when the object is", func() {
			e := decodeParams(`{}`)
			Expect(e).To(Equal(Params{}))
			_, ok := e.Get("a")
			Expect(ok).To(BeFalse())
			for range e.All() {
				Fail("an empty object yielded a parameter")
			}
			Expect(string(e.AppendCanonical(nil))).To(Equal(`{}`))
		})

		It("appends to the destination", func() {
			Expect(string(p.AppendCanonical([]byte("x")))).To(HavePrefix(`x{"a":"x",`))
		})

		It("does not let a returned value be extended into its neighbour", func() {
			v, _ := p.Get("a")
			Expect(v).To(HaveCap(len(v)))
		})

		It("decodes to a tree with numbers kept as text", func() {
			m, err := p.Map()
			Expect(err).NotTo(HaveOccurred())
			Expect(m).To(Equal(map[string]any{"a": "x", `a"`: json.Number("2.0"), "b": json.Number("3"), "c": nil}))
			m, err = Params{}.Map()
			Expect(err).NotTo(HaveOccurred())
			Expect(m).To(Equal(map[string]any{}))
		})
	})

	// Row and /v1 output: encoding/json compacts, and with HTML escaping on
	// escapes, what MarshalJSON returns, so the bytes equal the map's.
	Describe("JSON encoding", func() {
		tree := map[string]any{
			"<k>&":   "v<>&  ",
			"nested": map[string]any{"b": []any{json.Number("1e3"), json.Number("-0"), json.Number("1.0"), nil, true}, "a": map[string]any{}},
			"bad":    "x\xffy",
			"é":      " ",
		}
		DescribeTable("is the map's encoding",
			func(escapeHTML bool) {
				p, err := ParamsOf(tree)
				Expect(err).NotTo(HaveOccurred())
				encode := func(v any) string {
					var buf bytes.Buffer
					enc := json.NewEncoder(&buf)
					enc.SetEscapeHTML(escapeHTML)
					Expect(enc.Encode(v)).To(Succeed())
					return buf.String()
				}
				type row struct {
					Parameters Params `json:"parameters"`
				}
				type oldRow struct {
					Parameters map[string]any `json:"parameters"`
				}
				Expect(encode(row{p})).To(Equal(encode(oldRow{tree})))
				Expect(encode(map[string]any{"parameters": p})).To(Equal(encode(map[string]any{"parameters": tree})))
				Expect(encode(row{})).To(Equal(encode(oldRow{map[string]any{}})))
			},
			Entry("HTML escaping off", false),
			Entry("HTML escaping on", true),
		)
	})
})
