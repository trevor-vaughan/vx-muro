package wire

import (
	"os"
	"strings"
	"testing"
)

// BenchmarkCanonicalCatalog canonicalises every resource of a real catalog.
func BenchmarkCanonicalCatalog(b *testing.B) {
	raw, err := os.ReadFile("testdata/catalog_v9_openvox8_web1.json")
	if err != nil {
		b.Fatal(err)
	}
	c, err := DecodeCatalog(strings.NewReader(string(raw)))
	if err != nil {
		b.Fatal(err)
	}
	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		for _, r := range c.Resources {
			r.Body()
		}
	}
}
