package pdbapi

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	. "github.com/onsi/gomega"

	"github.com/voxpupuli/vx-muro/internal/collect"
	"github.com/voxpupuli/vx-muro/internal/store"
	"github.com/voxpupuli/vx-muro/internal/wire"
)

// benchCollection loads m into a fresh env's index, checks one GET of path
// returns 200 and wantRows rows, then times the GET. Collections are
// recorded into collect.Staging as in production: the test fake re-collects
// and keeps every response's rows, so the heap, and the GC's work, would grow
// with b.N.
func benchCollection(b *testing.B, m map[string]store.ExportDelta, q string, wantRows int) {
	b.Helper()
	e := newEnv(b)
	e.api.rec = collect.NewStaging(time.Minute, time.Now)
	e.idx.Load(m)
	path := query("/pdb/query/v4/resources", q)
	w := e.get(path)
	if w.Code != http.StatusOK {
		b.Fatalf("status %d: %s", w.Code, w.Body)
	}
	var rows []json.RawMessage
	if err := json.Unmarshal(w.Body.Bytes(), &rows); err != nil {
		b.Fatal(err)
	}
	if len(rows) != wantRows {
		b.Fatalf("%d rows, want %d", len(rows), wantRows)
	}
	b.ReportAllocs()
	for b.Loop() {
		e.get(path)
	}
}

// BenchmarkCollectionResponseAll serves 9,999 Sshkey rows (10,000 exporters
// less the excluded host) through the handler.
func BenchmarkCollectionResponseAll(b *testing.B) {
	m := map[string]store.ExportDelta{}
	for h := range 10000 {
		c := fmt.Sprintf("host%05d.example", h)
		m[c] = store.ExportDelta{Certname: c, Environment: "production", Upserts: []wire.Resource{
			{Type: "Sshkey", Title: c + "-key", Exported: true, Tags: []string{"sshkey"},
				Parameters: mustParams(map[string]any{"key": "AAAAB3NzaC1yc2E", "type": "ssh-rsa"})}}}
	}
	benchCollection(b, m, `["and",["=","type","Sshkey"],["=","exported",true],["not",["=","certname","host00000.example"]]]`, 9999)
}

// BenchmarkCollectionResponseGroup serves 50 of 50,000 Nagios_host rows
// selected by tag through the handler. Its estate must stay identical to
// collect.nagiosEstate(10000, h/10) (test helpers do not cross packages).
func BenchmarkCollectionResponseGroup(b *testing.B) {
	m := map[string]store.ExportDelta{}
	for h := range 10000 {
		c := fmt.Sprintf("host%05d.example", h)
		d := store.ExportDelta{Certname: c, Environment: "production"}
		for i := range 5 {
			d.Upserts = append(d.Upserts, wire.Resource{Type: "Nagios_host", Title: fmt.Sprintf("%s-check%d", c, i), Exported: true,
				Tags:       []string{"nagios_host", fmt.Sprintf("nagios_group_%d", h/10), "class", "monitored"},
				Parameters: mustParams(map[string]any{"address": c, "use": "generic-host"})})
		}
		m[c] = d
	}
	benchCollection(b, m, `["and",["=","type","Nagios_host"],["=","exported",true],["not",["=","certname","x"]],["=","tag","nagios_group_7"]]`, 50)
}

// ordinaryCatalog is a catalog of n resources and nearly twice as many edges,
// as ordinary ones have; change makes a tenth of the resources differ.
func ordinaryCatalog(certname string, n, change int) []byte {
	resources := make([]string, n)
	edges := make([]string, 0, 2*n)
	for i := range resources {
		c := 0
		if i%10 == 0 {
			c = change
		}
		resources[i] = fmt.Sprintf(`{"type":"File","title":"/etc/app%d/conf.d/file%d.conf","tags":["file","class","app%d","profile::app%d"],`+
			`"file":"/etc/puppetlabs/code/environments/production/modules/app/manifests/config.pp","line":%d,"exported":false,`+
			`"parameters":{"ensure":"file","owner":"root","group":"root","mode":"0644","content":"setting = %d\nother = %s\n"}}`,
			i%50, i, i%50, i%50, i, c, certname)
		if i > 0 {
			for _, e := range [][2]any{{i - 1, "before"}, {i / 2, "contains"}} {
				edges = append(edges, fmt.Sprintf(`{"source":{"type":"File","title":"/etc/app%d/conf.d/file%d.conf"},"target":{"type":"File","title":"/etc/app%d/conf.d/file%d.conf"},"relationship":%q}`,
					e[0].(int)%50, e[0], i%50, i, e[1]))
			}
		}
	}
	return bytes.Replace(catalogBody(certname, 0, resources...), []byte(`"edges":[]`), []byte(`"edges":[`+strings.Join(edges, ",")+`]`), 1)
}

// BenchmarkCommittedConcurrent sends ordinary commands under command_ack
// committed from four clients per CPU, each command for the next host:
// "unchanged" repeats what the host sent before, as most agent runs do.
func BenchmarkCommittedConcurrent(b *testing.B) {
	facts := func(host string, _, change int) []byte {
		values := make([]string, 1500)
		for i := range values {
			values[i] = fmt.Sprintf(`"fact_%d":{"name":"value %d of %s","size":%d}`, i, i, host, i%10*change)
		}
		return factsBody(host, 0, "{"+strings.Join(values, ",")+"}")
	}
	for _, c := range []struct {
		name, command, version string
		hosts                  int
		resources, changes     int
		body                   func(host string, resources, change int) []byte
	}{
		{"catalog1500/unchanged", "replace_catalog", "9", 40, 1500, 1, ordinaryCatalog},
		{"catalog1500/changed", "replace_catalog", "9", 40, 1500, 2, ordinaryCatalog},
		{"catalog11500/unchanged", "replace_catalog", "9", 8, 11500, 1, ordinaryCatalog},
		{"facts/unchanged", "replace_facts", "5", 40, 0, 1, facts},
	} {
		var e *env
		var urls []string
		var bodies [][]byte
		var size int
		b.Run(c.name, func(sub *testing.B) {
			if e == nil { // once, not for each b.N tried
				RegisterTestingT(b) // cmdRequest and gz expect
				e = newEnv(b)
				e.api.cfg.MaxRequestBytes = 32 << 20
				e.api.cfg.WriteTimeout = time.Minute
				for change := range c.changes {
					for h := range c.hosts {
						host := fmt.Sprintf("host%d", h)
						body := c.body(host, c.resources, change)
						size = len(body)
						r := cmdRequest(c.command, c.version, host, body)
						if w := e.do(r); w.Code != http.StatusOK {
							sub.Fatalf("status %d: %s", w.Code, w.Body)
						}
						urls, bodies = append(urls, r.URL.String()), append(bodies, gz(body))
					}
				}
			}
			var next atomic.Int64
			sub.SetParallelism(4)
			sub.ReportAllocs()
			sub.SetBytes(int64(size))
			sub.ResetTimer()
			sub.RunParallel(func(pb *testing.PB) {
				for pb.Next() {
					i := int(next.Add(1)) % len(urls)
					r := httptest.NewRequest(http.MethodPost, urls[i], bytes.NewReader(bodies[i]))
					r.Header.Set("Content-Encoding", "gzip")
					if w := e.do(r); w.Code != http.StatusOK {
						sub.Errorf("status %d: %s", w.Code, w.Body)
						return
					}
				}
			})
		})
	}
}
