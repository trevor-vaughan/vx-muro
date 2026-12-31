package store

import (
	"context"
	"encoding/json"
	"fmt"
	"strconv"
	"sync"
	"testing"
	"time"

	"github.com/voxpupuli/vx-muro/internal/wire"
)

// benchCatalog is a 1,500-resource catalog for host h at generation gen:
// 40 classes of 37 resources, bodies shared across hosts, with a tenth of
// the classes carrying gen so each generation changes ~150 resources.
func benchCatalog(h, gen int) wire.Catalog {
	var rs []wire.Resource
	var es []wire.Edge
	for k := range 40 {
		cls := wire.Resource{Type: "Class", Title: fmt.Sprintf("Cls%03d", (h+k)%120), Tags: []string{"class"}}
		rs = append(rs, cls)
		rev := 0
		if k%10 == gen%10 {
			rev = gen
		}
		for i := 1; i < 37; i++ {
			r := wire.Resource{
				Type: "File", Title: fmt.Sprintf("/etc/%s/f%03d", cls.Title, i), Tags: []string{"file", "class"},
				File: "/etc/puppetlabs/code/site.pp", Line: i,
				Parameters: mustParams(map[string]any{"ensure": "file", "content": fmt.Sprintf("%0200d", i), "rev": json.Number(strconv.Itoa(rev))}),
			}
			rs = append(rs, r)
			es = append(es, edge(cls.Ref(), r.Ref(), "contains"))
		}
	}
	return catalog(fmt.Sprintf("host%05d", h), time.Unix(int64(gen), 0), rs, es)
}

// BenchmarkWriteUnderReaders measures one changed-catalog write while 0-8
// goroutines read the store flat out the way /v1 and facts lookups do. It is
// the in-process form of the load test's mixed phase
// (docs/maintainer/performance.md); run it with GOGC=off, or a cpuprofile,
// or another driver's build tag, to see where the writer's time goes.
func BenchmarkWriteUnderReaders(b *testing.B) {
	const hosts = 50
	for _, readers := range []int{0, 1, 2, 4, 8} {
		b.Run(fmt.Sprintf("readers=%d", readers), func(b *testing.B) {
			s, err := Open(b.TempDir(), 4, testLogger())
			if err != nil {
				b.Fatal(err)
			}
			defer func() {
				if err := s.Close(); err != nil {
					b.Error(err)
				}
			}()
			ctx := context.Background()
			for h := range hosts {
				if _, err := s.ReplaceCatalog(ctx, time.Now().Add(time.Minute), benchCatalog(h, 0), nil, nil); err != nil {
					b.Fatal(err)
				}
			}
			rctx, cancel := context.WithCancel(ctx)
			var wg sync.WaitGroup
			for r := range readers {
				wg.Go(func() {
					for i := r; rctx.Err() == nil; i++ {
						name := fmt.Sprintf("host%05d", i%hosts)
						var err error
						if i%2 == 0 {
							_, err = s.Resources(rctx, ResourceFilter{Certname: name, Type: "File"}, nil, 100)
						} else {
							_, _, _, err = s.Resource(rctx, name, wire.Ref{Type: "Class", Title: fmt.Sprintf("Cls%03d", (i%hosts+i%40)%120)})
						}
						if err != nil && rctx.Err() == nil {
							b.Error(err)
							return
						}
					}
				})
			}
			gen := 1
			for b.Loop() {
				if _, err := s.ReplaceCatalog(ctx, time.Now().Add(time.Minute), benchCatalog(gen%hosts, gen), nil, nil); err != nil {
					b.Fatal(err)
				}
				gen++
			}
			cancel()
			wg.Wait()
		})
	}
}

// BenchmarkReplaceCatalogNewHost writes a first 1,500-resource catalog for a
// new host each iteration: every resource row, body and edge is inserted,
// the per-host cost of populating a store.
func BenchmarkReplaceCatalogNewHost(b *testing.B) {
	s, err := Open(b.TempDir(), 4, testLogger())
	if err != nil {
		b.Fatal(err)
	}
	defer func() {
		if err := s.Close(); err != nil {
			b.Error(err)
		}
	}()
	h := 0
	for b.Loop() {
		b.StopTimer() // building the catalog is not what is measured
		c := benchCatalog(h, 0)
		b.StartTimer()
		if _, err := s.ReplaceCatalog(context.Background(), time.Now().Add(time.Minute), c, nil, nil); err != nil {
			b.Fatal(err)
		}
		h++
	}
}

