package graphapi

import (
	"context"
	"fmt"
	"maps"
	"slices"
	"sort"
	"strings"

	"github.com/voxpupuli/vx-muro/internal/collect"
	"github.com/voxpupuli/vx-muro/internal/store"
	"github.com/voxpupuli/vx-muro/internal/wire"
)

// The metagraph read side. A host's collected copies that a collection
// record stands for (store.CollectionRecord.Materialises) are not stored as
// rows; /v1 materialises them from the record and the current export index,
// so they reflect current exports, not the host's last compiled catalog.
// docs/maintainer/architecture.md ("Collected resources: the metagraph").

// member is a collected resource one of a host's records stands for: the
// collected copy of the current export (wire.Resource.Collected) and the
// edges the record gives each member.
type member struct {
	res   wire.Resource
	edges []store.MemberEdge
}

// claims evaluates one host's records of one type, sorted by filter (as
// store returns them), against the export index, the host's own exports
// left out as at compile time. Each (type, title) belongs to the first
// record that matches it, as planElision decided at write time; it is a
// member only when that record materialises and the host does not store
// that (type, title) as a row (stored holds those titles): a stored row is
// what the catalog had (an override, a copy with edges of its own, a local
// resource), so no record's members or member edges stand in for it. Of
// two exporters of one (type, title), the first in certname order gives the
// copy. It stops with ctx's error once ctx has ended.
func (a *api) claims(ctx context.Context, certname, typ string, recs []store.CollectionRecord, stored map[string]bool, out map[wire.Ref]member) error {
	claimed := map[wire.Ref]bool{}
	for _, rec := range recs {
		filter, err := collect.ParseFilter(rec.Filter)
		if err != nil {
			return fmt.Errorf("stored collection of %s by %s: %w", rec.Type, rec.Certname, err)
		}
		q := collect.Query{Type: typ, ExcludeHost: certname, Filter: filter}
		if err := a.idx.View(typ).Each(ctx, q, func(row *collect.Row) {
			ref := row.Resource.Ref()
			if claimed[ref] {
				return
			}
			claimed[ref] = true
			if rec.Materialises && !stored[ref.Title] {
				out[ref] = member{res: row.Resource.Collected(), edges: rec.MemberEdges}
			}
		}); err != nil {
			return err
		}
	}
	return nil
}

// hostMembers returns certname's members of the types keep accepts (every
// type when keep is nil), whatever the host's state.
func (a *api) hostMembers(ctx context.Context, certname string, keep func(typ string) bool) (map[wire.Ref]member, error) {
	recs, err := a.st.Collections(ctx, certname)
	if err != nil {
		return nil, err
	}
	out := map[wire.Ref]member{}
	for typ, rs := range recordsByType(recs) {
		if (keep != nil && !keep(typ)) || !slices.ContainsFunc(rs, func(r store.CollectionRecord) bool { return r.Materialises }) {
			continue
		}
		titles, err := a.st.HostTitles(ctx, certname, typ)
		if err != nil {
			return nil, err
		}
		stored := make(map[string]bool, len(titles))
		for _, t := range titles {
			stored[t] = true
		}
		if err := a.claims(ctx, certname, typ, rs, stored, out); err != nil {
			return nil, err
		}
	}
	return out, nil
}

// recordsByType groups records by type, keeping their order.
func recordsByType(recs []store.CollectionRecord) map[string][]store.CollectionRecord {
	m := map[string][]store.CollectionRecord{}
	for _, r := range recs {
		m[r.Type] = append(m[r.Type], r)
	}
	return m
}

// typesWithEdgeTo returns the types of certname's materialising records
// whose members have an edge to or from ref.
func typesWithEdgeTo(recs []store.CollectionRecord, ref wire.Ref) map[string]bool {
	types := map[string]bool{}
	for _, r := range recs {
		if r.Materialises && slices.ContainsFunc(r.MemberEdges, func(e store.MemberEdge) bool { return e.Other == ref }) {
			types[r.Type] = true
		}
	}
	return types
}

// memberEdgesTo returns the members' edges that have ref at their other end.
func memberEdgesTo(ms map[wire.Ref]member, ref wire.Ref) []wire.Edge {
	var out []wire.Edge
	for mref, m := range ms {
		for _, e := range m.edges {
			if e.Other == ref {
				out = append(out, e.Edge(mref))
			}
		}
	}
	return out
}

// allMemberEdges returns every edge of every member.
func allMemberEdges(ms map[wire.Ref]member) []wire.Edge {
	var out []wire.Edge
	for mref, m := range ms {
		for _, e := range m.edges {
			out = append(out, e.Edge(mref))
		}
	}
	return out
}

