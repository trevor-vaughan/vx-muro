package config

import (
	"crypto/fips140"
	"crypto/tls"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"github.com/spf13/pflag"
)

// fakePuppet stands in for `puppet config print`; tests never run the real binary.
var fakePuppet = PuppetDefaults{
	Certname:    "ov.example.com",
	LocalCACert: "/ssl/certs/ca.pem",
	HostCRL:     "/ssl/crl.pem",
	SSLDir:      "/ssl",
	ConfDir:     "/etc/puppet",
}

func writeConfig(body string) string {
	p := filepath.Join(GinkgoT().TempDir(), "vx-muro.yaml")
	Expect(os.WriteFile(p, []byte(body), 0o600)).To(Succeed())
	return p
}

func newFlags(args ...string) *pflag.FlagSet {
	fs := pflag.NewFlagSet("test", pflag.ContinueOnError)
	RegisterFlags(fs)
	Expect(fs.Parse(args)).To(Succeed())
	return fs
}

func load(body string, args ...string) (Config, []string, error) {
	path := ""
	if body != "" {
		path = writeConfig(body)
	}
	return Load(path, newFlags(args...), fakePuppet)
}

// settingByKey returns the Setting registered under key.
func settingByKey(key string) Setting {
	for _, s := range Settings() {
		if s.Key == key {
			return s
		}
	}
	Fail("no " + key + " setting")
	return Setting{}
}

var _ = Describe("Settings", func() {
	It("covers every Config field exactly once", func() {
		covered := map[string]bool{}
		for _, s := range Settings() {
			Expect(s.Key).NotTo(BeEmpty(), "setting %+v lacks key", s)
			Expect(s.Default).NotTo(BeEmpty(), "setting %+v lacks default", s)
			Expect(s.Description).NotTo(BeEmpty(), "setting %+v lacks description", s)
			Expect(covered).NotTo(HaveKey(s.field), "field %s has two settings", s.field)
			covered[s.field] = true
		}
		typ := reflect.TypeOf(Config{})
		for i := 0; i < typ.NumField(); i++ {
			Expect(covered).To(HaveKey(typ.Field(i).Name), "Config.%s has no Setting", typ.Field(i).Name)
		}
		Expect(covered).To(HaveLen(typ.NumField()))
	})

	It("renders values for display", func() {
		c, _, err := load("identity_map: {b.example: reader, a.example: compiler}\nnode_ttl: 2d\n")
		Expect(err).NotTo(HaveOccurred())
		got := map[string]string{}
		for _, s := range Settings() {
			got[s.Key] = s.Value(c)
		}
		for key, want := range map[string]string{
			"identity_map":    "a.example=compiler,b.example=reader",
			"tls_min_version": "TLS 1.3",
			"node_ttl":        "48h0m0s",
			"listen":          "127.0.0.1:8081",
			"log_level":       "INFO",
		} {
			Expect(got).To(HaveKeyWithValue(key, want))
		}
	})

	// The text shown as tls_groups' default must not drift from the groups
	// applied, which FIPS mode narrows.
	It("shows the default TLS groups it applies", func() {
		shown, ok := strings.CutSuffix(settingByKey("tls_groups").Default, "; X25519 left out in FIPS mode>")
		Expect(ok).To(BeTrue(), "default text: %q", shown)
		names := strings.Split(strings.TrimPrefix(shown, "<"), ",")
		if fips140.Enabled() {
			names = slices.DeleteFunc(names, func(n string) bool { return n == "X25519" })
		}
		var applied []string
		for _, id := range DefaultTLSGroups() {
			applied = append(applied, TLSGroupName(id))
		}
		Expect(names).To(Equal(applied))
	})

	It("redacts the secrets in crl_source when rendering", func() {
		c, _, err := load("crl_source: https://alice:s3cret@ca/crl?token=t0ken\n")
		Expect(err).NotTo(HaveOccurred())
		Expect(c.CRLSource).To(Equal("https://alice:s3cret@ca/crl?token=t0ken"), "CRLSource must stay unchanged for use")
		for _, s := range Settings() {
			v := s.Value(c)
			Expect(v).NotTo(ContainSubstring("alice"), "Value(%s) leaks the URL's secrets", s.Key)
			Expect(v).NotTo(ContainSubstring("s3cret"), "Value(%s) leaks the URL's secrets", s.Key)
			Expect(v).NotTo(ContainSubstring("t0ken"), "Value(%s) leaks the URL's secrets", s.Key)
		}
	})
})

