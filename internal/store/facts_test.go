package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/voxpupuli/vx-muro/internal/wire"
)

func decodeValues(t testing.TB, s string) map[string]any {
	t.Helper()
	dec := json.NewDecoder(strings.NewReader(s))
	dec.UseNumber()
	var m map[string]any
	err := dec.Decode(&m)
	Expect(err).NotTo(HaveOccurred())
	return m
}

// mustParams is wire.ParamsOf for parameters a test knows are canonicalisable.
func mustParams(m map[string]any) wire.Params {
	p, err := wire.ParamsOf(m)
	if err != nil {
		panic(err)
	}
	return p
}

// paramText is the canonical JSON of p.
func paramText(p wire.Params) string { return string(p.AppendCanonical(nil)) }

func canon(t testing.TB, v any) string {
	t.Helper()
	b, err := wire.Canonical(v)
	Expect(err).NotTo(HaveOccurred())
	return string(b)
}

var t0 = time.Date(2026, 12, 16, 10, 0, 0, 0, time.UTC)

func facts(t testing.TB, certname string, ts time.Time, values string) wire.Facts {
	t.Helper()
	f, err := wire.DecodeFacts(strings.NewReader(fmt.Sprintf(
		`{"certname":%q,"environment":"production","producer":"puppet.example.com","producer_timestamp":%q,"values":%s}`,
		certname, ts.Format(time.RFC3339Nano), values)))
	Expect(err).NotTo(HaveOccurred())
	return f
}

func replace(t testing.TB, s *Store, f wire.Facts) bool {
	t.Helper()
	res, err := s.ReplaceFacts(context.Background(), soon(), f, nil)
	Expect(err).NotTo(HaveOccurred(), "ReplaceFacts: %v", err)
	return res.Applied
}

const nested = `{
  "os": {"family": "RedHat", "release": {"major": "10", "full": "10.0"}},
  "networking": {"interfaces": [{"name": "lo", "ip": "127.0.0.1"}, {"name": "eth0", "mtu": 1500}]},
  "empty_hash": {},
  "empty_array": [],
  "nested_empty": {"a": [], "b": {}, "c": [[], {}]},
  "big_int": 123456789012345678901234567890,
  "big_float": 1.000000000000000000001e400,
  "neg": -0.5,
  "flag": false,
  "nothing": null,
  "unicode": "héllo ✓",
  "list": [1, "two", [3, [4]]]
}`

func totalChanges(t testing.TB, s *Store) int64 {
	t.Helper()
	var n int64
	err := s.Submit(context.Background(), soon(), func(ctx context.Context, tx *sql.Tx) (func(), error) {
		return nil, tx.QueryRow(`SELECT total_changes()`).Scan(&n)
	})
	Expect(err).NotTo(HaveOccurred())
	return n
}

