// Package graphapi serves the /v1 read API: HAL JSON (application/hal+json)
// over the stored graph, so a client lands on a host, resource or fact and
// walks to its neighbours by following _links. docs/api/openapi.yaml
// describes every path. HEAD is answered as GET is (net/http drops the body);
// any other method is answered 405.
//
// Routing is by hand on the escaped path, one segment at a time, so a
// resource reference segment such as File%5B%2Fetc%2Fmotd%5D keeps its "/"
// inside the title. http.ServeMux would clean or redirect such paths.
package graphapi

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/voxpupuli/vx-muro/internal/collect"
	"github.com/voxpupuli/vx-muro/internal/config"
	"github.com/voxpupuli/vx-muro/internal/httperr"
	"github.com/voxpupuli/vx-muro/internal/store"
	"github.com/voxpupuli/vx-muro/internal/tlsauth"
	"github.com/voxpupuli/vx-muro/internal/wire"
)

const (
	halType = "application/hal+json"
	// defaultPageSize is the page size when the request gives no limit (or
	// max_page_size, if that is smaller).
	defaultPageSize = 100

	// readWait is how long a read waits for its turn (api.reads), and
	// retryAfter the Retry-After, in seconds, of the 503 when it gets none.
	readWait   = 5 * time.Second
	retryAfter = "5"
	// readLimit is how long a read may take once it has its turn. net/http's
	// write timeout does not end a handler, so without it a read would run on.
	readLimit = 30 * time.Second
)

// errBusy and errTooSlow end a read that got no turn within readWait, and one
// that took longer than readLimit.
var (
	errBusy    = errors.New("too many reads in progress")
	errTooSlow = errors.New("the read took too long")
)

type api struct {
	st  *store.Store
	idx *collect.Index
	cfg config.Config
	log *slog.Logger
	// holders is st.Holders; tests count its calls.
	holders func(ctx context.Context, typ string, titles []string) (map[string][]string, error)

	// reads holds an entry for each read under way. A read uses one of the
	// store's max_read_connections at a time, so with one entry fewer than
	// those, /v1 leaves a connection to the facts lookups compiles wait for
	// (unless there is only one).
	reads chan struct{}
	// readWait and readLimit are the constants; tests shorten them.
	readWait, readLimit time.Duration
}

// New returns the handler for /v1 and the paths under it. It only reads: st
// through its read pool and idx (which the /pdb command path keeps in step
// with st) for collected-from and collected-by.
func New(st *store.Store, idx *collect.Index, cfg config.Config, log *slog.Logger) http.Handler {
	return &api{st: st, idx: idx, cfg: cfg, log: log, holders: st.Holders,
		reads: make(chan struct{}, max(1, cfg.MaxReadConnections-1)), readWait: readWait, readLimit: readLimit}
}

// obj is a JSON object in a response body.
type obj = map[string]any

// httpError is a refusal (4xx) with the message for its {"error":...} body.
type httpError struct {
	code int
	msg  string
}

func (e *httpError) Error() string { return e.msg }

func badRequest(format string, args ...any) error {
	return &httpError{http.StatusBadRequest, wire.Clip(fmt.Sprintf(format, args...))}
}

func notFound(format string, args ...any) error {
	return &httpError{http.StatusNotFound, wire.Clip(fmt.Sprintf(format, args...))}
}