var _ = Describe("Load", func() {
	It("loads defaults without warnings and with every field set", func() {
		c, warns, err := load("")
		Expect(err).NotTo(HaveOccurred())
		Expect(warns).To(BeEmpty())
		v := reflect.ValueOf(c)
		for i := 0; i < v.NumField(); i++ {
			if name := v.Type().Field(i).Name; name != "LogLevel" {
				Expect(v.Field(i).IsZero()).To(BeFalse(), "Config.%s is zero after loading defaults", name)
			}
		}
		Expect(c.NodeTTL).To(Equal(7 * 24 * time.Hour))
		Expect(c.NodePurgeTTL).To(Equal(14 * 24 * time.Hour))
		Expect(c.WriteTimeout).To(Equal(20 * time.Second))
		Expect(c.MaxRequestBytes).To(BeEquivalentTo(32 << 20))
		Expect(c.TLSMinVersion).To(BeEquivalentTo(tls.VersionTLS13))
		Expect(c.Listen).To(Equal("127.0.0.1:8081"))
		Expect(c.LogFormat).To(Equal("json"))
		Expect(c.MaxPageSize).To(BeEquivalentTo(1000))
		Expect(c.MaxWalkDepth).To(BeEquivalentTo(10))
		Expect(c.MaxReadConnections).To(BeEquivalentTo(4))
		Expect(c.CommandAck).To(Equal(AckCommitted))
		Expect(c.CommandQueueSize).To(BeEquivalentTo(256 << 20))
		Expect(c.MemoryLimit).To(BeEquivalentTo(MemoryLimitOff))
	})

	It("refuses an unknown key, naming it", func() {
		_, _, err := load("nod_ttl: 1d\n")
		Expect(err).To(MatchError(ContainSubstring("nod_ttl")))
	})

	DescribeTable("refuses an invalid value, naming the key",
		func(key, yaml string) {
			_, _, err := load(yaml)
			Expect(err).To(MatchError(ContainSubstring(key)), "%q", yaml)
		},
		Entry("node_ttl: banana", "node_ttl", "node_ttl: banana\n"),
		Entry("node_ttl: -1h", "node_ttl", "node_ttl: -1h\n"),
		Entry("tls_min_version: 1.4", "tls_min_version", "tls_min_version: 1.4\n"),
		Entry("identity_map: {x: admin}", "identity_map", "identity_map: {x: admin}\n"),
		Entry("identity_map: [a]", "identity_map", "identity_map: [a]\n"),
		Entry("identity_map with an empty certname", "identity_map", "identity_map: {\"\": reader}\n"),
		Entry("identity_map with a blank certname", "identity_map", "identity_map: {a: compiler, \"  \": reader}\n"),
		Entry("listen: nonsense", "listen", "listen: nonsense\n"),
		Entry("log_level: loud", "log_level", "log_level: loud\n"),
		// slog's offsets would let a level above error hide every record.
		Entry("log_level: error+4", "log_level", "log_level: error+4\n"),
		Entry("log_level: info-1", "log_level", "log_level: info-1\n"),
		Entry("log_level: INFO+0", "log_level", "log_level: INFO+0\n"),
		Entry("log_format: xml", "log_format", "log_format: xml\n"),
		Entry("max_request_bytes: 0", "max_request_bytes", "max_request_bytes: 0\n"),
		// The body limit reads one byte past it, which must not overflow.
		Entry("max_request_bytes: MaxInt64", "max_request_bytes", "max_request_bytes: 9223372036854775807\n"),
		Entry("max_page_size: many", "max_page_size", "max_page_size: many\n"),
		Entry("max_read_connections: 0", "max_read_connections", "max_read_connections: 0\n"),
		Entry("max_read_connections: -1", "max_read_connections", "max_read_connections: -1\n"),
		Entry("site: empty", "site", "site: \"\"\n"),
		Entry("command_ack: enqueued", "command_ack", "command_ack: enqueued\n"),
		Entry("memory_limit: 0", "memory_limit", "memory_limit: 0\n"),
		Entry("command_spool_path on the store file", "command_spool_path", "data_dir: /var/lib/vxm\ncommand_spool_path: /var/lib/vxm/vx-muro.db\n"),
		Entry("command_spool_path: empty", "command_spool_path", "command_spool_path: \"\"\n"),
		Entry("command_spool_path on the store WAL", "command_spool_path", "data_dir: vxmdata\ncommand_spool_path: vxmdata/../vxmdata/vx-muro.db-wal\n"),
		Entry("memory_limit: -1", "memory_limit", "memory_limit: -1\n"),
		Entry("memory_limit: 2GiB", "memory_limit", "memory_limit: 2GiB\n"),
		Entry("memory_limit: none", "memory_limit", "memory_limit: none\n"),
		Entry("command_ack: empty", "command_ack", "command_ack: \"\"\n"),
		Entry("command_queue_size: 0", "command_queue_size", "command_queue_size: 0\n"),
		Entry("command_queue_size: -5", "command_queue_size", "command_queue_size: -5\n"),
		Entry("command_queue_size: lots", "command_queue_size", "command_queue_size: lots\n"),
		Entry("node_ttl: [1]", "node_ttl", "node_ttl: [1]\n"),
	)

	// A null is an empty value, not the text that spells it.
	DescribeTable("refuses a null as an empty value",
		func(key, yaml string) {
			_, _, err := load(yaml)
			Expect(err).To(MatchError(And(ContainSubstring(key), ContainSubstring("must not be empty"))), "%q", yaml)
		},
		Entry("data_dir: ~", "data_dir", "data_dir: ~\n"),
		Entry("site: null", "site", "site: null\n"),
		Entry("site: NULL", "site", "site: NULL\n"),
		Entry("site without a value", "site", "site:\n"),
		Entry("crl_source: !!null x", "crl_source", "crl_source: !!null x\n"),
		Entry("command_spool_path: ~", "command_spool_path", "command_spool_path: ~\n"),
		Entry("a list item", "tls_groups", "tls_groups: [X25519MLKEM768, ~]\n"),
		Entry("a mapping key", "identity_map", "identity_map: {~: reader, a: compiler}\n"),
		Entry("a mapping value", "identity_map", "identity_map: {a: ~}\n"),
	)

	It("takes a quoted null as text, also through Render", func() {
		path := writeConfig("site: \"null\"\ndata_dir: '~'\n")
		c, _, err := Load(path, newFlags(), fakePuppet)
		Expect(err).NotTo(HaveOccurred())
		Expect(c.Site).To(Equal("null"))
		Expect(c.DataDir).To(Equal("~"))

		out, err := Render(path, newFlags(), fakePuppet)
		Expect(err).NotTo(HaveOccurred())
		c, _, err = Load(writeConfig(string(out)), nil, PuppetDefaults{})
		Expect(err).NotTo(HaveOccurred(), "rendered config:\n%s", out)
		Expect(c.Site).To(Equal("null"))
		Expect(c.DataDir).To(Equal("~"))
	})

	It("refuses malformed YAML and a missing file", func() {
		_, _, err := load("node_ttl: [\n")
		Expect(err).To(HaveOccurred(), "malformed YAML accepted")
		_, _, err = Load(filepath.Join(GinkgoT().TempDir(), "absent.yaml"), newFlags(), fakePuppet)
		Expect(err).To(HaveOccurred(), "missing file accepted")
	})

	It("lets a flag override the file", func() {
		c, _, err := load("node_ttl: 1d\nlisten: 127.0.0.1:1\n", "--node-ttl", "2d")
		Expect(err).NotTo(HaveOccurred())
		Expect(c.NodeTTL).To(Equal(48*time.Hour), "flag lost")
		Expect(c.Listen).To(Equal("127.0.0.1:1"), "file value lost")
		c, _, err = load("", "--identity-map", "a=reader,b=compiler")
		Expect(err).NotTo(HaveOccurred())
		Expect(c.IdentityMap).To(Equal(map[string]Role{"a": RoleReader, "b": RoleCompiler}))
		_, _, err = load("", "--node-ttl", "banana")
		Expect(err).To(MatchError(ContainSubstring("node_ttl")))
	})

	It("accepts a d suffix on durations", func() {
		c, _, err := load("node_ttl: 7d\nnode_purge_ttl: 336h\n")
		Expect(err).NotTo(HaveOccurred())
		Expect(c.NodeTTL).To(Equal(168 * time.Hour))
		Expect(c.NodePurgeTTL).To(Equal(336 * time.Hour))
	})

	DescribeTable("quotes the original input in a duration error",
		func(in string) {
			_, _, err := load("node_ttl: " + in + "\n")
			Expect(err).To(MatchError(ContainSubstring(`"` + in + `"`)))
		},
		Entry("1.5.5d", "1.5.5d"),
		Entry("0d", "0d"),
		Entry("-3d", "-3d"),
		Entry("banana", "banana"),
	)

	It("refuses a node_purge_ttl below node_ttl", func() {
		_, _, err := load("node_ttl: 10d\nnode_purge_ttl: 5d\n")
		Expect(err).To(MatchError(ContainSubstring("node_purge_ttl")))
	})

	It("accepts a node_purge_ttl equal to node_ttl", func() {
		c, _, err := load("node_ttl: 7d\nnode_purge_ttl: 168h\n")
		Expect(err).NotTo(HaveOccurred())
		Expect(c.NodePurgeTTL).To(Equal(c.NodeTTL))
	})

	It("accepts the largest max_request_bytes and refuses one more by flag", func() {
		c, _, err := load("max_request_bytes: 9223372036854775806\n")
		Expect(err).NotTo(HaveOccurred())
		Expect(c.MaxRequestBytes).To(Equal(int64(math.MaxInt64 - 1)))
		_, _, err = load("", "--max-request-bytes", "9223372036854775807")
		Expect(err).To(MatchError(ContainSubstring("max_request_bytes")))
	})

	It("accepts max_read_connections of one", func() {
		c, _, err := load("max_read_connections: 1\n")
		Expect(err).NotTo(HaveOccurred())
		Expect(c.MaxReadConnections).To(BeEquivalentTo(1))
	})

	It("refuses an empty identity map", func() {
		_, _, err := load("identity_map: {}\n")
		Expect(err).To(MatchError(ContainSubstring("identity_map")), "yaml {}")
		// pflag itself refuses an empty --identity-map value, so an empty flag
		// map can only reach Load's parser through a programmatic caller.
		fs := pflag.NewFlagSet("test", pflag.ContinueOnError)
		RegisterFlags(fs)
		Expect(fs.Parse([]string{"--identity-map", ""})).To(MatchError(ContainSubstring("identity-map")), "empty flag")
		s := settingByKey("identity_map")
		Expect(s.parse(&Config{}, map[string]string{})).To(MatchError(ContainSubstring("at least one")))
	})

	// An unset shell variable makes `--identity-map "$READER=reader"` into
	// "=reader", which would match a certificate without a CN.
	DescribeTable("refuses an empty or blank certname in the identity map flag",
		func(value string) {
			_, _, err := load("", "--identity-map", value)
			Expect(err).To(MatchError(And(ContainSubstring("identity_map"), ContainSubstring("certname is empty"))))
		},
		Entry("empty", "=reader"),
		Entry("blank", "  =reader"),
		Entry("empty beside a named one", "a=compiler,=reader"),
	)

	DescribeTable("refuses a file holding more than one YAML document",
		func(body string) {
			_, _, err := load(body)
			Expect(err).To(MatchError(ContainSubstring("more than one YAML document")))
		},
		Entry("a later valid setting", "node_ttl: 1d\n---\nmax_request_bytes: 1\n"),
		Entry("a later unknown key", "node_ttl: 1d\n---\nno_such_key: 1\n"),
		Entry("an empty first document", "---\n---\nnode_ttl: 1d\n"),
	)

	It("refuses a syntax error after the first document", func() {
		_, _, err := load("node_ttl: 1d\n---\n[\n")
		Expect(err).To(MatchError(ContainSubstring("yaml")))
	})

	It("accepts one document with explicit start and end markers", func() {
		c, _, err := load("---\nnode_ttl: 2d\n...\n")
		Expect(err).NotTo(HaveOccurred())
		Expect(c.NodeTTL).To(Equal(48 * time.Hour))
	})

	// The example ships in the archives and packages, and the loader is
	// strict: a stale key or value there is a configuration the binary
	// refuses to start with.
	It("loads the shipped example configuration", func() {
		c, warns, err := Load("../../packaging/vx-muro.yaml.example", nil, PuppetDefaults{
			Certname: "other.example.com", SSLDir: "/ssl", LocalCACert: "/ssl/ca.pem", HostCRL: "/ssl/crl.pem",
		})
		Expect(err).NotTo(HaveOccurred())
		Expect(warns).To(BeEmpty())
		Expect(c.Site).To(Equal("puppet.example.com"))
		Expect(c.IdentityMap).To(Equal(map[string]Role{
			"puppet.example.com": RoleCompiler, "grapher.example.com": RoleReader,
		}))
		Expect(c.NodeTTL).To(Equal(7 * 24 * time.Hour))
		Expect(c.NodePurgeTTL).To(Equal(14 * 24 * time.Hour))
	})

	DescribeTable("validates the port of a listen address",
		func(key string, bad, good []string) {
			for _, b := range bad {
				_, _, err := load(key + ": \"" + b + "\"\n")
				Expect(err).To(MatchError(ContainSubstring(key)), "%s=%q", key, b)
			}
			for _, g := range good {
				_, _, err := load(key + ": \"" + g + "\"\n")
				Expect(err).NotTo(HaveOccurred(), "%s=%q", key, g)
			}
		},
		Entry("listen", "listen",
			[]string{"127.0.0.1:0", "127.0.0.1:65536", "127.0.0.1:http", "127.0.0.1:-1", "127.0.0.1:", "[::1]:99999", "127.0.0.1:+80"},
			[]string{":8081", "127.0.0.1:1", "[::1]:65535", "localhost:9151", "0.0.0.0:443"}),
		Entry("metrics_listen", "metrics_listen",
			[]string{"127.0.0.1:0", "127.0.0.1:65536", "127.0.0.1:http", "127.0.0.1:-1", "127.0.0.1:", "[::1]:99999", "127.0.0.1:+80"},
			[]string{":8082", "127.0.0.1:1", "[::1]:65535", "localhost:9150", "0.0.0.0:443"}),
	)

	DescribeTable("refuses a crl_source URL that is not https",
		func(source, scheme string) {
			_, _, err := load("crl_source: \"" + source + "\"\n")
			Expect(err).To(MatchError(And(ContainSubstring(`config key "crl_source"`),
				ContainSubstring(`scheme "`+scheme+`" is not supported`), ContainSubstring("https://"))))
		},
		Entry("http", "http://ca.example.com/crl", "http"),
		Entry("ftp", "ftp://ca.example.com/crl", "ftp"),
	)

	DescribeTable("hides the credentials of a refused crl_source",
		func(source string) {
			_, _, err := load("crl_source: \"" + source + "\"\n")
			Expect(err).To(MatchError(ContainSubstring(`config key "crl_source"`)))
			Expect(err.Error()).NotTo(ContainSubstring("secret"))
		},
		Entry("a bad scheme", "http://user:secret@ca.example.com/crl"),
		Entry("an unparsable URL", "https://user:secret@[bad/crl"),
	)

	// Without "//" the value would pass as a file path and be printed in full.
	DescribeTable("refuses a crl_source URL that is missing a slash, showing none of it",
		func(source string, parts ...string) {
			_, _, err := load("crl_source: \"" + source + "\"\n")
			Expect(err).To(MatchError(And(ContainSubstring(`config key "crl_source"`), ContainSubstring("https://host/path"))))
			for _, part := range parts {
				Expect(err.Error()).NotTo(ContainSubstring(part))
			}
		},
		Entry("one slash", "https:/user:secret@ca/crl", "user", "secret", "ca/crl"),
		Entry("no slash, upper case", "HTTPS:user:secret@ca/crl", "user", "secret", "ca/crl"),
		Entry("http with one slash", "http:/ca/crl", "ca/crl"),
	)

	DescribeTable("accepts a crl_source file or https URL",
		func(source string) {
			c, _, err := load("crl_source: \"" + source + "\"\n")
			Expect(err).NotTo(HaveOccurred())
			Expect(c.CRLSource).To(Equal(source))
		},
		Entry("a file", "/path/crl.pem"),
		Entry("https", "https://ca.example.com/crl"),
		Entry("upper-case HTTPS", "HTTPS://ca.example.com/crl"),
		Entry("a path through a directory named https:", "/etc/https:/crl.pem"),
		Entry("a relative path starting ./https:", "./https:x/crl.pem"),
	)

	DescribeTable("refuses listen addresses that cannot both be bound",
		func(listen, metrics string) {
			_, _, err := load("listen: \"" + listen + "\"\nmetrics_listen: \"" + metrics + "\"\n")
			Expect(err).To(MatchError(And(ContainSubstring(`config key "metrics_listen"`), MatchRegexp(`\blisten\b`))))
		},
		Entry(nil, "127.0.0.1:9150", "127.0.0.1:9150"),
		Entry(nil, "0.0.0.0:9150", "127.0.0.1:9150"),
		Entry(nil, "127.0.0.1:9150", "0.0.0.0:9150"),
		Entry(nil, ":9150", "127.0.0.1:9150"),
		Entry(nil, "[::]:9150", "127.0.0.1:9150"),
		Entry(nil, "[::1]:9150", "[0:0:0:0:0:0:0:1]:9150"),
		Entry(nil, "0.0.0.0:9150", "[::1]:9150"),
		Entry(nil, "localhost:9150", "127.0.0.1:9150"),
		Entry(nil, "LOCALHOST:9150", "127.0.0.1:9150"),
		Entry(nil, "ca.example.com:9150", "CA.example.com:9150"),
		Entry(nil, "127.0.0.1:09150", "127.0.0.1:9150"),
	)

	DescribeTable("accepts listen addresses that do not collide",
		func(listen, metrics string) {
			_, _, err := load("listen: \"" + listen + "\"\nmetrics_listen: \"" + metrics + "\"\n")
			Expect(err).NotTo(HaveOccurred())
		},
		Entry(nil, "127.0.0.1:8081", "127.0.0.1:9150"),
		Entry(nil, "127.0.0.1:9150", "127.0.0.2:9150"),
		Entry(nil, "127.0.0.1:9150", "[::1]:9150"),
		Entry(nil, "localhost:9150", "[::1]:9150"),
	)

	It("accepts command_ack queued with a queue size", func() {
		c, warns, err := load("command_ack: queued\ncommand_queue_size: 50\n")
		Expect(err).NotTo(HaveOccurred())
		Expect(warns).To(BeEmpty())
		Expect(c.CommandAck).To(Equal(AckQueued))
		Expect(c.CommandQueueSize).To(BeEquivalentTo(50))
		c, _, err = load("", "--command-ack", "queued")
		Expect(err).NotTo(HaveOccurred())
		Expect(c.CommandAck).To(Equal(AckQueued))
	})

	It("parses memory_limit", func() {
		c, _, err := load("memory_limit: 2147483648\n")
		Expect(err).NotTo(HaveOccurred())
		Expect(c.MemoryLimit).To(BeEquivalentTo(2 << 30))
		s := settingByKey("memory_limit")
		Expect(s.Value(c)).To(Equal("2147483648"))
		def, _, err := load("")
		Expect(err).NotTo(HaveOccurred())
		Expect(s.Value(def)).To(Equal("off"))
		c, _, err = load("memory_limit: off\n")
		Expect(err).NotTo(HaveOccurred())
		Expect(c.MemoryLimit).To(BeEquivalentTo(MemoryLimitOff))
	})

	It("defaults and accepts command_spool_path", func() {
		c, _, err := load("data_dir: /srv/vxm\n")
		Expect(err).NotTo(HaveOccurred())
		Expect(c.CommandSpoolPath).To(Equal("/srv/vxm/spool.db"), "default is next to the store")
		c, _, err = load("command_spool_path: /fast/vxm.spool\n")
		Expect(err).NotTo(HaveOccurred())
		Expect(c.CommandSpoolPath).To(Equal("/fast/vxm.spool"))
	})

	DescribeTable("refuses a command_spool_path on the CRL marks file",
		func(name string) {
			_, _, err := load("data_dir: /srv/vxm\ncommand_spool_path: /srv/vxm/../vxm/" + name + "\n")
			Expect(err).To(MatchError(And(ContainSubstring("command_spool_path"), ContainSubstring("CRL marks"))))
			_, _, err = load("data_dir: /srv/vxm\ncommand_spool_path: /srv/spool/" + name + "\n")
			Expect(err).NotTo(HaveOccurred(), "in another directory")
		},
		Entry("itself", "crl-marks.json"),
		Entry("while it is written", "crl-marks.json.tmp"),
	)

	It("refuses a command_spool_path on the store file whatever the spelling", func() {
		cwd, err := os.Getwd()
		Expect(err).NotTo(HaveOccurred())
		abs := filepath.Join(cwd, "vxmdata", "vx-muro.db")
		_, _, err = load("data_dir: vxmdata\ncommand_spool_path: " + abs + "\n")
		Expect(err).To(MatchError(ContainSubstring("command_spool_path")), "relative data_dir, absolute spool on the store file")
	})
})

