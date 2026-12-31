package collect

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"math/rand/v2"
	"reflect"
	"slices"
	"sort"
	"sync"
	"unsafe"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/voxpupuli/vx-muro/internal/store"
	"github.com/voxpupuli/vx-muro/internal/wire"
)

func res(typ, title string, tags []string, params map[string]any) wire.Resource {
	return wire.Resource{Type: typ, Title: title, Exported: true, Tags: tags, Parameters: mustParams(params)}
}

// mustParams is wire.ParamsOf for parameters a test knows are canonicalisable.
func mustParams(m map[string]any) wire.Params {
	p, err := wire.ParamsOf(m)
	if err != nil {
		panic(err)
	}
	return p
}

// paramValue is the canonical JSON of r's parameter name.
func paramValue(r wire.Resource, name string) string {
	v, _ := r.Parameters.Get(name)
	return string(v)
}

func mustParse(raw string) Query {
	GinkgoHelper()
	q, err := Parse([]byte(raw))
	Expect(err).NotTo(HaveOccurred(), "Parse(%s)", raw)
	return q
}

func rowKeys(rows []Row) []string {
	var out []string
	for _, r := range rows {
		out = append(out, r.Certname+"|"+r.Environment+"|"+r.Resource.Type+"|"+r.Resource.Title)
	}
	return out
}

// collectFrom collects q from idx for a spec, which has nothing to cancel.
func collectFrom(idx *Index, q Query) ([]Row, string) {
	GinkgoHelper()
	rows, digest, err := idx.View(q.Type).Collect(context.Background(), q)
	Expect(err).NotTo(HaveOccurred())
	return rows, digest
}

var _ = Describe("Index", func() {
	It("collects sorted, filtered and excluding the host", func() {
		idx := NewIndex()
		idx.Apply(store.ExportDelta{Certname: "b", Environment: "production", Upserts: []wire.Resource{
			res("Sshkey", "z", []string{"ssh"}, nil),
			res("Sshkey", "a", []string{"ssh"}, nil),
			res("Nagios_host", "b", nil, nil),
		}})
		idx.Apply(store.ExportDelta{Certname: "a", Environment: "dev", Upserts: []wire.Resource{
			res("Sshkey", "m", []string{"other"}, nil),
			res("Sshkey", "n", []string{"ssh"}, nil),
		}})
		idx.Apply(store.ExportDelta{Certname: "c", Environment: "production", Upserts: []wire.Resource{
			res("Sshkey", "c", []string{"ssh"}, nil),
		}})

		rows, _ := collectFrom(idx, mustParse(`["and",["=","type","Sshkey"],["=","exported",true],["not",["=","certname","c"]],["=","tag","ssh"]]`))
		Expect(rowKeys(rows)).To(Equal([]string{"a|dev|Sshkey|n", "b|production|Sshkey|a", "b|production|Sshkey|z"}))

		rows, _ = collectFrom(idx, mustParse(`["and",["=","type","sshkey"],["=","exported",true],["not",["=","certname","c"]]]`))
		Expect(rows).To(BeEmpty(), "type compares exactly; got %v", rowKeys(rows))
	})

	It("applies deletes, upserts and environment changes", func() {
		idx := NewIndex()
		q := mustParse(`["and",["=","type","Sshkey"],["=","exported",true],["not",["=","certname","x"]]]`)
		idx.Apply(store.ExportDelta{Certname: "h", Environment: "e1", Upserts: []wire.Resource{
			res("Sshkey", "a", nil, map[string]any{"v": "1"}), res("Sshkey", "b", nil, nil),
		}})
		idx.Apply(store.ExportDelta{Certname: "h", Environment: "e1",
			Upserts: []wire.Resource{res("Sshkey", "a", nil, map[string]any{"v": "2"})},
			Deletes: []wire.Ref{{Type: "Sshkey", Title: "b"}}})
		rows, _ := collectFrom(idx, q)
		Expect(rowKeys(rows)).To(Equal([]string{"h|e1|Sshkey|a"}))
		Expect(paramValue(rows[0].Resource, "v")).To(Equal(`"2"`), "upsert did not replace: %s", rows[0].Resource.Parameters.AppendCanonical(nil))

		idx.Apply(store.ExportDelta{Certname: "h", Environment: "e2"})
		rows, _ = collectFrom(idx, q)
		Expect(rowKeys(rows)).To(Equal([]string{"h|e2|Sshkey|a"}), "environment-only delta")

		idx.RemoveHost("h")
		rows, _ = collectFrom(idx, q)
		Expect(rows).To(BeEmpty(), "after RemoveHost: %v", rowKeys(rows))

		// Reactivation re-sends every current export as upserts.
		idx.Apply(store.ExportDelta{Certname: "h", Environment: "e2", Upserts: []wire.Resource{res("Sshkey", "a", nil, nil)}})
		idx.Apply(store.ExportDelta{Certname: "h", Environment: "e2", Upserts: []wire.Resource{res("Sshkey", "a", nil, nil)}})
		rows, _ = collectFrom(idx, q)
		Expect(rowKeys(rows)).To(Equal([]string{"h|e2|Sshkey|a"}), "after reactivation")
	})

	It("iterates over every export of a type in Collect's order", func() {
		idx := NewIndex()
		for _, h := range []string{"c", "a", "b"} {
			idx.Apply(store.ExportDelta{Certname: h, Environment: "production", Upserts: []wire.Resource{
				res("Sshkey", h+"2", []string{"ssh"}, nil), res("Sshkey", h+"1", nil, nil), res("Nagios_host", h, nil, nil),
			}})
		}
		collected, _ := collectFrom(idx, Query{Type: "Sshkey"})
		var all []Row
		for row := range idx.View("Sshkey").All() {
			all = append(all, *row)
		}
		Expect(all).To(Equal(collected))
		Expect(all).To(HaveLen(6))

		var first []Row
		for row := range idx.View("Sshkey").All() {
			first = append(first, *row)
			if len(first) == 3 {
				break
			}
		}
		Expect(first).To(Equal(collected[:3]), "stopped early")
		for row := range idx.View("Absent").All() {
			Fail("a type without exports has row " + row.Resource.Title)
		}
	})

	It("returns no rows but the full digest when only the excluded host matches", func() {
		idx := NewIndex()
		idx.Apply(store.ExportDelta{Certname: "a", Environment: "p", Upserts: []wire.Resource{res("Sshkey", "a", nil, nil)}})
		rows, got := collectFrom(idx, mustParse(`["and",["=","type","Sshkey"],["=","exported",true],["not",["=","certname","a"]]]`))
		_, want := collectFrom(idx, mustParse(`["and",["=","type","Sshkey"],["=","exported",true],["not",["=","certname","x"]]]`))
		Expect(rows).To(BeEmpty(), "rows")
		Expect(got).To(Equal(want), "digest")
	})

	It("returns no rows and the empty-array digest when nothing matches", func() {
		idx := NewIndex()
		idx.Apply(store.ExportDelta{Certname: "a", Environment: "p", Upserts: []wire.Resource{res("Sshkey", "a", nil, nil)}})
		rows, got := collectFrom(idx, mustParse(`["and",["=","type","Sshkey"],["=","exported",true],["not",["=","certname","x"]],["=","tag","nosuchtag"]]`))
		want := sha256.Sum256([]byte("[]"))
		Expect(rows).To(BeEmpty(), "rows")
		Expect(got).To(Equal(hex.EncodeToString(want[:])), "digest")
	})

	It("includes the excluded host in the digest", func() {
		idx := NewIndex()
		idx.Apply(store.ExportDelta{Certname: "a", Environment: "p", Upserts: []wire.Resource{res("Sshkey", "a", nil, nil)}})
		idx.Apply(store.ExportDelta{Certname: "b", Environment: "p", Upserts: []wire.Resource{res("Sshkey", "b", nil, nil)}})
		byA := mustParse(`["and",["=","type","Sshkey"],["=","exported",true],["not",["=","certname","a"]]]`)
		byB := mustParse(`["and",["=","type","Sshkey"],["=","exported",true],["not",["=","certname","b"]]]`)

		rowsA, dA := collectFrom(idx, byA)
		rowsB, dB := collectFrom(idx, byB)
		Expect(dA).NotTo(BeEmpty())
		Expect(dB).To(Equal(dA), "digests differ across excluded host")
		Expect(rowKeys(rowsA)).To(Equal([]string{"b|p|Sshkey|b"}), "rows excluding a")
		Expect(rowKeys(rowsB)).To(Equal([]string{"a|p|Sshkey|a"}), "rows excluding b")

		idx.Apply(store.ExportDelta{Certname: "a", Environment: "p", Upserts: []wire.Resource{res("Sshkey", "a", nil, map[string]any{"k": "v"})}})
		_, d := collectFrom(idx, byA)
		Expect(d).NotTo(Equal(dA), "digest unchanged after the excluded host's export body changed")
		_, empty := collectFrom(NewIndex(), byA)
		Expect(empty).NotTo(BeEmpty())
		Expect(empty).NotTo(Equal(dA), "empty match digest")
	})
})

