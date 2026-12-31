package main

import (
	"bytes"
	"context"
	"crypto/fips140"
	"encoding/json"
	"errors"
	"fmt"
	"go/build/constraint"
	"log/slog"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime/debug"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"github.com/onsi/gomega/gbytes"
	"go.yaml.in/yaml/v3"

	"github.com/voxpupuli/vx-muro/internal/config"
	"github.com/voxpupuli/vx-muro/internal/store"
	"github.com/voxpupuli/vx-muro/internal/testpki"
)

// runRoot drives the cobra root in-process and returns stdout, stderr and the error.
func runRoot(args ...string) (string, string, error) {
	var out, errOut bytes.Buffer
	root := newRoot()
	root.SetArgs(args)
	root.SetOut(&out)
	root.SetErr(&errOut)
	err := root.Execute()
	return out.String(), errOut.String(), err
}

// serve, setup and config check ask the puppet on PATH for defaults; no spec
// may depend on the one the host has.
var _ = BeforeEach(func() {
	GinkgoT().Setenv("PATH", GinkgoT().TempDir())
})

const validConfig = `site: test
cert: /c.pem
key: /c.key
trust_bundle: /ca.pem
crl_source: /crl.pem
identity_map: {a.example: compiler}
`

func writeConfigFile(t testing.TB, body string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "vx-muro.yaml")
	Expect(os.WriteFile(path, []byte(body), 0o600)).To(Succeed())
	return path
}

var versionLine = `^vx-muro \S+ \(commit \S+, built \S+, go1\.\d+(\.\d+)?, store schema ` + regexp.QuoteMeta(store.SchemaVersion) +
	`, spool format ` + strconv.Itoa(store.SpoolFormat) + `, fips140 \S+ (off|on|only)\)\n$`

// wantFIPS returns what the fips140 part of --version must say, from
// sources fipsState does not read: the module crypto/fips140 was built from
// (fips140.Version, "latest" for none) and the last fips140 setting in
// GODEBUG, else the build's pin (fips140.go: on for a FIPS build). module is
// a regexp: the build setting adds a hash suffix to some versions
// (v1.0.0-c2097c7c).
func wantFIPS(godebug string) (module, mode string) {
	module, mode = "none", "off"
	if v := fips140.Version(); v != "latest" {
		module, mode = regexp.QuoteMeta(v)+`(-[0-9a-f]+)?`, "on"
	}
	for _, kv := range strings.Split(godebug, ",") {
		if m, ok := strings.CutPrefix(kv, "fips140="); ok {
			mode = m
		}
	}
	return module, mode
}

// setupArgs returns flags for a `setup` run that needs no Puppet and no CA
// (the certificate already matches the key), writing its config to out.
func setupArgs(t testing.TB, out string, extra ...string) []string {
	t.Helper()
	dir := t.TempDir()
	ca := testpki.NewCA(t, "ca")
	leaf := ca.Leaf(t, "vx-muro.test")
	return append([]string{"setup", "--site", "test", "--identity-map", "a=compiler", "--crl-source", "/x",
		"--certname", "vx-muro.test", "--ca-url", "https://127.0.0.1:1",
		"--cert", testpki.WriteFile(t, dir, "c.pem", leaf.CertPEM), "--key", testpki.WriteFile(t, dir, "c.key", leaf.KeyPEM),
		"--trust-bundle", testpki.WriteFile(t, dir, "ca.pem", ca.CertPEM()),
		"--puppetdb-conf", filepath.Join(dir, "absent.conf"), "--write-config", out}, extra...)
}

// guardChild marks the re-executed test binary of the "version works when the
// guard would fail" spec; its value is the GODEBUG fips140 setting the child
// runs with, or "default" for none.
const guardChild = "VX_MURO_TEST_GUARD_CHILD"

const guardSpec = "works for --version and help when the guard would fail"

// jsonRecords parses every non-empty line of a JSON log.
func jsonRecords(log string) []map[string]any {
	GinkgoHelper()
	var records []map[string]any
	for _, line := range strings.Split(log, "\n") {
		if line == "" {
			continue
		}
		var r map[string]any
		Expect(json.Unmarshal([]byte(line), &r)).To(Succeed(), "not a JSON record: %q", line)
		records = append(records, r)
	}
	return records
}

// stopError returns the error attribute of the only ERROR record in a JSON log.
func stopError(log string) string {
	GinkgoHelper()
	var errs []map[string]any
	for _, r := range jsonRecords(log) {
		if r["level"] == "ERROR" {
			errs = append(errs, r)
		}
	}
	Expect(errs).To(HaveLen(1), "want one ERROR record in %s", log)
	Expect(errs[0]).To(HaveKeyWithValue("msg", "vx-muro stopped on an error"))
	cause, ok := errs[0]["error"].(string)
	Expect(ok).To(BeTrue(), "no error attribute in %s", log)
	return cause
}

func expectExit1(err error) {
	GinkgoHelper()
	var code exitCode
	Expect(errors.As(err, &code)).To(BeTrue(), "err = %v", err)
	Expect(code).To(Equal(exitCode(1)))
}

// freeAddrs returns two loopback addresses nothing listens on; config
// refuses port 0, so serve must be given real ports.
func freeAddrs() (string, string) {
	GinkgoHelper()
	var addrs [2]string
	for i := range addrs {
		l, err := net.Listen("tcp", "127.0.0.1:0")
		Expect(err).NotTo(HaveOccurred())
		defer func() { Expect(l.Close()).To(Succeed()) }()
		addrs[i] = l.Addr().String()
	}
	return addrs[0], addrs[1]
}

