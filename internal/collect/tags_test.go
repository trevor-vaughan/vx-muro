package collect

import (
	"context"
	"fmt"
	"maps"
	"math/rand/v2"
	"reflect"
	"slices"
	"sort"
	"strings"
	"time"
	"unsafe"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/voxpupuli/vx-muro/internal/store"
	"github.com/voxpupuli/vx-muro/internal/wire"
)

// queryWith is a collection query of typ by certname x with filter.
func queryWith(typ, filter string) string {
	return fmt.Sprintf(`["and",["=","type",%q],["=","exported",true],["not",["=","certname","x"]],%s]`, typ, filter)
}

// mayMatch prunes on tags only where every matching row must hold the tag;
// an or with an operand the tag set cannot decide (title, parameter, not)
// must not prune on its tag operand.
var _ = DescribeTable("mayMatch",
	func(filter string, want bool) {
		set := tagSet{tags: []string{"class", "g1", "web"}}
		q := mustParse(queryWith("T", filter))
		Expect(q.Filter.mayMatch(set)).To(Equal(want), "%s: mayMatch(%v)", filter, set.tags)
		Expect(q.Filter.mayMatch(tagSet{over: true})).To(BeTrue(), "%s: mayMatch(over)", filter)
	},
	Entry(`["=","tag","g1"]`, `["=","tag","g1"]`, true),
	Entry(`["=","tag","g2"]`, `["=","tag","g2"]`, false),
	Entry(`["=","tag","WEB"]`, `["=","tag","WEB"]`, true), // Parse lower-cases the operand
	Entry(`["and",["=","tag","g1"],["=","tag","g2"]]`, `["and",["=","tag","g1"],["=","tag","g2"]]`, false),
	Entry(`["and",["=","tag","g1"],["=","tag","class"],["=","tag","web"]]`, `["and",["=","tag","g1"],["=","tag","class"],["=","tag","web"]]`, true),
	Entry(`["or",["=","tag","g2"],["=","tag","g1"]]`, `["or",["=","tag","g2"],["=","tag","g1"]]`, true),
	Entry(`["or",["=","tag","g2"],["=","tag","g3"]]`, `["or",["=","tag","g2"],["=","tag","g3"]]`, false),
	Entry(`["or",["=","tag","g2"],["=","title","x"]]`, `["or",["=","tag","g2"],["=","title","x"]]`, true),
	Entry(`["or",["=","tag","g1"],["=","title","x"]]`, `["or",["=","tag","g1"],["=","title","x"]]`, true),
	Entry(`["or",["=","tag","g2"],["not",["=","tag","g1"]]]`, `["or",["=","tag","g2"],["not",["=","tag","g1"]]]`, true),
	Entry(`["or",["=","tag","g1"],["not",["=","tag","g2"]]]`, `["or",["=","tag","g1"],["not",["=","tag","g2"]]]`, true),
	Entry(`["not",["=","tag","g1"]]`, `["not",["=","tag","g1"]]`, true),
	Entry(`["not",["=","tag","g2"]]`, `["not",["=","tag","g2"]]`, true),
	Entry(`["=",["parameter","p"],1]`, `["=",["parameter","p"],1]`, true),
	Entry(`["=","title","x"]`, `["=","title","x"]`, true),
	Entry(`["and",["=","tag","g2"],["=",["parameter","p"],1]]`, `["and",["=","tag","g2"],["=",["parameter","p"],1]]`, false),
	Entry(`["and",["or",["=","tag","g2"],["=","tag","g3"]],["=","title","x"]]`, `["and",["or",["=","tag","g2"],["=","tag","g3"]],["=","title","x"]]`, false),
	Entry(`["or",["and",["=","tag","g2"],["=","title","x"]],["and",["=","tag","g1"],["=","title","y"]]]`, `["or",["and",["=","tag","g2"],["=","title","x"]],["and",["=","tag","g1"],["=","title","y"]]]`, true),
)