// model is the expected per-host export state, maintained alongside the index.
type model map[string]store.ExportDelta

func (m model) apply(d store.ExportDelta) {
	cur := m[d.Certname]
	byRef := map[wire.Ref]wire.Resource{}
	for _, r := range cur.Upserts {
		byRef[r.Ref()] = r
	}
	for _, ref := range d.Deletes {
		delete(byRef, ref)
	}
	for _, r := range d.Upserts {
		byRef[r.Ref()] = r
	}
	var ups []wire.Resource
	for _, r := range byRef {
		ups = append(ups, r)
	}
	sort.Slice(ups, func(i, j int) bool {
		if ups[i].Type != ups[j].Type {
			return ups[i].Type < ups[j].Type
		}
		return ups[i].Title < ups[j].Title
	})
	m[d.Certname] = store.ExportDelta{Certname: d.Certname, Environment: d.Environment, Upserts: ups}
}

func randomDelta(rng *rand.Rand, m model) store.ExportDelta {
	types := []string{"Sshkey", "Nagios_host", "File"}
	tags := []string{"a", "b", "c"}
	host := fmt.Sprintf("h%d", rng.IntN(6))
	d := store.ExportDelta{Certname: host, Environment: fmt.Sprintf("env%d", rng.IntN(2))}
	for range rng.IntN(5) {
		r := res(types[rng.IntN(len(types))], fmt.Sprintf("t%d", rng.IntN(8)),
			[]string{tags[rng.IntN(len(tags))]}, map[string]any{"p": fmt.Sprint(rng.IntN(3))})
		d.Upserts = append(d.Upserts, r)
	}
	for _, r := range m[host].Upserts {
		if rng.IntN(3) == 0 {
			d.Deletes = append(d.Deletes, r.Ref())
		}
	}
	// A delete never names a ref the same delta upserts.
	up := map[wire.Ref]bool{}
	for _, r := range d.Upserts {
		up[r.Ref()] = true
	}
	kept := d.Deletes[:0]
	for _, ref := range d.Deletes {
		if !up[ref] {
			kept = append(kept, ref)
		}
	}
	d.Deletes = kept
	return d
}