// servable returns a config serve can start from, keeping its data in a
// temporary directory and taking its CRL from crl (a good one if empty).
func servable(crl string) string {
	GinkgoHelper()
	dir := GinkgoT().TempDir()
	ca := testpki.NewCA(GinkgoTB(), "ca")
	leaf := ca.Leaf(GinkgoTB(), "vx-muro.test")
	if crl == "" {
		crl = testpki.WriteFile(GinkgoTB(), dir, "crl.pem", ca.CRL(GinkgoTB(), time.Now().Add(-time.Minute), time.Now().Add(time.Hour)))
	}
	api, metrics := freeAddrs()
	return "site: test\nidentity_map: {a.example: compiler}\n" +
		"listen: " + api + "\nmetrics_listen: " + metrics + "\n" +
		"data_dir: " + filepath.Join(dir, "data") + "\n" +
		"cert: " + testpki.WriteFile(GinkgoTB(), dir, "c.pem", leaf.CertPEM) + "\n" +
		"key: " + testpki.WriteFile(GinkgoTB(), dir, "c.key", leaf.KeyPEM) + "\n" +
		"trust_bundle: " + testpki.WriteFile(GinkgoTB(), dir, "ca.pem", ca.CertPEM()) + "\n" +
		"crl_source: " + crl + "\n"
}

var _ = Describe("serve", func() {
	DescribeTable("logs a startup failure as one ERROR record and exits 1",
		func(path func() string, cause string) {
			out, errOut, err := runRoot("serve", "--config", path())
			expectExit1(err)
			Expect(out).To(BeEmpty())
			Expect(stopError(errOut)).To(ContainSubstring(cause))
		},
		Entry("a missing config file", func() string { return filepath.Join(GinkgoT().TempDir(), "nope") }, "open config"),
		Entry("malformed YAML", func() string { return writeConfigFile(GinkgoTB(), "a: [\n") }, "yaml"),
		Entry("an unknown key", func() string { return writeConfigFile(GinkgoTB(), "no_such_key: 1\n") }, `unknown config key "no_such_key"`),
		Entry("a log level that would hide the record", func() string { return writeConfigFile(GinkgoTB(), validConfig+"log_level: error+4\n") }, `"error+4" is not debug, info, warn or error`),
		Entry("an unusable CRL file", func() string { return writeConfigFile(GinkgoTB(), servable("/nonexistent/crl.pem")) }, "first CRL load failed"),
	)

	DescribeTable("logs the failure in the text format asked for",
		func(args func() []string) {
			_, errOut, err := runRoot(append([]string{"serve"}, args()...)...)
			expectExit1(err)
			Expect(errOut).To(MatchRegexp(`^time=\S+ level=ERROR msg="vx-muro stopped on an error" error=.*no_such_key.*\n$`))
		},
		Entry("by flag", func() []string {
			return []string{"--log-format", "text", "--config", writeConfigFile(GinkgoTB(), "no_such_key: 1\n")}
		}),
		Entry("by a file that is otherwise invalid", func() []string {
			return []string{"--config", writeConfigFile(GinkgoTB(), "log_format: text\nno_such_key: 1\n")}
		}),
	)

	It("says nothing about puppet when no setting needs it", func() {
		_, errOut, err := runRoot("serve", "--config", writeConfigFile(GinkgoTB(), servable("/nonexistent/crl.pem")))
		expectExit1(err)
		Expect(errOut).NotTo(ContainSubstring("Puppet defaults unavailable"))
		Expect(errOut).NotTo(ContainSubstring("puppet binary"))
	})

	It("gives the puppet reason when a setting needs it", func() {
		body := strings.Replace(validConfig, "site: test\n", "", 1)
		_, errOut, err := runRoot("serve", "--config", writeConfigFile(GinkgoTB(), body))
		expectExit1(err)
		Expect(stopError(errOut)).To(And(ContainSubstring(`config key "site"`), ContainSubstring("puppet binary not found in PATH")))
		Expect(errOut).NotTo(ContainSubstring("note:"))
	})

	DescribeTable("leaves a command line error as plain text",
		func(arg, want string) {
			_, errOut, err := runRoot("serve", arg)
			Expect(err).To(HaveOccurred())
			Expect(errOut).To(HavePrefix("Error: " + want))
		},
		Entry("an unknown flag", "--bogus", "unknown flag: --bogus"),
		Entry("a stray argument", "stray", `unknown command "stray"`),
	)

	// The CRL is a FIFO, so serve blocks on it after loading the config: the
	// file is rewritten then, and the empty CRL that follows fails Run.
	It("logs a later failure as the loaded config says, not as the file says by then", func() {
		fifo := filepath.Join(GinkgoT().TempDir(), "crl.pem")
		Expect(syscall.Mkfifo(fifo, 0o600)).To(Succeed())
		body := servable(fifo)
		path := writeConfigFile(GinkgoTB(), body)
		go func() {
			defer GinkgoRecover()
			w, err := os.OpenFile(fifo, os.O_WRONLY, 0) // returns once serve reads
			Expect(err).NotTo(HaveOccurred())
			defer func() { Expect(w.Close()).To(Succeed()) }()
			Expect(os.WriteFile(path, []byte(body+"log_format: text\n"), 0o600)).To(Succeed())
		}()
		_, errOut, err := runRoot("serve", "--config", path)
		expectExit1(err)
		Expect(stopError(errOut)).To(ContainSubstring("first CRL load failed"))
	})

	It("exits 0 on a clean stop", func() {
		ctx, cancel := context.WithCancel(context.Background())
		DeferCleanup(cancel)
		log := gbytes.NewBuffer()
		root := newRoot()
		root.SetArgs([]string{"serve", "--config", writeConfigFile(GinkgoTB(), servable(""))})
		root.SetErr(log)
		done := make(chan error, 1)
		go func() { done <- root.ExecuteContext(ctx) }()
		Eventually(log).WithTimeout(10 * time.Second).Should(gbytes.Say(`"msg":"serving"`))
		cancel()
		Eventually(done).WithTimeout(30 * time.Second).Should(Receive(BeNil()))
		Expect(string(log.Contents())).NotTo(ContainSubstring(`"level":"ERROR"`))
	})
})

