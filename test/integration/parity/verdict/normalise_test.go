package verdict_test

import (
	"regexp"
	"strings"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/voxpupuli/vx-muro/test/integration/parity/verdict"
)

// compare renders both bodies with norm and reports whether they are equal.
func compare(norm verdict.Norm, a, b string) bool {
	GinkgoHelper()
	na, _, err := norm([]byte(a))
	Expect(err).NotTo(HaveOccurred())
	nb, _, err := norm([]byte(b))
	Expect(err).NotTo(HaveOccurred())
	return na == nb
}

const resources = `[
 {"certname":"web1","type":"Sshkey","title":"web1","resource":"sha1","tags":["sshkey","web"],"exported":true,"file":null,"parameters":{"port":80}},
 {"certname":"web2","type":"Sshkey","title":"web2","resource":"sha1b","tags":["web"],"exported":true,"file":"/a","parameters":{"port":81}}
]`

var _ = Describe("Resources", func() {
	DescribeTable("compares answers",
		func(other string, same bool) {
			Expect(compare(verdict.Resources, resources, other)).To(Equal(same))
		},
		Entry("same despite row order, tag order, key order and resource hash", `[
 {"type":"Sshkey","certname":"web2","title":"web2","resource":"sha256b","tags":["web"],"exported":true,"file":"/a","parameters":{"port":81}},
 {"certname":"web1","type":"Sshkey","title":"web1","resource":"sha256","tags":["web","sshkey"],"exported":true,"file":null,"parameters":{"port":80}}
]`, true),
		Entry("a parameter value differs", `[
 {"certname":"web1","type":"Sshkey","title":"web1","tags":["sshkey","web"],"exported":true,"file":null,"parameters":{"port":"80"}},
 {"certname":"web2","type":"Sshkey","title":"web2","tags":["web"],"exported":true,"file":"/a","parameters":{"port":81}}
]`, false),
		Entry("an extra field", `[
 {"certname":"web1","type":"Sshkey","title":"web1","tags":["sshkey","web"],"exported":true,"file":null,"parameters":{"port":80},"line":1},
 {"certname":"web2","type":"Sshkey","title":"web2","tags":["web"],"exported":true,"file":"/a","parameters":{"port":81}}
]`, false),
		Entry("null against set", `[
 {"certname":"web1","type":"Sshkey","title":"web1","tags":["sshkey","web"],"exported":true,"file":"/a","parameters":{"port":80}},
 {"certname":"web2","type":"Sshkey","title":"web2","tags":["web"],"exported":true,"file":"/a","parameters":{"port":81}}
]`, false),
		Entry("a tag is missing", `[
 {"certname":"web1","type":"Sshkey","title":"web1","tags":["web"],"exported":true,"file":null,"parameters":{"port":80}},
 {"certname":"web2","type":"Sshkey","title":"web2","tags":["web"],"exported":true,"file":"/a","parameters":{"port":81}}
]`, false),
		Entry("a row is missing", `[
 {"certname":"web1","type":"Sshkey","title":"web1","tags":["sshkey","web"],"exported":true,"file":null,"parameters":{"port":80}}
]`, false),
		Entry("an integer becomes a fraction", strings.Replace(resources, `"port":80`, `"port":80.0`, 1), false),
	)

	// Integers above 2^53 that float64 cannot tell apart.
	DescribeTable("keeps large integers apart",
		func(a, b string) {
			Expect(compare(verdict.Resources, a, b)).To(BeFalse())
		},
		Entry(nil, `[{"parameters":{"port":9007199254740992}}]`, `[{"parameters":{"port":9007199254740993}}]`),
	)
})

const nodes = `[{"certname":"web1","deactivated":null,"facts_environment":"production","facts_timestamp":"2026-01-01T00:00:00Z"},
 {"certname":"web2","deactivated":null,"facts_environment":"production","facts_timestamp":"2026-01-01T00:00:00Z"}]`

