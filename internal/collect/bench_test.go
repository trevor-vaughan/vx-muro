package collect

import (
	"context"
	"fmt"
	"slices"
	"testing"

	"github.com/voxpupuli/vx-muro/internal/store"
	"github.com/voxpupuli/vx-muro/internal/wire"
)

// BenchmarkCollectParamFilter collects 50 matches by parameter from 30k rows
// of one type (10k hosts x 3 exports).
func BenchmarkCollectParamFilter(b *testing.B) {
	m := map[string]store.ExportDelta{}
	for h := range 10000 {
		c := fmt.Sprintf("host%05d.example", h)
		d := store.ExportDelta{Certname: c, Environment: "production"}
		for i := range 3 {
			grp := fmt.Sprintf("g%d", h%200)
			if h%200 == 7 && i > 0 {
				grp = "other"
			}
			d.Upserts = append(d.Upserts, res("Sshkey", fmt.Sprintf("%s-%d", c, i), []string{"sshkey"},
				map[string]any{"grp": grp, "key": "AAAAB3NzaC1yc2E", "type": "ssh-rsa", "host_aliases": []any{c, "alias"}}))
		}
		m[c] = d
	}
	idx := NewIndex()
	idx.Load(m)
	q, err := Parse([]byte(`["and",["=","type","Sshkey"],["=","exported",true],["not",["=","certname","x"]],["=",["parameter","grp"],"g7"]]`))
	if err != nil {
		b.Fatal(err)
	}
	if rows, _, err := idx.View(q.Type).Collect(context.Background(), q); err != nil || len(rows) != 50 {
		b.Fatalf("matched %d rows, want 50: %v", len(rows), err)
	}
	b.ReportAllocs()
	for b.Loop() {
		if _, _, err := idx.View(q.Type).Collect(context.Background(), q); err != nil {
			b.Fatal(err)
		}
	}
}

// BenchmarkApplyLargeType applies a one-host delta to an index holding 30k
// rows of one type (10k hosts x 3 exports).
func BenchmarkApplyLargeType(b *testing.B) {
	m := map[string]store.ExportDelta{}
	for h := range 10000 {
		c := fmt.Sprintf("host%05d.example", h)
		d := store.ExportDelta{Certname: c, Environment: "production"}
		for i := range 3 {
			d.Upserts = append(d.Upserts, res("Sshkey", fmt.Sprintf("%s-%d", c, i), []string{"sshkey"},
				map[string]any{"key": "AAAAB3NzaC1yc2E", "type": "ssh-rsa"}))
		}
		m[c] = d
	}
	idx := NewIndex()
	idx.Load(m)
	d := store.ExportDelta{Certname: "host05000.example", Environment: "production",
		Upserts: []wire.Resource{res("Sshkey", "host05000.example-1", []string{"sshkey"}, map[string]any{"key": "new", "type": "ssh-rsa"})}}
	b.ReportAllocs()
	for b.Loop() {
		idx.Apply(d)
	}
}

// nagiosEstate builds hosts hosts of 5 Nagios_host exports each, tagged with
// the group group(h) returns for host h.
func nagiosEstate(hosts int, group func(h int) int) map[string]store.ExportDelta {
	m := make(map[string]store.ExportDelta, hosts)
	for h := range hosts {
		c := fmt.Sprintf("host%05d.example", h)
		d := store.ExportDelta{Certname: c, Environment: "production"}
		for i := range 5 {
			d.Upserts = append(d.Upserts, res("Nagios_host", fmt.Sprintf("%s-check%d", c, i),
				[]string{"nagios_host", fmt.Sprintf("nagios_group_%d", group(h)), "class", "monitored"},
				map[string]any{"address": c, "use": "generic-host"}))
		}
		m[c] = d
	}
	return m
}

const nagiosGroup7Query = `["and",["=","type","Nagios_host"],["=","exported",true],["not",["=","certname","x"]],["=","tag","nagios_group_7"]]`

func benchCollect(b *testing.B, m map[string]store.ExportDelta, query string, wantRows int) {
	b.Helper()
	idx := NewIndex()
	idx.Load(m)
	q, err := Parse([]byte(query))
	if err != nil {
		b.Fatal(err)
	}
	if rows, _, err := idx.View(q.Type).Collect(context.Background(), q); err != nil || len(rows) != wantRows {
		b.Fatalf("matched %d rows, want %d: %v", len(rows), wantRows, err)
	}
	b.ReportAllocs()
	for b.Loop() {
		if _, _, err := idx.View(q.Type).Collect(context.Background(), q); err != nil {
			b.Fatal(err)
		}
	}
}

// BenchmarkCollectTagGroup collects 50 rows by tag from 50k rows of one type
// where each group's hosts are adjacent.
func BenchmarkCollectTagGroup(b *testing.B) {
	benchCollect(b, nagiosEstate(10000, func(h int) int { return h / 10 }), nagiosGroup7Query, 50)
}