var _ = Describe("newLogger", func() {
	DescribeTable("applies the level and format",
		func(format string, isJSON bool) {
			var buf bytes.Buffer
			log := newLogger(&buf, config.Config{LogFormat: format, LogLevel: slog.LevelWarn})
			log.Info("hidden")
			log.Warn("shown")
			out := buf.String()
			Expect(out).NotTo(ContainSubstring("hidden"))
			Expect(out).To(ContainSubstring("shown"))
			Expect(json.Valid(bytes.TrimSpace(buf.Bytes()))).To(Equal(isJSON), out)
		},
		Entry("json", "json", true),
		Entry("text", "text", false),
	)
})

// status returns the exit status main gives for args.
func status(args ...string) (stdout, stderr string, code int) {
	var out, errOut bytes.Buffer
	root := newRoot()
	root.SetArgs(args)
	root.SetOut(&out)
	root.SetErr(&errOut)
	cmd, err := root.ExecuteC()
	return out.String(), errOut.String(), exitStatus(cmd, err)
}

// puppetTree returns a directory holding each file with its body.
func puppetTree(files map[string]string) string {
	GinkgoHelper()
	dir := GinkgoT().TempDir()
	for name, body := range files {
		Expect(os.WriteFile(filepath.Join(dir, name), []byte(body), 0o600)).To(Succeed())
	}
	return dir
}

var _ = Describe("preflight", func() {
	DescribeTable("counts what it scanned and found",
		func(files map[string]string, code int, summary string) {
			_, errOut, got := status("preflight", puppetTree(files))
			Expect(got).To(Equal(code), errOut)
			Expect(errOut).To(HaveSuffix(summary + "\n"))
		},
		Entry("a clean tree", map[string]string{"a.pp": "x", "b.epp": "x", "c.erb": "x"}, 0, "scanned 3 files: no calls found"),
		Entry("calls", map[string]string{"a.pp": "query_nodes('a')\nquery_facts('b')\n", "b.epp": "x", "c.erb": "x"}, 1, "scanned 3 files: 2 calls found"),
		Entry("one of each", map[string]string{"a.pp": "query_nodes('a')\n"}, 1, "scanned 1 file: 1 call found"),
	)

	It("prints only the calls on stdout", func() {
		dir := puppetTree(map[string]string{"a.pp": "\n$x = query_nodes('y')\n"})
		out, _, code := status("preflight", dir)
		Expect(code).To(Equal(1))
		Expect(out).To(Equal(filepath.Join(dir, "a.pp") + ":2: query_nodes\n"))

		out, errOut, code := status("preflight", puppetTree(map[string]string{"a.pp": "x"}))
		Expect(code).To(BeZero())
		Expect(out).To(BeEmpty())
		Expect(errOut).To(Equal("scanned 1 file: no calls found\n"))
	})

	DescribeTable("exits 2 on an error",
		func(want string, args ...string) {
			_, errOut, code := status(append([]string{"preflight"}, args...)...)
			Expect(code).To(Equal(2), errOut)
			Expect(errOut).To(HavePrefix("Error: "))
			Expect(errOut).To(ContainSubstring(want))
			Expect(errOut).NotTo(ContainSubstring("scanned"))
		},
		Entry("a missing directory", "no such file or directory", "/nonexistent/code"),
		Entry("a file", "main.go is not a directory", "main.go"),
		Entry("no argument", "missing argument <dir>, for example: vx-muro preflight /etc/puppetlabs/code"),
		Entry("two arguments", "takes one argument <dir>, received 2", "a", "b"),
		Entry("an unknown flag", "unknown flag: --bogus", "--bogus", "."),
	)

	// Exit 0 would read as "no calls found" about code that was never there.
	DescribeTable("exits 2 when it found no file to scan",
		func(files map[string]string, skipped string) {
			dir := puppetTree(files)
			out, errOut, code := status("preflight", dir)
			Expect(code).To(Equal(2), errOut)
			Expect(out).To(BeEmpty())
			Expect(errOut).To(Equal(skipped + "Error: no .pp, .epp or .erb file, nor .rb under lib/, to scan in " + dir + ": is it a Puppet code directory?\n"))
		},
		Entry("an empty directory", map[string]string{}, ""),
		Entry("only .rb files outside lib/", map[string]string{"x.rb": "x\n"}, "skipped 1 .rb files outside a lib/ directory (Puppet loads Ruby functions only from lib/)\n"),
	)

	// Such a file is there, so the message may not say that none was found.
	DescribeTable("exits 2 when it skipped every file it would scan",
		func(add func(path string), why string) {
			dir := puppetTree(nil)
			file := filepath.Join(dir, "a.pp")
			add(file)
			_, errOut, code := status("preflight", dir)
			Expect(code).To(Equal(2), errOut)
			Expect(errOut).To(Equal("warning: skipping " + file + ": " + why + "\nError: no .pp, .epp or .erb file, nor .rb under lib/, to scan in " + dir + ": is it a Puppet code directory?\n"))
		},
		Entry("a symlink", func(path string) {
			Expect(os.Symlink("elsewhere.pp", path)).To(Succeed())
		}, "symlinks are not followed"),
		Entry("over 10 MiB", func(path string) {
			Expect(os.WriteFile(path, nil, 0o600)).To(Succeed())
			Expect(os.Truncate(path, 10<<20+1)).To(Succeed())
		}, "larger than 10 MiB"),
	)

	It("warns about skipped Ruby files without changing the exit code", func() {
		_, errOut, code := status("preflight", puppetTree(map[string]string{"a.pp": "x", "x.rb": "x\n"}))
		Expect(code).To(BeZero())
		Expect(errOut).To(ContainSubstring("skipped 1 .rb files outside a lib/ directory"))
		Expect(errOut).To(HaveSuffix("scanned 1 file: no calls found\n"))
	})
})

