package graphapi

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/voxpupuli/vx-muro/internal/collect"
	"github.com/voxpupuli/vx-muro/internal/store"
	"github.com/voxpupuli/vx-muro/internal/wire"
)

// hostItem is a host as a list entry.
func (a *api) hostItem(certname string) obj {
	return obj{"certname": certname, "site": a.cfg.Site, "name": a.hostName(certname),
		"_links": obj{"self": href(hostHref(certname))}}
}

// hostPage is a page of hosts from names, which holds up to limit+1 sorted
// certnames: the extra one only says there is a next page.
func (a *api) hostPage(r *http.Request, names []string, limit int) obj {
	more := len(names) > limit
	if more {
		names = names[:limit]
	}
	items := make([]obj, 0, len(names))
	for _, c := range names {
		items = append(items, a.hostItem(c))
	}
	var cursor []string
	if more {
		cursor = []string{names[len(names)-1]}
	}
	return a.pageBody(r, "hosts", items, more, cursor)
}

// hosts lists active hosts (all of them, those whose fact at a dotted path
// has a value, or those with a class) or, with state, the hosts in one state.
func (a *api) hosts(r *http.Request) (any, error) {
	q, err := params(r, "fact", "value", "class", "state", "limit", "after")
	if err != nil {
		return nil, err
	}
	limit, after, err := a.page(q, 1)
	if err != nil {
		return nil, err
	}
	fact, byFact := q["fact"]
	value, hasValue := q["value"]
	class, byClass := q["class"]
	state, byState := q["state"]
	if byState {
		if state != "active" && state != "deactivated" && state != "expired" {
			return nil, badRequest("state %q is not active, deactivated or expired", state)
		}
		if byFact || hasValue || byClass {
			return nil, badRequest("state cannot be combined with fact, value or class, which search active hosts")
		}
	}
	var names []string
	switch {
	case (byFact || hasValue) && byClass:
		return nil, badRequest("fact and class cannot be combined; ask for one")
	case byFact || hasValue:
		if !byFact || !hasValue {
			return nil, badRequest("fact and value must be given together")
		}
		path, err := factPath(fact)
		if err != nil {
			return nil, err
		}
		names, err = a.st.HostsByFact(r.Context(), path, factValue(value), after[0], limit+1)
		if err != nil {
			return nil, err
		}
	case byClass:
		if strings.Trim(class, ":") == "" {
			return nil, badRequest("class must name a class")
		}
		title := classTitle(class)
		// With type and title fixed the sort key is [certname], the same as
		// this list's; ask for limit+1 so hostPage sees whether there is more.
		keys, err := a.st.Resources(r.Context(), store.ResourceFilter{Type: "Class", Title: title}, after, limit+1)
		if err != nil {
			return nil, err
		}
		for _, k := range keys {
			names = append(names, k.Certname)
		}
	case state == "deactivated" || state == "expired":
		if names, err = a.st.InactiveCertnames(r.Context(), state == "expired", after[0], limit+1); err != nil {
			return nil, err
		}
	default:
		if names, err = a.st.ActiveCertnames(r.Context(), after[0], limit+1); err != nil {
			return nil, err
		}
	}
	return a.hostPage(r, names, limit), nil
}

// factPath splits a dotted fact path. A segment of only digits is an array
// index, except the first, which is always the fact name.
func factPath(dotted string) ([]any, error) {
	var path []any
	for i, seg := range strings.Split(dotted, ".") {
		if seg == "" {
			return nil, badRequest("fact %q has an empty path segment", dotted)
		}
		if n, err := strconv.Atoi(seg); i > 0 && err == nil && seg[0] >= '0' && seg[0] <= '9' {
			path = append(path, n)
			continue
		}
		path = append(path, seg)
	}
	return path, nil
}

// factValue is v decoded as one JSON value if it is one, else v as a string.
func factValue(v string) any {
	dec := json.NewDecoder(strings.NewReader(v))
	dec.UseNumber()
	var out any
	if err := dec.Decode(&out); err != nil {
		return v
	}
	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		return v
	}
	return out
}

// classTitle is the title Puppet gives a class's Class resource: a leading
// "::" dropped and each "::" segment's first letter upper-cased, except for
// the main class, which Puppet titles "main" however name spells it.
func classTitle(name string) string {
	name = strings.TrimPrefix(name, "::")
	if strings.EqualFold(name, "main") {
		return "main"
	}
	segs := strings.Split(name, "::")
	for i, s := range segs {
		r, size := utf8.DecodeRuneInString(s)
		if size > 0 {
			segs[i] = string(unicode.ToUpper(r)) + s[size:]
		}
	}
	return strings.Join(segs, "::")
}

// requireHost returns certname's row, or a 404 if vx-muro has none.
func (a *api) requireHost(ctx context.Context, certname string) (store.Host, error) {
	h, found, err := a.st.Host(ctx, certname)
	if err != nil {
		return store.Host{}, err
	}
	if !found {
		return store.Host{}, notFound("host %s is not known to vx-muro", certname)
	}
	return h, nil
}

func optString(s string) any {
	if s == "" {
		return nil
	}
	return s
}

func optTime(t time.Time) any {
	if t.IsZero() {
		return nil
	}
	return t.UTC().Format("2006-01-02T15:04:05.000Z07:00")
}