// collectingCatalog is benchCatalog(h, gen) plus collected copies of
// sshkeys other hosts' Sshkeys, each contained by the host's first class,
// and the staged record that matched them (for a store that elides them).
func collectingCatalog(h, gen, sshkeys int) (wire.Catalog, []CollectionRecord) {
	c := benchCatalog(h, gen)
	container := c.Resources[0].Ref()
	rec := CollectionRecord{Certname: c.Certname, Type: "Sshkey", Digest: fmt.Sprintf("%064x", 1), At: time.Now(),
		Matched: make(map[wire.Ref]string, sshkeys)}
	for i := range sshkeys {
		r := wire.Resource{Type: "Sshkey", Title: fmt.Sprintf("host%05d.load.example", i+1), Tags: []string{"class", "ssh_keys", "sshkey"},
			Parameters: mustParams(map[string]any{"type": "ssh-ed25519", "key": fmt.Sprintf("AAAAC3NzaC1lZDI1NTE5AAAA%040d", i+1)})}
		rec.Matched[r.Ref()] = r.BodyDigest()
		c.Resources = append(c.Resources, r)
		c.Edges = append(c.Edges, edge(container, r.Ref(), "contains"))
	}
	return c, []CollectionRecord{rec}
}

// BenchmarkReplaceCatalogChanged writes a host's changed catalog, ~150 of
// its own resources different each time, with 0 or 10,000 collected
// Sshkeys (the all-collect-all host at 10,000 hosts): the catalog path
// after decoding, body digests and content digest included.
func BenchmarkReplaceCatalogChanged(b *testing.B) {
	for _, sshkeys := range []int{0, 10000} {
		b.Run(fmt.Sprintf("%d", 1480+sshkeys), func(b *testing.B) {
			s, err := Open(b.TempDir(), 4, testLogger())
			if err != nil {
				b.Fatal(err)
			}
			defer func() {
				if err := s.Close(); err != nil {
					b.Error(err)
				}
			}()
			var cats []wire.Catalog
			var recs [][]CollectionRecord
			for gen := range 10 {
				c, r := collectingCatalog(0, gen+1, sshkeys)
				cats, recs = append(cats, c), append(recs, r)
			}
			ctx := context.Background()
			if _, err := s.ReplaceCatalog(ctx, time.Now().Add(time.Minute), cats[0], recs[0], nil); err != nil {
				b.Fatal(err)
			}
			b.ReportAllocs()
			i := 1
			for b.Loop() {
				c := cats[i%len(cats)]
				c.ProducerTimestamp = time.Unix(int64(100+i), 0)
				if _, err := s.ReplaceCatalog(ctx, time.Now().Add(time.Minute), c, recs[i%len(cats)], nil); err != nil {
					b.Fatal(err)
				}
				i++
			}
		})
	}
}

// BenchmarkReplaceCatalogUnchanged replaces a host's catalog with the same
// catalog again, with 0 or 10,000 collected Sshkeys: the steady state of a
// fleet whose catalogs rarely change, where only the check-in is recorded.
func BenchmarkReplaceCatalogUnchanged(b *testing.B) {
	for _, sshkeys := range []int{0, 10000} {
		b.Run(fmt.Sprintf("%d", 1480+sshkeys), func(b *testing.B) {
			s, err := Open(b.TempDir(), 4, testLogger())
			if err != nil {
				b.Fatal(err)
			}
			defer func() {
				if err := s.Close(); err != nil {
					b.Error(err)
				}
			}()
			c, recs := collectingCatalog(0, 1, sshkeys)
			ctx := context.Background()
			if _, err := s.ReplaceCatalog(ctx, time.Now().Add(time.Minute), c, recs, nil); err != nil {
				b.Fatal(err)
			}
			b.ReportAllocs()
			i := 1
			for b.Loop() {
				c.ProducerTimestamp = time.Unix(int64(100+i), 0)
				res, err := s.ReplaceCatalog(ctx, time.Now().Add(time.Minute), c, recs, nil)
				if err != nil {
					b.Fatal(err)
				}
				if !res.Unchanged {
					b.Fatal("catalog not unchanged")
				}
				i++
			}
		})
	}
}

// BenchmarkReadEdges reads back the edges of a host with a 1,500-resource
// catalog (1,480 edges), the read behind /v1's edge listing.
func BenchmarkReadEdges(b *testing.B) {
	s, err := Open(b.TempDir(), 4, testLogger())
	if err != nil {
		b.Fatal(err)
	}
	defer func() {
		if err := s.Close(); err != nil {
			b.Error(err)
		}
	}()
	c := benchCatalog(0, 1)
	ctx := context.Background()
	if _, err := s.ReplaceCatalog(ctx, time.Now().Add(time.Minute), c, nil, nil); err != nil {
		b.Fatal(err)
	}
	b.ReportAllocs()
	for b.Loop() {
		edges, err := s.Edges(ctx, c.Certname)
		if err != nil {
			b.Fatal(err)
		}
		if len(edges) != len(c.Edges) {
			b.Fatalf("read %d edges, want %d", len(edges), len(c.Edges))
		}
	}
}