var _ = Describe("Index", func() {
	It("rebuilds to the same state as incremental application", func() {
		rng := rand.New(rand.NewPCG(1, 2))
		inc := NewIndex()
		m := model{}
		for i := range 50 {
			if i%13 == 12 {
				host := fmt.Sprintf("h%d", rng.IntN(6))
				inc.RemoveHost(host)
				delete(m, host)
				continue
			}
			d := randomDelta(rng, m)
			inc.Apply(d)
			m.apply(d)
		}
		loaded := NewIndex()
		loaded.Load(m)

		queries := []string{}
		for _, typ := range []string{"Sshkey", "Nagios_host", "File", "Absent"} {
			for _, excl := range []string{"h0", "h3", "nobody"} {
				base := fmt.Sprintf(`["and",["=","type",%q],["=","exported",true],["not",["=","certname",%q]]`, typ, excl)
				queries = append(queries, base+"]", base+`,["=","tag","a"]]`,
					base+`,["or",["=",["parameter","p"],"1"],["=","title","t3"]]]`)
			}
		}
		nonEmpty := 0
		for _, raw := range queries {
			q := mustParse(raw)
			gotRows, gotDigest := collectFrom(inc, q)
			wantRows, wantDigest := collectFrom(loaded, q)
			Expect(reflect.DeepEqual(gotRows, wantRows) && gotDigest == wantDigest).To(BeTrue(),
				"%s:\n incremental %v %s\n loaded      %v %s", raw, rowKeys(gotRows), gotDigest, rowKeys(wantRows), wantDigest)
			if len(gotRows) > 0 {
				nonEmpty++
			}
		}
		Expect(nonEmpty).To(BeNumerically(">=", len(queries)/3), "only %d of %d queries matched anything; test data too sparse", nonEmpty, len(queries))
	})

	It("replaces its state on Load", func() {
		idx := NewIndex()
		idx.Apply(store.ExportDelta{Certname: "old", Environment: "p", Upserts: []wire.Resource{res("Sshkey", "o", nil, nil)}})
		idx.Load(map[string]store.ExportDelta{"new": {Certname: "new", Environment: "p", Upserts: []wire.Resource{res("Sshkey", "n", nil, nil)}}})
		rows, _ := collectFrom(idx, mustParse(`["and",["=","type","Sshkey"],["=","exported",true],["not",["=","certname","x"]]]`))
		Expect(rowKeys(rows)).To(Equal([]string{"new|p|Sshkey|n"}))
	})

	// Checks, under -race, that readers see whole snapshots: every delta
	// re-sends all of one host's exports with a shared "gen" parameter, so
	// the rows of one host in one Collect share a generation.
	It("serves whole snapshots to Collect during Apply", func() {
		idx := NewIndex()
		q := mustParse(`["and",["=","type","Sshkey"],["=","exported",true],["not",["=","certname","h0"]]]`)
		var wg sync.WaitGroup
		stop := make(chan struct{})
		for range 4 {
			wg.Go(func() {
				defer GinkgoRecover()
				for {
					select {
					case <-stop:
						return
					default:
					}
					rows, _ := collectFrom(idx, q)
					for i := 1; i < len(rows); i++ {
						a, b := rows[i-1], rows[i]
						Expect(a.Certname > b.Certname || (a.Certname == b.Certname && a.Resource.Title >= b.Resource.Title)).To(BeFalse(),
							"rows out of order: %v", rowKeys(rows))
						if a.Certname == b.Certname {
							Expect(paramValue(b.Resource, "gen")).To(Equal(paramValue(a.Resource, "gen")),
								"host %s seen at generations %s and %s in one Collect", a.Certname, paramValue(a.Resource, "gen"), paramValue(b.Resource, "gen"))
						}
					}
				}
			})
		}
		rng := rand.New(rand.NewPCG(3, 4))
		current := map[string][]wire.Ref{}
		for gen := range 2000 {
			host := fmt.Sprintf("h%d", rng.IntN(6))
			if gen%17 == 16 {
				idx.RemoveHost(host)
				delete(current, host)
				continue
			}
			d := store.ExportDelta{Certname: host, Environment: "p"}
			keep := map[wire.Ref]bool{}
			for i := range 8 {
				if rng.IntN(2) == 0 {
					r := res("Sshkey", fmt.Sprintf("t%d", i), nil, map[string]any{"gen": fmt.Sprint(gen)})
					d.Upserts = append(d.Upserts, r)
					keep[r.Ref()] = true
				}
			}
			for _, ref := range current[host] {
				if !keep[ref] {
					d.Deletes = append(d.Deletes, ref)
				}
			}
			current[host] = current[host][:0]
			for _, r := range d.Upserts {
				current[host] = append(current[host], r.Ref())
			}
			idx.Apply(d)
		}
		close(stop)
		wg.Wait()
	})

	// Checks, under -race, that collections racing chunk splits, merges and
	// block replacements each see one whole snapshot: rows sorted with no
	// (certname, title) twice, and a digest equal to that of an index Loaded
	// with exactly those rows plus the excluded host's.
	It("serves whole snapshots to Collect during churn", func() {
		const hosts, stable = 600, "host0300"
		host := func(h int) string { return fmt.Sprintf("host%04d", h) }
		delta := func(h, gen int) store.ExportDelta {
			c := host(h)
			tags := []string{"sshkey", fmt.Sprintf("g%d", h%3)}
			return store.ExportDelta{Certname: c, Environment: "p", Upserts: []wire.Resource{
				res("Sshkey", c+"-a", tags, map[string]any{"key": fmt.Sprint(c, gen)}), res("Sshkey", c+"-b", tags, nil)}}
		}
		idx := NewIndex()
		idx.Apply(delta(300, 0))
		base := `["and",["=","type","Sshkey"],["=","exported",true],["not",["=","certname","` + stable + `"]]`
		queries := []Query{mustParse(base + "]"), mustParse(base + `,["=","tag","g1"]]`)}

		var wg sync.WaitGroup
		stop := make(chan struct{})
		for r := range 4 {
			q := queries[r%len(queries)]
			wg.Go(func() {
				defer GinkgoRecover()
				for {
					rows, digest := collectFrom(idx, q)
					m := map[string]store.ExportDelta{stable: delta(300, 0)}
					for i, row := range rows {
						if i > 0 {
							a := rows[i-1]
							Expect(a.Certname > row.Certname || (a.Certname == row.Certname && a.Resource.Title >= row.Resource.Title)).To(BeFalse(),
								"rows out of order or repeated: %v then %v", rowKeys(rows[i-1:i]), rowKeys(rows[i:i+1]))
						}
						d := m[row.Certname]
						d.Certname, d.Environment = row.Certname, row.Environment
						d.Upserts = append(d.Upserts, row.Resource)
						m[row.Certname] = d
					}
					ref := NewIndex()
					ref.Load(m)
					_, want := collectFrom(ref, q)
					Expect(digest).To(Equal(want), "digest over %d rows: not one snapshot", len(rows))
					select {
					case <-stop:
						return
					default:
					}
				}
			})
		}
		rng := rand.New(rand.NewPCG(5, 6))
		chunks := func() int { return len((*idx.snap.Load())["Sshkey"]) }
		most, merges := 0, 0
		for range 3 {
			perm := rng.Perm(hosts)
			for i, h := range perm {
				if host(h) != stable {
					idx.Apply(delta(h, 0))
					most = max(most, chunks())
				}
				// Replace a host inserted earlier in this round.
				if again := perm[rng.IntN(i+1)]; host(again) != stable {
					idx.Apply(delta(again, i))
				}
			}
			for h := range hosts {
				if host(h) != stable {
					before := chunks()
					idx.RemoveHost(host(h))
					if chunks() < before {
						merges++
					}
				}
			}
		}
		close(stop)
		wg.Wait()
		Expect(most).To(BeNumerically(">=", 5), "at most %d chunks, %d merges: churn did not split and merge", most, merges)
		Expect(merges).NotTo(BeZero(), "at most %d chunks, %d merges: churn did not split and merge", most, merges)
	})

	It("carries each row's digest", func() {
		idx := NewIndex()
		r := res("Sshkey", "a", []string{"ssh"}, map[string]any{"key": "k"})
		idx.Apply(store.ExportDelta{Certname: "b", Environment: "production", Upserts: []wire.Resource{r}})
		rows, _ := collectFrom(idx, mustParse(`["and",["=","type","Sshkey"],["=","exported",true],["not",["=","certname","c"]]]`))
		want := r.BodyDigest()
		Expect(rows).To(HaveLen(1))
		Expect(rows[0].Digest).To(Equal(want))
	})

	// Checks the copy-on-write layout: a one-host write replaces that host's
	// block of each touched type in a copy of the one chunk holding it,
	// shares every other chunk, block and untouched type, and leaves the old
	// snapshot intact.
	It("copies only the changed block on Apply", func() {
		m := map[string]store.ExportDelta{}
		for h := range 200 {
			c := fmt.Sprintf("host%04d", h*2)
			m[c] = store.ExportDelta{Certname: c, Environment: "p", Upserts: []wire.Resource{
				res("Sshkey", "s-"+c, nil, nil), res("File", "f-"+c, nil, nil)}}
		}
		idx := NewIndex()
		idx.Load(m)
		certs := func(cs []*chunk) (out []string) {
			for _, c := range cs {
				for _, b := range c.blocks {
					out = append(out, b.certname)
				}
			}
			return out
		}
		s0 := *idx.snap.Load()
		oldSshkey := certs(s0["Sshkey"])
		Expect(s0["Sshkey"]).To(HaveLen(4), "Load made %d Sshkey chunks of 200 blocks, want 4", len(s0["Sshkey"]))

		// host0140 is block 70: chunk 1, position 6.
		idx.Apply(store.ExportDelta{Certname: "host0140", Environment: "p", Upserts: []wire.Resource{res("Sshkey", "s2-host0140", nil, nil)}})
		s1 := *idx.snap.Load()
		Expect(&s1["File"][0]).To(BeIdenticalTo(&s0["File"][0]), "untouched type's chunk slice was copied")
		for i, c := range s1["Sshkey"] {
			if i == 1 {
				Expect(c).ToNot(BeIdenticalTo(s0["Sshkey"][i]), "chunk %d shared", i)
			} else {
				Expect(c).To(BeIdenticalTo(s0["Sshkey"][i]), "chunk %d shared", i)
			}
		}
		for i, b := range s1["Sshkey"][1].blocks {
			if i == 6 {
				Expect(b).ToNot(BeIdenticalTo(s0["Sshkey"][1].blocks[i]), "chunk 1 block %d (%s) shared", i, b.certname)
			} else {
				Expect(b).To(BeIdenticalTo(s0["Sshkey"][1].blocks[i]), "chunk 1 block %d (%s) shared", i, b.certname)
			}
		}
		b0, b1 := s0["Sshkey"][1].blocks[6], s1["Sshkey"][1].blocks[6]
		Expect(b1.certname).To(Equal("host0140"), "changed block")
		Expect(b1.rows).To(HaveLen(2), "changed block %s: new rows", b1.certname)
		Expect(b0.rows).To(HaveLen(1), "changed block %s: old rows", b1.certname)

		idx.Apply(store.ExportDelta{Certname: "host0141", Environment: "p", Upserts: []wire.Resource{res("Sshkey", "s-host0141", nil, nil)}})
		idx.Apply(store.ExportDelta{Certname: "host9999", Environment: "p", Upserts: []wire.Resource{res("Sshkey", "s-host9999", nil, nil)}})
		idx.Apply(store.ExportDelta{Certname: "a", Environment: "p", Upserts: []wire.Resource{res("Sshkey", "s-a", nil, nil)}})
		idx.Apply(store.ExportDelta{Certname: "host0002", Environment: "p", Deletes: []wire.Ref{{Type: "Sshkey", Title: "s-host0002"}}})
		idx.RemoveHost("host0000")
		s2 := *idx.snap.Load()
		want := append([]string{"a"}, oldSshkey[2:]...)
		want = slices.Insert(want, slices.Index(want, "host0142"), "host0141")
		want = append(want, "host9999")
		Expect(certs(s2["Sshkey"])).To(Equal(want), "Sshkey blocks")
		got := certs(s2["File"])
		Expect(got).To(HaveLen(199), "File blocks")
		Expect(got[0]).To(Equal("host0002"), "File blocks start")
		Expect(certs(s0["Sshkey"])).To(Equal(oldSshkey), "old snapshot changed")
		Expect(s0["Sshkey"][1].blocks[6].rows).To(HaveLen(1), "old snapshot's block changed")

		for c := range m {
			idx.RemoveHost(c)
		}
		Expect(*idx.snap.Load()).NotTo(HaveKey("File"), "type with no blocks left is still in the snapshot")
	})

	// Checks that Load gives each block its own rows array: blocks sharing
	// one array would keep every replaced host's stale rows alive while any
	// unchanged host's block remains. Host a's rows are a large allocation
	// (over 32 KiB) whose end is not page-aligned, so a separately
	// allocated block cannot start where it ends; only a shared array puts
	// b's rows there.
	It("gives Load-time blocks their own rows", func() {
		size := unsafe.Sizeof(entry{})
		n := int(32<<10/size) + 1
		for uintptr(n)*size%8192 == 0 {
			n++
		}
		m := map[string]store.ExportDelta{"b": {Certname: "b", Environment: "p", Upserts: []wire.Resource{res("Sshkey", "b", nil, nil)}}}
		a := store.ExportDelta{Certname: "a", Environment: "p"}
		for i := range n {
			a.Upserts = append(a.Upserts, res("Sshkey", fmt.Sprintf("a%05d", i), nil, nil))
		}
		m["a"] = a
		idx := NewIndex()
		idx.Load(m)
		chunks := (*idx.snap.Load())["Sshkey"]
		Expect(chunks).To(HaveLen(1), "chunks")
		blocks := chunks[0].blocks
		Expect(blocks).To(HaveLen(2), "blocks")
		Expect(blocks[0].rows).To(HaveLen(n), "block a rows")
		Expect(blocks[1].rows).To(HaveLen(1), "block b rows")
		end := uintptr(unsafe.Pointer(unsafe.SliceData(blocks[0].rows))) + uintptr(n)*size
		Expect(end).NotTo(Equal(uintptr(unsafe.Pointer(&blocks[1].rows[0]))), "Load-time blocks a and b share one rows array")
	})

	// Each row carries the digest of the copy a collecting catalog holds
	// (wire.Resource.Collected), computed once when the export is indexed.
	It("carries the collected digest on each row", func() {
		idx := NewIndex()
		e := res("Sshkey", "a", []string{"sshkey"}, map[string]any{"key": "K"})
		e.File, e.Line = "/site.pp", 3
		idx.Apply(store.ExportDelta{Certname: "a", Upserts: []wire.Resource{e}})
		rows, _ := collectFrom(idx, Query{Type: "Sshkey"})
		Expect(rows).To(HaveLen(1))
		want := e.Collected().BodyDigest()
		Expect(rows[0].CollectedDigest).To(Equal(want), "CollectedDigest")
		Expect(rows[0].CollectedDigest).NotTo(Equal(rows[0].Digest), "CollectedDigest equals the export digest")
	})

	It("lists its types", func() {
		idx := NewIndex()
		Expect(idx.Types()).To(BeEmpty(), "empty index Types")
		idx.Apply(store.ExportDelta{Certname: "a", Upserts: []wire.Resource{res("Sshkey", "a", nil, nil), res("File", "f", nil, nil)}})
		idx.Apply(store.ExportDelta{Certname: "b", Upserts: []wire.Resource{res("Sshkey", "b", nil, nil)}})
		Expect(idx.Types()).To(Equal([]string{"File", "Sshkey"}))
		idx.RemoveHost("a")
		Expect(idx.Types()).To(Equal([]string{"Sshkey"}), "Types after removing a")
	})

	// A delta with nothing to upsert for a host the index does not know (a
	// catalog applied to a host that stays deactivated, or that exports
	// nothing) leaves no entry for it.
	It("keeps no entry for an unknown host with nothing to upsert", func() {
		idx := NewIndex()
		idx.Apply(store.ExportDelta{Certname: "d", Environment: "production"})
		idx.Apply(store.ExportDelta{Certname: "e", Environment: "production", Deletes: []wire.Ref{{Type: "Sshkey", Title: "x"}}})
		Expect(idx.hosts).To(BeEmpty(), "host entries")
		idx.Apply(store.ExportDelta{Certname: "d", Environment: "dev", Upserts: []wire.Resource{res("Sshkey", "k", nil, nil)}})
		rows, _ := collectFrom(idx, Query{Type: "Sshkey"})
		Expect(rows).To(HaveLen(1), "after an upsert: %+v, want d's export in dev", rows)
		Expect(rows[0].Environment).To(Equal("dev"), "after an upsert")
	})

	// One host's block larger than the interval between checks, so that a
	// check per block alone would evaluate all of it.
	It("stops evaluating soon after its context is cancelled", func() {
		idx := NewIndex()
		rs := make([]wire.Resource, 4*ctxCheckRows)
		for i := range rs {
			rs[i] = res("Sshkey", fmt.Sprintf("k%05d", i), nil, nil)
		}
		idx.Apply(store.ExportDelta{Certname: "h", Environment: "e", Upserts: rs})
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		visited := 0
		err := idx.View("Sshkey").each(ctx, Query{Type: "Sshkey"}, func(*entry) {
			visited++
			cancel()
		})
		Expect(err).To(MatchError(context.Canceled))
		Expect(visited).To(BeNumerically("<=", ctxCheckRows), "of %d rows", len(rs))

		rows, digest, err := idx.View("Sshkey").Collect(ctx, Query{Type: "Sshkey"})
		Expect(err).To(MatchError(context.Canceled))
		Expect(rows).To(BeEmpty())
		Expect(digest).To(BeEmpty())
	})

	// A filter that rules every chunk out by its tags still costs its size once
	// a chunk.
	It("returns its context's error when tag pruning skips every chunk", func() {
		idx := NewIndex()
		idx.Apply(store.ExportDelta{Certname: "h", Environment: "e", Upserts: []wire.Resource{res("Sshkey", "k", []string{"ssh"}, nil)}})
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		q := mustParse(`["and",["=","type","Sshkey"],["=","exported",true],["not",["=","certname","x"]],["=","tag","nosuchtag"]]`)
		_, digest, err := idx.View(q.Type).Collect(ctx, q)
		Expect(err).To(MatchError(context.Canceled))
		Expect(digest).To(BeEmpty())
	})

	// Apply canonicalises only the upserted resource: kept entries keep
	// their canonical parameter maps, also across an environment change.
	It("reuses unchanged entries on Apply", func() {
		idx := NewIndex()
		param := func(v string) map[string]any { return map[string]any{"v": v} }
		idx.Apply(store.ExportDelta{Certname: "h", Environment: "e1", Upserts: []wire.Resource{
			res("Sshkey", "a", nil, param("1")), res("Sshkey", "b", nil, param("1")), res("Sshkey", "c", nil, param("1")),
		}})
		ptr := func(title string) uintptr {
			GinkgoHelper()
			e, ok := idx.hosts["h"].entries[wire.Ref{Type: "Sshkey", Title: title}]
			Expect(ok).To(BeTrue(), "no entry for %s", title)
			return reflect.ValueOf(e.params).Pointer()
		}
		a0, b0, c0 := ptr("a"), ptr("b"), ptr("c")
		published := func(title string) (e entry) {
			Expect(idx.View("Sshkey").each(context.Background(), Query{Type: "Sshkey"}, func(p *entry) {
				if p.Resource.Title == title {
					e = *p
				}
			})).To(Succeed())
			return e
		}
		oldA := published("a")

		idx.Apply(store.ExportDelta{Certname: "h", Environment: "e1",
			Upserts: []wire.Resource{res("Sshkey", "a", nil, param("2"))}})
		Expect(ptr("b") == b0 && ptr("c") == c0).To(BeTrue(), "unchanged entries were rebuilt")
		Expect(ptr("a")).NotTo(Equal(a0), "upserted entry was not rebuilt")
		newA := published("a")
		Expect(newA.params["v"]).To(Equal(`"2"`), "published a: params %v digest %s, was params %v digest %s", newA.params, newA.Digest, oldA.params, oldA.Digest)
		Expect(newA.Digest).NotTo(Equal(oldA.Digest), "published a digest")
		Expect(oldA.params["v"]).To(Equal(`"1"`), "old published a params")
		q := mustParse(`["and",["=","type","Sshkey"],["=","exported",true],["not",["=","certname","x"]]]`)
		rows, _ := collectFrom(idx, q)
		Expect(rowKeys(rows)).To(Equal([]string{"h|e1|Sshkey|a", "h|e1|Sshkey|b", "h|e1|Sshkey|c"}))

		idx.Apply(store.ExportDelta{Certname: "h", Environment: "e2"})
		Expect(ptr("b")).To(Equal(b0), "environment change rebuilt canonical parts")
		rows, _ = collectFrom(idx, q)
		Expect(rowKeys(rows)).To(Equal([]string{"h|e2|Sshkey|a", "h|e2|Sshkey|b", "h|e2|Sshkey|c"}), "after environment change")

		// An environment change and an upsert in one delta.
		oldB := published("b")
		idx.Apply(store.ExportDelta{Certname: "h", Environment: "e3",
			Upserts: []wire.Resource{res("Sshkey", "b", nil, param("3"))}})
		Expect(ptr("c")).To(Equal(c0), "environment change with an upsert rebuilt an unchanged entry's canonical parts")
		Expect(ptr("b")).NotTo(Equal(b0), "upserted entry was not rebuilt")
		newB := published("b")
		Expect(newB.params["v"]).To(Equal(`"3"`), "published b params")
		Expect(newB.Digest).NotTo(Equal(oldB.Digest), "published b digest")
		Expect(newB.Environment).To(Equal("e3"), "published b environment")
		rows, _ = collectFrom(idx, q)
		Expect(rowKeys(rows)).To(Equal([]string{"h|e3|Sshkey|a", "h|e3|Sshkey|b", "h|e3|Sshkey|c"}), "after environment change with an upsert")
	})
})