func (a *api) host(r *http.Request, certname string) (any, error) {
	if _, err := params(r); err != nil {
		return nil, err
	}
	h, err := a.requireHost(r.Context(), certname)
	if err != nil {
		return nil, err
	}
	state := "active"
	switch {
	case !h.DeactivatedAt.IsZero():
		state = "deactivated"
	case !h.ExpiredAt.IsZero():
		state = "expired"
	}
	self := hostHref(certname)
	return obj{
		"certname":            certname,
		"site":                a.cfg.Site,
		"name":                a.hostName(certname),
		"state":               state,
		"environment":         optString(cmp.Or(h.CatalogEnvironment, h.FactsEnvironment)),
		"facts_environment":   optString(h.FactsEnvironment),
		"catalog_environment": optString(h.CatalogEnvironment),
		"facts_timestamp":     optTime(h.FactsAt),
		"catalog_timestamp":   optTime(h.CatalogAt),
		"last_seen":           optTime(h.LastSeen),
		"_links": obj{
			"self":           href(self),
			"facts":          href(self + "/facts"),
			"resources":      href(self + "/resources"),
			"collected-from": href(self + "/collected-from"),
			"collected-by":   href(self + "/collected-by"),
		},
	}, nil
}

func (a *api) facts(r *http.Request, certname string) (any, error) {
	if _, err := params(r); err != nil {
		return nil, err
	}
	if _, err := a.requireHost(r.Context(), certname); err != nil {
		return nil, err
	}
	values, env, found, err := a.st.Facts(r.Context(), certname)
	if err != nil {
		return nil, err
	}
	if !found {
		return nil, notFound("no facts are stored for host %s", certname)
	}
	return obj{
		"certname":    certname,
		"site":        a.cfg.Site,
		"environment": optString(env),
		"values":      values,
		"_links":      obj{"self": href(hostHref(certname) + "/facts"), "host": href(hostHref(certname))},
	}, nil
}

// pageOf returns up to limit+1 of sorted that sort after after, for hostPage.
func pageOf(sorted []string, after string, limit int) []string {
	i := sort.SearchStrings(sorted, after)
	if i < len(sorted) && sorted[i] == after {
		i++
	}
	return sorted[i:min(len(sorted), i+limit+1)]
}

// collectedFrom lists the hosts whose exports certname's recorded
// collections match now: each record's type and filter evaluated against
// the export index, certname's own exports left out as at compile time.
func (a *api) collectedFrom(r *http.Request, certname string) (any, error) {
	q, err := params(r, "limit", "after")
	if err != nil {
		return nil, err
	}
	limit, after, err := a.page(q, 1)
	if err != nil {
		return nil, err
	}
	if _, err := a.requireHost(r.Context(), certname); err != nil {
		return nil, err
	}
	recs, err := a.st.Collections(r.Context(), certname)
	if err != nil {
		return nil, err
	}
	from := map[string]bool{}
	for _, rec := range recs {
		filter, err := collect.ParseFilter(rec.Filter)
		if err != nil {
			return nil, fmt.Errorf("stored collection of %s by %s: %w", rec.Type, certname, err)
		}
		q := collect.Query{Type: rec.Type, ExcludeHost: certname, Filter: filter}
		if err := a.idx.View(rec.Type).Each(r.Context(), q, func(row *collect.Row) { from[row.Certname] = true }); err != nil {
			return nil, err
		}
	}
	return a.hostPage(r, pageOf(sortedKeys(from), after[0], limit), limit), nil
}

// collectedBy lists the hosts with a recorded collection that matches at
// least one of certname's exports now. A deactivated or expired host's
// exports are not collectable, so it has none.
func (a *api) collectedBy(r *http.Request, certname string) (any, error) {
	q, err := params(r, "limit", "after")
	if err != nil {
		return nil, err
	}
	limit, after, err := a.page(q, 1)
	if err != nil {
		return nil, err
	}
	if _, err := a.requireHost(r.Context(), certname); err != nil {
		return nil, err
	}
	exports, err := a.st.HostExports(r.Context(), certname)
	if err != nil {
		return nil, err
	}
	byType := map[string][]wire.Resource{}
	for _, res := range exports {
		byType[res.Type] = append(byType[res.Type], res)
	}
	by := map[string]bool{}
	for typ, mine := range byType {
		recs, err := a.st.CollectorsOf(r.Context(), typ)
		if err != nil {
			return nil, err
		}
		// Many hosts collect with one filter: whether it matches any of
		// mine is worked out once a filter text.
		matches := map[string]bool{}
		for _, rec := range recs {
			if rec.Certname == certname || by[rec.Certname] {
				continue
			}
			match, seen := matches[rec.Filter]
			if !seen {
				filter, err := collect.ParseFilter(rec.Filter)
				if err != nil {
					return nil, fmt.Errorf("stored collection of %s by %s: %w", rec.Type, rec.Certname, err)
				}
				for _, res := range mine {
					if err := r.Context().Err(); err != nil {
						return nil, err
					}
					if filter == nil || filter.Match(res) {
						match = true
						break
					}
				}
				matches[rec.Filter] = match
			}
			if match {
				by[rec.Certname] = true
			}
		}
	}
	return a.hostPage(r, pageOf(sortedKeys(by), after[0], limit), limit), nil
}

func sortedKeys(m map[string]bool) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}