func (a *api) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		w.Header().Set("Allow", http.MethodGet+", "+http.MethodHead)
		httperr.Write(w, http.StatusMethodNotAllowed, wire.Clip(fmt.Sprintf("method %s on %s is not supported by vx-muro", r.Method, r.URL.Path)))
		return
	}
	start := time.Now()
	_, certname, _ := tlsauth.RoleOf(r, nil)
	sender, path := wire.Clip(certname), wire.Clip(r.URL.Path)
	body, err := a.read(r)
	if err != nil {
		var he *httpError
		if errors.As(err, &he) {
			httperr.Write(w, he.code, he.msg)
			return
		}
		switch {
		case errors.Is(err, errBusy):
			a.log.Warn("graph read refused: too many in progress", "sender", sender, "path", path)
			w.Header().Set("Retry-After", retryAfter)
			httperr.Write(w, http.StatusServiceUnavailable, "the read of "+path+" was refused: too many reads in progress; retry later")
			return
		case errors.Is(err, errTooSlow):
			a.log.Warn("graph read stopped: it took too long", "sender", sender, "path", path, "limit", a.readLimit.String())
			httperr.Write(w, http.StatusServiceUnavailable, fmt.Sprintf("the read of %s was not answered within %s", path, a.readLimit))
			return
		}
		a.st.NoteError(err)
		if errors.Is(err, store.ErrHoldersUnavailable) {
			a.log.Warn("graph read refused while the holders index is unusable", "path", path)
			httperr.Write(w, http.StatusServiceUnavailable, "cross-host reads are unavailable while vx-muro rebuilds its holders index; retry later")
			return
		}
		if r.Context().Err() != nil {
			// Answer all the same: a client that has only closed its sending
			// side still reads, and net/http would tell it 200.
			// The context's error: a driver names an interrupted read its own way.
			a.log.Info("client went away during graph read", "path", path, "error", r.Context().Err())
			httperr.Write(w, http.StatusServiceUnavailable, "the read of "+path+" was not answered: the connection was closed")
			return
		}
		a.log.Error("graph read failed", "path", path, "error", err)
		httperr.Write(w, http.StatusInternalServerError, "internal error serving "+path)
		return
	}
	// The query is left out: it can hold a fact's value.
	a.log.Info("graph read", "sender", sender, "path", path, "duration_seconds", time.Since(start).Seconds())
	w.Header().Set("Content-Type", halType)
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(body) // an error means the client has gone; there is no one left to tell
}

// read answers r with the whole 200 response, HAL JSON on one line. It holds
// a turn until the response is encoded, not while it is sent, so a slow client
// does not keep others waiting. /v1 itself reads nothing and takes no turn.
func (a *api) read(r *http.Request) ([]byte, error) {
	client := r.Context()
	if r.URL.Path != "/v1" {
		wait := time.NewTimer(a.readWait)
		defer wait.Stop()
		select {
		case a.reads <- struct{}{}:
			defer func() { <-a.reads }()
		case <-wait.C:
			return nil, errBusy
		case <-client.Done():
			return nil, client.Err()
		}
	}
	ctx, cancel := context.WithTimeout(client, a.readLimit)
	defer cancel()
	v, err := a.route(r.WithContext(ctx))
	if err != nil {
		var he *httpError
		if ctx.Err() != nil && client.Err() == nil && !errors.As(err, &he) {
			return nil, errTooSlow
		}
		return nil, err
	}
	var body bytes.Buffer
	enc := json.NewEncoder(&body)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(v); err != nil {
		return nil, err
	}
	return body.Bytes(), nil
}

func (a *api) route(r *http.Request) (any, error) {
	notServed := badRequest("path %s is not served by vx-muro", r.URL.Path)
	segs, ok := splitPath(r.URL.EscapedPath())
	if !ok || segs[0] != "v1" {
		return nil, notServed
	}
	switch {
	case len(segs) == 1:
		return a.root(r)
	case len(segs) == 2 && segs[1] == "hosts":
		return a.hosts(r)
	case len(segs) == 2 && segs[1] == "resources":
		return a.resources(r)
	case segs[1] != "hosts":
		return nil, notServed
	}
	certname := segs[2]
	switch len(segs) {
	case 3:
		return a.host(r, certname)
	case 4:
		switch segs[3] {
		case "facts":
			return a.facts(r, certname)
		case "resources":
			return a.hostResources(r, certname)
		case "collected-from":
			return a.collectedFrom(r, certname)
		case "collected-by":
			return a.collectedBy(r, certname)
		}
		return nil, notServed
	}
	if segs[3] != "resources" || len(segs) > 6 {
		return nil, notServed
	}
	ref, ok := parseRef(segs[4])
	if !ok {
		return nil, badRequest("%q is not a resource reference of the form Type[title]", segs[4])
	}
	if len(segs) == 5 {
		return a.resource(r, certname, ref)
	}
	switch segs[5] {
	case "dependents":
		return a.walk(r, certname, ref, true)
	case "dependencies":
		return a.walk(r, certname, ref, false)
	}
	return nil, notServed
}

// root answers /v1 with links to the lists a client starts from. A search of
// resources needs type or tag, so its link is a URI template (RFC 6570).
func (a *api) root(r *http.Request) (any, error) {
	if _, err := params(r); err != nil {
		return nil, err
	}
	return obj{"_links": obj{
		"self":      href("/v1"),
		"hosts":     href("/v1/hosts"),
		"resources": obj{"href": "/v1/resources{?type,title,tag,limit}", "templated": true},
	}}, nil
}