var _ = Describe("insecure settings", func() {
	It("warns once per insecure setting", func() {
		// The value is as config check prints it, after the key.
		shown := map[string]string{"metrics_listen": "0.0.0.0:9198", "tls_groups": "secp256r1,secp384r1", "tls_min_version": "TLS 1.1"}
		cases := map[string]string{
			"metrics_listen": "metrics_listen: 0.0.0.0:9198\n",
			"tls_groups":     "tls_groups: [secp256r1, secp384r1]\n",
		}
		if !fips140.Enabled() { // FIPS mode refuses it instead (FIPS refusals)
			cases["tls_min_version"] = "tls_min_version: \"1.1\"\n"
		}
		for key, body := range cases {
			c, warns, err := load(body)
			Expect(err).NotTo(HaveOccurred(), key)
			Expect(warns).To(HaveLen(1), key)
			Expect(warns[0]).To(HavePrefix("insecure setting: " + key + ": " + shown[key] + " relaxes security ("))
			n := 0
			for _, s := range Settings() {
				if s.Insecure != nil && s.Insecure(c) {
					n++
				}
			}
			Expect(n).To(Equal(1), "%s: insecure predicates fired", key)
		}
		_, warns, err := load("metrics_listen: localhost:9150\n")
		Expect(err).NotTo(HaveOccurred())
		Expect(warns).To(BeEmpty(), "localhost warned")
	})
})