var _ = DescribeTable("exit status outside preflight",
	func(want int, args ...string) {
		_, errOut, code := status(args...)
		Expect(code).To(Equal(want), errOut)
	},
	Entry("success", 0, "config", "defaults"),
	Entry("an error", 1, "config", "check", "/nonexistent"),
	Entry("an unknown command", 1, "frobnicate"),
)

var _ = Describe("setup", func() {
	It("exits 3 when PuppetDB has catalog edges off", func() {
		dir := GinkgoT().TempDir()
		conf := filepath.Join(dir, "puppetdb.conf")
		Expect(os.WriteFile(conf, []byte("[main]\ninclude_catalog_edges = false\n"), 0o600)).To(Succeed())
		_, _, err := runRoot("setup", "--site", "test", "--identity-map", "a=compiler", "--crl-source", "/x", "--certname", "vx-muro.test", "--ca-url", "https://127.0.0.1:1",
			"--cert", filepath.Join(dir, "c.pem"), "--key", filepath.Join(dir, "c.key"),
			"--trust-bundle", filepath.Join(dir, "ca.pem"), "--puppetdb-conf", conf)
		var code exitCode
		Expect(errors.As(err, &code)).To(BeTrue(), "err = %v", err)
		Expect(code).To(Equal(exitCode(3)))
	})

	It("prints the --listen port in server_urls when no config is written", func() {
		dir := GinkgoT().TempDir()
		ca := testpki.NewCA(GinkgoTB(), "ca")
		leaf := ca.Leaf(GinkgoTB(), "vx-muro.test")
		cert := testpki.WriteFile(GinkgoTB(), dir, "c.pem", leaf.CertPEM)
		key := testpki.WriteFile(GinkgoTB(), dir, "c.key", leaf.KeyPEM)
		out, _, err := runRoot("setup", "--site", "test", "--identity-map", "a=compiler", "--crl-source", "/x", "--certname", "vx-muro.test", "--ca-url", "https://127.0.0.1:1",
			"--cert", cert, "--key", key, "--trust-bundle", testpki.WriteFile(GinkgoTB(), dir, "ca.pem", ca.CertPEM()),
			"--puppetdb-conf", filepath.Join(dir, "absent.conf"), "--listen", "127.0.0.1:9443")
		Expect(err).NotTo(HaveOccurred())
		Expect(out).To(ContainSubstring("server_urls = https://localhost:9443\n"))
	})

	It("warns about an insecure setting before writing it, and only then", func() {
		out := filepath.Join(GinkgoT().TempDir(), "vx-muro.yaml")
		_, errOut, err := runRoot(setupArgs(GinkgoTB(), out, "--metrics-listen", "0.0.0.0:9150")...)
		Expect(err).NotTo(HaveOccurred())
		Expect(errOut).To(MatchRegexp(`(?m)^WARN insecure setting: metrics_listen: 0\.0\.0\.0:\d+ relaxes security `))
		Expect(strings.Index(errOut, "WARN ")).To(BeNumerically("<", strings.Index(errOut, "wrote configuration")))

		_, errOut, err = runRoot(setupArgs(GinkgoTB(), filepath.Join(GinkgoT().TempDir(), "vx-muro.yaml"))...)
		Expect(err).NotTo(HaveOccurred())
		Expect(errOut).NotTo(ContainSubstring("WARN"))
	})

	It("refuses to guess the certname without puppet", func() {
		args := setupArgs(GinkgoTB(), filepath.Join(GinkgoT().TempDir(), "vx-muro.yaml"))
		i := slices.Index(args, "--certname")
		args = slices.Delete(args, i, i+2)
		_, _, err := runRoot(args...)
		Expect(err).To(MatchError(ContainSubstring("--certname")))
	})

	Describe("--write-config", func() {
		It("writes the resolved keys", func() {
			out := filepath.Join(GinkgoT().TempDir(), "vx-muro.yaml")
			args := setupArgs(GinkgoTB(), out, "--node-ttl", "3d")
			_, _, err := runRoot(args...)
			Expect(err).NotTo(HaveOccurred())
			st, err := os.Stat(out)
			Expect(err).NotTo(HaveOccurred())
			Expect(st.Mode().Perm()).To(Equal(os.FileMode(0o600)))
			data, err := os.ReadFile(out)
			Expect(err).NotTo(HaveOccurred())
			Expect(string(data)).To(HavePrefix("# Written by vx-muro setup"))
			Expect(string(data)).To(ContainSubstring("node_ttl: 3d\n"))
			// What serve loads from the file alone must equal what setup resolved.
			got, _, err := config.Load(out, nil, config.PuppetDefaults{})
			Expect(err).NotTo(HaveOccurred(), "written config does not load without puppet")
			Expect(got.Site).To(Equal("test"))
			Expect(got.CRLSource).To(Equal("/x"))
			Expect(got.NodeTTL).To(Equal(72 * time.Hour))
			Expect(got.Cert).To(Equal(args[slices.Index(args, "--cert")+1]))
			Expect(got.Key).To(Equal(args[slices.Index(args, "--key")+1]))
			Expect(got.TrustBundle).To(Equal(args[slices.Index(args, "--trust-bundle")+1]))
			Expect(got.IdentityMap["a"]).To(Equal(config.RoleCompiler))
		})

		It("keeps an existing file", func() {
			out := filepath.Join(GinkgoT().TempDir(), "vx-muro.yaml")
			Expect(os.WriteFile(out, []byte("mine\n"), 0o640)).To(Succeed())
			_, errOut, err := runRoot(setupArgs(GinkgoTB(), out)...)
			Expect(err).NotTo(HaveOccurred())
			Expect(errOut).To(ContainSubstring("exists; not overwritten"))
			got, err := os.ReadFile(out)
			Expect(err).NotTo(HaveOccurred())
			Expect(string(got)).To(Equal("mine\n"))
		})

		It("refuses to follow a symlink", func() {
			dir := GinkgoT().TempDir()
			out := filepath.Join(dir, "vx-muro.yaml")
			Expect(os.Symlink(filepath.Join(dir, "target"), out)).To(Succeed())
			_, _, err := runRoot(setupArgs(GinkgoTB(), out)...)
			var code exitCode
			Expect(errors.As(err, &code)).To(BeTrue(), "err = %v", err)
			Expect(code).To(Equal(exitCode(1)))
			_, err = os.Lstat(filepath.Join(dir, "target"))
			Expect(err).To(HaveOccurred(), "symlink followed")
		})

		It("writes nothing when setup fails", func() {
			out := filepath.Join(GinkgoT().TempDir(), "vx-muro.yaml")
			conf := filepath.Join(GinkgoT().TempDir(), "puppetdb.conf")
			Expect(os.WriteFile(conf, []byte("[main]\ninclude_catalog_edges = false\n"), 0o600)).To(Succeed())
			_, _, err := runRoot(setupArgs(GinkgoTB(), out, "--puppetdb-conf", conf)...)
			var code exitCode
			Expect(errors.As(err, &code)).To(BeTrue(), "err = %v", err)
			Expect(code).To(Equal(exitCode(3)))
			_, err = os.Stat(out)
			Expect(err).To(HaveOccurred(), "config written despite failure")
		})
	})
})

