package wire

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"flag"
	"fmt"
	"math/rand/v2"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"sort"
	"strings"
	"testing"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

// optionalKeyError matches the refusal of any of the four optional
// top-level strings. The reference decoder checked them in map order, so
// which one it names when several are wrong varies from run to run.
var optionalKeyError = regexp.MustCompile(`"(transaction_uuid|catalog_uuid|code_id|job_id)" must be a string or null`)

func catalogFixtures(t testing.TB) map[string][]byte {
	t.Helper()
	paths, err := filepath.Glob(filepath.Join("testdata", "catalog_v*.json"))
	if err != nil || len(paths) == 0 {
		t.Fatalf("catalog fixtures: %v (%d)", err, len(paths))
	}
	out := map[string][]byte{}
	for _, p := range paths {
		b, err := os.ReadFile(p)
		if err != nil {
			t.Fatal(err)
		}
		out[filepath.Base(p)] = b
	}
	return out
}

// randomValue writes a random JSON value as text, with the forms a
// decoder can get wrong: escapes, invalid UTF-8, number spellings,
// duplicate names, empty and nested containers.
func randomValue(r *rand.Rand, b *strings.Builder, depth int) {
	switch n := r.IntN(10); {
	case n == 0:
		b.WriteString("null")
	case n == 1:
		b.WriteString([]string{"true", "false"}[r.IntN(2)])
	case n <= 3:
		b.WriteString([]string{"0", "-0", "1", "-17", "1.5", "1e3", "1E-7", "123456789012345678901234567890", "2.50", "0.0"}[r.IntN(10)])
	case n <= 6 || depth > 3:
		b.WriteString(randomString(r))
	case n <= 8:
		b.WriteString("{")
		for i := range r.IntN(4) {
			if i > 0 {
				b.WriteString(",")
			}
			b.WriteString(randomString(r))
			b.WriteString(":")
			randomValue(r, b, depth+1)
		}
		b.WriteString("}")
	default:
		b.WriteString("[")
		for i := range r.IntN(4) {
			if i > 0 {
				b.WriteString(",")
			}
			randomValue(r, b, depth+1)
		}
		b.WriteString("]")
	}
}

func randomString(r *rand.Rand) string {
	return []string{`"a"`, `"b"`, `"a"`, `""`, `"café"`, `"😀"`, `"tab\there"`, `"quote\"s"`,
		`"slash\/"`, "\"bad\xff\xfeutf8\"", `"\u0000"`, `"line\nbreak"`, `"ünïcödé"`, `"<html>&"`}[r.IntN(14)]
}

// randomCatalog writes a catalog document: mostly valid, with a random
// field of a random resource or edge given a random value of any kind.
func randomCatalog(r *rand.Rand) []byte {
	var b strings.Builder
	n := 1 + r.IntN(8)
	field := func(name, valid string) string {
		if r.IntN(12) == 0 {
			var v strings.Builder
			randomValue(r, &v, 0)
			return fmt.Sprintf("%q:%s", name, v.String())
		}
		return fmt.Sprintf("%q:%s", name, valid)
	}
	b.WriteString("{")
	b.WriteString(strings.Join([]string{
		field("certname", `"web01.example.com"`), field("version", `"1"`), field("environment", `"production"`),
		field("producer_timestamp", `"2026-12-17T10:00:00.000Z"`), field("producer", `"puppet"`),
		field("transaction_uuid", `null`), field("catalog_uuid", `"c"`), field("code_id", `null`), field("job_id", `null`),
	}, ","))
	if r.IntN(10) == 0 {
		b.WriteString(`,"inputs":`)
		randomValue(r, &b, 0)
	}
	if r.IntN(15) == 0 {
		b.WriteString(`,"surprise":1`)
	}
	b.WriteString(`,"resources":[`)
	for i := range n {
		if i > 0 {
			b.WriteString(",")
		}
		var params strings.Builder
		params.WriteString("{")
		for j := range r.IntN(5) {
			if j > 0 {
				params.WriteString(",")
			}
			params.WriteString(randomString(r) + ":")
			randomValue(r, &params, 0)
		}
		params.WriteString("}")
		parts := []string{
			field("type", `"File"`), field("title", fmt.Sprintf(`"/f%d"`, i)), field("exported", []string{"false", "true"}[r.IntN(2)]),
			field("file", []string{`null`, `"/m.pp"`}[r.IntN(2)]), field("line", []string{`null`, `7`, `0`}[r.IntN(3)]),
			field("tags", []string{`["file","class","file"]`, `[]`, `["b","a"]`}[r.IntN(3)]), field("parameters", params.String()),
		}
		if r.IntN(3) == 0 {
			parts = append(parts, field("kind", `"compilable_type"`))
		}
		if r.IntN(5) == 0 {
			parts = append(parts, field("aliases", `["x"]`))
		}
		if r.IntN(20) == 0 {
			parts = append(parts, field("type", `"Service"`)) // duplicate name: the last wins
		}
		r.Shuffle(len(parts), func(a, c int) { parts[a], parts[c] = parts[c], parts[a] })
		b.WriteString("{" + strings.Join(parts, ",") + "}")
	}
	b.WriteString(`],"edges":[`)
	for i := 1; i < n; i++ {
		if i > 1 {
			b.WriteString(",")
		}
		b.WriteString("{" + strings.Join([]string{
			field("source", `{"type":"File","title":"/f0"}`),
			field("target", fmt.Sprintf(`{"type":"File","title":"/f%d"}`, i)),
			field("relationship", []string{`"contains"`, `"before"`, `"notifies"`}[r.IntN(3)]),
		}, ",") + "}")
	}
	b.WriteString("]}")
	if r.IntN(30) == 0 {
		b.WriteString(" {}")
	}
	return []byte(b.String())
}