var _ = Describe("View.Each", func() {
	var idx *Index

	BeforeEach(func() {
		idx = NewIndex()
		for _, c := range []string{"b", "a", "c"} {
			idx.Apply(store.ExportDelta{Certname: c, Environment: "production", Upserts: []wire.Resource{
				res("Sshkey", "z-"+c, []string{"ssh"}, nil),
				res("Sshkey", "m-"+c, []string{"other"}, nil),
			}})
		}
	})

	DescribeTable("yields what Collect returns",
		func(query string, want []string) {
			q := mustParse(query)
			var got []Row
			Expect(idx.View(q.Type).Each(context.Background(), q, func(r *Row) { got = append(got, *r) })).To(Succeed())
			Expect(rowKeys(got)).To(Equal(want))
			rows, _ := collectFrom(idx, q)
			Expect(got).To(Equal(rows))
		},
		Entry("filtered, without the excluded host's exports",
			`["and",["=","type","Sshkey"],["=","exported",true],["not",["=","certname","b"]],["=","tag","ssh"]]`,
			[]string{"a|production|Sshkey|z-a", "c|production|Sshkey|z-c"}),
		Entry("unfiltered",
			`["and",["=","type","Sshkey"],["=","exported",true],["not",["=","certname","a"]]]`,
			[]string{"b|production|Sshkey|m-b", "b|production|Sshkey|z-b", "c|production|Sshkey|m-c", "c|production|Sshkey|z-c"}),
	)

	It("yields nothing and returns the context's error once it has ended", func() {
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		q := Query{Type: "Sshkey"}
		calls := 0
		Expect(idx.View(q.Type).Each(ctx, q, func(*Row) { calls++ })).To(MatchError(context.Canceled))
		Expect(calls).To(BeZero())
	})
})

