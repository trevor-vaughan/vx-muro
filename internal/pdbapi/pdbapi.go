// Package pdbapi serves the part of the PuppetDB HTTP API that the stock
// openvoxdb-termini uses: the command endpoint and three queries. The terminus
// acts on status codes alone and takes a 404 or 5xx for a broken server, so a
// request that is unsupported or invalid is refused with 400, or 413 when it is
// too large, and never with those. One that vx-muro cannot serve just now (a
// command it cannot store, a collection it cannot stage) gets a 503, so that
// the terminus fails over. Both have a one-line JSON body (httperr.Write).
//
// One exception: the PQL endpoint /pdb/query/v4 (and /pdb/query/v4/), which
// only puppetdb_query uses, refuses with a one-line text/plain 400. That
// function JSON-parses the body without checking the status, so a JSON error
// would reach the manifest as data and the compile would go on; plain text
// makes the parse, and so the compile, fail with vx-muro's message, as
// OpenVoxDB's own plain-text query errors do (writePlainError).
package pdbapi

import (
	"fmt"
	"log/slog"
	"net/http"
	"strings"

	"github.com/voxpupuli/vx-muro/internal/collect"
	"github.com/voxpupuli/vx-muro/internal/config"
	"github.com/voxpupuli/vx-muro/internal/httperr"
	"github.com/voxpupuli/vx-muro/internal/metrics"
	"github.com/voxpupuli/vx-muro/internal/store"
	"github.com/voxpupuli/vx-muro/internal/wire"
)

// Recorder is told about every collection a host makes: the query (its
// ExcludeHost is the collecting host), the digest of every match, the
// collector's own exports included, the view of the index it was answered
// from (collect.Index.View) and the rows to send. Record reports false when it
// has no room for it. Staged gives the catalog path the host's records, to be
// charged for before it takes them.
type Recorder interface {
	Record(q collect.Query, digest string, view collect.View, rows []collect.Row) bool
	Staged(certname string) collect.Staged
}

type api struct {
	st  *store.Store
	q   *Queue  // nil unless command_ack is queued
	mem *memory // what commands hold, those in q aside
	idx *collect.Index
	rec Recorder
	cfg config.Config
	m   *metrics.Metrics
	log *slog.Logger

	// The constants of these names, but for the specs.
	maxStaged, maxStagedText int64
}

// New returns the handler for /pdb/. Command after-hooks keep idx in step
// with st, so idx must already hold st's exports (collect.Index.Load).
//
// With cfg.CommandAck queued it opens the command spool
// (cfg.CommandSpoolPath), applies what an earlier run left in it, and
// returns the command queue, which the caller must Close before closing st;
// otherwise the queue is nil and the spool is never opened.
func New(st *store.Store, idx *collect.Index, rec Recorder, cfg config.Config, m *metrics.Metrics, log *slog.Logger) (http.Handler, *Queue, error) {
	a := &api{st: st, idx: idx, rec: rec, cfg: cfg, m: m, log: log, mem: newMemory(), maxStaged: maxStaged, maxStagedText: maxStagedText}
	// At 0 from the start, or increase() misses the first of each.
	for _, reason := range []string{refusedStoreReport, refusedUnsupported, refusedInvalid, refusedTooLarge} {
		m.CommandsRefused.WithLabelValues(reason)
	}
	for _, reason := range []string{refusedInvalid, refusedTooLarge, refusedUnreadable, refusedInternal, refusedWriteTimeout} {
		m.QueuedCommandsRejected.WithLabelValues(reason)
	}
	if cfg.CommandAck == config.AckQueued {
		spool, err := store.OpenSpool(cfg.CommandSpoolPath, log, st.Files()...)
		if err != nil {
			return nil, nil, err
		}
		spool.OnDamage(func() { m.DatabaseDamaged.WithLabelValues("spool").Set(1) })
		if a.q, err = newQueue(spool, cfg.CommandQueueSize, cfg.WriteTimeout, a.preparedSize, a.prepareQueued, st.NoteError, m, log); err != nil {
			_ = spool.Close() // the error being returned is the one that matters
			return nil, nil, err
		}
	}
	return a, a.q, nil
}

const (
	commandPath  = "/pdb/cmd/v1"
	queryPath    = "/pdb/query/v4"
	nodesPath    = queryPath + "/nodes"
	nodePrefix   = nodesPath + "/"
	factsSuffix  = "/facts"
	resourcePath = queryPath + "/resources"
)

func (a *api) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	p := r.URL.Path
	var handle func(http.ResponseWriter, *http.Request)
	method := http.MethodGet
	switch p {
	case commandPath:
		method, handle = http.MethodPost, a.command
	case resourcePath:
		handle = a.resources
	case nodesPath:
		handle = a.nodes
	default:
		rest, isNode := strings.CutPrefix(p, nodePrefix)
		certname, isFacts := strings.CutSuffix(rest, factsSuffix)
		if isNode && isFacts && certname != "" && !strings.Contains(certname, "/") {
			handle = func(w http.ResponseWriter, r *http.Request) { a.facts(w, r, certname) }
		}
	}
	if handle == nil {
		msg := fmt.Sprintf("query endpoint %s is not supported by vx-muro (no PQL)", wire.Clip(p))
		if p == queryPath || p == queryPath+"/" {
			// puppetdb_query's endpoint: see writePlainError.
			writePlainError(w, http.StatusBadRequest, msg)
			return
		}
		httperr.Write(w, http.StatusBadRequest, msg)
		return
	}
	if r.Method != method {
		msg := fmt.Sprintf("method %s on %s is not supported by vx-muro", wire.Clip(r.Method), wire.Clip(p))
		if p == commandPath {
			q := r.URL.Query()
			a.refuse(w, r, http.StatusBadRequest, refusedUnsupported, q.Get("command"), q.Get("certname"), msg)
			return
		}
		httperr.Write(w, http.StatusBadRequest, msg)
		return
	}
	handle(w, r)
}