var _ = Describe("facts", func() {
	It("Facts Round Trip", func() {
		t := GinkgoTB()
		s := openTest(t, t.TempDir())
		f := facts(t, "web01.example.com", t0, nested)
		Expect(replace(t, s, f)).To(BeTrue(), "first ReplaceFacts not applied")
		got, env, found, err := s.Facts(context.Background(), "web01.example.com")
		Expect(err).NotTo(HaveOccurred(), "Facts: found=%v err=%v", found, err)
		Expect(found).To(BeTrue(), "Facts: found=%v err=%v", found, err)
		Expect(env).To(BeEquivalentTo("production"), "environment = %q", env)
		g, w2 := canon(t, got), canon(t, decodeValues(t, nested))
		Expect(g).To(BeEquivalentTo(w2), "round trip mismatch\n got %s\nwant %s", g, w2)
	})

	It("Facts Empty Values", func() {
		t := GinkgoTB()
		s := openTest(t, t.TempDir())
		replace(t, s, facts(t, "bare", t0, `{}`))
		got, _, found, err := s.Facts(context.Background(), "bare")
		Expect(err).NotTo(HaveOccurred(), "Facts: found=%v err=%v", found, err)
		Expect(found).To(BeTrue(), "Facts: found=%v err=%v", found, err)
		Expect(got).To(BeEmpty(), "facts = %v, want empty", got)
	})

	It("Facts Unknown Host", func() {
		t := GinkgoTB()
		s := openTest(t, t.TempDir())
		_, _, found, err := s.Facts(context.Background(), "nobody")
		Expect(err).NotTo(HaveOccurred(), "Facts(unknown) found=%v err=%v", found, err)
		Expect(found).To(BeFalse(), "Facts(unknown) found=%v err=%v", found, err)
	})

	It("Fact Leaf Paths", func() {
		t := GinkgoTB()
		s := openTest(t, t.TempDir())
		replace(t, s, facts(t, "h", t0, `{"os":{"release":{"major":"10"}},"ifs":[{"n":"lo"}],"e":{}}`))
		rows, err := s.read.Query(`SELECT path, value FROM facts WHERE certname = 'h' ORDER BY path`)
		Expect(err).NotTo(HaveOccurred())
		defer func() {
			Expect(rows.Close()).To(Succeed())
		}()
		got := map[string]string{}
		for rows.Next() {
			var p, v string
			Expect(rows.Scan(&p, &v)).To(Succeed())
			got[p] = v
		}
		want := map[string]string{
			`["os","release","major"]`: `"10"`,
			`["ifs",0,"n"]`:            `"lo"`,
			`["e"]`:                    `{}`,
		}
		Expect(got).To(HaveLen(len(want)), "leaves = %v, want %v", got, want)
		for p, v := range want {
			Expect(got[p]).To(BeEquivalentTo(v), "leaf %s = %q, want %q", p, got[p], v)
		}
	})

	It("Facts Diff Writes Only Changed Leaves", func() {
		t := GinkgoTB()
		s := openTest(t, t.TempDir())
		replace(t, s, facts(t, "h", t0, `{"a":1,"b":{"c":2,"d":3},"e":[1,2],"f":"same"}`))

		before := totalChanges(t, s)
		// d changed, e[1] removed, g added; a, c, e[0], f unchanged.
		replace(t, s, facts(t, "h", t0.Add(time.Minute), `{"a":1,"b":{"c":2,"d":4},"e":[1],"f":"same","g":true}`))
		after := totalChanges(t, s)

		// 3 leaf changes plus 1 host row update.
		got2 := after - before
		Expect(got2).To(BeEquivalentTo(4), "rows changed = %d, want 4 (3 leaves + host)", got2)
		got, _, _, err := s.Facts(context.Background(), "h")
		Expect(err).NotTo(HaveOccurred())
		g, w2 := canon(t, got), `{"a":1,"b":{"c":2,"d":4},"e":[1],"f":"same","g":true}`
		Expect(g).To(BeEquivalentTo(w2), "facts = %s, want %s", g, w2)

		before = totalChanges(t, s)
		replace(t, s, facts(t, "h", t0.Add(2*time.Minute), `{"a":1,"b":{"c":2,"d":4},"e":[1],"f":"same","g":true}`))
		got3 := totalChanges(t, s) - before
		Expect(got3).To(BeEquivalentTo(1), "identical facts changed %d rows, want 1 (host only)", got3)
	})

	It("Facts Leaf Type Change", func() {
		t := GinkgoTB()
		s := openTest(t, t.TempDir())
		replace(t, s, facts(t, "h", t0, `{"x":{"y":1}}`))
		replace(t, s, facts(t, "h", t0.Add(time.Minute), `{"x":[5]}`))
		got, _, _, err := s.Facts(context.Background(), "h")
		Expect(err).NotTo(HaveOccurred())
		g := canon(t, got)
		Expect(g).To(BeEquivalentTo(`{"x":[5]}`), "facts = %s", g)
	})

	It("Older Facts Ignored", func() {
		t := GinkgoTB()
		s := openTest(t, t.TempDir())
		Expect(replace(t, s, facts(t, "h", t0, `{"v":"new"}`))).To(BeTrue(), "newer facts not applied")
		Expect(replace(t, s, facts(t, "h", t0.Add(-time.Second), `{"v":"old"}`))).To(BeFalse(), "older facts reported applied")
		got, _, _, err := s.Facts(context.Background(), "h")
		Expect(err).NotTo(HaveOccurred())
		g := canon(t, got)
		Expect(g).To(BeEquivalentTo(`{"v":"new"}`), "facts = %s, want newer kept", g)
		var ts int64
		Expect(s.read.QueryRow(`SELECT facts_producer_ts FROM hosts WHERE certname = 'h'`).Scan(&ts)).To(Succeed())
		Expect(ts).To(BeEquivalentTo(t0.UnixMilli()), "facts_producer_ts = %d, want %d", ts, t0.UnixMilli())
	})

	It("Facts Ignore Catalog Timestamp", func() {
		t := GinkgoTB()
		s := openTest(t, t.TempDir())
		replace(t, s, facts(t, "h", t0, `{"v":1}`))
		err := s.Submit(context.Background(), soon(), func(ctx context.Context, tx *sql.Tx) (func(), error) {
			_, err := tx.Exec(`UPDATE hosts SET catalog_producer_ts = ? WHERE certname = 'h'`, t0.Add(time.Hour).UnixMilli())
			return nil, err
		})
		Expect(err).NotTo(HaveOccurred())
		Expect(replace(t, s, facts(t, "h", t0.Add(time.Minute), `{"v":2}`))).To(BeTrue(), "facts newer than stored facts were refused because of a newer catalog")
	})

	It("Facts Host Bookkeeping", func() {
		t := GinkgoTB()
		s := openTest(t, t.TempDir())
		replace(t, s, facts(t, "h", t0, `{"v":1}`))
		deact := t0.Add(time.Minute).UnixMilli()
		err := s.Submit(context.Background(), soon(), func(ctx context.Context, tx *sql.Tx) (func(), error) {
			_, err := tx.Exec(`UPDATE hosts SET deactivated_at = ? WHERE certname = 'h'`, deact)
			return nil, err
		})
		Expect(err).NotTo(HaveOccurred())

		hostRow := func() (env string, factsAt, lastSeen int64, deactivated sql.NullInt64) {
			t.Helper()
			err := s.read.QueryRow(`SELECT facts_environment, facts_at, last_seen, deactivated_at FROM hosts WHERE certname = 'h'`).
				Scan(&env, &factsAt, &lastSeen, &deactivated)
			Expect(err).NotTo(HaveOccurred())
			return
		}

		// Facts produced before the deactivation do not reactivate the host.
		f := facts(t, "h", t0.Add(30*time.Second), `{"v":2}`)
		f.Environment = "staging"
		before := time.Now().UnixMilli()
		replace(t, s, f)
		env, factsAt, lastSeen, deactivated := hostRow()
		Expect(env).To(BeEquivalentTo("staging"), "facts_environment = %q", env)
		Expect(factsAt).To(BeNumerically(">=", before), "facts_at=%d last_seen=%d, want >= %d", factsAt, lastSeen, before)
		Expect(lastSeen).To(BeNumerically(">=", before), "facts_at=%d last_seen=%d, want >= %d", factsAt, lastSeen, before)
		Expect(deactivated.Valid).To(BeTrue(), "deactivated_at = %v, want kept %d", deactivated, deact)
		Expect(deactivated.Int64).To(BeEquivalentTo(deact), "deactivated_at = %v, want kept %d", deactivated, deact)

		// Facts produced after the deactivation clear it.
		replace(t, s, facts(t, "h", t0.Add(2*time.Minute), `{"v":3}`))
		_, _, _, deactivated2 := hostRow()
		Expect(deactivated2.Valid).To(BeFalse(), "deactivated_at = %v, want cleared", deactivated2)
	})
})

