package graphapi

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/voxpupuli/vx-muro/internal/collect"
	"github.com/voxpupuli/vx-muro/internal/config"
	"github.com/voxpupuli/vx-muro/internal/store"
	"github.com/voxpupuli/vx-muro/internal/wire"
)

const benchHosts = 2000

func benchHost(i int) string { return fmt.Sprintf("host%05d.example", i%benchHosts) }

// benchAPI serves benchHosts hosts that each export an Sshkey and collect
// the previous host's by a parameter equal to their own certname: as many
// distinct filters as hosts. With shared, every other host also exports
// Sshkey[shared], each with its own parameters, which the next one collects.
func benchAPI(b *testing.B, shared bool) http.Handler {
	b.Helper()
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	st, err := store.Open(b.TempDir(), 4, log)
	if err != nil {
		b.Fatal(err)
	}
	b.Cleanup(func() {
		if err := st.Close(); err != nil {
			b.Error(err)
		}
	})
	stored := 0
	keys := func(i int) []wire.Resource {
		k := wire.Resource{Type: "Sshkey", Title: benchHost(i), Exported: true, Tags: []string{"ssh", "sshkey"},
			Parameters: mustParams(map[string]any{"key": "AAAAB3NzaC1yc2E", "peer": benchHost(i + 1)})}
		if !shared || i%2 != 0 {
			return []wire.Resource{k}
		}
		s := k
		s.Title = "shared"
		return []wire.Resource{k, s}
	}
	exports := map[string]store.ExportDelta{}
	for i := range benchHosts {
		exports[benchHost(i)] = store.ExportDelta{Certname: benchHost(i), Environment: "production", Upserts: keys(i)}
		stored += len(keys(i))
	}
	idx := collect.NewIndex()
	idx.Load(exports)
	staging := collect.NewStaging(time.Hour, time.Now)
	for i := range benchHosts {
		h := benchHost(i)
		q, err := collect.Parse([]byte(query("Sshkey", h, `["=",["parameter","peer"],"`+h+`"]`)))
		if err != nil {
			b.Fatal(err)
		}
		view := idx.View(q.Type)
		rows, digest, err := view.Collect(context.Background(), q)
		if err != nil {
			b.Fatal(err)
		}
		staging.Record(q, digest, view, rows)
		rs := keys(i)
		for _, k := range keys(i + benchHosts - 1) {
			rs = append(rs, k.Collected())
		}
		c := wire.Catalog{Certname: h, Environment: "production", Producer: "puppet", Version: "1", ProducerTimestamp: t0,
			Resources: rs}
		if _, err := st.ReplaceCatalog(context.Background(), time.Now().Add(time.Minute), c, staging.Staged(h).Take(), nil); err != nil {
			b.Fatal(err)
		}
	}
	if n := st.ResourceCount(); n != int64(stored) {
		b.Fatalf("%d stored rows, want %d: the collected copies are not members", n, stored)
	}
	return New(st, idx, config.Config{Site: site, MaxPageSize: 1000, MaxWalkDepth: 10}, log)
}

func benchPage(b *testing.B, api http.Handler, name, href string) {
	b.Run(name, func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			w := httptest.NewRecorder()
			api.ServeHTTP(w, httptest.NewRequest(http.MethodGet, href, nil))
			if w.Code != http.StatusOK {
				b.Fatalf("GET %s: %d %s", href, w.Code, w.Body)
			}
		}
	})
}

// BenchmarkCrossHostPage reads one page of 100 from a search across hosts.
func BenchmarkCrossHostPage(b *testing.B) {
	api := benchAPI(b, false)
	benchPage(b, api, "type/first", "/v1/resources?type=Sshkey")
	benchPage(b, api, "type/middle", "/v1/resources?type=Sshkey&after="+encodeCursor([]string{benchHost(benchHosts / 2), ""}))
	benchPage(b, api, "type/last", "/v1/resources?type=Sshkey&after="+encodeCursor([]string{benchHost(benchHosts - 10), ""}))
	benchPage(b, api, "title", "/v1/resources?type=Sshkey&title="+benchHost(benchHosts/2))
	benchPage(b, api, "tag/first", "/v1/resources?tag=ssh")
	// Each differing copy of the shared title is a bucket of its own.
	benchPage(b, benchAPI(b, true), "tag/shared-title", "/v1/resources?tag=ssh")
}