// materialised returns up to about n members matching f (at least n when
// there are that many), as resource keys with their sort keys, that sort
// after after, sorted. last, when not nil, is a sort key past which the
// caller needs no member: across hosts, members after it may be left out.
// A named host's members come from its records whatever its state; across
// hosts, from active hosts' records (as store.Resources lists only active
// hosts).
func (a *api) materialised(ctx context.Context, f store.ResourceFilter, after, last []string, n int) ([]store.ResourceKey, error) {
	if f.Certname != "" {
		return a.hostMaterialised(ctx, f, after, n)
	}
	types := a.idx.Types()
	if f.Type != "" {
		types = []string{f.Type}
	}
	var out []store.ResourceKey
	for _, typ := range types {
		keys, err := a.typeMaterialised(ctx, f, typ, after, last, n)
		if err != nil {
			return nil, err
		}
		out = append(out, keys...)
	}
	sortKeys(out)
	return out, nil
}

func (a *api) hostMaterialised(ctx context.Context, f store.ResourceFilter, after []string, n int) ([]store.ResourceKey, error) {
	var keep func(string) bool
	if f.Type != "" {
		keep = func(typ string) bool { return typ == f.Type }
	}
	ms, err := a.hostMembers(ctx, f.Certname, keep)
	if err != nil {
		return nil, err
	}
	var out []store.ResourceKey
	for ref, m := range ms {
		if f.Tag != "" && !slices.Contains(m.res.Tags, f.Tag) {
			continue
		}
		sk := []string{ref.Type, ref.Title}
		if f.Type != "" {
			sk = []string{ref.Title}
		}
		if slices.Compare(sk, after) > 0 {
			out = append(out, store.ResourceKey{Certname: f.Certname, Ref: ref, SortKey: sk})
		}
	}
	sortKeys(out)
	return out[:min(len(out), n)], nil
}

// recordClaim is what one collection record selects, and whether its
// matches are members (store.CollectionRecord.Materialises).
type recordClaim struct {
	filter       collect.Expr
	materialises bool
}

// hostGroup is the active hosts whose records of one type are the same
// (filter and whether it materialises, in order), so they claim the same
// exports.
type hostGroup struct {
	recs      []recordClaim
	certnames []string
}

// member returns the export that g's hosts hold a copy of as a member, of
// one title's exporters in certname order: the choice claims makes, the
// first record that matches any and its first match. ok is false when no
// record matches, or that record does not materialise. It stops with ctx's
// error once ctx has ended: a title can have as many exporters as there are
// hosts.
func (g *hostGroup) member(ctx context.Context, exporters []*collect.Row) (row *collect.Row, ok bool, err error) {
	for _, r := range g.recs {
		for _, row := range exporters {
			if err := ctx.Err(); err != nil {
				return nil, false, err
			}
			if r.filter == nil || r.filter.Match(row.Resource) {
				return row, r.materialises, nil
			}
		}
	}
	return nil, false, nil
}

// hostGroups groups recs, as store.CollectorsOf returns them, by their
// hosts' record lists, leaving out hosts without a materialising record.
func hostGroups(recs []store.CollectionRecord) ([]*hostGroup, error) {
	var groups []*hostGroup
	bySig := map[string]*hostGroup{}
	filters := map[string]collect.Expr{}
	for len(recs) > 0 {
		n := slices.IndexFunc(recs, func(r store.CollectionRecord) bool { return r.Certname != recs[0].Certname })
		if n < 0 {
			n = len(recs)
		}
		mine := recs[:n]
		recs = recs[n:]
		if !slices.ContainsFunc(mine, func(r store.CollectionRecord) bool { return r.Materialises }) {
			continue
		}
		var sig strings.Builder
		for _, r := range mine {
			fmt.Fprintf(&sig, "%d:%s%t", len(r.Filter), r.Filter, r.Materialises)
		}
		g := bySig[sig.String()]
		if g == nil {
			g = &hostGroup{}
			for _, r := range mine {
				filter, parsed := filters[r.Filter]
				if !parsed {
					var err error
					if filter, err = collect.ParseFilter(r.Filter); err != nil {
						return nil, fmt.Errorf("stored collection of %s by %s: %w", r.Type, r.Certname, err)
					}
					filters[r.Filter] = filter
				}
				g.recs = append(g.recs, recordClaim{filter, r.Materialises})
			}
			bySig[sig.String()] = g
			groups = append(groups, g)
		}
		g.certnames = append(g.certnames, mine[0].Certname)
	}
	return groups, nil
}