var _ = Describe("facts near the limits", func() {
	// roundTrips stores values and expects the same back.
	roundTrips := func(values any) {
		GinkgoHelper()
		t := GinkgoTB()
		s := openTest(t, t.TempDir())
		want := canon(t, values)
		Expect(replace(t, s, facts(t, "h", t0, want))).To(BeTrue())
		got, _, _, err := s.Facts(context.Background(), "h")
		Expect(err).NotTo(HaveOccurred())
		Expect(canon(t, got)).To(Equal(want))
	}

	It("stores a large, ordinary document", func() {
		interfaces := map[string]any{}
		for i := range 5000 {
			interfaces[fmt.Sprintf("veth%04d", i)] = map[string]any{
				"mac": "02:00:00:00:00:00", "mtu": json.Number("1500"),
				"bindings": []any{map[string]any{"address": "192.0.2.1", "netmask": "255.255.255.0"}},
			}
		}
		values := map[string]any{"networking": map[string]any{"interfaces": interfaces}}
		doc := `{"values":` + canon(GinkgoTB(), values) + `}`
		Expect(wire.FactsSize(strings.NewReader(doc))).To(BeNumerically("<", wire.MaxFactsBytes/20), "charged")
		roundTrips(values)
	})

	It("stores a fact nested exactly wire.MaxNesting levels", func() {
		// nest encloses inner in levels arrays and objects, alternating.
		nest := func(levels int, inner any) any {
			for i := range levels {
				if i%2 == 0 {
					inner = []any{inner}
				} else {
					inner = map[string]any{"k": inner}
				}
			}
			return inner
		}
		roundTrips(map[string]any{"deep": nest(wire.MaxNesting, "x"), "deep_empty": nest(wire.MaxNesting-1, []any{})})
	})
})