var _ = Describe("Puppet defaults", func() {
	It("derives defaults from Puppet", func() {
		c, _, err := load("")
		Expect(err).NotTo(HaveOccurred())
		Expect(c.Site).To(Equal("ov.example.com"))
		Expect(c.TrustBundle).To(Equal("/ssl/certs/ca.pem"))
		Expect(c.CRLSource).To(Equal("/ssl/crl.pem"))
		Expect(c.Cert).To(Equal("/ssl/vx-muro/vx-muro.pem"))
		Expect(c.Key).To(Equal("/ssl/vx-muro/vx-muro.key"))
		Expect(c.IdentityMap).To(Equal(map[string]Role{"ov.example.com": RoleCompiler}))
	})

	It("needs no Puppet when every value is explicit", func() {
		body := "site: s\ntrust_bundle: /t\ncrl_source: /c\ncert: /p\nkey: /k\nidentity_map: {h: reader}\n"
		p := writeConfig(body)
		_, _, err := Load(p, newFlags(), PuppetDefaults{})
		Expect(err).NotTo(HaveOccurred())
	})

	DescribeTable("says why Puppet is unavailable and how to fix it",
		func(err error, ending string) {
			_, _, got := Load("", newFlags(), PuppetDefaults{Err: err})
			Expect(got).To(MatchError(And(ContainSubstring(`config key "site"`), HaveSuffix(ending))))
		},
		Entry("no puppet on PATH", fmt.Errorf("puppet binary not found in PATH: %w", exec.ErrNotFound),
			"unavailable: puppet binary not found in PATH: executable file not found in $PATH; set it, or put puppet on PATH (packages install it in /opt/puppetlabs/bin, which sudo's secure_path often leaves out)"),
		Entry("puppet ran and failed", errors.New("puppet config print: exit status 1: no such setting"),
			"unavailable: puppet config print: exit status 1: no such setting; set it, or fix the puppet error above"),
		Entry("no reason known", nil, "is unavailable; set it"),
	)

	It("fails to resolve Puppet when the binary is missing", func(ctx SpecContext) {
		GinkgoT().Setenv("PATH", GinkgoT().TempDir())
		p, err := ResolvePuppet(ctx)
		Expect(err).To(MatchError(ContainSubstring("puppet binary not found in PATH")))
		Expect(err).To(MatchError(exec.ErrNotFound))
		Expect(p).To(Equal(PuppetDefaults{Err: err}))
	})

	// fakePuppetBinary puts script on PATH as the only `puppet`.
	fakePuppetBinary := func(script string) (dir string) {
		dir = GinkgoT().TempDir()
		Expect(os.WriteFile(filepath.Join(dir, "puppet"), []byte("#!/bin/sh\n"+script), 0o700)).To(Succeed())
		GinkgoT().Setenv("PATH", dir)
		return dir
	}

	// Without --section server another section's certname or paths could be
	// read.
	It("asks puppet for the server section's settings", func(ctx SpecContext) {
		args := filepath.Join(GinkgoT().TempDir(), "args")
		fakePuppetBinary("printf '%s\\n' \"$@\" >'" + args + "'\n" +
			"echo 'certname = ov.example.com'\necho 'localcacert = /ssl/certs/ca.pem'\n" +
			"echo 'hostcrl = /ssl/crl.pem'\necho 'ssldir = /ssl'\necho 'confdir = /etc/puppet'\n")
		got, err := ResolvePuppet(ctx)
		Expect(err).NotTo(HaveOccurred())
		Expect(got).To(Equal(fakePuppet))
		Expect(os.ReadFile(args)).To(BeEquivalentTo("config\nprint\n--section\nserver\ncertname\nlocalcacert\nhostcrl\nssldir\nconfdir\n"))
	})

	It("reports what a failing puppet wrote to stderr", func(ctx SpecContext) {
		fakePuppetBinary("echo 'no such setting' >&2\nexit 1\n")
		p, err := ResolvePuppet(ctx)
		Expect(p).To(Equal(PuppetDefaults{Err: err}))
		var exit *exec.ExitError
		Expect(errors.As(err, &exit)).To(BeTrue(), "err = %v", err)
		Expect(err).To(MatchError(And(ContainSubstring("puppet config print"), ContainSubstring("no such setting"))))
	})

	It("parses `puppet config print` output", func() {
		out := "certname = ov.example.com\nlocalcacert = /ssl/certs/ca.pem\nhostcrl = /ssl/crl.pem\nssldir = /ssl\nconfdir = /etc/puppet\n"
		got, err := parsePuppetOutput([]byte(out))
		Expect(err).NotTo(HaveOccurred())
		Expect(got).To(Equal(fakePuppet))
		_, err = parsePuppetOutput([]byte("certname = x\n"))
		Expect(err).To(MatchError(ContainSubstring("localcacert")), "incomplete output accepted")
		noConfdir := "certname = x\nlocalcacert = /c\nhostcrl = /r\nssldir = /s\n"
		_, err = parsePuppetOutput([]byte(noConfdir))
		Expect(err).To(MatchError(ContainSubstring("confdir")), "output without confdir accepted")
	})
})