// BenchmarkCollectTagGroupScattered is BenchmarkCollectTagGroup with each
// group's hosts spread across the whole certname range.
func BenchmarkCollectTagGroupScattered(b *testing.B) {
	benchCollect(b, nagiosEstate(10000, func(h int) int { return h % 1000 }), nagiosGroup7Query, 50)
}

// BenchmarkCollectAll collects every row of a 10k-row type but one host's.
func BenchmarkCollectAll(b *testing.B) {
	m := map[string]store.ExportDelta{}
	for h := range 10000 {
		c := fmt.Sprintf("host%05d.example", h)
		m[c] = store.ExportDelta{Certname: c, Environment: "production", Upserts: []wire.Resource{
			res("Sshkey", c+"-key", []string{"sshkey"}, map[string]any{"key": "AAAAB3NzaC1yc2E", "type": "ssh-rsa"})}}
	}
	benchCollect(b, m, `["and",["=","type","Sshkey"],["=","exported",true],["not",["=","certname","host00000.example"]]]`, 9999)
}

// titleTagged returns a copy of m whose hosts export perHost Nagios_hosts
// each, every one also tagged with its own title, as Puppet tags a resource
// with its title when the title is a valid tag (Puppet::Util::Tagging
// tag_if_valid); exported titles are usually host-specific, so a chunk's
// tag set grows with its hosts' exports.
func titleTagged(m map[string]store.ExportDelta, perHost int) map[string]store.ExportDelta {
	out := make(map[string]store.ExportDelta, len(m))
	for c, d := range m {
		tmpl := d.Upserts[0]
		d.Upserts = make([]wire.Resource, perHost)
		for i := range perHost {
			title := fmt.Sprintf("%s-check%d", c, i)
			d.Upserts[i] = res("Nagios_host", title, append(slices.Clone(tmpl.Tags), title), nil)
			d.Upserts[i].Parameters = tmpl.Parameters
		}
		out[c] = d
	}
	return out
}

// BenchmarkCollectTagGroupTitleTags is BenchmarkCollectTagGroup on a
// title-tagged estate: with 5 exports a host a chunk's set holds ~330 tags;
// with 20, almost every chunk's set is over maxTagSet and only block sets
// prune.
func BenchmarkCollectTagGroupTitleTags(b *testing.B) {
	for _, perHost := range []int{5, 20} {
		b.Run(fmt.Sprintf("exports=%d", perHost), func(b *testing.B) {
			benchCollect(b, titleTagged(nagiosEstate(10000, func(h int) int { return h / 10 }), perHost), nagiosGroup7Query, 10*perHost)
		})
	}
}

// BenchmarkApplyNewHostTitleTags adds a host (perHost title-tagged
// exports) in the middle of a 10,000-host title-tagged type and removes it
// again: the writer's cost of a host appearing and vanishing.
func BenchmarkApplyNewHostTitleTags(b *testing.B) {
	for _, perHost := range []int{5, 20} {
		b.Run(fmt.Sprintf("exports=%d", perHost), func(b *testing.B) {
			m := titleTagged(nagiosEstate(10000, func(h int) int { return h / 10 }), perHost)
			idx := NewIndex()
			idx.Load(m)
			const c = "host05000.example-new"
			d := store.ExportDelta{Certname: c, Environment: "production"}
			for i := range perHost {
				title := fmt.Sprintf("%s-check%d", c, i)
				d.Upserts = append(d.Upserts, res("Nagios_host", title,
					[]string{"nagios_host", "nagios_group_500", "class", "monitored", title},
					map[string]any{"address": c, "use": "generic-host"}))
			}
			b.ReportAllocs()
			for b.Loop() {
				idx.Apply(d)
				idx.RemoveHost(c)
			}
		})
	}
}

// BenchmarkApplyHostManyExports upserts one export of a host holding 2,000
// exports of a 52k-row type.
func BenchmarkApplyHostManyExports(b *testing.B) {
	m := nagiosEstate(10000, func(h int) int { return h / 10 })
	big := store.ExportDelta{Certname: "host00000.example", Environment: "production"}
	for i := range 2000 {
		big.Upserts = append(big.Upserts, res("Nagios_host", fmt.Sprintf("%s-check%d", big.Certname, i),
			[]string{"nagios_host", "nagios_group_0", "class", "monitored"},
			map[string]any{"address": big.Certname, "use": "generic-host"}))
	}
	m[big.Certname] = big
	idx := NewIndex()
	idx.Load(m)
	// A ring of distinct deltas, built outside the timed loop.
	deltas := make([]store.ExportDelta, 256)
	for i := range deltas {
		deltas[i] = store.ExportDelta{Certname: big.Certname, Environment: "production", Upserts: []wire.Resource{
			res("Nagios_host", big.Certname+"-check1000", []string{"nagios_host", "nagios_group_0", "class", "monitored"},
				map[string]any{"address": fmt.Sprintf("10.0.0.%d", i), "use": "generic-host"})}}
	}
	b.ReportAllocs()
	n := 0
	for b.Loop() {
		idx.Apply(deltas[n%len(deltas)])
		n++
	}
}
