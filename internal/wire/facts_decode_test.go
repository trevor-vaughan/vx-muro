package wire

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"math/rand/v2"
	"os"
	"runtime"
	"strings"
	"testing"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

func factsDoc(values string) string {
	return `{"certname":"h","environment":"e","producer":"p","producer_timestamp":"2026-12-16T10:00:00Z","values":` + values + `}`
}

// referenceLeaves is how facts were flattened before DecodeFacts did it from
// the token stream, kept as the reference: by encoding/json into a tree,
// then leaf by leaf through Canonical. ok is false for a document that is
// not one JSON object with an object for "values".
func referenceLeaves(t testing.TB, doc []byte) (leaves map[string]string, ok bool) {
	t.Helper()
	canonical := func(v any) string {
		t.Helper()
		b, err := Canonical(v)
		if err != nil {
			t.Fatalf("canonical form of %v: %v", v, err)
		}
		return string(b)
	}
	dec := json.NewDecoder(bytes.NewReader(doc))
	dec.UseNumber()
	var v any
	if dec.Decode(&v) != nil {
		return nil, false
	}
	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		return nil, false
	}
	m, _ := v.(map[string]any)
	values, ok := m["values"].(map[string]any)
	if !ok {
		return nil, false
	}
	leaves = map[string]string{}
	var flatten func(v any, path []any)
	flatten = func(v any, path []any) {
		switch t := v.(type) {
		case map[string]any:
			if len(t) > 0 || len(path) == 0 {
				for k, child := range t {
					flatten(child, append(path[:len(path):len(path)], k))
				}
				return
			}
		case []any:
			if len(t) > 0 {
				for i, child := range t {
					flatten(child, append(path[:len(path):len(path)], i))
				}
				return
			}
		}
		leaves[canonical(path)] = canonical(v)
	}
	flatten(values, nil)
	return leaves, true
}

// randomJSON writes a random value, with few distinct names, so that they
// repeat within an object, spelled in several ways.
func randomJSON(rng *rand.Rand, b *strings.Builder, depth int) {
	pick := func(from ...string) { b.WriteString(from[rng.IntN(len(from))]) }
	space := func() { pick("", "", "", " ", "\n\t") }
	space()
	switch k := rng.IntN(10); {
	case k < 4 && depth > 0:
		b.WriteByte('{')
		for i := range rng.IntN(5) {
			if i > 0 {
				b.WriteByte(',')
			}
			space()
			pick(`"a"`, `"a"`, `"\u0061"`, `"b"`, `"b\"]"`, `""`, `"a,b"`, `"é"`, `"\u00e9"`, "\"\xff\"", "\"\xfe\"", `"\ud800"`, `"0"`)
			space()
			b.WriteByte(':')
			randomJSON(rng, b, depth-1)
		}
		b.WriteByte('}')
	case k < 6 && depth > 0:
		b.WriteByte('[')
		for i := range rng.IntN(4) {
			if i > 0 {
				b.WriteByte(',')
			}
			randomJSON(rng, b, depth-1)
		}
		b.WriteByte(']')
	default:
		pick("0", "-0", "1.50", "1E+2", "123456789012345678901234567890", "true", "false", "null",
			`""`, `"x"`, `"<&>"`, `"\u2028"`, `"\/\n\u0001"`, "\"\xc3\"", `{}`, `[]`)
	}
	space()
}

// repeatedNames are facts that give a name more than once, and the leaves
// each flattens to.
var repeatedNames = []struct {
	name, values string
	want         map[string]string
}{
	{"object over object", `{"a":{"x":1,"y":{"z":2}},"b":0,"a":{"w":3}}`, map[string]string{`["b"]`: `0`, `["a","w"]`: `3`}},
	{"scalar over object", `{"a":{"x":1},"a":2}`, map[string]string{`["a"]`: `2`}},
	{"object over scalar", `{"a":2,"a":{"x":1}}`, map[string]string{`["a","x"]`: `1`}},
	{"empty object over object", `{"a":{"x":1},"a":{}}`, map[string]string{`["a"]`: `{}`}},
	{"shorter array over array", `{"a":[1,2],"a":[3]}`, map[string]string{`["a",0]`: `3`}},
	{"object, scalar, object", `{"a":{"x":1},"a":2,"a":{"y":3}}`, map[string]string{`["a","y"]`: `3`}},
	{"spelled differently", `{"\u0061":{"x":1},"a":{"y":3}}`, map[string]string{`["a","y"]`: `3`}},
}

// FuzzDecodeFacts checks DecodeFacts against referenceLeaves on any input: a
// document the reference cannot flatten is refused, and an accepted one has
// the reference's leaves.
func FuzzDecodeFacts(f *testing.F) {
	fixture, err := os.ReadFile("testdata/facts_v5.json")
	if err != nil {
		f.Fatal(err)
	}
	f.Add(fixture)
	for _, c := range repeatedNames {
		f.Add([]byte(factsDoc(c.values)))
	}
	f.Fuzz(func(t *testing.T, doc []byte) {
		got, err := DecodeFacts(bytes.NewReader(doc))
		want, ok := referenceLeaves(t, doc)
		switch {
		case err != nil:
		case !ok:
			t.Fatalf("accepted a document encoding/json does not flatten: %q", doc)
		case !maps.Equal(got.Leaves, want):
			t.Fatalf("leaves %v, encoding/json gives %v", got.Leaves, want)
		}
	})
}

