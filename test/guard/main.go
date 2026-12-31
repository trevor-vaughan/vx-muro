// Command guard fails when the repository could publish anything: a release,
// an image, a chart, a package, a transparency-log entry. It allow-lists what
// GitHub workflows may run (.github/workflows) and checks .goreleaser.yaml and
// the offline cosign signing config; it scans for publishing commands in the
// Taskfile, scripts/, local actions (.github/actions), and, under --tree,
// every Taskfile (any YAML in .taskfiles too), *.sh, cliff.toml, Venom suite
// and Venom user executor. Run it through
// scripts/check-no-publish.sh (task ci:guard). Rules, limits and backstops:
// docs/maintainer/architecture.md, "No-publish guard".
//
// Usage: guard [--workflows DIR] [--goreleaser FILE] [--taskfile FILE]
//
//	[--scripts DIR] [--actions DIR] [--tree DIR]
//
// Paths are relative to the current directory; the signing config is read at
// --tree/packaging/cosign/offline-signing-config.json. Output: one
// "file:line: rule: message" per violation; exit 1 if any, 2 on bad usage. A
// missing workflows, scripts or actions directory passes.
package main

import (
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"sort"
)

func main() {
	workflows := flag.String("workflows", ".github/workflows", "directory of GitHub workflow files")
	goreleaser := flag.String("goreleaser", ".goreleaser.yaml", "GoReleaser config file")
	taskfile := flag.String("taskfile", "Taskfile.yml", "Taskfile")
	scripts := flag.String("scripts", "scripts", "directory of shell scripts (absent is fine)")
	actions := flag.String("actions", ".github/actions", "directory of local actions (absent is fine)")
	tree := flag.String("tree", ".", "repository root: every Taskfile (any YAML in .taskfiles too), *.sh, cliff.toml, Venom suite and Venom user executor under it is scanned")
	flag.Parse()
	if flag.NArg() != 0 {
		fmt.Fprintln(os.Stderr, "guard: unexpected arguments:", flag.Args())
		os.Exit(2)
	}

	vs := CheckWorkflowDir(*workflows)
	vs = append(vs, CheckGoreleaser(*goreleaser)...)
	vs = append(vs, CheckTaskfile(*taskfile)...)
	vs = append(vs, CheckScripts(*scripts)...)
	vs = append(vs, CheckActions(*actions)...)
	vs = append(vs, CheckTree(*tree)...)
	vs = append(vs, CheckSigningConfig(filepath.Join(*tree, offlineSigningConfig))...)
	sort.SliceStable(vs, func(i, j int) bool {
		if vs[i].file != vs[j].file {
			return vs[i].file < vs[j].file
		}
		return vs[i].line < vs[j].line
	})
	// scripts/ is reachable through both --scripts and --tree.
	vs = dedupe(vs)
	for _, v := range vs {
		fmt.Println(v)
	}
	if len(vs) > 0 {
		fmt.Fprintf(os.Stderr, "guard: %d publishing construct(s) found\n", len(vs))
		os.Exit(1)
	}
	fmt.Println("ci:guard: no publishing constructs")
}