// rowsWithTags returns one entry per tag list.
func rowsWithTags(tags ...[]string) []entry {
	rows := make([]entry, len(tags))
	for i, ts := range tags {
		rows[i].Resource.Tags = ts
	}
	return rows
}

// distinctTags returns n tags t<prefix>0000.. in descending order.
func distinctTags(prefix string, n int) []string {
	out := make([]string, n)
	for i := range n {
		out[n-1-i] = fmt.Sprintf("%s%04d", prefix, i)
	}
	return out
}

var _ = Describe("tagSet", func() {
	It("caps at maxTagSet", func() {
		exact := distinctTags("t", maxTagSet)
		// Split across rows, unsorted, with duplicates.
		s := rowsTagSet(rowsWithTags(exact[:600], exact[500:], []string{exact[3], exact[3]}, nil))
		Expect(s.over).To(BeFalse(), "%d distinct tags: over", maxTagSet)
		Expect(s.tags).To(HaveLen(maxTagSet), "%d distinct tags: tags", maxTagSet)
		Expect(slices.IsSorted(s.tags)).To(BeTrue(), "%d distinct tags: sorted", maxTagSet)
		for _, tag := range exact {
			Expect(s.has(tag)).To(BeTrue(), "has(%s)", tag)
		}
		Expect(s.has("t9999") || s.has("")).To(BeFalse(), "has reports a tag the set does not hold")
		over := rowsTagSet(rowsWithTags(distinctTags("t", maxTagSet+1)))
		Expect(over.over && over.tags == nil && over.has("anything")).To(BeTrue(), "%d distinct tags: %+v, want over with nil tags", maxTagSet+1, over)
		none := rowsTagSet(rowsWithTags(nil, nil))
		Expect(none).To(Equal(tagSet{}), "rows without tags, want the empty set")
		Expect(none.has("a")).To(BeFalse(), "rows without tags")

		mk := func(tags []string) *block {
			rows := rowsWithTags(tags)
			return &block{rows: rows, tagSet: rowsTagSet(rows)}
		}
		a, b := distinctTags("a", maxTagSet/2), distinctTags("b", maxTagSet/2)
		u := blocksTagSet([]*block{mk(a), mk(b), mk(a[:3])})
		Expect(u.over).To(BeFalse(), "union of %d distinct: over", maxTagSet)
		Expect(u.tags).To(HaveLen(maxTagSet), "union of %d distinct: tags", maxTagSet)
		Expect(slices.IsSorted(u.tags)).To(BeTrue(), "union of %d distinct: sorted", maxTagSet)
		Expect(u.has(a[0]) && u.has(b[0])).To(BeTrue(), "union of %d distinct: has", maxTagSet)
		u = blocksTagSet([]*block{mk(a), mk(b), mk([]string{"c"})})
		Expect(u.over && u.tags == nil).To(BeTrue(), "union of %d distinct: %d tags, over %v, want over", maxTagSet+1, len(u.tags), u.over)
		u = blocksTagSet([]*block{mk([]string{"x"}), {tagSet: tagSet{over: true}}})
		Expect(u.over && u.tags == nil).To(BeTrue(), "union with an over block: %+v, want over", u)
		u = blocksTagSet([]*block{mk(nil), mk(nil)})
		Expect(u).To(Equal(tagSet{}), "union of empty sets, want the empty set")
	})
})

// refRow is the part of a Row the reference scan compares.
type refRow struct{ Certname, Environment, Title, Digest string }

func refRows(rows []Row) []refRow {
	out := []refRow{}
	for _, r := range rows {
		out = append(out, refRow{r.Certname, r.Environment, r.Resource.Title, r.Digest})
	}
	return out
}

