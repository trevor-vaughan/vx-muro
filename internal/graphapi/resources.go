package graphapi

import (
	"context"
	"errors"
	"net/http"
	"sort"
	"strconv"
	"strings"

	"github.com/voxpupuli/vx-muro/internal/store"
	"github.com/voxpupuli/vx-muro/internal/wire"
)

// resourceItem is a resource as a list entry.
func (a *api) resourceItem(certname string, ref wire.Ref) obj {
	return obj{"certname": certname, "site": a.cfg.Site, "name": a.resourceName(certname, ref),
		"type": ref.Type, "title": ref.Title, "ref": ref.String(),
		"_links": obj{"self": href(resourceHref(certname, ref)), "host": href(hostHref(certname))}}
}

// resourcePage answers a resource list: f's matches, stored rows and
// materialised members merged, paged in the order store.Resources defines
// for f.
func (a *api) resourcePage(r *http.Request, q map[string]string, f store.ResourceFilter) (any, error) {
	limit, after, err := a.page(q, f.SortKeyLen())
	if err != nil {
		return nil, err
	}
	rows, err := a.st.Resources(r.Context(), f, after, limit+1)
	if errors.Is(err, store.ErrBadSortKey) {
		return nil, badRequest("after %q is not a cursor from a next link of this list", q["after"])
	}
	if err != nil {
		return nil, err
	}
	// Rows that fill the page leave no place for a member after the last.
	var last []string
	if len(rows) > limit {
		last = rows[limit].SortKey
	}
	members, err := a.materialised(r.Context(), f, after, last, limit+1)
	if err != nil {
		return nil, err
	}
	keys := mergeKeys(rows, members, limit+1)
	more := len(keys) > limit
	keys = keys[:min(len(keys), limit)]
	items := make([]obj, 0, len(keys))
	for _, k := range keys {
		items = append(items, a.resourceItem(k.Certname, k.Ref))
	}
	var next []string
	if more {
		next = keys[len(keys)-1].SortKey
	}
	return a.pageBody(r, "resources", items, more, next), nil
}

// resources lists active hosts' resources by type (and title) or tag.
func (a *api) resources(r *http.Request) (any, error) {
	q, err := params(r, "type", "title", "tag", "limit", "after")
	if err != nil {
		return nil, err
	}
	for _, k := range []string{"type", "title", "tag"} {
		if v, ok := q[k]; ok && v == "" {
			return nil, badRequest("%s must not be empty", k)
		}
	}
	// Puppet stores tags lower case; match the queried tag as collection does.
	f := store.ResourceFilter{Type: q["type"], Title: q["title"], Tag: strings.ToLower(q["tag"])}
	if f.Type == "" && f.Tag == "" {
		return nil, badRequest("resources are searched by type (and optionally title) or by tag; give at least one of type or tag")
	}
	if f.Title != "" && f.Type == "" {
		return nil, badRequest("title needs type")
	}
	return a.resourcePage(r, q, f)
}

// hostResources lists one host's resources, optionally by type and tag.
func (a *api) hostResources(r *http.Request, certname string) (any, error) {
	q, err := params(r, "type", "tag", "limit", "after")
	if err != nil {
		return nil, err
	}
	for _, k := range []string{"type", "tag"} {
		if v, ok := q[k]; ok && v == "" {
			return nil, badRequest("%s must not be empty", k)
		}
	}
	if _, err := a.requireHost(r.Context(), certname); err != nil {
		return nil, err
	}
	return a.resourcePage(r, q, store.ResourceFilter{Certname: certname, Type: q["type"], Tag: strings.ToLower(q["tag"])})
}

// lookupResource returns the resource and its edges, or a 404 naming
// whichever of host and resource vx-muro does not have. The resource is a
// stored row or a member of one of the host's records (materialised); the
// edges are the stored ones and those members' edges that have it at an
// end.
func (a *api) lookupResource(ctx context.Context, certname string, ref wire.Ref) (wire.Resource, []wire.Edge, error) {
	res, edges, found, err := a.st.Resource(ctx, certname, ref)
	if err != nil {
		return wire.Resource{}, nil, err
	}
	if found {
		recs, err := a.st.Collections(ctx, certname)
		if err != nil {
			return wire.Resource{}, nil, err
		}
		if types := typesWithEdgeTo(recs, ref); len(types) > 0 {
			ms, err := a.hostMembers(ctx, certname, func(typ string) bool { return types[typ] })
			if err != nil {
				return wire.Resource{}, nil, err
			}
			edges = append(edges, memberEdgesTo(ms, ref)...)
		}
		return res, edges, nil
	}
	ms, err := a.hostMembers(ctx, certname, func(typ string) bool { return typ == ref.Type })
	if err != nil {
		return wire.Resource{}, nil, err
	}
	if m, ok := ms[ref]; ok {
		for _, e := range m.edges {
			edges = append(edges, e.Edge(ref))
		}
		return m.res, edges, nil
	}
	return wire.Resource{}, nil, a.noResource(ctx, certname, ref)
}

// noResource is the error for a resource certname neither stores nor has as
// a member: a 404 naming the host if vx-muro does not have it, else one
// naming the resource.
func (a *api) noResource(ctx context.Context, certname string, ref wire.Ref) error {
	if _, err := a.requireHost(ctx, certname); err != nil {
		return err
	}
	return notFound("resource %s is not in the catalog of host %s", ref, certname)
}

// notifying holds the ordering relationships that also send a refresh. The
// other ordering relationships are "before" and "required-by". Every edge's
// source is managed before its target (catalog_format_v9 "<edge>").
var notifying = map[string]bool{"notifies": true, "subscription-of": true}