// A damaged facts row is an error, not a wrong fact tree.
var _ = DescribeTable("damaged fact rows are refused",
	func(fragment string, leaves ...[2]string) {
		root := map[string]any{}
		var err error
		for _, l := range leaves {
			if err = insertLeaf(root, l[0], l[1]); err != nil {
				break
			}
		}
		if err == nil {
			_, err = finishTree(root)
		}
		Expect(err).To(MatchError(ContainSubstring(fragment)))
	},
	Entry("path not JSON", "leaf path", [2]string{`nope`, `1`}),
	Entry("path not an array", "is not a non-empty array", [2]string{`{"a":1}`, `1`}),
	Entry("empty path", "is not a non-empty array", [2]string{`[]`, `1`}),
	Entry("first step not a name", "does not start with a fact name", [2]string{`[0]`, `1`}),
	Entry("value not JSON", `leaf ["a"] value`, [2]string{`["a"]`, `nope`}),
	Entry("duplicate key", "duplicate leaf", [2]string{`["a"]`, `1`}, [2]string{`["a"]`, `2`}),
	Entry("duplicate index", "duplicate leaf", [2]string{`["a",0]`, `1`}, [2]string{`["a",0]`, `2`}),
	Entry("leaf where members are", "duplicate leaf", [2]string{`["a","b"]`, `1`}, [2]string{`["a"]`, `2`}),
	Entry("index under an object", "index 0 under an object", [2]string{`["a","b"]`, `1`}, [2]string{`["a",0]`, `2`}),
	Entry("key under an array", "key k under an array", [2]string{`["a",0]`, `1`}, [2]string{`["a","k"]`, `2`}),
	Entry("negative index", "bad index -1", [2]string{`["a",-1]`, `1`}),
	Entry("fractional index", "bad index 1.5", [2]string{`["a",1.5]`, `1`}),
	Entry("path through a leaf", "passes through a leaf", [2]string{`["a"]`, `1`}, [2]string{`["a","b"]`, `2`}),
	Entry("array gap", "array index 2 with only 2 elements", [2]string{`["a",0]`, `1`}, [2]string{`["a",2]`, `2`}),
	Entry("nested array gap", "array index 1 with only 1 elements", [2]string{`["a","b",1]`, `1`}),
)