// typeMaterialised is materialised across hosts for one type. Members are
// generated a bucket at a time in sort order, a bucket being every member
// that shares the first sort key column (one title, or one body digest).
// A page costs two scans of the type's exports, a read of its collection
// records and, for each title it reaches, each group's filters on that
// title's exporters: once a title, however many buckets its differing
// copies make in a tag search. What it keeps for a title is dropped at the
// title's last bucket: at once when a bucket is a title, but not in a tag
// search, whose digest order can leave every title with differing copies
// open together, one entry per matching group each.
func (a *api) typeMaterialised(ctx context.Context, f store.ResourceFilter, typ string, after, last []string, n int) ([]store.ResourceKey, error) {
	view := a.idx.View(typ)
	// buckets maps each bucket to its title: a body digest covers the title.
	buckets := map[string]string{}
	for row := range view.All() {
		title := row.Resource.Title
		if (f.Title != "" && title != f.Title) || (f.Tag != "" && !slices.Contains(row.Resource.Tags, f.Tag)) {
			continue
		}
		// By type and title there is one bucket, and the sort key is the
		// certname alone; otherwise the bucket is the key's first column.
		var b string
		if f.Tag != "" || f.Title == "" {
			b = title
			if f.Tag != "" {
				b = row.CollectedDigest
			}
			if b < after[0] || (last != nil && b > last[0]) {
				continue
			}
		}
		buckets[b] = title
	}
	if len(buckets) == 0 {
		return nil, nil
	}
	recs, err := a.st.CollectorsOf(ctx, typ)
	if err != nil {
		return nil, err
	}
	groups, err := hostGroups(recs)
	if err != nil {
		return nil, err
	}
	if len(groups) == 0 {
		return nil, nil
	}
	// Which exporter's copy a member is depends on every exporter of its
	// title, whether or not f selects that exporter's.
	exporters := make(map[string][]*collect.Row, len(buckets))
	for _, title := range buckets {
		exporters[title] = nil
	}
	for row := range view.All() {
		if rows, reached := exporters[row.Resource.Title]; reached {
			exporters[row.Resource.Title] = append(rows, row)
		}
	}
	type choice struct {
		group *hostGroup
		row   *collect.Row
	}
	// What the walk keeps about a title between its buckets, filled when
	// first needed.
	type titleState struct {
		left           int // buckets not yet walked
		chosen         []choice
		holders        []string
		made, readHeld bool
	}
	states := make(map[string]*titleState, len(exporters))
	for _, title := range buckets {
		if states[title] == nil {
			states[title] = &titleState{}
		}
		states[title].left++
	}
	var out []store.ResourceKey
	for _, b := range slices.Sorted(maps.Keys(buckets)) {
		if len(out) >= n {
			break
		}
		title := buckets[b]
		state := states[title]
		if state.left--; state.left == 0 {
			delete(states, title) // state itself lasts until this bucket is done
		}
		if !state.made {
			for _, g := range groups {
				row, ok, err := g.member(ctx, exporters[title])
				if err != nil {
					return nil, err
				}
				if ok {
					state.chosen = append(state.chosen, choice{g, row})
				}
			}
			state.made = true
		}
		var bucket []store.ResourceKey
		for _, c := range state.chosen {
			if f.Tag != "" && c.row.CollectedDigest != b {
				continue
			}
			for _, h := range c.group.certnames {
				if h == c.row.Certname {
					continue
				}
				var sk []string
				switch {
				case f.Tag != "":
					sk = []string{b, h, typ, title}
				case f.Title != "":
					sk = []string{h}
				default:
					sk = []string{title, h}
				}
				if slices.Compare(sk, after) > 0 {
					bucket = append(bucket, store.ResourceKey{Certname: h, Ref: wire.Ref{Type: typ, Title: title}, SortKey: sk})
				}
			}
		}
		if len(bucket) == 0 {
			continue
		}
		// A host that stores the ref as a row lists that row, not a member.
		// That covers every exporter of the title, so g.member need not choose
		// again without a host's own export, which claims leaves out.
		if !state.readHeld {
			byTitle, err := a.holders(ctx, typ, []string{title})
			if err != nil {
				return nil, err
			}
			state.holders, state.readHeld = byTitle[title], true
		}
		bucket = slices.DeleteFunc(bucket, func(k store.ResourceKey) bool {
			_, stored := slices.BinarySearch(state.holders, k.Certname)
			return stored
		})
		sortKeys(bucket)
		out = append(out, bucket...)
	}
	return out, nil
}

func sortKeys(keys []store.ResourceKey) {
	sort.Slice(keys, func(i, j int) bool { return slices.Compare(keys[i].SortKey, keys[j].SortKey) < 0 })
}

// mergeKeys merges two lists sorted by sort key into the first n of their
// union, keeping a stored row over a member with the same key.
func mergeKeys(rows, members []store.ResourceKey, n int) []store.ResourceKey {
	out := make([]store.ResourceKey, 0, min(n, len(rows)+len(members)))
	i, j := 0, 0
	for len(out) < n && (i < len(rows) || j < len(members)) {
		switch {
		case j == len(members):
			out = append(out, rows[i])
			i++
		case i == len(rows):
			out = append(out, members[j])
			j++
		default:
			switch c := slices.Compare(rows[i].SortKey, members[j].SortKey); {
			case c < 0:
				out = append(out, rows[i])
				i++
			case c > 0:
				out = append(out, members[j])
				j++
			default:
				out = append(out, rows[i])
				i++
				j++
			}
		}
	}
	return out
}
