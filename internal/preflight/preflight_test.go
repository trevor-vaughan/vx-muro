package preflight

import (
	"bytes"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

func write(root, rel, body string) {
	GinkgoHelper()
	p := filepath.Join(root, rel)
	Expect(os.MkdirAll(filepath.Dir(p), 0o755)).To(Succeed())
	Expect(os.WriteFile(p, []byte(body), 0o644)).To(Succeed())
}

var _ = Describe("ScanWarn", func() {
	It("finds calls", func() {
		root := GinkgoT().TempDir()
		write(root, "a/manifests/x.pp", "$n = puppetdb_query(['from','nodes'])\n$m = query_nodes ('a')\n")
		write(root, "a/templates/t.epp", "ok\n<%= query_facts('a', ['b']) %>\n")
		write(root, "a/templates/t.erb", "x\ny\n<%= scope.call_function('query_resources', [1]) %>\n")
		write(root, "a/lib/puppet/f.rb", "x = call_function(\"puppetdb_query\", q)\n")
		write(root, "a/files/not_lib.rb", "puppetdb_query(1)\n")
		write(root, "a/manifests/ok.pp", "my_query_nodes('a')\nquery_nodes_x(1)\nputs puppetdb_query\n")
		got, _, err := ScanWarn(root, io.Discard)
		Expect(err).NotTo(HaveOccurred())
		p := func(rel string) string { return filepath.Join(root, rel) }
		Expect(got).To(Equal([]Finding{
			{p("a/lib/puppet/f.rb"), 1, "puppetdb_query"},
			{p("a/manifests/x.pp"), 1, "puppetdb_query"},
			{p("a/manifests/x.pp"), 2, "query_nodes"},
			{p("a/templates/t.epp"), 2, "query_facts"},
			{p("a/templates/t.erb"), 3, "query_resources"},
		}))
	})

	It("counts only the files it read", func() {
		root, outside := GinkgoT().TempDir(), GinkgoT().TempDir()
		write(outside, "o.pp", "x\n")
		write(root, "m/manifests/a.pp", "query_nodes('a')\n")
		write(root, "m/templates/b.epp", "x\n")
		write(root, "m/templates/c.erb", "x\n")
		write(root, "m/lib/d.rb", "x\n")
		write(root, "m/files/not_scanned.rb", "x\n")
		write(root, "m/README.md", "x\n")
		write(root, "m/manifests/big.pp", strings.Repeat("#", maxFileSize+1))
		Expect(os.Symlink(filepath.Join(outside, "o.pp"), filepath.Join(root, "m/manifests/link.pp"))).To(Succeed())
		_, scanned, err := ScanWarn(root, io.Discard)
		Expect(err).NotTo(HaveOccurred())
		Expect(scanned).To(Equal(4))
	})

	It("reports nothing for a clean tree", func() {
		root := GinkgoT().TempDir()
		write(root, "m/manifests/init.pp", "class m { notify { 'x': } }\n")
		got, _, err := ScanWarn(root, io.Discard)
		Expect(err).NotTo(HaveOccurred())
		Expect(got).To(BeEmpty())
	})

	It("ignores comments", func() {
		root := GinkgoT().TempDir()
		write(root, "m/manifests/c.pp", "  # puppetdb_query(['x'])\n$a = 1\n")
		write(root, "m/lib/c.rb", "# query_facts('x')\n")
		got, _, err := ScanWarn(root, io.Discard)
		Expect(err).NotTo(HaveOccurred())
		Expect(got).To(BeEmpty())
	})

	It("scans a Ruby line starting with #{, which is interpolation", func() {
		root := GinkgoT().TempDir()
		write(root, "m/lib/f.rb", strings.Join([]string{
			"x = <<~Q",
			"  #{puppetdb_query(q)}",
			"Q",
			"# {query_nodes(1)}",
			"#query_facts(1)",
			"",
		}, "\n"))
		// Puppet has no such interpolation: there it is a comment.
		write(root, "m/manifests/c.pp", "#{puppetdb_query(q)}\n")
		got, _, err := ScanWarn(root, io.Discard)
		Expect(err).NotTo(HaveOccurred())
		Expect(got).To(Equal([]Finding{{filepath.Join(root, "m/lib/f.rb"), 2, "puppetdb_query"}}))
	})

	It("finds the old function_<name> call form in Ruby, once per call", func() {
		root := GinkgoT().TempDir()
		write(root, "m/templates/t.erb", strings.Join([]string{
			"<%= scope.function_query_nodes(['a']) %>",
			"<%= scope.function_query_facts [['a'], ['b']] %>",
			"<% function_puppetdb_query([q]) %>",
			"<%= scope.function_query_resources(x) + scope.function_query_nodes(y) %>",
			"<% my_function_query_nodes(1); function_query_nodes_x(1) %>",
			"",
		}, "\n"))
		write(root, "m/lib/puppet/parser/functions/f.rb", strings.Join([]string{
			"  # function_query_nodes([q])",
			"  function_query_nodes [q]",
			"  send(:function_query_facts, [q])",
			"",
		}, "\n"))
		// Puppet code has no such form.
		write(root, "m/manifests/x.pp", "function_query_nodes('a')\n")
		write(root, "m/templates/t.epp", "<% function_query_nodes('a') %>\n")
		got, _, err := ScanWarn(root, io.Discard)
		Expect(err).NotTo(HaveOccurred())
		rb := filepath.Join(root, "m/lib/puppet/parser/functions/f.rb")
		erb := filepath.Join(root, "m/templates/t.erb")
		Expect(got).To(Equal([]Finding{
			{rb, 2, "query_nodes"},
			{rb, 3, "query_facts"},
			{erb, 1, "query_nodes"},
			{erb, 2, "query_facts"},
			{erb, 3, "puppetdb_query"},
			{erb, 4, "query_resources"},
			{erb, 4, "query_nodes"},
		}))
	})

	// lines are those a call is reported on, in a .pp file.
	DescribeTable("skips /* */ comments in manifests",
		func(body string, lines ...int) {
			root := GinkgoT().TempDir()
			write(root, "x.pp", body)
			got, _, err := ScanWarn(root, io.Discard)
			Expect(err).NotTo(HaveOccurred())
			var reported []int
			for _, f := range got {
				reported = append(reported, f.Line)
			}
			Expect(fmt.Sprint(reported)).To(Equal(fmt.Sprint(lines)))
		},
		Entry("on one line", "/* query_nodes('a') */\n"),
		Entry("over several lines", "  /*\n   * query_nodes('a')\n   # query_facts('a')\n  */\n"),
		Entry("then a call on a later line", "/* query_nodes('a') */\nquery_nodes('b')\n", 2),
		Entry("then a call after the end of a one-line comment", "/* query_nodes('a') */ query_nodes('b')\n", 1),
		Entry("then a call after the end of a long comment", "/*\nquery_nodes('a')\n*/ query_nodes('b')\n", 3),
		Entry("closed on a line starting with #", "/*\n# */ query_nodes('b')\n", 2),
		Entry("not nesting", "/*\n/* a */\nquery_nodes('b')\n", 3),
		Entry("never closed", "/*\nquery_nodes('a')\n# query_nodes('c')\n\nquery_nodes('b')\n", 2, 5),
		Entry("never closed, on the call's line", "/* query_nodes('a')\n", 1),
		Entry("not closed by the * that opens it", "/*/\nquery_nodes('a')\n", 2),
		Entry("closed, then one never closed", "/*\nquery_nodes('a')\n*/\n/*\nquery_nodes('b')\n", 5),
		Entry("not opened by a glob in a string", "file { 'puppet:///x/*': }\nquery_nodes('a')\n$c = '*/5'\n", 2),
		Entry("not opened after code", "$a = 1 /*\nquery_nodes('a')\n*/\n", 2),
		Entry("not opened inside a # comment", "# /*\nquery_nodes('a')\n# */\n", 2),
	)

	It("scans /* */ text outside manifests", func() {
		root := GinkgoT().TempDir()
		write(root, "m/templates/t.epp", "/*\n<%= query_nodes('a') %>\n*/\n")
		write(root, "m/templates/t.erb", "/*\n<%= scope.function_query_nodes(['a']) %>\n*/\n")
		write(root, "m/lib/f.rb", "/*\nquery_nodes(1)\n*/\n")
		got, _, err := ScanWarn(root, io.Discard)
		Expect(err).NotTo(HaveOccurred())
		Expect(got).To(HaveLen(3))
	})

	It("skips symlinks with a warning", func() {
		root, outside := GinkgoT().TempDir(), GinkgoT().TempDir()
		write(outside, "o.pp", "puppetdb_query(1)\n")
		write(outside, "d/o.pp", "puppetdb_query(1)\n")
		Expect(os.Symlink(outside, filepath.Join(root, "dir"))).To(Succeed())
		Expect(os.Symlink(filepath.Join(outside, "o.pp"), filepath.Join(root, "file.pp"))).To(Succeed())
		var warn bytes.Buffer
		got, _, err := ScanWarn(root, &warn)
		Expect(err).NotTo(HaveOccurred())
		Expect(got).To(BeEmpty())
		for _, name := range []string{"dir", "file.pp"} {
			Expect(warn.String()).To(ContainSubstring(filepath.Join(root, name)), "no warning naming skipped symlink %s", name)
		}
	})

	It("follows a symlinked root", func() {
		real := GinkgoT().TempDir()
		write(real, "m/manifests/x.pp", "$n = puppetdb_query(['from','nodes'])\n")
		link := filepath.Join(GinkgoT().TempDir(), "code")
		Expect(os.Symlink(real, link)).To(Succeed())
		got, _, err := ScanWarn(link, io.Discard)
		Expect(err).NotTo(HaveOccurred())
		Expect(got).To(HaveLen(1), "want the call under the symlinked root")
		Expect(got[0].Function).To(Equal("puppetdb_query"))
		Expect(got[0].Line).To(Equal(1))
	})

	It("finds method calls", func() {
		root := GinkgoT().TempDir()
		write(root, "m/manifests/x.pp", strings.Join([]string{
			"$r = $q.puppetdb_query",
			"$s = $q.puppetdb_query()",
			"$t = ['a'].query_nodes('b')",
			"$q.query_facts |$f| { notice($f) }",
			"$u = $x.query_resources_x",
			"",
		}, "\n"))
		write(root, "m/templates/t.epp", "<%= $q.query_nodes %>\n")
		got, _, err := ScanWarn(root, io.Discard)
		Expect(err).NotTo(HaveOccurred())
		p := func(rel string) string { return filepath.Join(root, rel) }
		Expect(got).To(Equal([]Finding{
			{p("m/manifests/x.pp"), 1, "puppetdb_query"},
			{p("m/manifests/x.pp"), 2, "puppetdb_query"},
			{p("m/manifests/x.pp"), 3, "query_nodes"},
			{p("m/manifests/x.pp"), 4, "query_facts"},
			{p("m/templates/t.epp"), 1, "query_nodes"},
		}))
	})

	It("skips a huge file with a warning", func() {
		root := GinkgoT().TempDir()
		write(root, "big.pp", "puppetdb_query(1)\n"+strings.Repeat("#"+strings.Repeat("x", 1023)+"\n", 10<<10))
		var warn bytes.Buffer
		got, _, err := ScanWarn(root, &warn)
		Expect(err).NotTo(HaveOccurred())
		Expect(got).To(BeEmpty())
		Expect(warn.String()).To(ContainSubstring("big.pp"), "no warning naming file")
	})

	DescribeTable("errors on a root that is not a directory, naming it",
		func(arg func(file string) string) {
			root := GinkgoT().TempDir()
			write(root, "x.pp", "query_nodes('a')\n")
			path := arg(filepath.Join(root, "x.pp"))
			_, _, err := ScanWarn(path, io.Discard)
			Expect(err).To(MatchError(path + " is not a directory"))
		},
		Entry("a file", func(file string) string { return file }),
		Entry("a symlink to a file", func(file string) string {
			link := filepath.Join(GinkgoT().TempDir(), "code")
			Expect(os.Symlink(file, link)).To(Succeed())
			return link
		}),
	)

	It("errors on a missing root", func() {
		_, _, err := ScanWarn(filepath.Join(GinkgoT().TempDir(), "nope"), io.Discard)
		Expect(err).To(HaveOccurred())
	})

	// A clean result gates a migration, so nothing may go unscanned in silence.
	DescribeTable("errors on what it cannot read, naming it",
		func(rel string) {
			if os.Geteuid() == 0 {
				Skip("root reads whatever the mode")
			}
			root := GinkgoT().TempDir()
			write(root, "m/manifests/x.pp", "$n = query_nodes('a')\n")
			path := filepath.Join(root, rel)
			info, err := os.Stat(path)
			Expect(err).NotTo(HaveOccurred())
			Expect(os.Chmod(path, 0)).To(Succeed())
			DeferCleanup(os.Chmod, path, info.Mode().Perm())
			_, _, err = ScanWarn(root, io.Discard)
			Expect(err).To(MatchError(And(ContainSubstring(path), MatchRegexp("permission denied"))))
		},
		Entry("a manifest", "m/manifests/x.pp"),
		Entry("a directory", "m/manifests"),
	)

	It("warns about Ruby files outside lib", func() {
		root := GinkgoT().TempDir()
		write(root, "a/files/one.rb", "puppetdb_query(1)\n")
		write(root, "a/spec/two.rb", "x\n")
		write(root, "a/lib/ok.rb", "x\n")
		write(root, "a/mylib/three.rb", "x\n")
		var warn bytes.Buffer
		_, _, err := ScanWarn(root, &warn)
		Expect(err).NotTo(HaveOccurred())
		Expect(warn.String()).To(Equal("skipped 3 .rb files outside a lib/ directory (Puppet loads Ruby functions only from lib/)\n"))
	})

	It("does not warn when all Ruby files are under lib", func() {
		root := GinkgoT().TempDir()
		write(root, "a/lib/ok.rb", "x\n")
		var warn bytes.Buffer
		_, _, err := ScanWarn(root, &warn)
		Expect(err).NotTo(HaveOccurred())
		Expect(warn.Len()).To(BeZero(), "unexpected warning %q", warn.String())
	})
})