// splitPath splits an escaped path into unescaped segments. It refuses
// (ok=false) a path without a leading "/", an empty segment (so "//" and a
// trailing "/"), and a malformed escape.
func splitPath(escaped string) (segs []string, ok bool) {
	rest, found := strings.CutPrefix(escaped, "/")
	if !found {
		return nil, false
	}
	for _, raw := range strings.Split(rest, "/") {
		seg, err := url.PathUnescape(raw)
		if err != nil || seg == "" {
			return nil, false
		}
		segs = append(segs, seg)
	}
	return segs, true
}

// parseRef parses Type[title]: Type is everything before the first "[",
// title everything between it and the final "]", so titles may hold "[" and
// "]". Both must be non-empty.
func parseRef(seg string) (wire.Ref, bool) {
	i := strings.IndexByte(seg, '[')
	if i <= 0 || !strings.HasSuffix(seg, "]") || len(seg) < i+3 {
		return wire.Ref{}, false
	}
	return wire.Ref{Type: seg[:i], Title: seg[i+1 : len(seg)-1]}, true
}

// params returns the request's query parameters, refusing any not in
// allowed, any given more than once, and an unparseable query string.
func params(r *http.Request, allowed ...string) (map[string]string, error) {
	vals, err := url.ParseQuery(r.URL.RawQuery)
	if err != nil {
		return nil, badRequest("query string of %s is malformed: %v", r.URL.Path, err)
	}
	out := make(map[string]string, len(vals))
	for k, vs := range vals {
		if !slices.Contains(allowed, k) {
			return nil, badRequest("query parameter %q is not supported on %s (supported: %s)", k, r.URL.Path, strings.Join(allowed, ", "))
		}
		if len(vs) != 1 {
			return nil, badRequest("query parameter %q is given %d times", k, len(vs))
		}
		out[k] = vs[0]
	}
	return out, nil
}

// page reads ?limit= and ?after=. after is the decoded cursor, keys strings
// long (all empty when absent: the first page).
func (a *api) page(q map[string]string, keys int) (limit int, after []string, err error) {
	limit = min(defaultPageSize, a.cfg.MaxPageSize)
	if s, ok := q["limit"]; ok {
		n, err := strconv.Atoi(s)
		if err != nil || n < 1 {
			return 0, nil, badRequest("limit %q is not a positive integer", s)
		}
		if n > a.cfg.MaxPageSize {
			return 0, nil, badRequest("limit %d is above max_page_size %d", n, a.cfg.MaxPageSize)
		}
		limit = n
	}
	after = make([]string, keys)
	if s, ok := q["after"]; ok {
		raw, err := base64.RawURLEncoding.DecodeString(s)
		var got []string
		if err == nil {
			err = json.Unmarshal(raw, &got)
		}
		if err != nil || len(got) != keys {
			return 0, nil, badRequest("after %q is not a cursor from a next link of this list", s)
		}
		after = got
	}
	return limit, after, nil
}

// encodeCursor is the opaque ?after= value for a page ending at sort key keys.
func encodeCursor(keys []string) string {
	b, err := json.Marshal(keys)
	if err != nil {
		panic("graphapi: cursor not encodable: " + err.Error())
	}
	return base64.RawURLEncoding.EncodeToString(b)
}

// pageBody is a HAL list page: items embedded under key, a self link, and a
// next link (the request with after set to cursor) when more is true.
func (a *api) pageBody(r *http.Request, key string, items []obj, more bool, cursor []string) obj {
	links := obj{"self": href(r.URL.RequestURI())}
	if more {
		q := r.URL.Query()
		q.Set("after", encodeCursor(cursor))
		links["next"] = href(r.URL.EscapedPath() + "?" + q.Encode())
	}
	if items == nil {
		items = []obj{}
	}
	return obj{"_links": links, "_embedded": obj{key: items}}
}

func href(h string) obj { return obj{"href": h} }

func hostHref(certname string) string { return "/v1/hosts/" + url.PathEscape(certname) }

func resourceHref(certname string, ref wire.Ref) string {
	return hostHref(certname) + "/resources/" + url.PathEscape(ref.String())
}

func (a *api) hostName(certname string) string { return a.cfg.Site + "/" + certname }

func (a *api) resourceName(certname string, ref wire.Ref) string {
	return a.cfg.Site + "/" + certname + "/" + ref.String()
}
