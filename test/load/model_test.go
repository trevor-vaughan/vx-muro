package main

import (
	"encoding/json"
	"reflect"
	"slices"
	"strconv"
	"time"

	"github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/voxpupuli/vx-muro/internal/wire"
)

func exportedCount(m *model, h int) int {
	n := 0
	for _, r := range m.catalog(h, 0, nil, time.Unix(0, 0), 0).Resources {
		if r.Exported {
			n++
		}
	}
	return n
}

// groupCollection is the collection of host h's Nagios group in m.
func groupCollection(m *model, h int) collection {
	return collection{typ: "Nagios_host", filter: `["=","tag","` + groupTag(m.collectGroup(h)) + `"]`}
}

var _ = ginkgo.Describe("profile collections", func() {
	ginkgo.It("has every all-collect-all host collect its group and the Sshkeys", func() {
		a, err := newModel(1000, 1500, profileAllCollect)
		Expect(err).NotTo(HaveOccurred())
		Expect(a.collections(7)).To(Equal([]collection{groupCollection(a, 7), {typ: "Sshkey"}}), "all-collect-all host 7 collects")
	})

	ginkgo.Describe("typical", func() {
		var b *model

		ginkgo.BeforeEach(func() {
			var err error
			b, err = newModel(1000, 1500, profileTypical)
			Expect(err).NotTo(HaveOccurred())
		})

		ginkgo.DescribeTable("host collections",
			func(h int, want func(b *model) []collection) {
				Expect(b.collections(h)).To(Equal(want(b)), "typical host %d collects", h)
			},
			ginkgo.Entry("host 0", 0, func(*model) []collection { return []collection{{typ: "Nagios_host"}} }),
			ginkgo.Entry("last monitor", monitors-1, func(*model) []collection { return []collection{{typ: "Nagios_host"}} }),
			ginkgo.Entry("first non-monitor", monitors, func(*model) []collection { return nil }),
			ginkgo.Entry("host 50", 50, func(b *model) []collection { return []collection{groupCollection(b, 50)} }),
			ginkgo.Entry("host 150", 150, func(b *model) []collection { return []collection{groupCollection(b, 150)} }),
			ginkgo.Entry("host 151", 151, func(*model) []collection { return nil }),
			ginkgo.Entry("host 999", 999, func(*model) []collection { return nil }),
		)

		ginkgo.It("has 1% of 1,000 hosts as group collectors", func() {
			lbs := 0
			for h := range b.hosts {
				if got := b.collections(h); len(got) == 1 && got[0].filter != "" {
					lbs++
				}
			}
			Expect(lbs).To(Equal(10), "group collectors at 1,000 hosts (1%%)")
		})
	})

	ginkgo.DescribeTable("regular hosts collect nothing",
		func(h int) {
			c, err := newModel(1000, 1500, profileRegular)
			Expect(err).NotTo(HaveOccurred())
			Expect(c.collections(h)).To(BeNil(), "regular host %d collects", h)
		},
		ginkgo.Entry("host 0", 0),
		ginkgo.Entry("host 1", 1),
		ginkgo.Entry("host 50", 50),
		ginkgo.Entry("host 999", 999),
	)
})

var _ = ginkgo.Describe("profile exports", func() {
	ginkgo.DescribeTable("exported resources per profile",
		func(profile string, want int) {
			m, err := newModel(100, 1500, profile)
			Expect(err).NotTo(HaveOccurred())
			Expect(exportedCount(m, 3)).To(Equal(want), "profile %s: exported resources", profile)
			// Every profile carries the same own resources, exported or not, so
			// catalogs are the same size apart from what a host collects.
			Expect(m.catalog(3, 0, nil, time.Unix(0, 0), 0).Resources).To(HaveLen(ownResources+classesPerHost*m.perClass), "profile %s: resources", profile)
		},
		ginkgo.Entry("all-collect-all", profileAllCollect, nagiosPerHost+1),
		ginkgo.Entry("typical", profileTypical, nagiosPerHost+1),
		ginkgo.Entry("regular", profileRegular, 0),
	)
})

var _ = ginkgo.Describe("newModel", func() {
	ginkgo.It("refuses an unknown profile", func() {
		_, err := newModel(100, 1500, "d")
		Expect(err).To(HaveOccurred(), "newModel accepted profile d")
	})
})