var _ = Describe("config", func() {
	DescribeTable("keeps plain-text errors outside serve",
		func(args ...string) {
			_, errOut, err := runRoot(append(args, writeConfigFile(GinkgoTB(), "no_such_key: 1\n"))...)
			Expect(err).To(HaveOccurred())
			Expect(errOut).To(ContainSubstring("note: Puppet defaults unavailable"))
			Expect(errOut).To(MatchRegexp(`(?m)^Error: .*unknown config key "no_such_key"$`))
		},
		Entry("config check", "config", "check"),
		Entry("setup", "setup", "--config"),
	)

	It("check takes nothing from a puppet on the host", func() {
		_, errOut, err := runRoot("config", "check", writeConfigFile(GinkgoTB(), validConfig))
		Expect(err).NotTo(HaveOccurred())
		Expect(errOut).To(ContainSubstring("puppet binary not found in PATH"))
	})

	It("refuses an unknown subcommand", func() {
		_, errOut, code := status("config", "bogus")
		Expect(code).To(Equal(1))
		Expect(errOut).To(Equal("Error: unknown command \"bogus\" for \"vx-muro config\"\n"))
	})

	It("prints help when given no subcommand", func() {
		out, _, code := status("config")
		Expect(code).To(BeZero())
		Expect(out).To(And(ContainSubstring("Available Commands:"), ContainSubstring("check"), ContainSubstring("defaults")))
	})

	DescribeTable("check names its argument",
		func(want string, args ...string) {
			_, errOut, code := status(append([]string{"config", "check"}, args...)...)
			Expect(code).To(Equal(1))
			Expect(errOut).To(Equal("Error: " + want + ", for example: vx-muro config check /etc/vx-muro/vx-muro.yaml\n"))
		},
		Entry("when it is missing", "missing argument <file>"),
		Entry("when there are two", "takes one argument <file>, received 2", "a", "b"),
	)

	It("defaults lists every key", func() {
		out, _, err := runRoot("config", "defaults")
		Expect(err).NotTo(HaveOccurred())
		for _, s := range config.Settings() {
			Expect(strings.Contains(out, "\n"+s.Key+": ") || strings.HasPrefix(out, s.Key+": ")).
				To(BeTrue(), "config defaults omits %s", s.Key)
		}
	})

	It("check accepts a valid file", func() {
		out, _, err := runRoot("config", "check", writeConfigFile(GinkgoTB(), validConfig))
		Expect(err).NotTo(HaveOccurred())
		for _, want := range []string{"site: test\n", "identity_map: a.example=compiler\n", "listen: 127.0.0.1:8081\n"} {
			Expect(out).To(ContainSubstring(want))
		}
	})

	It("check warns about an insecure setting, and only then", func() {
		out, errOut, err := runRoot("config", "check", writeConfigFile(GinkgoTB(), validConfig+"metrics_listen: 0.0.0.0:9150\n"))
		Expect(err).NotTo(HaveOccurred())
		Expect(errOut).To(MatchRegexp(`(?m)^WARN insecure setting: metrics_listen: 0\.0\.0\.0:\d+ relaxes security `))
		Expect(out).To(ContainSubstring("metrics_listen: 0.0.0.0:9150\n"))

		_, errOut, err = runRoot("config", "check", writeConfigFile(GinkgoTB(), validConfig))
		Expect(err).NotTo(HaveOccurred())
		Expect(errOut).NotTo(ContainSubstring("WARN"))
	})

	// config does not import the store, so it names the store's file itself.
	DescribeTable("check refuses the store's own files as command_spool_path",
		func(suffix string) {
			dir := GinkgoT().TempDir()
			body := validConfig + "data_dir: " + dir + "\ncommand_spool_path: " + filepath.Join(dir, store.DBFile+suffix) + "\n"
			_, _, err := runRoot("config", "check", writeConfigFile(GinkgoTB(), body))
			Expect(err).To(MatchError(ContainSubstring(`"command_spool_path"`)))
			Expect(err).To(MatchError(ContainSubstring("the store's own file")))
		},
		Entry("the database", ""),
		Entry("its write-ahead log", "-wal"),
		Entry("its shared memory file", "-shm"),
	)

	// The real entry-point error path: main exits 1 for any error that is not
	// an exitCode, so a plain error is exit status 1.
	DescribeTable("check refusals are plain errors (exit 1) naming the key",
		func(body, key string) {
			_, _, err := runRoot("config", "check", writeConfigFile(GinkgoTB(), body))
			Expect(err).To(HaveOccurred())
			var code exitCode
			Expect(errors.As(err, &code)).To(BeFalse(), "err = %v", err)
			Expect(err.Error()).To(ContainSubstring(key))
		},
		Entry("unknown key", validConfig+"no_such_key: 1\n", "no_such_key"),
		Entry("invalid value", validConfig+"listen: 127.0.0.1:99999\n", "listen"),
		Entry("empty identity map", strings.Replace(validConfig, "{a.example: compiler}", "{}", 1), "identity_map"),
	)
})

