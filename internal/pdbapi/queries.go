package pdbapi

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/big"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/voxpupuli/vx-muro/internal/collect"
	"github.com/voxpupuli/vx-muro/internal/httperr"
	"github.com/voxpupuli/vx-muro/internal/wire"
)

// timestampFormat is OpenVoxDB's: ISO-8601 UTC with milliseconds.
const timestampFormat = "2006-01-02T15:04:05.000Z"

// resources answers the collection query the resource terminus builds. Each
// row carries its encoded bytes (collect.Row.JSON), shared with the index:
// the response is those bytes in an array, nothing is encoded or modified.
func (a *api) resources(w http.ResponseWriter, r *http.Request) {
	start := time.Now()
	raw, ok := queryParam(r)
	if !ok {
		a.m.CollectionErrors.Inc()
		httperr.Write(w, http.StatusBadRequest, "resources query: the query parameter is required")
		return
	}
	q, err := collect.Parse([]byte(raw))
	if err != nil {
		a.m.CollectionErrors.Inc()
		httperr.Write(w, http.StatusBadRequest, fmt.Sprintf("resources query is not supported by vx-muro: %v", err))
		return
	}
	view := a.idx.View(q.Type)
	rows, digest, err := view.Collect(r.Context(), q)
	if err != nil {
		// Only the request's context ends the evaluation.
		a.m.CollectionErrors.Inc()
		a.queryFailed(w, r, "resources", err)
		return
	}
	if age := time.Since(a.st.CreatedAt()); age < a.cfg.RunInterval {
		// A cold store answers with what has repopulated so far (docs/maintainer/architecture.md, "Cold store").
		a.log.Warn("store is younger than run_interval; collection may be incomplete",
			"store_age", age.Truncate(time.Second).String(), "certname", wire.Clip(q.ExcludeHost), "type", wire.Clip(q.Type))
	}
	if !a.rec.Record(q, digest, view, rows) {
		// Answered all the same, the host's catalog would be stored without
		// this collection's record.
		a.m.CollectionErrors.Inc()
		a.log.Warn("collection refused: the staged collection records leave no room for its record",
			"certname", wire.Clip(q.ExcludeHost), "type", wire.Clip(q.Type))
		w.Header().Set("Retry-After", memoryRetryAfter)
		httperr.Write(w, http.StatusServiceUnavailable,
			fmt.Sprintf("resources query of %s for %s was refused: too many collections are waiting for their catalogs", wire.Clip(q.ExcludeHost), wire.Clip(q.Type)))
		return
	}

	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	bw := bufio.NewWriter(w)
	err = writeArray(bw, len(rows), func(i int) error {
		_, err := bw.Write(rows[i].JSON)
		return err
	})
	if err == nil {
		err = bw.Flush()
	}
	if err != nil {
		// The status is already sent; the client sees a truncated body.
		a.m.CollectionErrors.Inc()
		a.log.Info("collection response not delivered", "certname", wire.Clip(q.ExcludeHost), "type", wire.Clip(q.Type), "error", err)
		return
	}
	a.m.CollectionDuration.Observe(time.Since(start).Seconds())
}

// writeArray writes "[", each element separated by ",", then "]".
func writeArray(w io.Writer, n int, elem func(i int) error) error {
	if _, err := io.WriteString(w, "["); err != nil {
		return err
	}
	for i := range n {
		if i > 0 {
			if _, err := io.WriteString(w, ","); err != nil {
				return err
			}
		}
		if err := elem(i); err != nil {
			return err
		}
	}
	_, err := io.WriteString(w, "]\n")
	return err
}

// queryParam returns the query parameter; ok is false when it is absent.
func queryParam(r *http.Request) (string, bool) {
	vals, ok := r.URL.Query()["query"]
	if !ok {
		return "", false
	}
	return vals[0], true
}

type factRow struct {
	Certname    string `json:"certname"`
	Name        string `json:"name"`
	Value       any    `json:"value"`
	Environment string `json:"environment"`
}

// facts answers /pdb/query/v4/nodes/<certname>/facts as OpenVoxDB does: 404
// for a host never seen, otherwise the facts of an active host, one row per
// top-level fact (none for an inactive host or one without facts).
func (a *api) facts(w http.ResponseWriter, r *http.Request, certname string) {
	if _, ok := queryParam(r); ok {
		httperr.Write(w, http.StatusBadRequest, "facts query: a query parameter is not supported by vx-muro on this endpoint")
		return
	}
	host, found, err := a.st.Host(r.Context(), certname)
	if err != nil {
		a.queryFailed(w, r, "facts", err)
		return
	}
	if !found {
		httperr.Write(w, http.StatusNotFound, "No information is known about node "+wire.Clip(certname))
		return
	}
	rows := []factRow{}
	if host.Active() {
		values, env, found, err := a.st.Facts(r.Context(), certname)
		if err != nil {
			a.queryFailed(w, r, "facts", err)
			return
		}
		if found {
			for name, v := range values {
				rows = append(rows, factRow{Certname: certname, Name: name, Value: v, Environment: env})
			}
			sort.Slice(rows, func(i, j int) bool { return rows[i].Name < rows[j].Name })
		}
	}
	writeJSON(w, http.StatusOK, rows)
}