// updateGolden re-records testdata/catalog_decode_golden.json from the
// current decoder instead of only comparing with it:
//
//	go test ./internal/wire -update-golden
//
// Only that form works: the flag exists in this package's test binary alone,
// so a run that takes in other packages (./internal/..., task test) fails on
// it in them.
//
// Use it after changing a fixture, benchCatalogJSON or a random generator,
// or for an intended change of behaviour, and review the diff: a result
// that changes for an unchanged document is a change in the decoder.
var updateGolden = flag.Bool("update-golden", false, "re-record the golden corpus from the current decoder")

// goldenCase is one document of the golden corpus and its recorded result.
type goldenCase struct {
	Name, Result string
}

type corpusDoc struct {
	name string
	doc  []byte
}

// goldenCorpus is the fixtures (a real terminus catalog among them), the
// load-test-shaped benchmark catalog, literal edge cases and 5,000 random
// catalogs (randomCatalog, seeded), valid and with fields of every kind.
func goldenCorpus(t testing.TB) []corpusDoc {
	t.Helper()
	var out []corpusDoc
	fixtures := catalogFixtures(t)
	names := make([]string, 0, len(fixtures))
	for name := range fixtures {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		out = append(out, corpusDoc{name, fixtures[name]})
	}
	out = append(out, corpusDoc{"bench", benchCatalogJSON(t, 1600)})
	for i, doc := range []string{
		``, `nope`, `[]`, `[] {}`, `"x"`, `{}`, `{"a":1}`, `{"resources":[],"edges":[]}`,
		`{"certname":"a","certname":"b"}`, `{`, `{"resources":[{`,
	} {
		out = append(out, corpusDoc{fmt.Sprintf("literal %d", i), []byte(doc)})
	}
	r := rand.New(rand.NewPCG(1, 2))
	for i := range 5000 {
		out = append(out, corpusDoc{fmt.Sprintf("random %d", i), randomCatalog(r)})
	}
	return out
}

// goldenResult is what a decode gave: the refusal (a syntax error as
// "invalid JSON"; which of the four optional strings is named when several
// are wrong varied with the previous decoder's map order), or a sha256 of
// the catalog's metadata, content digest, every resource's canonical body
// and every edge.
func goldenResult(t testing.TB, c Catalog, err error) string {
	t.Helper()
	if err != nil {
		msg := err.Error()
		if strings.Contains(msg, "invalid JSON") {
			return "refused: invalid JSON"
		}
		return "refused: " + optionalKeyError.ReplaceAllString(msg, "OPTIONAL must be a string or null")
	}
	h := sha256.New()
	_, _ = fmt.Fprintf(h, "%q %q %q %q %s %q %q %q %q %s\n", c.Certname, c.Version, c.Environment, c.Producer,
		c.ProducerTimestamp.UTC().Format(time.RFC3339Nano), c.TransactionUUID, c.CatalogUUID, c.CodeID, c.JobID, c.ContentDigest())
	for _, r := range c.Resources {
		body, _ := r.Body()
		_, _ = fmt.Fprintf(h, "%s\n", body)
	}
	for _, e := range c.Edges {
		_, _ = fmt.Fprintf(h, "%q %q %q %q %q\n", e.Source.Type, e.Source.Title, e.Target.Type, e.Target.Title, e.Relationship)
	}
	return "accepted: " + hex.EncodeToString(h.Sum(nil))
}