var _ = DescribeTable("defaultPuppetDBConf",
	func(in config.PuppetDefaults, want string) {
		Expect(defaultPuppetDBConf(in)).To(Equal(want))
	},
	Entry("confdir known", config.PuppetDefaults{ConfDir: "/etc/puppet"}, "/etc/puppet/puppetdb.conf"),
	Entry("puppet unavailable", config.PuppetDefaults{}, "/etc/puppetlabs/puppet/puppetdb.conf"),
)

var _ = DescribeTable("--help shows an example",
	func(args ...string) {
		out, _, err := runRoot(append(args, "--help")...)
		Expect(err).NotTo(HaveOccurred())
		Expect(out).To(MatchRegexp(`(?m)^Examples:\n  .*vx-muro ` + strings.Join(args, " ")))
	},
	Entry("serve", "serve"),
	Entry("setup", "setup"),
	Entry("preflight", "preflight"),
	Entry("config check", "config", "check"),
	Entry("config defaults", "config", "defaults"),
)

var _ = Describe("--help", func() {
	It("starts by saying what vx-muro is", func() {
		out, _, err := runRoot("--help")
		Expect(err).NotTo(HaveOccurred())
		Expect(out).To(HavePrefix("vx-muro is a small stand-in for PuppetDB"))
	})
})

var _ = Describe("help and completion", func() {
	DescribeTable("fail on a name they do not know",
		func(message string, args ...string) {
			root := newRoot()
			var out, errOut bytes.Buffer
			root.SetArgs(args)
			root.SetOut(&out)
			root.SetErr(&errOut)
			cmd, err := root.ExecuteC()
			Expect(exitStatus(cmd, err)).To(Equal(1))
			Expect(errOut.String()).To(Equal("Error: " + message + "\n"))
			Expect(out.String()).To(BeEmpty())
		},
		Entry("help", `unknown help topic "bogus"`, "help", "bogus"),
		Entry("help below a command", `unknown help topic "config bogus"`, "help", "config", "bogus"),
		Entry("help past a leaf", `unknown help topic "serve bogus"`, "help", "serve", "bogus"),
		Entry("completion", `unknown command "bogus" for "vx-muro completion"`, "completion", "bogus"),
		Entry("a shell with an argument", `unknown command "bogus" for "vx-muro completion bash"`, "completion", "bash", "bogus"),
	)

	DescribeTable("succeed",
		func(want string, args ...string) {
			// cobra's completion commands keep the stdout of the time the
			// root was built, whatever SetOut says later.
			stdout := os.Stdout
			file, err := os.Create(filepath.Join(GinkgoT().TempDir(), "stdout"))
			Expect(err).NotTo(HaveOccurred())
			os.Stdout = file
			DeferCleanup(func() { os.Stdout = stdout })
			out, errOut, err := runRoot(args...)
			os.Stdout = stdout
			Expect(err).NotTo(HaveOccurred())
			Expect(errOut).To(BeEmpty())
			Expect(file.Close()).To(Succeed())
			script, err := os.ReadFile(file.Name())
			Expect(err).NotTo(HaveOccurred())
			Expect(out + string(script)).To(ContainSubstring(want))
		},
		Entry("help", "Available Commands:", "help"),
		Entry("help for a command", "vx-muro serve [flags]", "help", "serve"),
		Entry("help for a subcommand", "vx-muro config check <file>", "help", "config", "check"),
		Entry("help for a shell", "vx-muro completion bash", "help", "completion", "bash"),
		Entry("completion alone", "Available Commands:", "completion"),
		Entry("the bash script", "__start_vx-muro", "completion", "bash"),
		Entry("the zsh script", "#compdef vx-muro", "completion", "zsh"),
		Entry("the fish script", "complete -c vx-muro", "completion", "fish"),
		Entry("help of a shell", "source <(vx-muro completion bash)", "completion", "bash", "--help"),
	)
})

