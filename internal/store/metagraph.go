package store

import (
	"crypto/sha256"
	"slices"
	"sort"
	"strconv"
	"strings"

	"github.com/voxpupuli/vx-muro/internal/wire"
)

// The metagraph: a host's collected resources are stored as references
// through its collection records, not as rows. docs/maintainer/architecture.md
// ("Collected resources: the metagraph") explains the representation.

// elisionPlan is which of a catalog's resources ReplaceCatalog leaves out
// of host_resources because a collection record stands for them.
type elisionPlan struct {
	// elided holds the resources a record stands for.
	elided map[wire.Ref]bool
	// records are the staged records with Materialises and MemberEdges set,
	// to be stored.
	records []CollectionRecord
	// digest covers elided and every record's member edges; nil when
	// nothing is elided.
	digest []byte
}

// planElision decides, from the catalog alone and the host's staged
// records, which resources to elide. It never guesses: a resource is elided
// only when
//
//   - the first record (in (type, filter) order) whose matched set holds its
//     (type, title) has the resource's exact body digest there, so it is
//     the collected copy of the current export (an override, a local
//     resource of the same type and title, or exporters that disagree do not
//     match);
//   - none of its edges joins it to another such resource; and
//   - its edges, with itself left out, are the edges most of that record's
//     candidates share (ties to the lowest encoding), which the record
//     stores once.
//
// Everything else is stored as an ordinary row. sums[i] is the body digest
// of c.Resources[i].
func planElision(c wire.Catalog, sums [][32]byte, staged []CollectionRecord) elisionPlan {
	records := slices.Clone(staged)
	sort.SliceStable(records, func(i, j int) bool {
		if records[i].Type != records[j].Type {
			return records[i].Type < records[j].Type
		}
		return records[i].Filter < records[j].Filter
	})
	plan := elisionPlan{records: records}
	for i := range records {
		records[i].Materialises, records[i].MemberEdges = false, nil
	}

	// At most every matched ref is claimed, and no more than the catalog has
	// resources; sizing the maps for that avoids regrowing them at
	// all-collect-all scale, where each holds thousands of refs.
	matchedRefs := 0
	for _, rec := range records {
		matchedRefs += len(rec.Matched)
	}
	claim := make(map[wire.Ref]int, min(matchedRefs, len(c.Resources))) // candidate -> record index
	for k, r := range c.Resources {
		if r.Exported {
			continue
		}
		ref := r.Ref()
		for i, rec := range records {
			if rec.Type != r.Type {
				continue
			}
			d, ok := rec.Matched[ref]
			if !ok {
				continue
			}
			if sum, ok := hexSum(d); ok && sum == sums[k] {
				claim[ref] = i
			}
			break
		}
	}
	// The plan is made: the matched sets, thousands of refs each at
	// all-collect-all scale, must not live on in the prepared catalog.
	for i := range records {
		records[i].Matched = nil
	}
	if len(claim) == 0 {
		return plan
	}

	edges := make(map[wire.Ref][]MemberEdge, len(claim))
	out := map[wire.Ref]bool{}
	for _, e := range c.Edges {
		_, src := claim[e.Source]
		_, dst := claim[e.Target]
		switch {
		case src && dst:
			out[e.Source], out[e.Target] = true, true
		case src:
			edges[e.Source] = append(edges[e.Source], MemberEdge{Relationship: e.Relationship, MemberIsSource: true, Other: e.Target})
		case dst:
			edges[e.Target] = append(edges[e.Target], MemberEdge{Relationship: e.Relationship, Other: e.Source})
		}
	}

	// Group each record's candidates by their edges.
	type group struct {
		edges   []MemberEdge
		members []wire.Ref
	}
	groups := make([]map[string]*group, len(records))
	for ref, i := range claim {
		if out[ref] {
			continue
		}
		es := edges[ref]
		sort.Slice(es, func(a, b int) bool { return memberEdgeLess(es[a], es[b]) })
		es = slices.Compact(es)
		key := memberEdgesKey(es)
		if groups[i] == nil {
			groups[i] = map[string]*group{}
		}
		g := groups[i][key]
		if g == nil {
			g = &group{edges: es}
			groups[i][key] = g
		}
		g.members = append(g.members, ref)
	}
	plan.elided = make(map[wire.Ref]bool, len(claim))
	for i, gs := range groups {
		var best *group
		var bestKey string
		for key, g := range gs {
			if best == nil || len(g.members) > len(best.members) || (len(g.members) == len(best.members) && key < bestKey) {
				best, bestKey = g, key
			}
		}
		if best == nil {
			continue
		}
		records[i].Materialises = true
		records[i].MemberEdges = best.edges
		if records[i].MemberEdges == nil {
			records[i].MemberEdges = []MemberEdge{}
		}
		for _, ref := range best.members {
			plan.elided[ref] = true
		}
	}
	if len(plan.elided) == 0 {
		plan.elided = nil
		return plan
	}
	plan.digest = planDigest(plan)
	return plan
}