// Stored certnames, paths and keys are client text of any length, so errors
// quote only their start.
var _ = Describe("errors over damaged stored data", func() {
	long := strings.Repeat("h", 5000)
	clipped := func(err error) {
		GinkgoHelper()
		Expect(err).To(HaveOccurred())
		Expect(err.Error()).To(ContainSubstring(" bytes)"))
		Expect(err.Error()).NotTo(ContainSubstring(long[:2000]))
	}

	DescribeTable("clip what insertLeaf quotes",
		func(leaves ...[2]string) {
			root := map[string]any{}
			var err error
			for _, l := range leaves {
				if err = insertLeaf(root, l[0], l[1]); err != nil {
					break
				}
			}
			clipped(err)
		},
		Entry("a path that is not JSON", [2]string{long, `1`}),
		Entry("a path that is not an array", [2]string{`"` + long + `"`, `1`}),
		Entry("a path with no fact name", [2]string{`[0,"` + long + `"]`, `1`}),
		Entry("the path of a bad value", [2]string{`["` + long + `"]`, `nope`}),
		Entry("a duplicate leaf", [2]string{`["` + long + `"]`, `1`}, [2]string{`["` + long + `"]`, `2`}),
		Entry("a key under an array", [2]string{`["a",0]`, `1`}, [2]string{`["a","` + long + `"]`, `2`}),
		Entry("an index under an object", [2]string{`["a","b"]`, `1`}, [2]string{`["a",` + strings.Repeat("1", 5000) + `]`, `2`}),
		Entry("a bad index", [2]string{`["a",` + strings.Repeat("9", 5000) + `]`, `1`}),
		Entry("a path through a leaf", [2]string{`["` + long + `"]`, `1`}, [2]string{`["` + long + `","b"]`, `2`}),
	)

	It("clip the certname of a stored export body", func() {
		clipped(addExport(map[string]ExportDelta{}, long, "production", "nope"))
	})

	It("clip the ref and certname of a damaged resource body", func() {
		s := openTest(GinkgoTB(), GinkgoT().TempDir())
		title := strings.Repeat("t", 5000)
		replaceCat(GinkgoTB(), s, catalog(long, t0, []wire.Resource{res(GinkgoTB(), "File", title, false, `{}`)}, nil))
		_, err := s.write.ExecContext(context.Background(), `UPDATE bodies SET body = 'nope'`)
		Expect(err).NotTo(HaveOccurred())
		_, _, _, err = s.Resource(context.Background(), long, wire.Ref{Type: "File", Title: title})
		clipped(err)
		Expect(err.Error()).To(ContainSubstring("stored body of File["))
		Expect(err.Error()).NotTo(ContainSubstring(title[:2000]))
	})

	// The certname of a host whose stored facts are damaged, as every read
	// of them quotes it.
	DescribeTable("clip the certname of damaged facts",
		func(path, value string, read func(s *Store) error) {
			s := openTest(GinkgoTB(), GinkgoT().TempDir())
			replace(GinkgoTB(), s, facts(GinkgoTB(), long, t0, `{"a":[1]}`))
			_, err := s.write.ExecContext(context.Background(), `UPDATE facts SET path = ?, value = ?`, path, value)
			Expect(err).NotTo(HaveOccurred())
			clipped(read(s))
		},
		Entry("Facts, bad leaf", `["a",0]`, `nope`, factsOf(long)),
		Entry("Facts, array gap", `["a",1]`, `1`, factsOf(long)),
		Entry("search, bad leaf", `["a",0]`, `nope`, hostsByFact([]any{"a"})),
		Entry("search, array gap", `["a",1]`, `1`, hostsByFact([]any{"a"})),
	)
})

func factsOf(certname string) func(s *Store) error {
	return func(s *Store) error {
		_, _, _, err := s.Facts(context.Background(), certname)
		return err
	}
}

// hostsByFact searches for a non-empty array, which rebuilds every host's
// value at path.
func hostsByFact(path []any) func(s *Store) error {
	return func(s *Store) error {
		_, err := s.HostsByFact(context.Background(), path, []any{json.Number("1")}, "", 10)
		return err
	}
}
