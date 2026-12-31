package wire

import (
	"bytes"
	"encoding/json"
	"fmt"
	"runtime"
	"sync/atomic"
	"testing"
)

// benchCatalogJSON is a replace_catalog body shaped like the load test's
// all-collect-all host: own resources in 40 classes plus collected Sshkeys,
// total resources in all, each contained by its class or Class[main].
func benchCatalogJSON(b testing.TB, total int) []byte {
	b.Helper()
	own := min(total, 1500)
	var rs, es []any
	ref := func(typ, title string) map[string]any { return map[string]any{"type": typ, "title": title} }
	rs = append(rs, map[string]any{"type": "Class", "title": "main", "tags": []string{"class"}, "exported": false,
		"file": nil, "line": nil, "parameters": map[string]any{"name": "main"}})
	for i := 1; i < own; i++ {
		cls := fmt.Sprintf("Cls%03d", i%40)
		title := fmt.Sprintf("/etc/%s/file%04d.conf", cls, i)
		rs = append(rs, map[string]any{"type": "File", "title": title, "tags": []string{"file", "class", "cls"}, "exported": false,
			"file": "/etc/puppetlabs/code/environments/production/modules/cls/manifests/init.pp", "line": i,
			"parameters": map[string]any{"ensure": "file", "owner": "root", "mode": "0644", "content": fmt.Sprintf("setting_%d = %0120d\n", i, i)}})
		es = append(es, map[string]any{"source": ref("Class", "main"), "target": ref("File", title), "relationship": "contains"})
	}
	for i := own; i < total; i++ {
		title := fmt.Sprintf("host%05d.load.example", i)
		rs = append(rs, map[string]any{"type": "Sshkey", "title": title, "tags": []string{"sshkey", "class", "ssh_keys"}, "exported": false,
			"file": nil, "line": nil, "parameters": map[string]any{"type": "ssh-ed25519", "key": fmt.Sprintf("AAAAC3NzaC1lZDI1NTE5AAAA%040d", i)}})
		es = append(es, map[string]any{"source": ref("Class", "main"), "target": ref("Sshkey", title), "relationship": "contains"})
	}
	body, err := json.Marshal(map[string]any{"certname": "host00000.load.example", "version": "1", "environment": "production",
		"transaction_uuid": nil, "catalog_uuid": nil, "code_id": nil, "job_id": nil,
		"producer_timestamp": "2026-12-17T10:00:00.000Z", "producer": "puppet", "resources": rs, "edges": es})
	if err != nil {
		b.Fatal(err)
	}
	return body
}

// BenchmarkCatalogPath is the handler's share of a replace_catalog: decode,
// content digest, and each resource's body and digest, as store.ReplaceCatalog
// prepares them.
func BenchmarkCatalogPath(b *testing.B) {
	for _, n := range []int{1500, 11500} {
		b.Run(fmt.Sprint(n), func(b *testing.B) {
			body := benchCatalogJSON(b, n)
			b.ReportAllocs()
			b.SetBytes(int64(len(body)))
			for b.Loop() {
				c, err := DecodeCatalog(bytes.NewReader(body))
				if err != nil {
					b.Fatal(err)
				}
				c.ContentDigest()
				for _, r := range c.Resources {
					r.Body()
				}
			}
		})
	}
}

// BenchmarkCatalogPathParallelMixed decodes the way the load does: GOMAXPROCS
// concurrent decodes of catalogs of the sizes a host's catalog takes there
// (1,500 own resources plus 0 to 1,000 collected Sshkeys), with a GC every
// gcEvery decodes (the load saw one per 4.3: 13,392 decodes, 3,098 GCs).
// B/op shows whether the raw slices survive between decodes; a GC every
// 200 ms instead would keep the pool warm and hide the cost.
func BenchmarkCatalogPathParallelMixed(b *testing.B) {
	const gcEvery = 4
	sizes := []int{1500, 1750, 2000, 2250, 2500}
	bodies := make([][]byte, len(sizes))
	var total int64
	for i, n := range sizes {
		bodies[i] = benchCatalogJSON(b, n)
		total += int64(len(bodies[i]))
	}
	var next, decoded atomic.Uint64
	b.ReportAllocs()
	b.SetBytes(total / int64(len(sizes)))
	b.RunParallel(func(pb *testing.PB) {
		i := int(next.Add(1))
		for pb.Next() {
			i++
			if _, err := DecodeCatalog(bytes.NewReader(bodies[i%len(bodies)])); err != nil {
				b.Error(err)
				return
			}
			if decoded.Add(1)%gcEvery == 0 {
				runtime.GC()
			}
		}
	})
}