// scanCollect is Collect and Staged.Take's matched set computed from m
// without the index: every row of q.Type sorted by (certname, title), kept
// when q.Filter.Match holds, digest over every match, rows and matched set
// without q.ExcludeHost's. digests, if not nil, memoises each resource's
// body and collected-copy digests by its address in m: model.apply replaces
// a host's Upserts array rather than writing to it, so an address names one
// resource value for as long as digests holds it.
func scanCollect(m model, q Query, digests map[*wire.Resource][2]string) (rows []refRow, digest string, matched map[wire.Ref]string) {
	GinkgoHelper()
	type hostRow struct {
		certname, env string
		r             *wire.Resource
	}
	var all []hostRow
	for certname, d := range m {
		for i := range d.Upserts {
			if r := &d.Upserts[i]; r.Type == q.Type {
				all = append(all, hostRow{certname, d.Environment, r})
			}
		}
	}
	sort.Slice(all, func(i, j int) bool {
		if all[i].certname != all[j].certname {
			return all[i].certname < all[j].certname
		}
		return all[i].r.Title < all[j].r.Title
	})
	rows, keys, matched := []refRow{}, []any{}, map[wire.Ref]string{}
	for _, hr := range all {
		if q.Filter != nil && !q.Filter.Match(*hr.r) {
			continue
		}
		d, ok := digests[hr.r]
		if !ok {
			d[0], d[1] = hr.r.BodyDigest(), hr.r.Collected().BodyDigest()
			if digests != nil {
				digests[hr.r] = d
			}
		}
		body, c := d[0], d[1]
		keys = append(keys, []string{hr.certname, hr.r.Type, hr.r.Title, body})
		if hr.certname == q.ExcludeHost {
			continue
		}
		rows = append(rows, refRow{hr.certname, hr.env, hr.r.Title, body})
		if prev, seen := matched[hr.r.Ref()]; seen && prev != c {
			c = ""
		}
		matched[hr.r.Ref()] = c
	}
	digest, err := wire.Digest(keys)
	Expect(err).NotTo(HaveOccurred())
	return rows, digest, matched
}

var pruneTypes = []string{"Nagios_host", "Sshkey", "File"}

// pruneEstate generates exports for the property test. Hosts carry their
// group's tag (groups of 25 adjacent hosts), the type's tag on most rows, a
// mixed-case spelling of web on some, a few scattered tags, no tag at all on
// some rows, 20 host-unique tags each in a run of hosts (chunks over
// maxTagSet), and one host's rows carry more than maxTagSet tags.
type pruneEstate struct {
	rng                *rand.Rand
	uniqLo, uniqHi     int
	overHost, inserted int
}

func (e *pruneEstate) host(certname string, h int, env string) store.ExportDelta {
	rng := e.rng
	d := store.ExportDelta{Certname: certname, Environment: env}
	for _, typ := range pruneTypes {
		if rng.IntN(3) == 0 {
			continue
		}
		for i := range 1 + rng.IntN(2) {
			title := fmt.Sprintf("%s-%d", certname, i)
			if shared := fmt.Sprintf("shared%d", rng.IntN(3)); rng.IntN(10) == 0 && !slices.ContainsFunc(d.Upserts, func(r wire.Resource) bool {
				return r.Ref() == wire.Ref{Type: typ, Title: shared}
			}) {
				title = shared
			}
			var tags []string
			if rng.IntN(10) > 0 {
				if rng.IntN(10) > 0 {
					tags = append(tags, strings.ToLower(typ))
				}
				if rng.IntN(5) > 0 {
					tags = append(tags, fmt.Sprintf("g%d", h/25))
				}
				if rng.IntN(7) == 0 {
					tags = append(tags, []string{"Web", "web", "WEB"}[rng.IntN(3)])
				}
				if rng.IntN(5) == 0 {
					tags = append(tags, fmt.Sprintf("s%d", rng.IntN(5)))
				}
				if h >= e.uniqLo && h < e.uniqHi {
					for k := range 20 {
						tags = append(tags, fmt.Sprintf("u%d_%d", h, k))
					}
				}
				if h == e.overHost {
					tags = append(tags, distinctTags("x", maxTagSet+50)...)
				}
			}
			params := map[string]any{"p": []string{"a", "b", "c"}[rng.IntN(3)], "n": rng.IntN(3)}
			if rng.IntN(2) == 0 {
				params["arr"] = []any{"x", []string{"y", "z"}[rng.IntN(2)]}
			}
			d.Upserts = append(d.Upserts, res(typ, title, tags, params))
		}
	}
	return d
}

