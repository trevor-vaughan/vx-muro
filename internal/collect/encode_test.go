package collect

import (
	"encoding/json"
	"strings"
	"unsafe"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/voxpupuli/vx-muro/internal/store"
	"github.com/voxpupuli/vx-muro/internal/wire"
)

// allRows returns every row of every type, no host excluded.
func allRows(idx *Index) []Row {
	var rows []Row
	for _, typ := range idx.Types() {
		r, _ := collectFrom(idx, Query{Type: typ})
		rows = append(rows, r...)
	}
	return rows
}

var _ = Describe("encoded rows", func() {
	It("follows the environment", func() {
		idx := NewIndex()
		idx.Apply(store.ExportDelta{Certname: "a", Environment: "production", Upserts: []wire.Resource{
			res("Sshkey", "a-key", []string{"sshkey"}, map[string]any{"key": "k"}),
			res("Nagios_host", "a1", nil, nil),
			res("Nagios_host", "a2", []string{"x"}, map[string]any{"use": "generic"}),
		}})
		idx.Apply(store.ExportDelta{Certname: "b", Environment: "production", Upserts: []wire.Resource{
			res("Sshkey", "b-key", []string{"sshkey"}, map[string]any{"key": "k"}),
		}})
		before := map[string]Row{}
		for _, r := range allRows(idx) {
			before[r.Certname+"|"+r.Resource.Title] = r
		}

		idx.Apply(store.ExportDelta{Certname: "a", Environment: "staging"})

		rows := allRows(idx)
		Expect(rows).To(HaveLen(4))
		for _, r := range rows {
			var got map[string]any
			Expect(json.Unmarshal(r.JSON, &got)).To(Succeed(), "%s %s: %s", r.Certname, r.Resource.Title, r.JSON)
			old := before[r.Certname+"|"+r.Resource.Title]
			if r.Certname == "a" {
				Expect(got["environment"]).To(Equal("staging"), "a %s: environment (Row %s): %s", r.Resource.Title, r.Environment, r.JSON)
				Expect(r.Environment).To(Equal("staging"), "a %s: Row environment: %s", r.Resource.Title, r.JSON)
				// Only the environment differs.
				want := strings.Replace(string(old.JSON), `"environment":"production"`, `"environment":"staging"`, 1)
				Expect(string(r.JSON)).To(Equal(want), "a %s JSON", r.Resource.Title)
				continue
			}
			Expect(got["environment"]).To(Equal("production"), "b environment")
			Expect(unsafe.SliceData(r.JSON)).To(BeIdenticalTo(unsafe.SliceData(old.JSON)), "another host's row was re-encoded")
		}
	})

	It("accounts for its bytes", func() {
		idx := NewIndex()
		check := func(when string) {
			GinkgoHelper()
			var want int64
			for _, r := range allRows(idx) {
				want += int64(len(r.JSON))
			}
			Expect(idx.EncodedBytes()).To(Equal(want), "%s: EncodedBytes()", when)
		}
		check("empty")
		idx.Load(map[string]store.ExportDelta{
			"a": {Certname: "a", Environment: "production", Upserts: []wire.Resource{
				res("Sshkey", "a-key", []string{"sshkey"}, map[string]any{"key": "k"}),
				res("Nagios_host", "a1", nil, nil),
			}},
			"b": {Certname: "b", Environment: "dev", Upserts: []wire.Resource{
				res("Sshkey", "b-key", nil, map[string]any{"key": "kk"}),
			}},
		})
		Expect(idx.EncodedBytes()).NotTo(BeZero(), "EncodedBytes() after Load")
		check("after Load")
		idx.Apply(store.ExportDelta{Certname: "c", Environment: "production", Upserts: []wire.Resource{
			res("Sshkey", "c-key", nil, nil)}})
		check("after a new host")
		idx.Apply(store.ExportDelta{Certname: "a", Environment: "production", Upserts: []wire.Resource{
			res("Sshkey", "a-key", []string{"sshkey", "longer"}, map[string]any{"key": "a much longer key"})}})
		check("after a replacing upsert")
		idx.Apply(store.ExportDelta{Certname: "a", Environment: "production",
			Deletes: []wire.Ref{{Type: "Nagios_host", Title: "a1"}, {Type: "Nagios_host", Title: "absent"}}})
		check("after a delete")
		idx.Apply(store.ExportDelta{Certname: "b", Environment: "a-much-longer-environment"})
		check("after an environment change")
		idx.Apply(store.ExportDelta{Certname: "b", Environment: "e", Deletes: []wire.Ref{{Type: "Sshkey", Title: "b-key"}},
			Upserts: []wire.Resource{res("Nagios_host", "b1", nil, nil)}})
		check("after an environment change with a delete and an upsert")
		idx.RemoveHost("a")
		check("after RemoveHost")
		idx.RemoveHost("absent")
		check("after RemoveHost of an unknown host")
		idx.RemoveHost("b")
		idx.RemoveHost("c")
		Expect(idx.EncodedBytes()).To(BeZero(), "EncodedBytes() with no hosts")
		idx.Load(map[string]store.ExportDelta{"d": {Certname: "d", Environment: "production",
			Upserts: []wire.Resource{res("Sshkey", "d-key", nil, nil)}}})
		check("after a second Load")
	})

	It("encodes the row shape", func() {
		got := encodeRow("h", "production", "d", wire.Resource{Type: "Sshkey", Title: "<a&b>\u2028é"})
		want := `{"certname":"h","resource":"d","type":"Sshkey","title":"<a&b>\u2028é","exported":true,"tags":[],"file":null,"line":null,"environment":"production","parameters":{}}` + "\n"
		Expect(string(got)).To(Equal(want), "encodeRow")
		got = encodeRow("h", "e", "d", wire.Resource{Type: "T", Title: "t", Tags: []string{"x"}, File: "/f.pp", Line: 3,
			Parameters: mustParams(map[string]any{"n": json.Number("1e400")})})
		want = `{"certname":"h","resource":"d","type":"T","title":"t","exported":true,"tags":["x"],"file":"/f.pp","line":3,"environment":"e","parameters":{"n":1e400}}` + "\n"
		Expect(string(got)).To(Equal(want), "encodeRow")
	})
})