var _ = Describe("RedactURL", func() {
	DescribeTable("hides credentials, queries and fragments",
		func(in, want string) { Expect(RedactURL(in)).To(Equal(want)) },
		Entry("/etc/puppetlabs/puppet/ssl/crl.pem", "/etc/puppetlabs/puppet/ssl/crl.pem", "/etc/puppetlabs/puppet/ssl/crl.pem"),
		Entry("https://ca.example.com:8140/crl", "https://ca.example.com:8140/crl", "https://ca.example.com:8140/crl"),
		Entry("https://user:pass@ca/crl?token=x&other=y", "https://user:pass@ca/crl?token=x&other=y", "https://xxxxx@ca/crl?…"),
		Entry("https://justuser@ca/crl", "https://justuser@ca/crl", "https://xxxxx@ca/crl"),
		Entry("https://ca/crl?token=sekrit#frag", "https://ca/crl?token=sekrit#frag", "https://ca/crl?…#…"),
		Entry("https://ca/crl#access_token=sekrit", "https://ca/crl#access_token=sekrit", "https://ca/crl#…"),
		Entry("https://ca/crl?sekrit", "https://ca/crl?sekrit", "https://ca/crl?…"),
		Entry("https://ca/crl?", "https://ca/crl?", "https://ca/crl?…"),
		Entry("https://user:pass@ca/%zz?token=x", "https://user:pass@ca/%zz?token=x", "<unparseable URL>"),
		Entry("https://user:secret@h/crl", "https://user:secret@h/crl", "https://xxxxx@h/crl"),
		Entry("crl.pem", "crl.pem", "crl.pem"),
		Entry("/etc/x/crl.pem", "/etc/x/crl.pem", "/etc/x/crl.pem"),
	)

	// url.Parse takes each of these without error and finds no userinfo, so
	// nothing would be replaced. Load's error, config check (Value) and the
	// msg=setting record (Value) must all hide the password.
	DescribeTable("hides the whole of a malformed URL",
		func(in string) {
			Expect(RedactURL(in)).To(Equal("<unparseable URL>"))
			Expect(settingByKey("crl_source").Value(Config{CRLSource: in})).To(Equal("<unparseable URL>"))
			// A value Load accepts is shown through Value, checked above.
			if _, _, err := load("", "--crl-source", in); err != nil {
				Expect(err.Error()).To(ContainSubstring("crl_source"))
				Expect(err.Error()).NotTo(ContainSubstring("secret"))
			}
		},
		Entry("userinfo before the scheme", "user:secret@https://ca/crl"),
		Entry("the password as the scheme's name", "secret:x@https://ca/crl"),
		Entry("no colon after the scheme", "http//user:secret@h/?u=https://a"),
		Entry("three slashes", "https:///user:secret@ca/crl"),
		Entry("a doubled scheme", "https://https://user:secret@ca/crl"),
		Entry("a slash in the password", "https://user:12/secret@ca/crl"),
		Entry("a slash after letters in the password", "https://user:pa/ss@h/crl"),
		Entry("a question mark in the password", "https://user:12?secret@h/crl"),
		Entry("a hash in a token", "https://tok3n#x@h/crl"),
		Entry("an at sign and a question mark in the password", "https://user:p@ss?x@h/crl"),
		Entry("an at sign in the password", "https://user:p@ss@h/crl"),
	)

	// The "@" rule costs output only: the URL is still loaded as written.
	It("loads a valid URL it does not show, with @ in its path and query", func() {
		const source = "https://ca/p@th/crl?as=a@b"
		c, _, err := load("", "--crl-source", source)
		Expect(err).NotTo(HaveOccurred())
		Expect(c.CRLSource).To(Equal(source))
		Expect(settingByKey("crl_source").Value(c)).To(Equal("<unparseable URL>"))
	})
})