// replace returns a delta that makes certname's exports exactly d's.
func replace(m model, d store.ExportDelta) store.ExportDelta {
	up := map[wire.Ref]bool{}
	for _, r := range d.Upserts {
		up[r.Ref()] = true
	}
	for _, r := range m[d.Certname].Upserts {
		if !up[r.Ref()] {
			d.Deletes = append(d.Deletes, r.Ref())
		}
	}
	return d
}

// filter returns a random filter of every shape Parse accepts, depth ≤ depth.
func (e *pruneEstate) filter(depth int, hosts []string) string {
	rng := e.rng
	if depth > 0 && rng.IntN(3) > 0 {
		var xs []string
		for range 2 + rng.IntN(2) {
			xs = append(xs, e.filter(depth-1, hosts))
		}
		switch rng.IntN(5) {
		case 0:
			return `["not",` + xs[0] + `]`
		case 1, 2:
			return `["and",` + strings.Join(xs, ",") + `]`
		default:
			return `["or",` + strings.Join(xs, ",") + `]`
		}
	}
	switch rng.IntN(10) {
	case 0:
		titles := []string{"shared0", "shared1", "nosuchtitle", hosts[rng.IntN(len(hosts))] + "-0"}
		return fmt.Sprintf(`["=","title",%q]`, titles[rng.IntN(len(titles))])
	case 1:
		params := []string{`["parameter","p"],"a"`, `["parameter","n"],1`, `["parameter","arr"],["x","y"]`, `["parameter","zz"],"a"`}
		return `["=",` + params[rng.IntN(len(params))] + `]`
	}
	var tag string
	switch rng.IntN(12) {
	case 0:
		tag = []string{"Web", "web", "WEB"}[rng.IntN(3)]
	case 1:
		tag = strings.ToLower(pruneTypes[rng.IntN(len(pruneTypes))])
	case 2:
		tag = fmt.Sprintf("s%d", rng.IntN(6))
	case 3:
		tag = fmt.Sprintf("u%d_%d", e.uniqLo+rng.IntN(e.uniqHi-e.uniqLo+5), rng.IntN(20))
	case 4:
		tag = fmt.Sprintf("x%04d", rng.IntN(maxTagSet+60))
	case 5:
		tag = "absent"
	case 6:
		tag = fmt.Sprintf("G%d", rng.IntN(30))
	default:
		tag = fmt.Sprintf("g%d", rng.IntN(30))
	}
	return fmt.Sprintf(`["=","tag",%q]`, tag)
}

// pruneStats counts what one seed of the pruning property test exercised.
type pruneStats struct{ queries, nonEmpty, visits, pruned, blockVisits, blockPruned, chunkChanges int }