var _ = Describe("setup --help", func() {
	It("points exit 4 at the printed message when the CA refuses to sign", func() {
		out, _, err := runRoot("setup", "--help")
		Expect(err).NotTo(HaveOccurred())
		Expect(out).To(ContainSubstring("if the CA refuses to sign it, see the printed message"))
		Expect(out).To(ContainSubstring("printed as soon as setup starts to wait"))
	})

	It("says that a certificate which is not for the key is left alone", func() {
		out, _, err := runRoot("setup", "--help")
		Expect(err).NotTo(HaveOccurred())
		Expect(out).To(And(ContainSubstring("key or certificate is never overwritten"),
			ContainSubstring("not the certificate for the key (nothing is changed)")))
	})
})

var _ = Describe("version", func() {
	It("--version prints the stamped line", func() {
		root := newRoot()
		var out bytes.Buffer
		root.SetOut(&out)
		root.SetArgs([]string{"--version"})
		Expect(root.Execute()).To(Succeed())
		Expect(out.String()).To(MatchRegexp(versionLine))
		// Standard leg: "fips140 none off"; FIPS leg (GOFIPS140=v1.26.0,
		// GODEBUG=fips140=only): "fips140 v1.26.0 only".
		module, mode := wantFIPS(os.Getenv("GODEBUG"))
		Expect(out.String()).To(MatchRegexp(`, fips140 ` + module + ` ` + mode + `\)\n$`))
	})

	// GODEBUG is read at start, so each mode runs in a re-executed test
	// binary. Under fips140=off a FIPS build refuses every command but
	// --version and help with exit status 1; a standard build runs them all.
	// With no fips140 setting a FIPS build is pinned on (fips140.go) and a
	// standard build is off.
	It(guardSpec, func() {
		setting := os.Getenv(guardChild)
		if setting == "" {
			var inherited []string
			for _, kv := range strings.Split(os.Getenv("GODEBUG"), ",") {
				if kv != "" && !strings.HasPrefix(kv, "fips140=") {
					inherited = append(inherited, kv)
				}
			}
			for _, setting := range []string{"off", "on", "default"} {
				cmd := exec.Command(os.Args[0], "-test.run=^TestVxMuro$", "-ginkgo.focus="+regexp.QuoteMeta(guardSpec))
				godebug := inherited
				if setting != "default" {
					godebug = append(slices.Clone(inherited), "fips140="+setting)
				}
				cmd.Env = append(os.Environ(), guardChild+"="+setting, "GODEBUG="+strings.Join(godebug, ","))
				out, err := cmd.CombinedOutput()
				Expect(err).NotTo(HaveOccurred(), "child with fips140 setting %s:\n%s", setting, out)
				Expect(string(out)).To(ContainSubstring("Ran 1 of "), "child with fips140 setting %s:\n%s", setting, out)
				Expect(string(out)).To(ContainSubstring("SUCCESS!"), "child with fips140 setting %s:\n%s", setting, out)
			}
			return
		}
		module, mode := wantFIPS(os.Getenv("GODEBUG"))
		out, _, err := runRoot("--version")
		Expect(err).NotTo(HaveOccurred())
		Expect(out).To(MatchRegexp(`, fips140 ` + module + ` ` + mode + `\)\n$`))
		out, _, err = runRoot("help")
		Expect(err).NotTo(HaveOccurred())
		Expect(out).To(ContainSubstring("Available Commands"))
		if module != "none" && mode == "off" {
			// serve's refusal is a log record like its other failures.
			_, errOut, err := runRoot("serve")
			expectExit1(err)
			Expect(stopError(errOut)).To(ContainSubstring("GODEBUG=fips140=off"))
		}
		_, _, err = runRoot("config", "check", writeConfigFile(GinkgoTB(), validConfig))
		if module == "none" || mode != "off" {
			Expect(err).NotTo(HaveOccurred(), "config check, module %s, fips140=%s", module, mode)
			return
		}
		// A plain error: main exits 1, as for a config error (exit 2 is
		// setup's "CA refused the localhost name").
		Expect(err).To(HaveOccurred(), "config check on a FIPS build under fips140=off")
		var code exitCode
		Expect(errors.As(err, &code)).To(BeFalse(), "want a plain error (exit 1), got %v", err)
		for _, want := range []string{"FIPS build", "GODEBUG=fips140=off"} {
			Expect(err.Error()).To(ContainSubstring(want))
		}
	})

	It("versionString reports stamped values", func() {
		oldV, oldC, oldD := version, commit, date
		DeferCleanup(func() { version, commit, date = oldV, oldC, oldD })
		version, commit, date = "1.2.3", "abc1234", "2026-12-18T10:00:00Z"
		got := versionString()
		module, mode := wantFIPS(os.Getenv("GODEBUG"))
		want := `^` + regexp.QuoteMeta("1.2.3 (commit abc1234, built 2026-12-18T10:00:00Z, "+goVersion()+", store schema "+store.SchemaVersion+", spool format "+strconv.Itoa(store.SpoolFormat)+", fips140 ") +
			module + ` ` + mode + `\)$`
		Expect(got).To(MatchRegexp(want))
	})

	It("versionString falls back to build info when unset", func() {
		oldV, oldC, oldD := version, commit, date
		DeferCleanup(func() { version, commit, date = oldV, oldC, oldD })
		version, commit, date = "", "", ""
		got := versionString()
		Expect(got).To(HavePrefix("dev (commit "))
		Expect(got).NotTo(ContainSubstring("commit ,"))
	})
})