// queryFailed answers a store read error: a server fault, unless the request's
// context has ended. That is answered too, as clientGone does: a client that
// has only closed its sending side still reads, and net/http would tell it 200.
func (a *api) queryFailed(w http.ResponseWriter, r *http.Request, what string, err error) {
	a.st.NoteError(err)
	if r.Context().Err() != nil {
		// The context's error: a driver names an interrupted read its own way.
		a.log.Info("client went away during query", "query", what, "error", r.Context().Err())
		httperr.Write(w, http.StatusServiceUnavailable, what+" query was not answered: the connection was closed")
		return
	}
	a.log.Error("query failed", "query", what, "error", err)
	httperr.Write(w, http.StatusInternalServerError, what+" query failed: internal error")
}

// nodeRow is one row of /pdb/query/v4/nodes. vx-muro keeps no reports, so
// the report fields are always null; Active hosts only, so deactivated and
// expired are null too.
type nodeRow struct {
	Certname                     string  `json:"certname"`
	Deactivated                  *string `json:"deactivated"`
	Expired                      *string `json:"expired"`
	CatalogTimestamp             *string `json:"catalog_timestamp"`
	FactsTimestamp               *string `json:"facts_timestamp"`
	ReportTimestamp              *string `json:"report_timestamp"`
	CatalogEnvironment           *string `json:"catalog_environment"`
	FactsEnvironment             *string `json:"facts_environment"`
	ReportEnvironment            *string `json:"report_environment"`
	LatestReportStatus           *string `json:"latest_report_status"`
	LatestReportHash             *string `json:"latest_report_hash"`
	LatestReportNoop             *bool   `json:"latest_report_noop"`
	LatestReportNoopPending      *bool   `json:"latest_report_noop_pending"`
	LatestReportCorrectiveChange *bool   `json:"latest_report_corrective_change"`
	LatestReportJobID            *string `json:"latest_report_job_id"`
	CachedCatalogStatus          *string `json:"cached_catalog_status"`
}

func timestamp(t time.Time) *string {
	if t.IsZero() {
		return nil
	}
	s := t.UTC().Format(timestampFormat)
	return &s
}

func nonEmpty(s string) *string {
	if s == "" {
		return nil
	}
	return &s
}

// factFilter is one term of the facts search: [op, ["fact", name], value],
// negated for ["not", ["=", ...]].
type factFilter struct {
	op    string
	name  string
	value any
	canon string // canonical JSON of value, for "="
	// num is value parsed (parseExact) when it is a number; nil when it is
	// not, or does not parse, so that no number matches it.
	num    *big.Rat
	negate bool
}

func (f factFilter) match(v any, present bool) bool {
	if f.op == "=" {
		eq := false
		if present {
			// Two numbers compare by value (4 = 4.0), as in OpenVoxDB;
			// anything else by canonical JSON.
			_, qNum := f.value.(json.Number)
			vn, vNum := v.(json.Number)
			if qNum && vNum {
				c, ok := compareNumber(vn, f.num)
				eq = ok && c == 0
			} else {
				c, err := wire.Canonical(v)
				eq = err == nil && string(c) == f.canon
			}
		}
		return eq != f.negate
	}
	n, ok := v.(json.Number)
	if !present || !ok {
		return false
	}
	c, ok := compareNumber(n, f.num)
	if !ok {
		return false
	}
	switch f.op {
	case ">":
		return c > 0
	case "<":
		return c < 0
	case ">=":
		return c >= 0
	default: // "<="
		return c <= 0
	}
}

// maxExponent is Postgres numeric's decimal exponent limit. OpenVoxDB compares
// fact numbers as SQL numeric, which is exact and refuses a larger exponent;
// the bound also stops a literal like 1e999999999 from making big.Rat build a
// huge power of ten.
const maxExponent = 131072

// compareNumber orders a JSON number against b, a query operand parsed
// once with parseExact (nil if that failed), exactly, as SQL numeric does
// (so 1e400 > 1 and 0.1 != 0.10000000000000001). ok is false, and the pair
// matches under no operator, when either does not parse or has an
// exponent beyond maxExponent (Postgres would refuse it). "=" uses it too,
// so every operator agrees.
func compareNumber(a json.Number, b *big.Rat) (c int, ok bool) {
	ar, aok := parseExact(a)
	if !aok || b == nil {
		return 0, false
	}
	return ar.Cmp(b), true
}

func parseExact(n json.Number) (*big.Rat, bool) {
	lit := string(n)
	if i := strings.IndexAny(lit, "eE"); i >= 0 {
		exp, err := strconv.Atoi(lit[i+1:])
		if err != nil || exp > maxExponent || exp < -maxExponent {
			return nil, false
		}
	}
	return new(big.Rat).SetString(lit)
}