// pruneSeed runs rounds rounds of the pruning property test on the estate
// seed generates.
func pruneSeed(seed, rounds int) pruneStats {
	GinkgoHelper()
	var st pruneStats
	e := &pruneEstate{rng: rand.New(rand.NewPCG(uint64(seed), 99))}
	rng := e.rng
	n := 300 + rng.IntN(401)
	e.uniqLo = rng.IntN(n - 80)
	e.uniqHi = e.uniqLo + 80
	e.overHost = rng.IntN(n)
	m := model{}
	for h := range n {
		c := fmt.Sprintf("h%04d", h)
		m[c] = e.host(c, h, "production")
	}
	idx := NewIndex()
	idx.Load(m)
	staging, _ := newTestStaging(time.Hour)
	digests := map[*wire.Resource][2]string{}
	type pending struct {
		host, digest string
		matched      map[wire.Ref]string
	}
	var staged *pending
	for round := range rounds {
		hosts := slices.Sorted(maps.Keys(m))
		before := len(idx.View("Nagios_host").chunks)
		for range 1 + rng.IntN(3) {
			switch op := rng.IntN(20); {
			case op < 6: // new exports for an existing host
				c := hosts[rng.IntN(len(hosts))]
				var h int
				_, err := fmt.Sscanf(c, "h%d", &h)
				Expect(err).NotTo(HaveOccurred(), "host name %q", c)
				d := replace(m, e.host(c, h, m[c].Environment))
				idx.Apply(d)
				m.apply(d)
			case op < 9: // same tags, new parameters
				c := hosts[rng.IntN(len(hosts))]
				d := store.ExportDelta{Certname: c, Environment: m[c].Environment}
				for _, r := range m[c].Upserts {
					r.Parameters = mustParams(map[string]any{"p": []string{"a", "b", "c"}[rng.IntN(3)], "n": rng.IntN(3)})
					d.Upserts = append(d.Upserts, r)
				}
				idx.Apply(d)
				m.apply(d)
			case op < 11: // environment only
				c := hosts[rng.IntN(len(hosts))]
				d := store.ExportDelta{Certname: c, Environment: fmt.Sprintf("env%d", rng.IntN(3))}
				idx.Apply(d)
				m.apply(d)
			case op < 13:
				c := hosts[rng.IntN(len(hosts))]
				idx.RemoveHost(c)
				delete(m, c)
			case op < 15: // a run of new hosts next to one another
				base := hosts[rng.IntN(len(hosts))]
				var h int
				_, err := fmt.Sscanf(base, "h%d", &h)
				Expect(err).NotTo(HaveOccurred(), "host name %q", base)
				for range 40 + rng.IntN(60) {
					c := fmt.Sprintf("%s-n%04d", base[:5], e.inserted)
					e.inserted++
					d := e.host(c, h, "production")
					idx.Apply(d)
					m.apply(d)
				}
			case op < 17 && len(hosts) > 200: // a run of adjacent hosts removed
				lo := rng.IntN(len(hosts))
				for _, c := range hosts[lo:min(lo+40+rng.IntN(60), len(hosts))] {
					idx.RemoveHost(c)
					delete(m, c)
				}
			case op < 18:
				idx.Load(m)
			}
			Expect(m).NotTo(BeEmpty(), "seed %d: estate emptied", seed)
		}
		if len(idx.View("Nagios_host").chunks) != before {
			st.chunkChanges++
		}
		if staged != nil {
			got := staging.Staged(staged.host).Take()
			Expect(len(got) == 1 && got[0].Digest == staged.digest && reflect.DeepEqual(got[0].Matched, staged.matched)).To(BeTrue(),
				"seed %d round %d: Take(%s) = %+v, want matched %v", seed, round, staged.host, got, staged.matched)
			staged = nil
		}
		hosts = slices.Sorted(maps.Keys(m))
		for qn := range 2 {
			typ := pruneTypes[rng.IntN(len(pruneTypes))]
			if rng.IntN(20) == 0 {
				typ = "Absent"
			}
			exclude := hosts[rng.IntN(len(hosts))]
			if rng.IntN(5) == 0 {
				exclude = "nobody"
			}
			raw := fmt.Sprintf(`["and",["=","type",%q],["=","exported",true],["not",["=","certname",%q]]`, typ, exclude)
			if rng.IntN(8) > 0 {
				raw += "," + e.filter(3, hosts)
			}
			q := mustParse(raw + "]")
			view := idx.View(typ)
			gotRows, gotDigest, err := view.Collect(context.Background(), q)
			Expect(err).NotTo(HaveOccurred())
			wantRows, wantDigest, wantMatched := scanCollect(m, q, digests)
			if got := refRows(gotRows); !reflect.DeepEqual(got, wantRows) || gotDigest != wantDigest {
				i := 0
				for i < min(len(got), len(wantRows)) && got[i] == wantRows[i] {
					i++
				}
				Fail(fmt.Sprintf("seed %d round %d: %s:\n index %d rows, %s, from row %d: %.300v\n scan  %d rows, %s, from row %d: %.300v",
					seed, round, raw, len(got), gotDigest, i, got[i:], len(wantRows), wantDigest, i, wantRows[i:]))
			}
			st.queries++
			if len(wantRows) > 0 {
				st.nonEmpty++
			}
			if q.Filter != nil {
				for _, c := range view.chunks {
					st.visits++
					if !q.Filter.mayMatch(c.tagSet) {
						st.pruned++
						continue
					}
					for _, b := range c.blocks {
						st.blockVisits++
						if !q.Filter.mayMatch(b.tagSet) {
							st.blockPruned++
						}
					}
				}
			}
			if qn == 0 && exclude != "nobody" {
				staging.Record(q, gotDigest, view, gotRows)
				staged = &pending{host: exclude, digest: gotDigest, matched: wantMatched}
			}
		}
	}
	return st
}