var _ = Describe("flattening facts", func() {
	It("gives what flattening the decoded tree gives, whatever the document", func() {
		rng := rand.New(rand.NewPCG(1, 2))
		accepted, refused := 0, 0
		for range 30_000 {
			var values, again strings.Builder
			randomJSON(rng, &values, 5)
			doc := factsDoc(values.String())
			switch rng.IntN(6) {
			case 0: // values before certname, and twice
				randomJSON(rng, &again, 3)
				doc = `{"values":` + again.String() + `,` + doc[1:]
			case 1: // one byte changed, dropped or added at the end
				i := rng.IntN(len(doc))
				doc = doc[:i] + []string{"", "\"", "{", "}", ",", "0", "\\"}[rng.IntN(7)] + doc[i+1:]
			case 2:
				doc += []string{" \n", "x", "{}", "]", `"`}[rng.IntN(5)]
			}
			want, ok := referenceLeaves(GinkgoTB(), []byte(doc))
			got, err := DecodeFacts(strings.NewReader(doc))
			if !ok {
				Expect(err).To(HaveOccurred(), "accepted %q", doc)
				refused++
				continue
			}
			if err != nil {
				// Refused for the envelope, which the reference does not check.
				Expect(err).To(MatchError(MatchRegexp(`^facts: (unknown key|"[a-z_]+" (is|must))`)), "%q", doc)
				continue
			}
			Expect(got.Leaves).To(Equal(want), "%q", doc)
			accepted++
		}
		Expect(accepted).To(BeNumerically(">", 5000), "documents compared")
		Expect(refused).To(BeNumerically(">", 1000), "documents refused by both")
	})

	entries := []any{func(values string, want map[string]string) {
		f, err := DecodeFacts(strings.NewReader(factsDoc(values)))
		Expect(err).NotTo(HaveOccurred())
		Expect(f.Leaves).To(Equal(want))
	}}
	for _, c := range repeatedNames {
		entries = append(entries, Entry(c.name, c.values, c.want))
	}
	DescribeTable("the last of repeated names wins, whole", entries...)
})

var _ = Describe("the limits on facts", func() {
	refused := func(values, fragment string) {
		GinkgoHelper()
		_, err := DecodeFacts(strings.NewReader(factsDoc(values)))
		Expect(err).To(MatchError(ContainSubstring(fragment)))
	}

	It("accepts leaves of exactly MaxFactsBytes and refuses one byte more", func() {
		n := MaxFactsBytes - factLeafOverhead - len(`["k"]""`)
		value := `"` + strings.Repeat("v", n) + `"`
		f, err := DecodeFacts(strings.NewReader(factsDoc(`{"k":` + value + `}`)))
		Expect(err).NotTo(HaveOccurred())
		Expect(f.Leaves).To(HaveLen(1))
		refused(`{"kk":`+value+`}`, "too large")
	})

	It("accepts a fact nested exactly MaxNesting levels and refuses one more", func() {
		_, err := DecodeFacts(strings.NewReader(factsDoc(`{"a":` + nestedJSON(MaxNesting, `1`) + `,"b":` + nestedJSON(MaxNesting-1, `[]`) + `}`)))
		Expect(err).NotTo(HaveOccurred())
		refused(`{"a":`+nestedJSON(MaxNesting+1, `1`)+`}`, "nested")
		refused(`{"a":`+nestedJSON(MaxNesting, `[]`)+`}`, "nested")
	})

	// What is charged must cover what is held, or MaxFactsBytes and the
	// queue's bound are not bounds.
	DescribeTable("charges leaves at least the memory they hold",
		func(element func(i int) string, open, end string) {
			var doc strings.Builder
			doc.WriteString(`{"certname":"h","values":{"a":` + open)
			for i := range 300_000 {
				if i > 0 {
					doc.WriteByte(',')
				}
				doc.WriteString(element(i))
			}
			doc.WriteString(end + `}}`)
			count := factsDecoder{catalogDecoder: newCatalogDecoder(newJSONDecoder(strings.NewReader(doc.String()))), countOnly: true}
			_, _ = count.decode() // the error is checked below
			charged := count.size
			Expect(FactsSize(strings.NewReader(doc.String()))).To(BeNumerically(">=", charged), "the whole size")
			d := factsDecoder{catalogDecoder: newCatalogDecoder(newJSONDecoder(strings.NewReader(doc.String())))}
			var before, after runtime.MemStats
			runtime.GC()
			runtime.ReadMemStats(&before)
			_, err := d.decode()
			runtime.GC()
			runtime.ReadMemStats(&after)
			Expect(err).To(MatchError(ContainSubstring(`"environment" is required`)))
			Expect(d.size).To(Equal(charged), "charged when flattened")
			held := int64(after.HeapAlloc) - int64(before.HeapAlloc)
			GinkgoWriter.Printf("held %d B, charged %d B per leaf\n", held/300_000, charged/300_000)
			// The floor, the leaves' own text, shows that the heap was
			// measured: without it a bad sample passes the bound.
			var text int
			for path, value := range d.leaves {
				text += len(path) + len(value)
			}
			Expect(held).To(BeNumerically(">", text), "measured too little")
			Expect(held).To(BeNumerically("<=", charged))
			runtime.KeepAlive(&d)
		},
		Entry("numbers in an array", func(int) string { return `0` }, `[`, `]`),
		Entry("empty objects in an array", func(int) string { return `{}` }, `[`, `]`),
		Entry("objects in an array", func(int) string { return `{"":0}` }, `[`, `]`),
		Entry("numbers in an object", func(i int) string { return fmt.Sprintf(`"%d":0`, i) }, `{`, `}`),
		Entry("strings in an object", func(i int) string { return fmt.Sprintf(`"%d":"xxxxxxxxxxxxxxxxx"`, i) }, `{`, `}`),
		Entry("objects in an object", func(i int) string { return fmt.Sprintf(`"%d":{"":0}`, i) }, `{`, `}`),
	)
})