// Pins Collect's digests on a fixed dataset: the digest is recorded per
// collector and compared across restarts and versions, so any change to how
// it is computed is a behaviour change.
var _ = Describe("Collect's pinned digests", Ordered, func() {
	var idx *Index
	BeforeAll(func() {
		idx = NewIndex()
		for h := range 5 {
			c := fmt.Sprintf("host%d.example", h)
			d := store.ExportDelta{Certname: c, Environment: "production"}
			for i := range 3 {
				d.Upserts = append(d.Upserts,
					res("Sshkey", fmt.Sprintf("%s-%d", c, i), []string{"ssh"}, map[string]any{"grp": fmt.Sprintf("g%d", (h+i)%2)}),
					res("Nagios_host", fmt.Sprintf("n\"%dé", i), nil, nil))
			}
			idx.Apply(d)
		}
	})

	DescribeTable("digest",
		func(query, want string) {
			_, got := collectFrom(idx, mustParse(query))
			Expect(got).To(Equal(want), "%s: digest", query)
		},
		Entry(`["and",["=","type","Sshkey"],["=","exported",true],["not",["=","certname","host1.example"]]]`, `["and",["=","type","Sshkey"],["=","exported",true],["not",["=","certname","host1.example"]]]`, "1a138e2357ee2dba618515add3b4a1efdf29ed1ce2cc117f8d62d2e58ae64c98"),
		Entry(`["and",["=","type","Sshkey"],["=","exported",true],["not",["=","certname","x"]],["=",["parameter","grp"],"g1"]]`, `["and",["=","type","Sshkey"],["=","exported",true],["not",["=","certname","x"]],["=",["parameter","grp"],"g1"]]`, "447cdc6bd59859b5e47e904263638225e6c8102eb0bf61d61d9c408b558482af"),
		Entry(`["and",["=","type","Nagios_host"],["=","exported",true],["not",["=","certname","x"]]]`, `["and",["=","type","Nagios_host"],["=","exported",true],["not",["=","certname","x"]]]`, "92760bb5be35a3bc243793b32bb3cc35347c53b60582b7f171f58d23e441d187"),
		Entry(`["and",["=","type","Sshkey"],["=","exported",true],["not",["=","certname","x"]],["=","tag","ssh"]]`, `["and",["=","type","Sshkey"],["=","exported",true],["not",["=","certname","x"]],["=","tag","ssh"]]`, "1a138e2357ee2dba618515add3b4a1efdf29ed1ce2cc117f8d62d2e58ae64c98"),
		Entry(`["and",["=","type","Sshkey"],["=","exported",true],["not",["=","certname","x"]],["or",["=","tag","ssh"],["=",["parameter","grp"],"g1"]]]`, `["and",["=","type","Sshkey"],["=","exported",true],["not",["=","certname","x"]],["or",["=","tag","ssh"],["=",["parameter","grp"],"g1"]]]`, "1a138e2357ee2dba618515add3b4a1efdf29ed1ce2cc117f8d62d2e58ae64c98"),
		Entry(`["and",["=","type","Sshkey"],["=","exported",true],["not",["=","certname","x"]],["=","tag","nosuchtag"]]`, `["and",["=","type","Sshkey"],["=","exported",true],["not",["=","certname","x"]],["=","tag","nosuchtag"]]`, "4f53cda18c2baa0c0354bb5f9a3ecbe5ed12ab4d8e11ba873c2f11161202b945"),
		Entry(`["and",["=","type","Sshkey"],["=","exported",true],["not",["=","certname","x"]],["or",["=","tag","nosuchtag"],["=",["parameter","grp"],"g1"]]]`, `["and",["=","type","Sshkey"],["=","exported",true],["not",["=","certname","x"]],["or",["=","tag","nosuchtag"],["=",["parameter","grp"],"g1"]]]`, "447cdc6bd59859b5e47e904263638225e6c8102eb0bf61d61d9c408b558482af"),
		Entry(`["and",["=","type","Absent"],["=","exported",true],["not",["=","certname","x"]]]`, `["and",["=","type","Absent"],["=","exported",true],["not",["=","certname","x"]]]`, "4f53cda18c2baa0c0354bb5f9a3ecbe5ed12ab4d8e11ba873c2f11161202b945"),
	)
})