// A property test: random estates changed by random Apply,
// RemoveHost and Load between rounds (so chunks split, merge and are
// re-cut, and staged views stay live), random queries of every shape Parse
// accepts, each answered by the index and by scanCollect without it. Rows,
// digest and Staged.Take's matched set must be equal.
var _ = Describe("pruned collection equals a scan", Ordered, ContinueOnFailure, func() {
	const seeds, rounds = 200, 30
	// stats memoises each seed's counters for the current run (reset in
	// BeforeAll, so --ginkgo.repeat does not accumulate). The aggregate spec
	// computes any seed no seed spec ran, so it is correct when focused alone.
	var stats map[int]pruneStats
	BeforeAll(func() { stats = map[int]pruneStats{} })
	seedStats := func(seed int) pruneStats {
		GinkgoHelper()
		if st, ok := stats[seed]; ok {
			return st
		}
		st := pruneSeed(seed, rounds)
		stats[seed] = st
		return st
	}
	for seed := range seeds {
		It(fmt.Sprint("seed ", seed), func() { seedStats(seed) })
	}

	It("prunes, matches and splits across all seeds", func() {
		var total pruneStats
		for seed := range seeds {
			st := seedStats(seed)
			total.queries += st.queries
			total.nonEmpty += st.nonEmpty
			total.visits += st.visits
			total.pruned += st.pruned
			total.blockVisits += st.blockVisits
			total.blockPruned += st.blockPruned
			total.chunkChanges += st.chunkChanges
		}
		queries, nonEmpty, visits, pruned, chunkChanges := total.queries, total.nonEmpty, total.visits, total.pruned, total.chunkChanges
		GinkgoWriter.Printf("%d queries, %d with rows; %d of %d chunk visits pruned, then %d of %d block visits; chunk count changed in %d rounds\n",
			queries, nonEmpty, pruned, visits, total.blockPruned, total.blockVisits, chunkChanges)
		Expect(total.blockPruned).NotTo(BeZero(), "no block of %d visited in a matching chunk was pruned", total.blockVisits)
		Expect(nonEmpty*3).To(BeNumerically(">=", queries), "only %d of %d queries matched anything", nonEmpty, queries)
		Expect(pruned*3).To(BeNumerically(">=", visits), "only %d of %d chunk visits pruned", pruned, visits)
		Expect(chunkChanges).To(BeNumerically(">=", seeds*rounds/10), "chunk count changed in only %d of %d rounds: chunks did not split or merge", chunkChanges, seeds*rounds)
	})
})