// rowsOf is r as vx-muro's collection query returns it.
func rowsOf(rs []wire.Resource) []map[string]any {
	var out []map[string]any
	for _, r := range rs {
		params, err := r.Parameters.Map()
		Expect(err).NotTo(HaveOccurred())
		tags := make([]any, len(r.Tags))
		for i, t := range r.Tags {
			tags[i] = t
		}
		row := map[string]any{"type": r.Type, "title": r.Title, "tags": tags, "exported": true,
			"parameters": params, "file": nil, "line": nil}
		if r.File != "" {
			row["file"] = r.File
			row["line"] = json.Number(strconv.Itoa(r.Line))
		}
		out = append(out, row)
	}
	return out
}

// collectedFrom pins the model to what OpenVox builds for a
// collected resource (exported_collector.rb, indirector/resource/puppetdb.rb,
// checked against catalogs compiled in the integration stack): a new
// resource from the row's type, title and parameters, so file and line are
// null and exported false, tagged by the collecting class rather than the
// exporting one. Sshkeys are exported and collected in the same class, so
// their tags come out the same; Nagios_hosts are exported by Monitored and
// collected by Monitor, so their class tag differs.
var _ = ginkgo.Describe("collectedFrom", func() {
	ginkgo.It("builds collected resources like Puppet", func() {
		m, err := newModel(100, 1500, profileAllCollect)
		Expect(err).NotTo(HaveOccurred())
		var exported []wire.Resource
		for _, r := range m.catalog(3, 0, nil, time.Unix(0, 0), 0).Resources {
			if r.Exported {
				Expect(r.File).NotTo(BeEmpty(), "export %s has no file; manifests declare exports", r.Ref())
				Expect(r.Line).NotTo(BeZero(), "export %s has no line; manifests declare exports", r.Ref())
				exported = append(exported, r)
			}
		}
		got, err := collectedFrom(rowsOf(exported))
		Expect(err).NotTo(HaveOccurred())
		Expect(got).To(HaveLen(len(exported)), "collected resources")
		for i, c := range got {
			e := exported[i]
			Expect(c.Ref()).To(Equal(e.Ref()), "collected %+v from export %+v", c, e)
			Expect(c.Exported).To(BeFalse(), "collected %s exported", c.Ref())
			Expect(c.File).To(BeEmpty(), "collected %s file", c.Ref())
			Expect(c.Line).To(BeZero(), "collected %s line", c.Ref())
			Expect(c.Parameters).To(Equal(e.Parameters), "collected %s parameters", c.Ref())
			want := slices.Clone(e.Tags)
			if e.Type == "Nagios_host" {
				want[slices.Index(want, "monitored")] = "monitor"
			}
			slices.Sort(want)
			have := slices.Sorted(slices.Values(c.Tags))
			Expect(have).To(Equal(want), "collected %s tags", c.Ref())
		}
	})

	ginkgo.It("refuses a type the model does not export", func() {
		_, err := collectedFrom([]map[string]any{{"type": "File", "title": "/x", "tags": []any{"file"}, "parameters": map[string]any{}}})
		Expect(err).To(HaveOccurred(), "collectedFrom accepted a type the model does not export")
	})
})

// A small change (the paced phase's) gives three of the host's own
// resources new parameters and leaves every other resource as it was.
var _ = ginkgo.Describe("small change", func() {
	ginkgo.It("changes three resources per change and differs per host", func() {
		m, err := newModel(100, 1500, profileTypical)
		Expect(err).NotTo(HaveOccurred())
		ts := time.Unix(0, 0)
		before := m.catalog(5, 0, nil, ts, 0)
		after := m.catalog(5, 0, nil, ts, 1)
		again := m.catalog(5, 0, nil, ts, 2)
		Expect(after.Resources).To(HaveLen(len(before.Resources)), "resources after the change")
		changed, changedAgain := 0, 0
		for i := range before.Resources {
			b, err := json.Marshal(before.Resources[i])
			Expect(err).NotTo(HaveOccurred())
			a, err := json.Marshal(after.Resources[i])
			Expect(err).NotTo(HaveOccurred())
			g, err := json.Marshal(again.Resources[i])
			Expect(err).NotTo(HaveOccurred())
			if string(a) != string(b) {
				changed++
			}
			if string(g) != string(a) {
				changedAgain++
			}
		}
		Expect(changed).To(Equal(3), "resources touched by a small change")
		Expect(changedAgain).To(Equal(3), "resources touched by the next")
		// A small change is per host: host 6's gives its own hostname file a
		// new body.
		other, changedOther := m.catalog(6, 0, nil, ts, 0), m.catalog(6, 0, nil, ts, 1)
		Expect(changedOther.Resources[3]).NotTo(Equal(other.Resources[3]), "host 6's hostname file")
		Expect(json.Marshal(changedOther.Resources[3])).To(ContainSubstring("# revision 1"))
	})
})