var _ = DescribeTable("log_level takes the four names in any case",
	func(in string, want slog.Level) {
		c, _, err := load("", "--log-level", in)
		Expect(err).NotTo(HaveOccurred())
		Expect(c.LogLevel).To(Equal(want))
	},
	Entry(nil, "debug", slog.LevelDebug),
	Entry(nil, "Info", slog.LevelInfo),
	Entry(nil, "WARN", slog.LevelWarn),
	Entry(nil, "eRRoR", slog.LevelError),
)

var _ = Describe("LogSettings", func() {
	DescribeTable("resolves the logging keys from flag, file, then default, never failing",
		func(body string, args []string, format string, level slog.Level) {
			path := ""
			if body != "" {
				path = writeConfig(body)
			}
			Expect(LogSettings(path, newFlags(args...))).To(Equal(Config{LogFormat: format, LogLevel: level}))
		},
		Entry("nothing set", "", []string{}, "json", slog.LevelInfo),
		Entry("from the file", "log_format: text\nlog_level: debug\n", []string{}, "text", slog.LevelDebug),
		Entry("flags over the file", "log_format: text\nlog_level: debug\n", []string{"--log-format", "json", "--log-level", "warn"}, "json", slog.LevelWarn),
		Entry("beside an unknown and an invalid key", "log_format: text\nno_such_key: 1\nlisten: x\n", []string{}, "text", slog.LevelInfo),
		Entry("invalid values", "log_format: xml\nlog_level: loud\n", []string{}, "json", slog.LevelInfo),
		Entry("a level with an offset", "log_level: error+4\n", []string{}, "json", slog.LevelInfo),
		Entry("unreadable values", "log_format: [text]\nlog_level:\n", []string{}, "json", slog.LevelInfo),
		Entry("malformed YAML", "log_format: text\na: [\n", []string{}, "json", slog.LevelInfo),
		Entry("a flag beside malformed YAML", "a: [\n", []string{"--log-format", "text"}, "text", slog.LevelInfo),
	)

	It("takes the defaults for a missing file", func() {
		got := LogSettings(filepath.Join(GinkgoT().TempDir(), "nope"), nil)
		Expect(got).To(Equal(Config{LogFormat: "json", LogLevel: slog.LevelInfo}))
	})
})