var _ = DescribeTable("identityFrom",
	func(linkCommit, linkDate, revision, modified, wantCommit, wantDate string) {
		oldV, oldC, oldD := version, commit, date
		DeferCleanup(func() { version, commit, date = oldV, oldC, oldD })
		version, commit, date = "", linkCommit, linkDate
		var settings []debug.BuildSetting
		if revision != "" {
			settings = []debug.BuildSetting{
				{Key: "vcs.revision", Value: revision},
				{Key: "vcs.time", Value: "2026-01-02T03:04:05Z"},
				{Key: "vcs.modified", Value: modified},
			}
		}
		v, c, d := identityFrom(settings)
		Expect([]string{v, c, d}).To(Equal([]string{"dev", wantCommit, wantDate}))
	},
	Entry("cuts a long revision to 12 characters", "", "", "0123456789abcdef0123", "false", "0123456789ab", "2026-01-02T03:04:05Z"),
	Entry("keeps a short revision", "", "", "0123abc", "false", "0123abc", "2026-01-02T03:04:05Z"),
	Entry("marks a modified tree", "", "", "0123456789abcdef0123", "true", "0123456789ab-dirty", "2026-01-02T03:04:05Z"),
	Entry("trusts a link-time commit and date over a modified tree", "abc1234", "2026-12-18T10:00:00Z", "0123456789abcdef0123", "true", "abc1234", "2026-12-18T10:00:00Z"),
	Entry("says unknown without VCS settings", "", "", "", "", "unknown", "unknown"),
)

var _ = DescribeTable("fipsGuard",
	func(module string, enabled, refused bool) {
		err := fipsGuard(module, enabled)
		if !refused {
			Expect(err).NotTo(HaveOccurred())
			return
		}
		Expect(err).To(HaveOccurred())
		for _, want := range []string{"FIPS build", "GODEBUG=fips140=off", module} {
			Expect(err.Error()).To(ContainSubstring(want))
		}
	},
	func(module string, enabled, refused bool) string {
		return fmt.Sprintf("fipsGuard(%q, %t) refused=%t", module, enabled, refused)
	},
	Entry(nil, "none", false, false),
	Entry(nil, "none", true, false),
	Entry(nil, "v1.0.0-c2097c7c", true, false),
	Entry(nil, "v1.26.0", true, false),
	Entry(nil, "v1.0.0-c2097c7c", false, true),
	Entry(nil, "v1.26.0", false, true),
)

// The go command tags a GOFIPS140 build only fips140v<major>.<minor>, so
// fips140.go's constraint must name the tag of Taskfile.yml's FIPS_MODULE;
// otherwise that build lacks the fips140=on pin and the guard refuses every run.
// task go:lint builds with FIPS_MODULE too, and .golangci.yml sets its tag.
var _ = Describe("FIPS module pin", func() {
	It("matches Taskfile.yml's FIPS_MODULE", func() {
		taskfile, err := os.ReadFile("../../Taskfile.yml")
		Expect(err).NotTo(HaveOccurred())
		m := regexp.MustCompile(`(?m)^\s+FIPS_MODULE: (v(\d+)\.(\d+)\.\S+)$`).FindSubmatch(taskfile)
		Expect(m).NotTo(BeNil(), "Taskfile.yml sets no FIPS_MODULE")
		tag := "fips140v" + string(m[2]) + "." + string(m[3])
		src, err := os.ReadFile("fips140.go")
		Expect(err).NotTo(HaveOccurred())
		var expr constraint.Expr
		for _, line := range strings.Split(string(src), "\n") {
			if constraint.IsGoBuild(line) {
				expr, err = constraint.Parse(line)
				Expect(err).NotTo(HaveOccurred())
			}
		}
		Expect(expr).NotTo(BeNil(), "fips140.go has no //go:build line")
		Expect(expr.Eval(func(tg string) bool { return tg == tag })).To(BeTrue(),
			"FIPS_MODULE %s builds with tag %s, which fips140.go's constraint %q leaves out", m[1], tag, expr)
		Expect(string(src)).To(ContainSubstring("\n//go:debug fips140=on\n"), "fips140.go does not pin fips140=on")

		var lint struct {
			Run struct {
				BuildTags []string `yaml:"build-tags"`
			}
		}
		data, err := os.ReadFile("../../.golangci.yml")
		Expect(err).NotTo(HaveOccurred())
		Expect(yaml.Unmarshal(data, &lint)).To(Succeed())
		lintTags := slices.DeleteFunc(lint.Run.BuildTags, func(tg string) bool { return !strings.HasPrefix(tg, "fips140v") })
		Expect(lintTags).To(Equal([]string{tag}), "the FIPS build tag of .golangci.yml for FIPS_MODULE %s", m[1])
	})
})