// maxFactTerms is the most terms one facts search may have. The facts terminus
// sends a handful. Each costs a read of its fact's values, and a number of
// eight bytes takes up to 54 KB once parsed (maxExponent).
const maxFactTerms = 100

// parseFactSearch accepts exactly the form the facts terminus builds:
// ["and", F, F...] with F = [OP, ["fact", name], value], OP one of = > < >= <=
// (the ordering operators need a number), or ["not", ["=", ["fact", name], value]].
func parseFactSearch(raw string) ([]factFilter, error) {
	dec := json.NewDecoder(strings.NewReader(raw))
	dec.UseNumber()
	var q any
	if err := dec.Decode(&q); err != nil {
		return nil, fmt.Errorf("invalid JSON: %v", wire.ClipError(err))
	}
	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		return nil, errors.New("trailing data after the query")
	}
	top, ok := q.([]any)
	if !ok || len(top) == 0 || top[0] != "and" {
		return nil, fmt.Errorf("query must be [\"and\", ...], got %s", fragment(q))
	}
	if len(top) == 1 {
		// OpenVoxDB refuses it too: 'and' takes at least one argument.
		return nil, errors.New(`"and" needs at least one term`)
	}
	if n := len(top) - 1; n > maxFactTerms {
		return nil, fmt.Errorf("query has %d terms, more than %d", n, maxFactTerms)
	}
	filters := make([]factFilter, 0, len(top)-1)
	for _, term := range top[1:] {
		f, err := parseFactTerm(term)
		if err != nil {
			return nil, err
		}
		filters = append(filters, f)
	}
	return filters, nil
}

func parseFactTerm(term any) (factFilter, error) {
	bad := fmt.Errorf("unsupported term %s", fragment(term))
	t, ok := term.([]any)
	if !ok {
		return factFilter{}, bad
	}
	negate := false
	if len(t) == 2 && t[0] == "not" {
		inner, ok := t[1].([]any)
		if !ok || len(inner) == 0 || inner[0] != "=" {
			return factFilter{}, bad
		}
		t, negate = inner, true
	}
	if len(t) != 3 {
		return factFilter{}, bad
	}
	op, _ := t[0].(string)
	field, ok := t[1].([]any)
	if !ok || len(field) != 2 || field[0] != "fact" {
		return factFilter{}, bad
	}
	name, ok := field[1].(string)
	if !ok {
		return factFilter{}, bad
	}
	f := factFilter{op: op, name: name, value: t[2], negate: negate}
	if n, ok := t[2].(json.Number); ok {
		if r, ok := parseExact(n); ok {
			f.num = r
		}
	}
	switch op {
	case "=":
		c, err := wire.Canonical(t[2])
		if err != nil {
			return factFilter{}, bad
		}
		f.canon = string(c)
	case ">", "<", ">=", "<=":
		if _, ok := t[2].(json.Number); !ok {
			return factFilter{}, fmt.Errorf("%s needs a number in %s", op, fragment(term))
		}
	default:
		return factFilter{}, bad
	}
	return f, nil
}

// fragment renders part of a query for an error message.
func fragment(v any) string {
	b, err := wire.Canonical(v)
	if err != nil {
		return wire.Clip(fmt.Sprintf("%v", v))
	}
	return wire.Clip(string(b))
}

// nodes answers the facts search (/pdb/query/v4/nodes?query=...) over active
// hosts, sorted by certname.
func (a *api) nodes(w http.ResponseWriter, r *http.Request) {
	raw, ok := queryParam(r)
	if !ok {
		httperr.Write(w, http.StatusBadRequest, "nodes query: the query parameter is required")
		return
	}
	filters, err := parseFactSearch(raw)
	if err != nil {
		httperr.Write(w, http.StatusBadRequest, fmt.Sprintf("nodes query is not supported by vx-muro: %v", err))
		return
	}
	hosts, err := a.st.ActiveHosts(r.Context())
	if err != nil {
		a.queryFailed(w, r, "nodes", err)
		return
	}
	values := map[string]map[string]any{}
	for _, f := range filters {
		if _, done := values[f.name]; done {
			continue
		}
		if values[f.name], err = a.st.FactValues(r.Context(), f.name); err != nil {
			a.queryFailed(w, r, "nodes", err)
			return
		}
	}
	rows := []nodeRow{}
	for _, h := range hosts {
		matched := true
		for _, f := range filters {
			v, present := values[f.name][h.Certname]
			if !f.match(v, present) {
				matched = false
				break
			}
		}
		if matched {
			rows = append(rows, nodeRow{
				Certname:           h.Certname,
				CatalogTimestamp:   timestamp(h.CatalogAt),
				FactsTimestamp:     timestamp(h.FactsAt),
				CatalogEnvironment: nonEmpty(h.CatalogEnvironment),
				FactsEnvironment:   nonEmpty(h.FactsEnvironment),
			})
		}
	}
	writeJSON(w, http.StatusOK, rows)
}