// tagIfValid is pinned to Puppet's tag_if_valid: a title that is
// a valid tag is added lower-cased, with its "::" segments; any other title
// adds nothing; a tag already held is not repeated.
var _ = ginkgo.Describe("tagIfValid", func() {
	ginkgo.DescribeTable("tags a title like Puppet",
		func(title string, want []string) {
			Expect(tagIfValid([]string{"x"}, title)).To(Equal(want), "tagIfValid(%q)", title)
		},
		ginkgo.Entry(`"host00003.load.example-check1"`, "host00003.load.example-check1", []string{"x", "host00003.load.example-check1"}),
		ginkgo.Entry(`"Host_A"`, "Host_A", []string{"x", "host_a"}),
		ginkgo.Entry(`"Foo::Bar"`, "Foo::Bar", []string{"x", "foo::bar", "foo", "bar"}),
		ginkgo.Entry(`"x"`, "x", []string{"x"}),
		ginkgo.Entry(`"/etc/hostname"`, "/etc/hostname", []string{"x"}),
		ginkgo.Entry(`"-lead"`, "-lead", []string{"x"}),
		ginkgo.Entry(`"a b"`, "a b", []string{"x"}),
		ginkgo.Entry(`""`, "", []string{"x"}),
		ginkgo.Entry(`"tail\n"`, "tail\n", []string{"x"}),
	)
})

// Every exported resource carries its title as a tag, as Puppet tags it, in
// every profile (the resources are the same).
var _ = ginkgo.Describe("exports tagged with title", func() {
	ginkgo.DescribeTable("exportable resources carry their title",
		func(profile string) {
			m, err := newModel(100, 1500, profile)
			Expect(err).NotTo(HaveOccurred())
			n := 0
			for _, r := range m.catalog(3, 0, nil, time.Unix(0, 0), 0).Resources {
				if r.Type == "Nagios_host" || r.Type == "Sshkey" {
					n++
					Expect(r.Tags).To(ContainElement(r.Title), "profile %s: %s tags lack its title", profile, r.Ref())
				}
			}
			Expect(n).To(Equal(nagiosPerHost+1), "profile %s: exportable resources", profile)
		},
		ginkgo.Entry("all-collect-all", profileAllCollect),
		ginkgo.Entry("regular", profileRegular),
	)
})

// A new generation (the full-change, steady and rate phases' changed
// catalog) gives every member of changedClasses of the host's classes new
// parameters, about a tenth of the catalog, and leaves the rest.
var _ = ginkgo.Describe("catalog generation change", func() {
	ginkgo.It("changes the members of changedClasses classes each time", func() {
		m, err := newModel(100, 1500, profileRegular)
		Expect(err).NotTo(HaveOccurred())
		ts := time.Unix(0, 0)
		for gen := range 2 {
			before := m.catalog(5, gen, nil, ts, 0)
			after := m.catalog(5, gen+1, nil, ts, 0)
			Expect(after.Resources).To(HaveLen(len(before.Resources)))
			changed := map[string]int{} // members changed, by class tag
			for i, r := range after.Resources {
				Expect(r.Ref()).To(Equal(before.Resources[i].Ref()))
				if !reflect.DeepEqual(r, before.Resources[i]) {
					changed[r.Tags[1]]++
				}
			}
			Expect(changed).To(HaveLen(changedClasses), "classes changed from generation %d to %d", gen, gen+1)
			for class, n := range changed {
				Expect(n).To(Equal(m.perClass-1), "members of %s changed from generation %d to %d", class, gen, gen+1)
			}
		}
	})
})

// The minimums are refused under the names the user typed: `task load`'s
// variable, or `load`'s own flag.
var _ = ginkgo.Describe("newModel minimums", func() {
	ginkgo.DescribeTable("names the Task variable, the flag and the minimum",
		func(hosts, resources int, want string) {
			_, err := newModel(hosts, resources, profileAllCollect)
			Expect(err).To(MatchError(want))
		},
		ginkgo.Entry("too few resources", 20, 89, "RESOURCES (--resources) must be at least 90"),
		ginkgo.Entry("too few hosts", 19, 90, "HOSTS (--hosts) must be at least 20"),
	)

	ginkgo.It("accepts the minimums themselves", func() {
		_, err := newModel(20, 90, profileAllCollect)
		Expect(err).NotTo(HaveOccurred())
	})
})