var _ = Describe("Render", func() {
	It("round trips without Puppet", func() {
		path := writeConfig("node_ttl: 3d\nlisten: 127.0.0.1:9000\n")
		flags := newFlags("--listen", "127.0.0.1:9443", "--crl-source", "https://u:p@crl.example/crl.pem?token=s", "--identity-map", "a=reader", "--tls-groups", "SecP256r1MLKEM768,secp256r1")
		want, _, err := Load(path, flags, fakePuppet)
		Expect(err).NotTo(HaveOccurred())
		data, err := Render(path, flags, fakePuppet)
		Expect(err).NotTo(HaveOccurred())
		out := writeConfig(string(data))
		got, _, err := Load(out, nil, PuppetDefaults{})
		Expect(err).NotTo(HaveOccurred(), "rendered file does not load without puppet:\n%s", data)
		Expect(got).To(Equal(want), "round trip differs:\n%s", data)
		for _, line := range []string{"node_ttl: 3d", "listen: 127.0.0.1:9443", "crl_source: https://u:p@crl.example/crl.pem?token=s", "tls_groups: SecP256r1MLKEM768,secp256r1"} {
			Expect(string(data)).To(ContainSubstring(line + "\n"))
		}
		Expect(string(data)).NotTo(ContainSubstring("data_dir"), "an unset non-Puppet key was written")
	})

	It("fails when a key has no value", func() {
		_, err := Render("", newFlags(), PuppetDefaults{})
		Expect(err).To(HaveOccurred(), "rendered with no Puppet defaults and no explicit values")
	})

	It("quotes awkward values", func() {
		flags := newFlags("--data-dir", "/srv/a: b #c", "--site", "- x")
		want, _, err := Load("", flags, fakePuppet)
		Expect(err).NotTo(HaveOccurred())
		data, err := Render("", flags, fakePuppet)
		Expect(err).NotTo(HaveOccurred())
		got, _, err := Load(writeConfig(string(data)), nil, PuppetDefaults{})
		Expect(err).NotTo(HaveOccurred(), string(data))
		Expect(got).To(Equal(want))
	})

	It("round trips every setting", func() {
		body := `site: s.example
data_dir: /srv/vxm
listen: 127.0.0.1:9443
metrics_listen: 127.0.0.1:9999
cert: /c.pem
key: /c.key
trust_bundle: /ca.pem
crl_source: https://user:pw@crl.example/crl.pem?token=s#f
identity_map:
  a.example: reader
  b.example: compiler
node_ttl: 3d
node_purge_ttl: 30d
collection_staging_timeout: 5m
write_timeout: 45s
command_ack: queued
command_queue_size: "1048576"
command_spool_path: /srv/vxm-spool/spool.db
memory_limit: "2147483648"
crl_refresh_interval: 1h
run_interval: 1h
max_request_bytes: "1000000"
max_page_size: "500"
max_walk_depth: "5"
max_read_connections: "8"
tls_min_version: "1.2"
tls_groups: [X25519MLKEM768, secp384r1]
log_level: debug
log_format: text
`
		path := writeConfig(body)
		for _, s := range Settings() {
			Expect(body).To(ContainSubstring(s.Key+":"), "fixture lacks setting %q; add it so the round trip covers it", s.Key)
		}
		for name, p := range map[string]string{"every key": path, "defaults only": ""} {
			want, _, err := Load(p, newFlags(), fakePuppet)
			Expect(err).NotTo(HaveOccurred(), name)
			data, err := Render(p, newFlags(), fakePuppet)
			Expect(err).NotTo(HaveOccurred(), name)
			got, _, err := Load(writeConfig(string(data)), nil, PuppetDefaults{})
			Expect(err).NotTo(HaveOccurred(), "%s: round trip\n%s", name, data)
			Expect(got).To(Equal(want), "%s: round trip\n%s", name, data)
		}
	})

	DescribeTable("refuses non-UTF-8 input",
		func(args ...string) {
			_, err := Render("", newFlags(args...), fakePuppet)
			Expect(err).To(MatchError(ContainSubstring("UTF-8")))
		},
		Entry("value", "--data-dir", "/srv/\xff"),
		Entry("map key", "--identity-map", "a\xff=reader"),
		Entry("map value", "--identity-map", "a=\xff"),
	)

	It("points the header at the docs", func() {
		data, err := Render("", newFlags(), fakePuppet)
		Expect(err).NotTo(HaveOccurred())
		Expect(string(data)).To(ContainSubstring("docs/user/configuration.md"))
	})
})
