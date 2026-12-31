package wire

import (
	"bytes"
	"encoding/json"
	"slices"
	"sort"
	"strconv"
	"strings"
	"testing"
	"time"
)

// FuzzDecodeCatalog checks DecodeCatalog against encoding/json on any
// input: a document encoding/json cannot read is refused as invalid JSON,
// and an accepted one has exactly the fields encoding/json (UseNumber)
// reads from it, tags sorted and deduplicated.
func FuzzDecodeCatalog(f *testing.F) {
	for _, c := range goldenCorpus(f)[:40] {
		f.Add(c.doc)
	}
	// Two optional strings that differ, so that one read into the other's
	// field shows.
	f.Add([]byte(`{"certname":"a","version":"1","environment":"e","producer_timestamp":"2026-12-16T10:00:00Z",` +
		`"code_id":"code","job_id":"job","resources":[],"edges":[]}`))
	f.Fuzz(func(t *testing.T, doc []byte) {
		got, err := DecodeCatalog(bytes.NewReader(doc))
		dec := json.NewDecoder(bytes.NewReader(doc))
		dec.UseNumber()
		var v any
		stdErr := dec.Decode(&v)
		if stdErr != nil {
			if err == nil || !strings.Contains(err.Error(), "invalid JSON") {
				t.Fatalf("encoding/json: %v; DecodeCatalog: %v", stdErr, err)
			}
			return
		}
		if err != nil {
			return
		}
		m := v.(map[string]any)
		if got.Certname != m["certname"] || got.Version != m["version"] || got.Environment != m["environment"] {
			t.Fatalf("metadata %+v from %v", got, m)
		}
		// Absent and null optional strings are both "".
		for key, have := range map[string]string{
			"producer": got.Producer, "transaction_uuid": got.TransactionUUID,
			"catalog_uuid": got.CatalogUUID, "code_id": got.CodeID, "job_id": got.JobID,
		} {
			if s, _ := m[key].(string); s != have {
				t.Fatalf("%s %q, encoding/json read %v", key, have, m[key])
			}
		}
		ts, err := time.Parse(time.RFC3339Nano, m["producer_timestamp"].(string))
		if err != nil || !ts.Equal(got.ProducerTimestamp) {
			t.Fatalf("producer_timestamp %v, encoding/json read %v", got.ProducerTimestamp, m["producer_timestamp"])
		}
		resources := m["resources"].([]any)
		if len(resources) != len(got.Resources) {
			t.Fatalf("%d resources, encoding/json read %d", len(got.Resources), len(resources))
		}
		for i, raw := range resources {
			rm := raw.(map[string]any)
			r := got.Resources[i]
			if r.Type != rm["type"] || r.Title != rm["title"] || r.Exported != rm["exported"] || !sameParams(r.Parameters, rm["parameters"]) {
				t.Fatalf("resources[%d] = %+v, encoding/json read %v", i, r, rm)
			}
			var tags []string
			for _, tag := range rm["tags"].([]any) {
				tags = append(tags, tag.(string))
			}
			sort.Strings(tags)
			tags = slices.Compact(tags)
			if !slices.Equal(tags, r.Tags) {
				t.Fatalf("resources[%d] tags %v, encoding/json read %v", i, r.Tags, rm["tags"])
			}
			if f, _ := rm["file"].(string); f != r.File {
				t.Fatalf("resources[%d] file %q, encoding/json read %v", i, r.File, rm["file"])
			}
			if n, ok := rm["line"].(json.Number); ok && n.String() != strconv.Itoa(r.Line) {
				t.Fatalf("resources[%d] line %d, encoding/json read %v", i, r.Line, n)
			}
		}
		edges := m["edges"].([]any)
		if len(edges) != len(got.Edges) {
			t.Fatalf("%d edges, encoding/json read %d", len(got.Edges), len(edges))
		}
		ref := func(tree any) Ref {
			rm := tree.(map[string]any)
			return Ref{Type: rm["type"].(string), Title: rm["title"].(string)}
		}
		for i, raw := range edges {
			em := raw.(map[string]any)
			want := Edge{Source: ref(em["source"]), Target: ref(em["target"]), Relationship: em["relationship"].(string)}
			if got.Edges[i] != want {
				t.Fatalf("edges[%d] = %+v, encoding/json read %v", i, got.Edges[i], em)
			}
		}
	})
}

// sameParams reports whether p is the canonical form of the tree
// encoding/json read.
func sameParams(p Params, tree any) bool {
	want, err := Canonical(tree)
	return err == nil && bytes.Equal(p.AppendCanonical(nil), want)
}