var _ = Describe("Nodes", func() {
	DescribeTable("compares answers by certname, environments and shape",
		func(other string, same bool) {
			Expect(compare(verdict.Nodes, nodes, other)).To(Equal(same))
		},
		Entry("same despite row order and timestamps", `[{"certname":"web2","deactivated":null,"facts_environment":"production","facts_timestamp":"2027-01-01T00:00:00Z"},
 {"certname":"web1","deactivated":null,"facts_environment":"production","facts_timestamp":"2027-01-01T00:00:00Z"}]`, true),
		Entry("another certname", `[{"certname":"web1","deactivated":null,"facts_environment":"production","facts_timestamp":"x"},
 {"certname":"web3","deactivated":null,"facts_environment":"production","facts_timestamp":"x"}]`, false),
		Entry("null against set", `[{"certname":"web1","deactivated":"x","facts_environment":"production","facts_timestamp":"x"},
 {"certname":"web2","deactivated":null,"facts_environment":"production","facts_timestamp":"x"}]`, false),
		Entry("only an environment differs", strings.Replace(nodes, `"production"`, `"test"`, 1), false),
		Entry("an environment is null", strings.Replace(nodes, `"production"`, `null`, 1), false),
		Entry("an extra field", `[{"certname":"web1","deactivated":null,"facts_environment":"production","facts_timestamp":"x","expired":null},
 {"certname":"web2","deactivated":null,"facts_environment":"production","facts_timestamp":"x"}]`, false),
	)
})

const facts = `[
 {"certname":"web1","environment":"production","name":"kernel","value":"Linux"},
 {"certname":"web1","environment":"production","name":"vxm_role","value":"web"},
 {"certname":"web1","environment":"production","name":"vxm_weight","value":4},
 {"certname":"web1","environment":"production","name":"os","value":{"family":"RedHat","release":{"major":"10"}}},
 {"certname":"web1","environment":"production","name":"system_uptime","value":{"seconds":1}}
]`

// with returns facts with the value of one fact replaced.
func with(name, value string) string {
	GinkgoHelper()
	re := regexp.MustCompile(`("name":"` + name + `","value":).*?(\}(?:,\n|\n\]))`)
	Expect(re.MatchString(facts)).To(BeTrue(), "no fact %s", name)
	return re.ReplaceAllString(facts, "${1}"+value+"${2}")
}

var _ = Describe("Facts", func() {
	DescribeTable("compares answers",
		func(other func() string, same bool) {
			Expect(compare(verdict.Facts, facts, other())).To(Equal(same))
		},
		Entry("same when only an unlisted fact's value differs", func() string { return with("system_uptime", `{"seconds":99}`) }, true),
		Entry("same despite key order in a structured fact", func() string {
			return with("os", `{"release":{"major":"10"},"family":"RedHat"}`)
		}, true),
		Entry("a string fact differs", func() string { return with("kernel", `"Windows"`) }, false),
		Entry("a custom fact is null", func() string { return with("vxm_role", `null`) }, false),
		Entry("a number is stringified", func() string { return with("vxm_weight", `"4"`) }, false),
		Entry("a structured fact differs inside", func() string {
			return with("os", `{"family":"RedHat","release":{"major":"9"}}`)
		}, false),
		Entry("an unlisted fact is missing", func() string {
			return regexp.MustCompile(`,\n [^\n]*"system_uptime"[^\n]*`).ReplaceAllString(facts, "")
		}, false),
		Entry("an extra field", func() string { return strings.Replace(facts, `"value":"Linux"`, `"value":"Linux","x":1`, 1) }, false),
		Entry("another environment", func() string { return strings.Replace(facts, `"production"`, `"test"`, 1) }, false),
	)
})

var _ = DescribeTable("Facts refuses an answer without one of the facts whose value it compares",
	func(name string) {
		_, _, err := verdict.Facts([]byte(strings.Replace(facts, `"name":"`+name+`"`, `"name":"renamed"`, 1)))
		Expect(err).To(MatchError(ContainSubstring("no fact " + name)))
	},
	Entry(nil, "kernel"),
	Entry(nil, "vxm_role"),
	Entry(nil, "vxm_weight"),
	Entry(nil, "os"),
)

var _ = DescribeTable("the normalisers refuse a body that is not an array of objects",
	func(norm verdict.Norm, body, says string) {
		_, _, err := norm([]byte(body))
		Expect(err).To(MatchError(ContainSubstring(says)))
	},
	Entry("resources, not an array", verdict.Norm(verdict.Resources), `{}`, "not a JSON array"),
	Entry("resources, not an object", verdict.Norm(verdict.Resources), `[1]`, "row 0 is not an object"),
	Entry("nodes, not an array", verdict.Norm(verdict.Nodes), `{}`, "not a JSON array"),
	Entry("nodes, not an object", verdict.Norm(verdict.Nodes), `[1]`, "row 0 is not an object"),
	Entry("facts, not an array", verdict.Norm(verdict.Facts), `{}`, "not a JSON array"),
	Entry("facts, not JSON", verdict.Norm(verdict.Facts), `[`, "unexpected EOF"),
	Entry("resources, a second value", verdict.Norm(verdict.Resources), `[] []`, "trailing data"),
	Entry("nodes, garbage after the array", verdict.Norm(verdict.Nodes), `[]x`, "trailing data"),
)