// DecodeCatalog is checked against the recorded results for the golden
// corpus (testdata/catalog_decode_golden.json): the same catalogs, digests
// and bodies, or the same refusals. They were recorded from the previous,
// generic decoder (decode to maps, then validate) before it was removed,
// except catalog_v9_openvox8_web1.json's, re-recorded from the current
// decoder when a module in that fixture was renamed: it pins behaviour but
// is no independent check (the parameters corpus spec in params_test.go
// still is one for its parameters). Whatever -update-golden re-records is
// likewise the current decoder's own result.
var _ = Describe("DecodeCatalog golden corpus", func() {
	It("matches the recorded results", func() {
		path := filepath.Join("testdata", "catalog_decode_golden.json")
		corpus := goldenCorpus(GinkgoTB())
		got := make([]goldenCase, len(corpus))
		accepted := 0
		for i, c := range corpus {
			cat, err := DecodeCatalog(bytes.NewReader(c.doc))
			got[i] = goldenCase{c.name, goldenResult(GinkgoTB(), cat, err)}
			if err == nil {
				accepted++
			}
		}
		Expect(accepted).To(BeNumerically(">=", 300), "the corpus no longer exercises acceptance (%d of %d accepted)", accepted, len(corpus))
		if *updateGolden {
			b, err := json.MarshalIndent(got, "", " ")
			Expect(err).NotTo(HaveOccurred())
			Expect(os.WriteFile(path, append(b, '\n'), 0o644)).To(Succeed())
		}
		b, err := os.ReadFile(path)
		Expect(err).NotTo(HaveOccurred())
		var golden []goldenCase
		Expect(json.Unmarshal(b, &golden)).To(Succeed())
		Expect(golden).To(HaveLen(len(got)), "golden results vs documents")
		var mismatches []string
		for i, g := range got {
			if golden[i] != g {
				mismatches = append(mismatches, fmt.Sprintf("%s: %s, want %s (%s)", g.Name, g.Result, golden[i].Result, golden[i].Name))
			}
		}
		Expect(mismatches).To(BeEmpty())
	})
})

// nestedJSON is inner enclosed in levels arrays and objects, alternating.
func nestedJSON(levels int, inner string) string {
	var open, end strings.Builder
	for i := range levels {
		if i%2 == 0 {
			open.WriteString(`{"k":`)
		} else {
			open.WriteString(`[`)
		}
	}
	for i := levels - 1; i >= 0; i-- {
		if i%2 == 0 {
			end.WriteString(`}`)
		} else {
			end.WriteString(`]`)
		}
	}
	return open.String() + inner + end.String()
}

// nestedCatalog is a catalog of one resource whose parameter p is value.
func nestedCatalog(value string) string {
	return `{"certname":"h","version":"1","environment":"production","producer_timestamp":"2026-12-16T10:00:00.000Z",` +
		`"edges":[],"resources":[{"type":"File","title":"/a","tags":[],"exported":false,"parameters":{"p":` + value + `}}]}`
}

var _ = Describe("the nesting limit of parameters", func() {
	It("accepts a value nested exactly MaxNesting levels", func() {
		value := nestedJSON(MaxNesting, `"x"`)
		c, err := DecodeCatalog(strings.NewReader(nestedCatalog(value)))
		Expect(err).NotTo(HaveOccurred())
		got, ok := c.Resources[0].Parameters.Get("p")
		Expect(ok).To(BeTrue())
		Expect(string(got)).To(Equal(value))
	})

	DescribeTable("refuses one level more",
		func(value string) {
			_, err := DecodeCatalog(strings.NewReader(nestedCatalog(value)))
			Expect(err).To(MatchError(ContainSubstring("nested")))
		},
		Entry("around a scalar", nestedJSON(MaxNesting+1, `"x"`)),
		Entry("ending in an empty container", nestedJSON(MaxNesting, `[]`)),
		Entry("beside a shallow value", `[1,`+nestedJSON(MaxNesting, `"x"`)+`]`),
	)

	// Each level copies what it encloses, so the document is to be refused
	// on the way down, before the string is read.
	It("refuses deep nesting around a large string without copying it", func() {
		doc := nestedCatalog(nestedJSON(5000, `"`+strings.Repeat("x", 4<<20)+`"`))
		var before, after runtime.MemStats
		runtime.ReadMemStats(&before)
		_, err := DecodeCatalog(strings.NewReader(doc))
		runtime.ReadMemStats(&after)
		Expect(err).To(MatchError(ContainSubstring("nested")))
		Expect(after.TotalAlloc-before.TotalAlloc).To(BeNumerically("<", 1<<20), "bytes allocated")
	})

	// A store may hold bodies accepted before there was a limit; refusing to
	// read them back would stop vx-muro from starting.
	It("does not apply to a stored body", func() {
		value := nestedJSON(MaxNesting+1, `"x"`)
		r, err := DecodeResourceBody([]byte(`{"exported":false,"file":"","line":0,"parameters":{"p":` + value + `},"tags":[],"title":"/a","type":"File"}`))
		Expect(err).NotTo(HaveOccurred())
		got, ok := r.Parameters.Get("p")
		Expect(ok).To(BeTrue())
		Expect(string(got)).To(Equal(value))
	})
})