// BenchmarkResourcesAcrossHosts reads the first 100-row page of a list
// across 500 hosts of 200 resources each, built once: 20 classes of 9
// files, each class one of 60, each file one of 5 bodies, a quarter of the
// classes' files tagged web. tag and type are /v1/resources' searches;
// type_title is the class lookup behind /v1/hosts?class=; none is the
// unfiltered list, the largest read across hosts.
func BenchmarkResourcesAcrossHosts(b *testing.B) {
	const hosts, classes, files = 500, 20, 9
	s, err := Open(b.TempDir(), 4, testLogger())
	if err != nil {
		b.Fatal(err)
	}
	defer func() {
		if err := s.Close(); err != nil {
			b.Error(err)
		}
	}()
	ctx := context.Background()
	for h := range hosts {
		var rs []wire.Resource
		for k := range classes {
			cls := wire.Resource{Type: "Class", Title: fmt.Sprintf("Cls%03d", (h+k)%60), Tags: []string{"class"}}
			rs = append(rs, cls)
			tags := []string{"file", "class"}
			if k%4 == 0 {
				tags = append(tags, "web")
			}
			for i := range files {
				rs = append(rs, wire.Resource{
					Type: "File", Title: fmt.Sprintf("/etc/%s/f%02d", cls.Title, i), Tags: tags,
					File: "/etc/puppetlabs/code/site.pp", Line: i,
					Parameters: mustParams(map[string]any{"ensure": "file", "rev": json.Number(strconv.Itoa((h + i) % 5))}),
				})
			}
		}
		c := catalog(fmt.Sprintf("host%05d", h), time.Unix(1, 0), rs, nil)
		if _, err := s.ReplaceCatalog(ctx, time.Now().Add(time.Minute), c, nil, nil); err != nil {
			b.Fatal(err)
		}
	}
	for _, bm := range []struct {
		name string
		f    ResourceFilter
	}{
		{"tag", ResourceFilter{Tag: "web"}},
		{"type", ResourceFilter{Type: "File"}},
		{"type_title", ResourceFilter{Type: "Class", Title: "Cls007"}},
		{"none", ResourceFilter{}},
	} {
		b.Run(bm.name, func(b *testing.B) {
			b.ReportAllocs()
			for b.Loop() {
				keys, err := s.Resources(ctx, bm.f, nil, 100)
				if err != nil {
					b.Fatal(err)
				}
				if len(keys) != 100 {
					b.Fatalf("read %d rows, want 100", len(keys))
				}
			}
		})
	}
}

// BenchmarkLoadHolders times rebuildHolders over about a million
// host_resources rows: 650 hosts of 1,500 resources, 1,400 of them shared
// with every other host (so each body has hundreds of holders, as in a
// profile-b estate) and 100 the host's own. It reports ns/row.
func BenchmarkLoadHolders(b *testing.B) {
	const hosts, shared, own = 650, 1400, 100
	s, err := Open(b.TempDir(), 4, testLogger())
	if err != nil {
		b.Fatal(err)
	}
	defer func() {
		if err := s.Close(); err != nil {
			b.Error(err)
		}
	}()
	ctx := context.Background()
	for h := range hosts {
		rs := make([]wire.Resource, 0, shared+own)
		for i := range shared {
			rs = append(rs, wire.Resource{
				Type: "File", Title: fmt.Sprintf("/etc/shared/f%04d", i),
				File: "/etc/puppetlabs/code/site.pp", Line: i,
				Parameters: mustParams(map[string]any{"ensure": "file"}),
			})
		}
		for i := range own {
			rs = append(rs, wire.Resource{
				Type: "File", Title: fmt.Sprintf("/etc/%05d/f%03d", h, i),
				File: "/etc/puppetlabs/code/site.pp", Line: i,
				Parameters: mustParams(map[string]any{"ensure": "file"}),
			})
		}
		c := catalog(fmt.Sprintf("host%05d", h), time.Unix(1, 0), rs, nil)
		if _, err := s.ReplaceCatalog(ctx, time.Now().Add(time.Minute), c, nil, nil); err != nil {
			b.Fatal(err)
		}
	}
	const rows = hosts * (shared + own)
	b.ReportAllocs()
	for b.Loop() {
		if err := s.rebuildHolders(); err != nil {
			b.Fatal(err)
		}
	}
	b.ReportMetric(float64(b.Elapsed().Nanoseconds())/float64(b.N)/rows, "ns/row")
}
