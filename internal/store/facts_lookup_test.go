package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"math/rand/v2"
	"slices"
	"strings"
	"testing"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

// oddFactNames sort next to one another and hold the characters that sort
// near the ",", "-" and "]" bounding a fact's range of leaf paths.
var oddFactNames = []string{"a", "a,b", "a-b", "a]", `a\`, "a^", "a+", "a.b", `a"`}

// factEstate stores 30 hosts' facts, generated from a fixed seed and written
// in an order unrelated to certname order, then deactivates 4 hosts and
// expires 3. It returns the active hosts' fact values by certname.
func factEstate(t testing.TB, s *Store) map[string]map[string]any {
	t.Helper()
	rng := rand.New(rand.NewPCG(4, 2))
	families := []string{"RedHat", "Debian", "Suse"}
	pick := func(xs ...string) string { return xs[rng.IntN(len(xs))] }
	order := rng.Perm(30)
	all := map[string]map[string]any{}
	for k, i := range order {
		certname := fmt.Sprintf("host%02d.example", i)
		disks := []any{}
		n := rng.IntN(13)
		if i%5 == 0 {
			// Index 1 and indices 10 and 11 share a prefix as path text.
			n = 12
		}
		for j := range n {
			disks = append(disks, map[string]any{"name": fmt.Sprintf("sd%c", 'a'+j), "size": []int{100, 200}[rng.IntN(2)]})
		}
		v := map[string]any{
			"os": map[string]any{
				"family":  pick(families...),
				"release": map[string]any{"major": pick("9", "10"), "full": pick("10.0", "10.1")},
			},
			"os_family":      pick(families...),
			"kernel":         "Linux",
			"uptime_seconds": rng.IntN(1_000_000),
			"serial":         fmt.Sprintf("serial-%d", i),
			"disks":          disks,
			"tags":           []any{pick("web", "db"), pick("eu", "us")},
		}
		if k == len(order)-1 {
			// The last host written is never made inactive.
			v["serial"] = "rare-1"
		}
		if rng.IntN(2) == 0 {
			v["role"] = pick("web", "db")
		}
		if rng.IntN(4) == 0 {
			v["empty_hash"] = map[string]any{}
		}
		for _, name := range oddFactNames {
			switch rng.IntN(3) {
			case 0:
				v[name] = pick("x", "y")
			case 1:
				v[name] = map[string]any{"x": pick("x", "y"), "y": []any{1, pick("p", "q")}}
			}
		}
		if i%5 == 0 {
			// Fixed values, set after the random draws so the stream is
			// unchanged: elements of every array index 0..11, as objects and
			// as arrays, and one object value under a name with ",".
			grid, matrix := []any{}, []any{}
			for j := range 12 {
				grid = append(grid, map[string]any{"cell": j})
				matrix = append(matrix, []any{j, "m"})
			}
			v["grid"], v["matrix"] = grid, matrix
			v["a,b"] = map[string]any{"x": "x", "y": []any{1, "p"}}
		}
		text, err := json.Marshal(v)
		Expect(err).NotTo(HaveOccurred())
		f := facts(t, certname, t0, string(text))
		Expect(replace(t, s, f)).To(BeTrue(), "ReplaceFacts(%s) not applied", certname)
		all[certname] = decodeValues(t, string(text))
	}
	for _, i := range order[:4] {
		certname := fmt.Sprintf("host%02d.example", i)
		deactivate(t, s, certname, t0.Add(time.Hour))
		delete(all, certname)
	}
	for _, i := range order[4:7] {
		certname := fmt.Sprintf("host%02d.example", i)
		err := s.Submit(context.Background(), soon(), func(ctx context.Context, tx *sql.Tx) (func(), error) {
			_, err := tx.ExecContext(ctx, `UPDATE hosts SET expired_at = ? WHERE certname = ?`, t0.UnixMilli(), certname)
			return nil, err
		})
		Expect(err).NotTo(HaveOccurred())
		delete(all, certname)
	}
	return all
}

// lookupFact follows path (object keys as strings, array indices as ints)
// from a host's top-level facts.
func lookupFact(v any, path []any) (any, bool) {
	for _, step := range path {
		switch step := step.(type) {
		case string:
			m, ok := v.(map[string]any)
			if !ok {
				return nil, false
			}
			if v, ok = m[step]; !ok {
				return nil, false
			}
		case int:
			a, ok := v.([]any)
			if !ok || step < 0 || step >= len(a) {
				return nil, false
			}
			v = a[step]
		default:
			return nil, false
		}
	}
	return v, true
}

// readRows returns query's rows on the read pool, each row's two text
// columns joined by a space.
func readRows(t testing.TB, s *Store, query string, args ...any) []string {
	t.Helper()
	rows, err := s.read.Query(query, args...)
	Expect(err).NotTo(HaveOccurred())
	defer func() { Expect(rows.Close()).To(Succeed()) }()
	var out []string
	for rows.Next() {
		var a, b string
		Expect(rows.Scan(&a, &b)).To(Succeed())
		out = append(out, a+" "+b)
	}
	Expect(rows.Err()).NotTo(HaveOccurred())
	return out
}

var _ = Describe("fact lookups", Ordered, ContinueOnFailure, func() {
	var s *Store
	var active map[string]map[string]any
	BeforeAll(func() {
		t := GinkgoTB()
		s = openTest(t, t.TempDir())
		active = factEstate(t, s)
		Expect(active).To(HaveLen(23))
	})

	DescribeTable("FactValues equals the oracle",
		func(name string, minHosts int) {
			t := GinkgoTB()
			want := map[string]string{}
			for certname, values := range active {
				if v, ok := values[name]; ok {
					want[certname] = canon(t, v)
				}
			}
			Expect(len(want)).To(BeNumerically(">=", minHosts), "fixture has too few hosts with %q", name)
			values, err := s.FactValues(context.Background(), name)
			Expect(err).NotTo(HaveOccurred())
			got := map[string]string{}
			for certname, v := range values {
				got[certname] = canon(t, v)
			}
			Expect(got).To(Equal(want))
		},
		Entry("a scalar fact", "kernel", 23),
		Entry("a structured fact", "os", 23),
		Entry("an array fact", "disks", 23),
		Entry("a fact absent on some hosts", "role", 1),
		Entry("a fact name that prefixes another", "os_family", 23),
		Entry("a fact absent everywhere", "nothing", 0),
		Entry(`a name sorting before "a,b" and "a-b"`, "a", 1),
		Entry(`a name with ","`, "a,b", 1),
		Entry(`a name with "-"`, "a-b", 1),
		Entry(`a name with "]"`, "a]", 1),
		Entry(`a name with "\"`, `a\`, 1),
		Entry(`a name with "^"`, "a^", 1),
		Entry(`a name with "+"`, "a+", 1),
		Entry(`a name with a quote`, `a"`, 1),
	)

	DescribeTable("HostsByFact equals the oracle page by page",
		func(path []any, value string, limit, minHosts int) {
			t := GinkgoTB()
			want := canon(t, decodeValues(t, `{"v":`+value+`}`)["v"])
			var all []string
			for certname, values := range active {
				if v, ok := lookupFact(values, path); ok && canon(t, v) == want {
					all = append(all, certname)
				}
			}
			slices.Sort(all)
			Expect(len(all)).To(BeNumerically(">=", minHosts), "fixture has too few matching hosts")
			after := ""
			for page := 0; ; page++ {
				Expect(page).To(BeNumerically("<=", len(all)/limit+1), "paging does not end")
				got, err := s.HostsByFact(context.Background(), path, decodeValues(t, `{"v":`+value+`}`)["v"], after, limit)
				Expect(err).NotTo(HaveOccurred())
				start := min(page*limit, len(all))
				end := min(start+limit, len(all))
				var wantPage []string
				if end > start {
					wantPage = all[start:end]
				}
				Expect(got).To(Equal(wantPage), "page %d after %q", page, after)
				if len(got) < limit {
					break
				}
				after = got[len(got)-1]
			}
		},
		Entry("a common value, limit 1", []any{"os", "family"}, `"RedHat"`, 1, 3),
		Entry("a common value, limit 3", []any{"os", "family"}, `"RedHat"`, 3, 3),
		Entry("a common value, limit 100", []any{"os", "family"}, `"RedHat"`, 100, 3),
		Entry("a rare value, limit 1", []any{"serial"}, `"rare-1"`, 1, 1),
		Entry("a rare value, limit 3", []any{"serial"}, `"rare-1"`, 3, 1),
		Entry("a leaf in an array, limit 3", []any{"disks", 10, "name"}, `"sdk"`, 3, 2),
		Entry("a non-leaf value, limit 3", []any{"os", "release"}, `{"full":"10.1","major":"10"}`, 3, 2),
		Entry("a non-leaf array element, limit 3", []any{"disks", 0}, `{"name":"sda","size":100}`, 3, 2),
		Entry("a non-leaf value under a name with \",\", limit 100", []any{"a,b"}, `{"x":"x","y":[1,"p"]}`, 100, 1),
		Entry("an object element at index 0", []any{"grid", 0}, `{"cell":0}`, 100, 1),
		Entry("an object element at index 1", []any{"grid", 1}, `{"cell":1}`, 100, 1),
		Entry("an object element at index 10", []any{"grid", 10}, `{"cell":10}`, 100, 1),
		Entry("an array element at index 0", []any{"matrix", 0}, `[0,"m"]`, 100, 1),
		Entry("an array element at index 1", []any{"matrix", 1}, `[1,"m"]`, 100, 1),
		Entry("an array element at index 10", []any{"matrix", 10}, `[10,"m"]`, 100, 1),
		Entry("an object element that matches no host", []any{"grid", 1}, `{"cell":2}`, 100, 0),
	)

	DescribeTable("factValuesQuery reads exactly the leaves at or below the path",
		func(path []any, minRows int) {
			t := GinkgoTB()
			whole := canon(t, path)
			stem := whole[:len(whole)-1]
			activeRows := `SELECT f.certname, f.path FROM facts f JOIN hosts h ON h.certname = f.certname
				WHERE h.deactivated_at IS NULL AND h.expired_at IS NULL`
			var want []string
			for _, row := range readRows(t, s, activeRows) {
				certname, p, _ := strings.Cut(row, " ")
				var leaf []any
				dec := json.NewDecoder(strings.NewReader(p))
				dec.UseNumber()
				Expect(dec.Decode(&leaf)).To(Succeed())
				if len(leaf) >= len(path) && canon(t, leaf[:len(path)]) == whole {
					want = append(want, certname+" "+p)
				}
			}
			Expect(len(want)).To(BeNumerically(">=", minRows), "fixture has too few leaves at %s", whole)
			got := readRows(t, s, `SELECT certname, path FROM (`+factValuesQuery+`)`, whole, stem+",", stem+"-")
			slices.Sort(want)
			slices.Sort(got)
			Expect(got).To(Equal(want))
		},
		Entry("a fact name", []any{"os"}, 23),
		Entry("a fact name that prefixes another", []any{"os_family"}, 23),
		Entry(`a name sorting before "a,b" and "a-b"`, []any{"a"}, 1),
		Entry(`a name with "]"`, []any{"a]"}, 1),
		Entry("a nested object", []any{"os", "release"}, 46),
		Entry("array index 1, which prefixes 10 and 11 as text", []any{"disks", 1}, 2),
		Entry("array index 0", []any{"disks", 0}, 2),
		Entry("a leaf below an array index", []any{"disks", 1, "name"}, 1),
	)

	DescribeTable("fact lookups seek the primary key per host",
		func(query string, args []any, want []string) {
			plan := queryPlan(GinkgoTB(), s, query, args...)
			Expect(strings.Split(plan, "\n")).To(Equal(want), "plan:\n%s", plan)
		},
		Entry("FactValues", factValuesQuery, []any{`["os"]`, `["os",`, `["os"-`},
			[]string{"SCAN h", "SEARCH f USING PRIMARY KEY (certname=? AND path>? AND path<?)"}),
		Entry("a value below an array index", factValuesQuery, []any{`["disks",1]`, `["disks",1,`, `["disks",1-`},
			[]string{"SCAN h", "SEARCH f USING PRIMARY KEY (certname=? AND path>? AND path<?)"}),
		Entry("HostsByFact of a leaf, paged without a sort", hostsByFactLeafQuery, []any{`["os","family"]`, `"RedHat"`, "", 3},
			[]string{"SEARCH h USING INDEX sqlite_autoindex_hosts_1 (certname>?)", "SEARCH f USING PRIMARY KEY (certname=? AND path=?)"}),
	)

	// ANALYZE on a store whose facts is small and hosts is inflated makes the
	// planner prefer facts as the outer loop, which would need a sort by
	// certname. Only CROSS JOIN keeps hosts first. Only the first plan line
	// is compared: other lines (a bloom filter, a sort) vary by SQLite build.
	DescribeTable("the leaf query keeps hosts as the outer loop when statistics favor facts",
		func(query, wantFirst string) {
			t := GinkgoTB()
			dir := t.TempDir()
			setup, err := Open(dir, 4, testLogger())
			Expect(err).NotTo(HaveOccurred())
			for i := range 300 {
				Expect(replace(t, setup, facts(t, fmt.Sprintf("host%03d.example", i), t0, `{"k":"v"}`))).To(BeTrue())
			}
			err = setup.Submit(context.Background(), soon(), func(ctx context.Context, tx *sql.Tx) (func(), error) {
				if _, err := tx.ExecContext(ctx, `DELETE FROM facts WHERE certname >= 'host002'`); err != nil {
					return nil, err
				}
				if _, err := tx.ExecContext(ctx, `ANALYZE`); err != nil {
					return nil, err
				}
				_, err := tx.ExecContext(ctx, `UPDATE sqlite_stat1 SET stat = '1000000 1' WHERE tbl = 'hosts'`)
				return nil, err
			})
			Expect(err).NotTo(HaveOccurred())
			// A connection opened now loads the statistics; one that was open
			// during the UPDATE does not reload them.
			Expect(setup.Close()).To(Succeed())
			skewed := openTest(t, dir)
			plan := queryPlan(t, skewed, query, `["k"]`, `"v"`, "", 3)
			Expect(strings.SplitN(plan, "\n", 2)[0]).To(HavePrefix(wantFirst), "plan:\n%s", plan)
		},
		Entry("the real query", hostsByFactLeafQuery, "SEARCH h USING INDEX sqlite_autoindex_hosts_1"),
		Entry("the same query with a plain JOIN starts at facts, as the guard prevents",
			strings.Replace(hostsByFactLeafQuery, "CROSS JOIN", "JOIN", 1), "SEARCH f"),
	)

	It("facts has no index besides its key", func() {
		rows, err := s.read.Query(`SELECT name, origin FROM pragma_index_list('facts')`)
		Expect(err).NotTo(HaveOccurred())
		defer func() { Expect(rows.Close()).To(Succeed()) }()
		var extra []string
		for rows.Next() {
			var name, origin string
			Expect(rows.Scan(&name, &origin)).To(Succeed())
			if origin != "pk" {
				extra = append(extra, name)
			}
		}
		Expect(rows.Err()).NotTo(HaveOccurred())
		Expect(extra).To(BeEmpty())
	})
})