func isOrdering(rel string) bool { return rel != "contains" }

func (a *api) resource(r *http.Request, certname string, ref wire.Ref) (any, error) {
	if _, err := params(r); err != nil {
		return nil, err
	}
	res, edges, err := a.lookupResource(r.Context(), certname, ref)
	if err != nil {
		return nil, err
	}
	// Link relations from this resource's point of view; the mapping is
	// documented in docs/api/openapi.yaml (ResourceLinks).
	rels := map[string]map[wire.Ref]bool{}
	add := func(rel string, to wire.Ref) {
		if rels[rel] == nil {
			rels[rel] = map[wire.Ref]bool{}
		}
		rels[rel][to] = true
	}
	for _, e := range edges {
		if e.Source == ref {
			switch {
			case e.Relationship == "contains":
				add("contains", e.Target)
			case notifying[e.Relationship]:
				add("notifies", e.Target)
				add("before", e.Target)
			default:
				add("required-by", e.Target)
				add("before", e.Target)
			}
		}
		if e.Target == ref {
			switch {
			case e.Relationship == "contains":
				add("contained-in", e.Source)
			case notifying[e.Relationship]:
				add("notified-by", e.Source)
				add("after", e.Source)
			default:
				add("requires", e.Source)
				add("after", e.Source)
			}
		}
	}
	self := resourceHref(certname, ref)
	links := obj{
		"self":         href(self),
		"host":         href(hostHref(certname)),
		"dependents":   href(self + "/dependents"),
		"dependencies": href(self + "/dependencies"),
	}
	for _, rel := range []string{"contained-in", "contains", "requires", "required-by", "notifies", "notified-by", "before", "after"} {
		refs := sortedRefs(rels[rel])
		ls := make([]obj, 0, len(refs))
		for _, to := range refs {
			ls = append(ls, obj{"href": resourceHref(certname, to), "name": to.String()})
		}
		links[rel] = ls
	}
	tags := res.Tags
	if tags == nil {
		tags = []string{}
	}
	var line any
	if res.Line != 0 {
		line = res.Line
	}
	return obj{
		"certname":   certname,
		"site":       a.cfg.Site,
		"name":       a.resourceName(certname, ref),
		"type":       ref.Type,
		"title":      ref.Title,
		"ref":        ref.String(),
		"tags":       tags,
		"exported":   res.Exported,
		"file":       optString(res.File),
		"line":       line,
		"parameters": res.Parameters,
		"_links":     links,
	}, nil
}

func sortedRefs(set map[wire.Ref]bool) []wire.Ref {
	out := make([]wire.Ref, 0, len(set))
	for r := range set {
		out = append(out, r)
	}
	sort.Slice(out, func(i, j int) bool { return wire.RefLess(out[i], out[j]) })
	return out
}

// walk is a breadth-first walk over the host's ordering edges (containment
// is not followed): forward from source to target for dependents, backward
// for dependencies. Each resource appears once, at its shallowest depth;
// within a depth, resources are sorted by (type, title).
func (a *api) walk(r *http.Request, certname string, origin wire.Ref, dependents bool) (any, error) {
	q, err := params(r, "depth")
	if err != nil {
		return nil, err
	}
	depth := a.cfg.MaxWalkDepth
	if s, ok := q["depth"]; ok {
		n, err := strconv.Atoi(s)
		if err != nil || n < 1 {
			return nil, badRequest("depth %q is not a positive integer", s)
		}
		if n > a.cfg.MaxWalkDepth {
			return nil, badRequest("depth %d is above max_walk_depth %d", n, a.cfg.MaxWalkDepth)
		}
		depth = n
	}
	_, _, stored, err := a.st.Resource(r.Context(), certname, origin)
	if err != nil {
		return nil, err
	}
	ms, err := a.hostMembers(r.Context(), certname, nil)
	if err != nil {
		return nil, err
	}
	if _, isMember := ms[origin]; !stored && !isMember {
		return nil, a.noResource(r.Context(), certname, origin)
	}
	edges, err := a.st.Edges(r.Context(), certname)
	if err != nil {
		return nil, err
	}
	edges = append(edges, allMemberEdges(ms)...)
	next := map[wire.Ref][]wire.Ref{}
	for _, e := range edges {
		if !isOrdering(e.Relationship) {
			continue
		}
		if dependents {
			next[e.Source] = append(next[e.Source], e.Target)
		} else {
			next[e.Target] = append(next[e.Target], e.Source)
		}
	}
	seen := map[wire.Ref]bool{origin: true}
	frontier := []wire.Ref{origin}
	items := []obj{}
	for d := 1; d <= depth && len(frontier) > 0; d++ {
		level := map[wire.Ref]bool{}
		for _, from := range frontier {
			for _, to := range next[from] {
				if !seen[to] {
					seen[to] = true
					level[to] = true
				}
			}
		}
		frontier = sortedRefs(level)
		for _, to := range frontier {
			it := a.resourceItem(certname, to)
			it["depth"] = d
			items = append(items, it)
		}
	}
	direction := "dependencies"
	if dependents {
		direction = "dependents"
	}
	return obj{
		"certname":  certname,
		"site":      a.cfg.Site,
		"name":      a.resourceName(certname, origin),
		"ref":       origin.String(),
		"direction": direction,
		"depth":     depth,
		"_links":    obj{"self": href(r.URL.RequestURI()), "origin": href(resourceHref(certname, origin))},
		"_embedded": obj{"resources": items},
	}, nil
}