var _ = Describe("tag matching", func() {
	// Tags are stored as exported, and a tag filter lower-cases its operand,
	// so only the export tagged exactly "web" matches tag == 'web' or 'WEB',
	// with or without pruning.
	It("matches tag case like a scan", func() {
		m := model{}
		idx := NewIndex()
		for h := range 200 {
			c := fmt.Sprintf("host%03d", h)
			d := store.ExportDelta{Certname: c, Environment: "production", Upserts: []wire.Resource{
				res("Sshkey", c, []string{[]string{"Web", "web", "WEB"}[h%3]}, nil)}}
			idx.Apply(d)
			m.apply(d)
		}
		for _, tag := range []string{"web", "WEB", "Web"} {
			q := mustParse(queryWith("Sshkey", fmt.Sprintf(`["=","tag",%q]`, tag)))
			rows, digest := collectFrom(idx, q)
			wantRows, wantDigest, _ := scanCollect(m, q, nil)
			got := refRows(rows)
			Expect(reflect.DeepEqual(got, wantRows) && digest == wantDigest).To(BeTrue(),
				"tag %s: index %v %s, scan %v %s", tag, got, digest, wantRows, wantDigest)
			Expect(rows).To(HaveLen(67), "tag %s: rows, want the 67 exports tagged web", tag)
			for _, r := range rows {
				Expect(r.Resource.Tags).To(Equal([]string{"web"}), "tag %s: row of %s", tag, r.Certname)
			}
		}
	})

	// A group's ten adjacent hosts sit in one or two chunks, and within them
	// only their ten blocks may match.
	It("visits one chunk for a group query", func() {
		idx := NewIndex()
		idx.Load(nagiosEstate(10000, func(h int) int { return h / 10 }))
		q := mustParse(nagiosGroup7Query)
		var chunks, blocks int
		for _, c := range idx.View("Nagios_host").chunks {
			if !q.Filter.mayMatch(c.tagSet) {
				continue
			}
			chunks++
			for _, b := range c.blocks {
				if q.Filter.mayMatch(b.tagSet) {
					blocks++
				}
			}
		}
		Expect(chunks).To(BeNumerically(">=", 1), "chunks that may match")
		Expect(chunks).To(BeNumerically("<=", 2), "chunks that may match")
		Expect(blocks).To(Equal(10), "blocks that may match")
	})

	// A write that changes parameters but not tags reuses the chunk's tag
	// slice; one that adds a tag gets a new slice holding it, and the old
	// snapshot's chunk keeps its own.
	It("reuses chunk tags when tags are unchanged", func() {
		m := nagiosEstate(100, func(h int) int { return h / 10 })
		idx := NewIndex()
		idx.Load(m)
		first := idx.View("Nagios_host").chunks[0]
		d := m["host00005.example"]
		d.Upserts = slices.Clone(d.Upserts)
		d.Upserts[0].Parameters = mustParams(map[string]any{"address": "changed"})
		idx.Apply(d)
		same := idx.View("Nagios_host").chunks[0]
		Expect(same).ToNot(BeIdenticalTo(first), "Apply did not replace the chunk")
		Expect(unsafe.SliceData(same.tags)).To(BeIdenticalTo(unsafe.SliceData(first.tags)), "tags unchanged but the chunk's tag slice was rebuilt")
		d.Upserts[1].Tags = append(slices.Clone(d.Upserts[1].Tags), "brand_new")
		idx.Apply(d)
		grown := idx.View("Nagios_host").chunks[0]
		Expect(unsafe.SliceData(grown.tags)).ToNot(BeIdenticalTo(unsafe.SliceData(same.tags)), "a new tag reused the old tag slice")
		Expect(grown.has("brand_new") && !same.has("brand_new") && !first.has("brand_new")).To(BeTrue(),
			"brand_new: new chunk %v, old chunks %v %v; want only the new", grown.has("brand_new"), same.has("brand_new"), first.has("brand_new"))
	})
})