// memberEdgesKey is a string identifying a sorted edge list: each field
// length-prefixed, so no title can make two lists collide.
func memberEdgesKey(es []MemberEdge) string {
	var b strings.Builder
	for _, e := range es {
		end := "t"
		if e.MemberIsSource {
			end = "s"
		}
		for _, f := range []string{e.Relationship, end, e.Other.Type, e.Other.Title} {
			writeField(&b, f)
		}
	}
	return b.String()
}

func writeField(b *strings.Builder, f string) {
	b.WriteString(strconv.Itoa(len(f)))
	b.WriteByte(':')
	b.WriteString(f)
}

// planDigest hashes the elided refs and each materialising record's key and
// member edges, all sorted, so the stored catalog digest changes whenever
// the plan does.
func planDigest(p elisionPlan) []byte {
	var b strings.Builder
	elided := make([]wire.Ref, 0, len(p.elided))
	for ref := range p.elided {
		elided = append(elided, ref)
	}
	sortRefs(elided)
	size := 0
	for _, ref := range elided {
		size += len(ref.Type) + len(ref.Title) + 16 // the "e" field and two length prefixes
	}
	b.Grow(size)
	for _, ref := range elided {
		writeField(&b, "e")
		writeField(&b, ref.Type)
		writeField(&b, ref.Title)
	}
	for _, r := range p.records {
		if r.Materialises {
			writeField(&b, "r")
			writeField(&b, r.Type)
			writeField(&b, r.Filter)
			writeField(&b, memberEdgesKey(r.MemberEdges))
		}
	}
	sum := sha256.Sum256([]byte(b.String()))
	return sum[:]
}

// storedCatalogDigest is the catalog_digest stored for a catalog with
// content digest content under plan: content alone when nothing is elided,
// else a digest of both, so an unchanged catalog is skipped only when its
// elision is unchanged too.
func storedCatalogDigest(content []byte, plan elisionPlan) []byte {
	if plan.digest == nil {
		return content
	}
	sum := sha256.Sum256(append(slices.Clone(content), plan.digest...))
	return sum[:]
}

// hexSum decodes a hex sha256 digest without allocating; ok is false for
// anything else, "" (exporters disagree) included.
func hexSum(h string) (sum [32]byte, ok bool) {
	if len(h) != 64 {
		return sum, false
	}
	for i := range sum {
		hi, ok1 := unhex(h[2*i])
		lo, ok2 := unhex(h[2*i+1])
		if !ok1 || !ok2 {
			return sum, false
		}
		sum[i] = hi<<4 | lo
	}
	return sum, true
}

func unhex(c byte) (byte, bool) {
	switch {
	case c >= '0' && c <= '9':
		return c - '0', true
	case c >= 'a' && c <= 'f':
		return c - 'a' + 10, true
	case c >= 'A' && c <= 'F':
		return c - 'A' + 10, true
	}
	return 0, false
}