// mixedTags is the dataset of the mixed-tag digest specs and the row counts
// its construction implies.
type mixedTags struct {
	idx              *Index
	total            int
	has              map[string]int // rows per tag
	sshAndDB, dbOrG1 int
}

// Pins digests and row counts of tag filters over 240 hosts (several chunks
// of blocks) whose rows carry mixed tag sets: ssh and db exist only on the
// first 120 hosts (some rows have only db), so a pruned collection that
// drops some rows, or skips a chunk it should read, changes a count or
// digest. Tag "Web" is mixed-case: a tag filter lower-cases its operand, so
// tag=web and tag=Web match no row.
var _ = Describe("mixed-tag filters' pinned digests and row counts", Ordered, func() {
	var f *mixedTags
	BeforeAll(func() {
		f = &mixedTags{idx: NewIndex(), has: map[string]int{}}
		for h := range 240 {
			c := fmt.Sprintf("host%03d.example", h)
			var tags []string
			switch {
			case h < 120 && h%4 == 0:
				tags = []string{"Web"}
			case h < 120 && h%4 == 1:
				tags = []string{"ssh"}
			case h < 120 && h%4 == 2:
				tags = []string{"ssh", "db"}
			case h < 120 && h%8 == 3:
				tags = []string{"db"}
			case h >= 120 && h%2 == 0:
				tags = []string{"Web"}
			}
			d := store.ExportDelta{Certname: c, Environment: "production"}
			for i := range 2 {
				grp := fmt.Sprintf("g%d", (h+i)%3)
				d.Upserts = append(d.Upserts, res("Sshkey", fmt.Sprintf("%s-%d", c, i), tags, map[string]any{"grp": grp}))
				f.total++
				for _, tag := range tags {
					f.has[tag]++
				}
				if slices.Contains(tags, "ssh") && slices.Contains(tags, "db") {
					f.sshAndDB++
				}
				if slices.Contains(tags, "db") || grp == "g1" {
					f.dbOrG1++
				}
			}
			f.idx.Apply(d)
		}
	})

	DescribeTable("filter",
		func(filter, wantDigest string, wantRows func(*mixedTags) int) {
			const env = `["and",["=","type","Sshkey"],["=","exported",true],["not",["=","certname","x"]],%s]`
			rows, got := collectFrom(f.idx, mustParse(fmt.Sprintf(env, filter)))
			Expect(rows).To(HaveLen(wantRows(f)), "%s: row count", filter)
			Expect(got).To(Equal(wantDigest), "%s: digest", filter)
		},
		Entry(`["=","tag","ssh"]`, `["=","tag","ssh"]`, "ee422b9ecbbe21d395066d2e9ee7c6affafd941fc5bb35f02cb465a018a4aa02", func(f *mixedTags) int { return f.has["ssh"] }),
		Entry(`["=","tag","db"]`, `["=","tag","db"]`, "0afebab0b11a5ad9b77d38927964294dc42ed1c36d83fff2ffdbe14420c3086f", func(f *mixedTags) int { return f.has["db"] }),
		Entry(`["or",["=","tag","db"],["=",["parameter","grp"],"g1"]]`, `["or",["=","tag","db"],["=",["parameter","grp"],"g1"]]`, "7fabc44a7844786faa596be3dfc49f5517a6d561a352e0c5cd4d0631cd26be7e", func(f *mixedTags) int { return f.dbOrG1 }),
		Entry(`["not",["=","tag","ssh"]]`, `["not",["=","tag","ssh"]]`, "2289db0e11657fa105dc149b71a3ae84cb74806bdaba6f318894a9314ac21d56", func(f *mixedTags) int { return f.total - f.has["ssh"] }),
		Entry(`["and",["=","tag","ssh"],["=","tag","db"]]`, `["and",["=","tag","ssh"],["=","tag","db"]]`, "14dab78c145ed282fe3d9e0d594f5843cc46efc52378b40331556067c036c967", func(f *mixedTags) int { return f.sshAndDB }),
		Entry(`["=","tag","web"]`, `["=","tag","web"]`, "4f53cda18c2baa0c0354bb5f9a3ecbe5ed12ab4d8e11ba873c2f11161202b945", func(*mixedTags) int { return 0 }),
		Entry(`["=","tag","Web"]`, `["=","tag","Web"]`, "4f53cda18c2baa0c0354bb5f9a3ecbe5ed12ab4d8e11ba873c2f11161202b945", func(*mixedTags) int { return 0 }),
	)
})
