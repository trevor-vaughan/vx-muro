package main

import (
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"

	"go.yaml.in/yaml/v3"
)

// violation is one publishing construct, reported as "file:line: rule: msg".
type violation struct {
	file string
	line int
	rule string
	msg  string
}

func (v violation) String() string {
	return fmt.Sprintf("%s:%d: %s: %s", v.file, v.line, v.rule, v.msg)
}

// offlineSigningConfig is the only signing config signing may use: it lists no
// transparency log, so signing never reaches Rekor.
const offlineSigningConfig = "packaging/cosign/offline-signing-config.json"

// megalintAction runs MegaLinter with the shared configuration.
const megalintAction = "trevor-vaughan/megalint-config"

// The design is an allow-list for what a workflow may run (actions, task
// targets, triggers, permissions) and a deny-list for what the build files
// those targets reach may contain (shell.go). The allow-list is the strong
// half: it does not depend on recognising every publishing tool.
var (
	// allowedActions maps owner/repo to the only commit it may be pinned to.
	// Adding one is a deliberate edit here and in docs/maintainer/architecture.md.
	allowedActions = map[string]string{
		"actions/checkout":        "3d3c42e5aac5ba805825da76410c181273ba90b1", // v7.0.1
		"actions/setup-go":        "d8cbb8045d7f43706b9177cceb36c1f91a6644d5", // v7.1.0
		"actions/upload-artifact": "cf430e030ddbb5b0abf93d22962f4752f3646cd9", // v7.0.2
		megalintAction:            "7ec431e73e065874b4c42965a1381f9edab98a40", // v0.7.1
	}
	// allowedTasks are the Taskfile targets a workflow step may invoke.
	allowedTasks = map[string]bool{
		"lint": true, "vuln": true, "ci:guard": true, "test": true, "check": true, "tools": true,
		"chart:lint": true, "chart:test": true, "unit:check": true, "integration": true,
		"release:check": true, "release:test": true, "release:snapshot": true, "artifacts:test": true,
		"artifacts:systemd": true,
		// The FIPS legs of test and integration, so a matrix job names each leg's
		// task literally instead of passing FIPS=1 (VAR=value is refused).
		"test:fips": true, "integration:fips": true,
		// The store's tests on the SQLite drivers behind build tags.
		"test:drivers": true,
		// The images suite 05 needs (vxmi-server, vxmi-agent), and the stack's removal.
		"integration:up": true, "integration:down": true,
		// Venom alone, for the job that needs no release tools.
		"tools:venom": true,
		// podman-compose by hash, for the jobs that run the integration stack.
		"tools:podman-compose": true,
	}
)

// CheckWorkflowDir checks every *.yml and *.yaml directly in dir (the only
// files GitHub runs). A missing dir is no violation; an unreadable one is.
func CheckWorkflowDir(dir string) []violation {
	info, err := os.Stat(dir)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return []violation{{dir, 1, "unreadable", err.Error()}}
	}
	if !info.IsDir() {
		return []violation{{dir, 1, "unreadable", "workflows path is not a directory"}}
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return []violation{{dir, 1, "unreadable", err.Error()}}
	}
	var files []string
	var vs []violation
	for _, e := range entries {
		name := e.Name()
		switch {
		case e.IsDir():
			// GitHub does not run workflows in subdirectories.
		case strings.HasSuffix(name, ".yml") || strings.HasSuffix(name, ".yaml"):
			files = append(files, filepath.Join(dir, name))
		default:
			vs = append(vs, violation{filepath.Join(dir, name), 1, "workflow-file", "only lower-case .yml/.yaml files may live here: any other name may or may not be run by GitHub"})
		}
	}
	for _, f := range files {
		vs = append(vs, CheckWorkflows(f)...)
	}
	return vs
}

// parseYAML decodes every document in file. A parse error, a non-mapping
// document or a duplicate key is a violation, so a file the guard cannot read
// exactly as its consumer does never passes.
func parseYAML(file string) ([]*yaml.Node, []violation) {
	f, err := os.Open(file)
	if err != nil {
		return nil, []violation{{file, 1, "unreadable", err.Error()}}
	}
	defer func() { _ = f.Close() }() // read-only: nothing to flush
	dec := yaml.NewDecoder(f)
	var docs []*yaml.Node
	var vs []violation
	for {
		var n yaml.Node
		err := dec.Decode(&n)
		if errors.Is(err, io.EOF) {
			return docs, vs
		}
		if err != nil {
			return nil, append(vs, violation{file, 1, "unreadable", err.Error()})
		}
		if n.Kind != yaml.DocumentNode || len(n.Content) != 1 || deref(n.Content[0]).Kind != yaml.MappingNode {
			return nil, append(vs, violation{file, 1, "unreadable", "document is not a mapping"})
		}
		if expandedSize(n.Content[0], maxExpandedNodes) > maxExpandedNodes {
			return nil, append(vs, violation{file, 1, "alias-expansion", fmt.Sprintf("YAML aliases expand to more than %d nodes", maxExpandedNodes)})
		}
		vs = append(vs, duplicateKeys(file, n.Content[0])...)
		docs = append(docs, deref(n.Content[0]))
	}
}

// maxExpandedNodes bounds a document's size with its aliases expanded. The
// checks follow aliases, so nested aliases (a "billion laughs" file) would
// otherwise make them do exponential work.
const maxExpandedNodes = 100_000

// expandedSize counts the nodes of n with aliases expanded. It stops counting
// once the count passes budget, so its own work is bounded by budget.
func expandedSize(n *yaml.Node, budget int) int {
	size := 1
	for _, ch := range deref(n).Content {
		if size > budget {
			break
		}
		size += expandedSize(ch, budget-size)
	}
	return size
}

// duplicateKeys reports repeated keys in any mapping: YAML consumers disagree
// on which one wins (first, last, error), so a guard cannot rely on either.
// It also refuses merge keys, and aliases used as keys: the checks would read
// such a key as its anchor's name, not as the string it stands for.
func duplicateKeys(file string, n *yaml.Node) []violation {
	var vs []violation
	if n.Kind == yaml.MappingNode {
		seen := map[string]bool{}
		for i := 0; i+1 < len(n.Content); i += 2 {
			k := n.Content[i]
			if k.Kind == yaml.AliasNode {
				vs = append(vs, violation{file, k.Line, "alias-key", "YAML alias *" + k.Value + " used as a mapping key; write the key out"})
			}
			if k.Value == "<<" {
				vs = append(vs, violation{file, k.Line, "merge-key", "YAML merge keys (<<) are read differently by different consumers; write the keys out"})
			}
			if seen[k.Value] {
				vs = append(vs, violation{file, k.Line, "duplicate-key", "key " + k.Value + " appears twice in one mapping"})
			}
			seen[k.Value] = true
		}
	}
	if n.Kind != yaml.AliasNode {
		for _, ch := range n.Content {
			vs = append(vs, duplicateKeys(file, ch)...)
		}
	}
	return vs
}

func deref(n *yaml.Node) *yaml.Node {
	for n != nil && n.Kind == yaml.AliasNode {
		n = n.Alias
	}
	return n
}

// get returns the key node and value for key in mapping m, or nil, nil.
func get(m *yaml.Node, key string) (k, v *yaml.Node) {
	m = deref(m)
	if m == nil || m.Kind != yaml.MappingNode {
		return nil, nil
	}
	for i := 0; i+1 < len(m.Content); i += 2 {
		if m.Content[i].Value == key {
			return m.Content[i], deref(m.Content[i+1])
		}
	}
	return nil, nil
}

// CheckWorkflows checks one workflow file against the no-publish rules.
func CheckWorkflows(file string) []violation {
	docs, vs := parseYAML(file)
	for _, root := range docs {
		c := checker{file: file}
		c.workflow(root)
		vs = append(vs, c.vs...)
	}
	return vs
}

type checker struct {
	file    string
	vs      []violation
	tooDeep bool // the depth limit is reported once per document
	// scanned holds the shell texts script has read, nesting how many it is in.
	scanned map[logicalLine]bool
	nesting int
}

// add records a violation, once.
func (c *checker) add(line int, rule, format string, args ...any) {
	if v := (violation{c.file, line, rule, fmt.Sprintf(format, args...)}); !slices.Contains(c.vs, v) {
		c.vs = append(c.vs, v)
	}
}

func (c *checker) workflow(root *yaml.Node) {
	c.onlyKeys(root, "workflow", "name", "run-name", "on", "permissions", "concurrency", "env", "jobs")
	c.env(root)
	if k, v := get(root, "concurrency"); k != nil {
		c.onlyKeys(v, "concurrency", "group", "cancel-in-progress")
	}
	if k, v := get(root, "permissions"); k == nil {
		c.add(root.Line, "missing-permissions", "no top-level permissions block: the default token may be writable (set permissions: contents: read)")
	} else {
		c.permissions(v, "write-permission", false)
	}
	if k, v := get(root, "on"); k != nil {
		c.triggers(v)
	} else {
		c.add(root.Line, "trigger-not-allowed", "no on: block")
	}
	if _, jobs := get(root, "jobs"); jobs != nil && jobs.Kind == yaml.MappingNode {
		for i := 1; i < len(jobs.Content); i += 2 {
			c.job(deref(jobs.Content[i]))
		}
	}
	c.references(root, nil)
}

// permissions accepts read-all, none, or a mapping whose every value is read
// or none. Anything else, including write-all and expressions, is a violation;
// comments allows pull-requests: write as well (megalintOnly).
func (c *checker) permissions(n *yaml.Node, rule string, comments bool) {
	switch n.Kind {
	case yaml.ScalarNode:
		if n.Value != "read-all" && n.Value != "none" {
			c.add(n.Line, rule, "permissions: %s (only read-all, none, or per-scope read/none are allowed)", n.Value)
		}
	case yaml.MappingNode:
		for i := 0; i+1 < len(n.Content); i += 2 {
			v := deref(n.Content[i+1])
			if comments && n.Content[i].Value == "pull-requests" && v.Kind == yaml.ScalarNode && v.Value == "write" {
				continue
			}
			if v.Kind != yaml.ScalarNode || (v.Value != "read" && v.Value != "none") {
				c.add(v.Line, rule, "%s: %s (only read or none is allowed)", n.Content[i].Value, v.Value)
			}
		}
	default:
		c.add(n.Line, rule, "permissions is neither a scalar nor a mapping")
	}
}

// megalintOnly reports whether a job runs the pinned MegaLinter action and
// nothing but actions. Only such a job may hold pull-requests: write, for the
// action's summary comment: no run line shares its token.
func megalintOnly(job *yaml.Node) bool {
	_, steps := get(job, "steps")
	if steps == nil || steps.Kind != yaml.SequenceNode {
		return false
	}
	found := false
	for _, s := range steps.Content {
		s = deref(s)
		if k, _ := get(s, "run"); k != nil {
			return false
		}
		if _, u := get(s, "uses"); u != nil && u.Value == megalintAction+"@"+allowedActions[megalintAction] {
			found = true
		}
	}
	return found
}

// triggers allows pull_request, push limited to branches, and workflow_dispatch
// without inputs. Everything else is refused: release, registry_package and
// create are publication events; schedule, workflow_run, repository_dispatch,
// pull_request_target and the rest have no reason to exist before a release
// is decided. A push with no branches filter also fires on tag pushes.
func (c *checker) triggers(on *yaml.Node) {
	event := func(name string, line int, cfg *yaml.Node) {
		switch name {
		case "pull_request":
		case "workflow_dispatch":
			if k, _ := get(cfg, "inputs"); k != nil {
				c.add(k.Line, "trigger-not-allowed", "workflow_dispatch inputs are caller-controlled text")
			}
		case "push":
			if k, _ := get(cfg, "tags"); k != nil {
				c.add(k.Line, "tag-trigger", "push triggers on tags")
				return
			}
			if k, _ := get(cfg, "tags-ignore"); k != nil {
				c.add(k.Line, "tag-trigger", "push with tags-ignore still fires on every tag that is not ignored; filter on branches")
				return
			}
			kb, _ := get(cfg, "branches")
			ki, _ := get(cfg, "branches-ignore")
			if kb == nil && ki == nil {
				c.add(line, "tag-trigger", "push without a branches filter also fires on tag pushes")
			}
		case "release", "registry_package":
			c.add(line, "release-trigger", "triggers on %s", name)
		case "create":
			c.add(line, "tag-trigger", "triggers on create, which fires when a tag is created")
		default:
			c.add(line, "trigger-not-allowed", "trigger %s is not allowed (pull_request, push to branches, workflow_dispatch without inputs)", name)
		}
	}
	switch on.Kind {
	case yaml.ScalarNode:
		event(on.Value, on.Line, nil)
	case yaml.SequenceNode:
		for _, e := range on.Content {
			event(deref(e).Value, e.Line, nil)
		}
	case yaml.MappingNode:
		for i := 0; i+1 < len(on.Content); i += 2 {
			event(on.Content[i].Value, on.Content[i].Line, deref(on.Content[i+1]))
		}
	}
}

// onlyKeys refuses every key of mapping n not in allowed. A workflow, job or
// step key this guard does not know (defaults, container, services,
// working-directory, ...) can change what a run line means.
func (c *checker) onlyKeys(n *yaml.Node, what string, allowed ...string) {
	n = deref(n)
	if n == nil || n.Kind != yaml.MappingNode {
		return
	}
	for i := 0; i+1 < len(n.Content); i += 2 {
		k := n.Content[i]
		if !has(allowed, k.Value) {
			c.add(k.Line, "key-not-allowed", "%s key %q is not allowed", what, k.Value)
		}
	}
}

// allowedEnv are the only environment variables a workflow may set, each with
// a literal value of the given shape. Everything else is refused, notably
// BASH_ENV, PATH, GO*, DOCKER_*, GORELEASER_*, COSIGN_*, LD_*: they change
// what `task` and the tools it starts do. Task exposes the environment as
// template variables, so even a harmless name with an expression is injection.
var allowedEnv = map[string]*regexp.Regexp{
	"MODE": regexp.MustCompile(`^(human|llm)$`),
	// Makes artifacts.sh fail, not skip, when suite 03 finds no Docker Engine.
	"VXM_REQUIRE_DOCKER": regexp.MustCompile(`^1$`),
}

// env checks a node's env mapping (workflow, job or step level).
func (c *checker) env(n *yaml.Node) {
	k, env := get(n, "env")
	if k == nil || env.Kind != yaml.MappingNode {
		if k != nil {
			c.add(k.Line, "env-not-allowed", "env is not a mapping")
		}
		return
	}
	for i := 0; i+1 < len(env.Content); i += 2 {
		name, val := env.Content[i], deref(env.Content[i+1])
		re, ok := allowedEnv[name.Value]
		switch {
		case !ok:
			c.add(name.Line, "env-not-allowed", "env %s is not allowed (allowed: %s)", name.Value, strings.Join(slices.Sorted(maps.Keys(allowedEnv)), ", "))
		case strings.Contains(val.Value, "${{"):
			// reported by references: expressions are never allowed here
		case val.Kind != yaml.ScalarNode || !re.MatchString(val.Value):
			c.add(val.Line, "env-not-allowed", "env %s value %q does not match %s", name.Value, val.Value, re)
		}
	}
}

// hostedRunner is the only runner label: a self-hosted runner brings host
// credentials and state into the job.
const hostedRunner = "ubuntu-24.04"

func (c *checker) job(job *yaml.Node) {
	c.onlyKeys(job, "job", "name", "runs-on", "permissions", "needs", "if", "timeout-minutes", "env", "steps", "secrets", "uses", "strategy")
	c.env(job)
	if k, st := get(job, "strategy"); k != nil {
		c.strategy(k, st)
	}
	line := job.Line
	k, r := get(job, "runs-on")
	if k != nil {
		line = k.Line
	}
	if k == nil || r.Kind != yaml.ScalarNode || r.Value != hostedRunner {
		c.add(line, "runs-on-not-allowed", "runs-on must be exactly %s", hostedRunner)
	}
	if k, v := get(job, "permissions"); k != nil {
		c.permissions(v, "job-write-permission", megalintOnly(job))
	}
	if k, _ := get(job, "secrets"); k != nil {
		c.add(k.Line, "secret-ref", "job passes secrets to a called workflow")
	}
	// No job may call a reusable workflow, not even one naming an allowed
	// action: it would run jobs this guard never reads.
	if k, u := get(job, "uses"); k != nil {
		c.add(k.Line, "action-not-allowed", "job uses %q: a job may not call a reusable workflow", u.Value)
	}
	if k, cond := get(job, "if"); k != nil {
		c.condition(cond)
	}
	matrix, _ := get(job, "strategy")
	if _, steps := get(job, "steps"); steps != nil && steps.Kind == yaml.SequenceNode {
		for _, s := range steps.Content {
			c.step(deref(s), matrix != nil)
		}
	}
}

// cryptoMatrix is the one matrix a job may have. It carries no value into a
// run line or an input: it only selects, through an if: on matrix.crypto,
// between two steps whose task names are literal.
var cryptoMatrix = []string{"standard", "fips"}

// strategy allows exactly strategy.matrix.crypto: [standard, fips], with
// fail-fast: false if wanted (so one leg's failure does not hide the other's
// result), and nothing else: no other matrix key, no include or exclude, no
// max-parallel, no expression (references reports those).
func (c *checker) strategy(k, st *yaml.Node) {
	c.onlyKeys(st, "strategy", "matrix", "fail-fast")
	if ff, v := get(st, "fail-fast"); ff != nil && (v.Kind != yaml.ScalarNode || v.Value != "false") {
		c.add(ff.Line, "matrix-not-allowed", "fail-fast must be exactly false")
	}
	_, matrix := get(st, "matrix")
	if matrix == nil || matrix.Kind != yaml.MappingNode {
		c.add(k.Line, "matrix-not-allowed", "strategy must be exactly matrix: {crypto: [%s]}", strings.Join(cryptoMatrix, ", "))
		return
	}
	c.onlyKeys(matrix, "matrix", "crypto")
	line := k.Line
	var got []string
	ck, crypto := get(matrix, "crypto")
	if ck != nil {
		line = ck.Line
		for _, e := range crypto.Content {
			got = append(got, deref(e).Value)
		}
	}
	if ck == nil || crypto.Kind != yaml.SequenceNode || !slices.Equal(got, cryptoMatrix) {
		c.add(line, "matrix-not-allowed", "matrix.crypto must be exactly [%s]", strings.Join(cryptoMatrix, ", "))
	}
}

// step checks one step; matrix says its job has the crypto matrix.
func (c *checker) step(s *yaml.Node, matrix bool) {
	c.onlyKeys(s, "step", "name", "id", "if", "uses", "with", "run", "shell", "env", "timeout-minutes", "continue-on-error")
	c.env(s)
	if k, cond := get(s, "if"); k != nil {
		c.condition(cond)
	}
	if _, u := get(s, "uses"); u != nil {
		c.uses(u)
		if k, w := get(s, "with"); k != nil {
			c.with(u.Value, w)
		} else if strings.HasPrefix(u.Value, "actions/upload-artifact@") {
			c.add(u.Line, "with-not-allowed", "upload-artifact needs retention-days: at most %d", maxRetentionDays)
		}
		// Without it checkout leaves the job's token in
		// .git/config for every later step.
		if repo, _, _ := strings.Cut(u.Value, "@"); repo == "actions/checkout" {
			_, w := get(s, "with")
			if k, _ := get(w, "persist-credentials"); k == nil {
				c.add(u.Line, "with-not-allowed", "actions/checkout needs persist-credentials: false")
			}
		} else if repo == megalintAction {
			// Unset, the image is a moving :latest tag and the scope is the
			// changed files, which skips every repository scanner.
			_, w := get(s, "with")
			for _, name := range []string{"megalinter-image", "validate-all-codebase"} {
				if k, _ := get(w, name); k == nil {
					c.add(u.Line, "with-not-allowed", "%s needs %s", megalintAction, name)
				}
			}
		}
	}
	if k, sh := get(s, "shell"); k != nil && sh.Value != "bash" && sh.Value != "sh" {
		c.add(k.Line, "run-not-allowed", "shell: %s (only bash or sh)", sh.Value)
	}
	if _, r := get(s, "run"); r != nil {
		c.run(r, stepLeg(s), matrix)
	}
}

// maxRetentionDays bounds how long a run's artifacts stay downloadable.
const maxRetentionDays = 7

// withInputs allow-lists the inputs of each allowed action, with the shape of
// the literal value allowed. Left out on purpose: checkout's repository, ref,
// submodules, token and ssh-key (they check out a tree this guard never read)
// and setup-go's download URL (it swaps the toolchain every task runs), and
// MegaLinter's verify (skips the image's attestation checks) and
// extra-env-vars.
var withInputs = map[string]map[string]*regexp.Regexp{
	"actions/checkout": {
		"fetch-depth":         regexp.MustCompile(`^[0-9]+$`),
		"persist-credentials": regexp.MustCompile(`^false$`),
	},
	"actions/setup-go": {
		"go-version-file": regexp.MustCompile(`^go\.mod$`),
		"cache":           regexp.MustCompile(`^(true|false)$`),
	},
	"actions/upload-artifact": {
		"name":              regexp.MustCompile(`^[A-Za-z0-9_.-]+$`),
		"path":              regexp.MustCompile(`^([A-Za-z0-9_*.-][A-Za-z0-9_/*.-]*)(\n[A-Za-z0-9_*.-][A-Za-z0-9_/*.-]*)*\n?$`),
		"if-no-files-found": regexp.MustCompile(`^(warn|error|ignore)$`),
		"retention-days":    regexp.MustCompile(`^[1-7]$`),
		// Every path under .test-output/ is hidden to upload-artifact; with it
		// set, hiddenUploadOK narrows the paths to a literal list.
		"include-hidden-files": regexp.MustCompile(`^true$`),
	},
	megalintAction: {
		"validate-all-codebase": regexp.MustCompile(`^true$`),
		"github-comment":        regexp.MustCompile(`^true$`),
		"megalinter-image":      regexp.MustCompile(`^ghcr\.io/trevor-vaughan/megalinter-custom-flavor:0\.7\.1-ml10\.2\.0@sha256:8dbf3030fd838d6654487f81329911112c8f1c44b69641f4cb72654c2194e225$`),
	},
}

// hiddenUploadPaths are the only paths under .test-output/ an upload that
// includes hidden files may name, each exactly: the public key (never the
// directory that held the private one or suite 03's test PKI) and the result
// directories the workflows upload. dist/ paths are literal, no globs.
var (
	hiddenUploadPaths = []string{
		".test-output/release/cosign.pub", ".test-output/integration",
		".test-output/artifacts/venom", ".test-output/systemd/venom",
	}
	distUploadPath = regexp.MustCompile(`^dist/[A-Za-z0-9_./-]*$`)
)

// hiddenUploadOK reports whether every line of an upload path is allowed.
func hiddenUploadOK(path string) bool {
	lines := strings.Fields(path)
	for _, l := range lines {
		if !has(hiddenUploadPaths, l) && !distUploadPath.MatchString(l) {
			return false
		}
	}
	return len(lines) > 0
}

// pathValue is the literal value of the with: path input ("" if absent).
func pathValue(w *yaml.Node) string {
	if _, v := get(w, "path"); v != nil {
		return v.Value
	}
	return ""
}

// with checks an allowed action's inputs against withInputs. upload-artifact
// must also set retention-days (the default is 90 days).
func (c *checker) with(uses string, w *yaml.Node) {
	repo, _, _ := strings.Cut(uses, "@")
	allowed := withInputs[repo]
	if w.Kind != yaml.MappingNode {
		c.add(w.Line, "with-not-allowed", "with is not a mapping")
		return
	}
	for i := 0; i+1 < len(w.Content); i += 2 {
		name, val := w.Content[i], deref(w.Content[i+1])
		re, ok := allowed[name.Value]
		switch {
		case !ok:
			c.add(name.Line, "with-not-allowed", "%s input %q is not allowed", repo, name.Value)
		case strings.Contains(val.Value, "${{"):
			// reported by references
		case val.Kind != yaml.ScalarNode || !re.MatchString(val.Value) || strings.Contains(val.Value, ".."):
			c.add(val.Line, "with-not-allowed", "%s input %s value %q does not match %s", repo, name.Value, val.Value, re)
		}
	}
	if k, v := get(w, "include-hidden-files"); k != nil && !hiddenUploadOK(pathValue(w)) {
		c.add(v.Line, "with-not-allowed", "include-hidden-files uploads only literal paths under dist/ and the listed .test-output/ paths")
	}
	if repo == "actions/upload-artifact" {
		if k, _ := get(w, "retention-days"); k == nil {
			c.add(w.Line, "with-not-allowed", "upload-artifact needs retention-days: at most %d", maxRetentionDays)
		}
	}
}

// conditionTokens are the only names an if: expression may use.
var (
	conditionTokens = []string{"github.event_name", "github.ref", "github.ref_name", "matrix.crypto", "success", "failure", "always", "cancelled", "true", "false"}
	stringLiteral   = regexp.MustCompile(`'[^']*'`)
	identifier      = regexp.MustCompile(`[A-Za-z_][A-Za-z0-9_.-]*`)
)

// legCondition is the only form of if: that names the matrix value, and its
// submatch is the leg. No negation, no ||, no second operand.
var legCondition = regexp.MustCompile(`^(?:failure\(\)\s*&&\s*)?matrix\.crypto == '(standard|fips)'$`)

// stepLeg returns the crypto leg a step's if: selects, or "" for none.
func stepLeg(s *yaml.Node) string {
	_, cond := get(s, "if")
	if cond == nil {
		return ""
	}
	expr := strings.TrimSpace(cond.Value)
	expr = strings.TrimSpace(strings.TrimSuffix(strings.TrimPrefix(expr, "${{"), "}}"))
	if m := legCondition.FindStringSubmatch(expr); m != nil {
		return m[1]
	}
	return ""
}

// condition allows if: expressions over the event name and ref, the crypto
// matrix value, and the status functions. Contexts such as inputs, secrets,
// vars and the event payload are attacker- or maintainer-controlled text.
func (c *checker) condition(n *yaml.Node) {
	expr := strings.TrimSpace(n.Value)
	expr = strings.TrimSpace(strings.TrimSuffix(strings.TrimPrefix(expr, "${{"), "}}"))
	if strings.Contains(expr, "matrix.crypto") && !legCondition.MatchString(expr) {
		c.add(n.Line, "expression-not-allowed", "if: may use matrix.crypto only as [failure() && ]matrix.crypto == 'standard' or 'fips', so the leg a step belongs to is unambiguous")
		return
	}
	for _, id := range identifier.FindAllString(stringLiteral.ReplaceAllString(expr, "''"), -1) {
		if !has(conditionTokens, id) {
			c.add(n.Line, "expression-not-allowed", "if: uses %q; only %s are allowed", id, strings.Join(conditionTokens, ", "))
			return
		}
	}
}

var (
	// sha40 is a full commit id: a tag or branch can move, a commit cannot.
	sha40 = regexp.MustCompile(`^[0-9a-f]{40}$`)
	// runForbidden are characters that chain, substitute, redirect, quote or
	// expand; an allowed run line needs none of them.
	runForbidden = "&|;$`()<>{}\\\"'*?!~#"
)

// taskInstall is the one `go install` a workflow may run: Task, pinned.
const taskInstall = "github.com/go-task/task/v3/cmd/task@v3.55.0"

// systemdRunLine is the one line that runs a task as root with an
// environment: suite 05 needs root, VXM_SYSTEMD_TEST=1 and the caller's PATH
// (sudo's secure_path overrides a preserved PATH and would hide task and the
// Go tools, hence env PATH=). Only the task variables are preserved, not the
// whole environment. It is matched whole, so no other variable, command or
// target rides along.
const systemdRunLine = `sudo --preserve-env=MODE,VARIANTS env "PATH=$PATH" VXM_SYSTEMD_TEST=1 task artifacts:systemd`

// uses allows exactly the pinned actions in allowedActions. Anything else,
// including local actions, reusable workflows and docker://, is refused: it
// would run code this guard never reads.
func (c *checker) uses(n *yaml.Node) {
	repo, ref, _ := strings.Cut(n.Value, "@")
	if want, ok := allowedActions[repo]; !ok || ref != want || !sha40.MatchString(ref) {
		c.add(n.Line, "action-not-allowed", "uses %q: only %s, pinned to the listed commit", n.Value, allowedList())
	}
}

func allowedList() string {
	var s []string
	for repo := range allowedActions {
		s = append(s, repo)
	}
	slices.Sort(s)
	return strings.Join(s, ", ")
}

// run allows only: [sudo] task TARGET..., systemdRunLine, and the pinned `go
// install` of Task. One command per line, no chaining, quoting, expansion,
// interpolation or VAR=value (Task lets a CLI variable override any Taskfile
// variable, including tool versions and TOOLS_BIN). Comments are stripped first.
func (c *checker) run(n *yaml.Node, leg string, matrix bool) {
	if n.Kind != yaml.ScalarNode {
		c.add(n.Line, "run-not-allowed", "run is not a string")
		return
	}
	lines, _, _ := logicalLines(n.Value, firstLine(n), asWritten, false)
	for _, l := range lines {
		if strings.TrimSpace(l.text) == "" {
			continue
		}
		err := allowedRunLine(l.text)
		if err == "" && (leg != "" || matrix) {
			err = legRunLine(l.text, leg)
		}
		if err != "" {
			c.add(l.line, "run-not-allowed", "%s: %q", err, strings.TrimSpace(l.text))
		}
	}
}

// cryptoTasks build and test one crypto variant. In a matrix job a step that
// runs one must select its leg, or both legs would run the same variant.
var cryptoTasks = []string{"test", "test:fips", "integration", "integration:fips"}

// legRunLine ties a step of a matrix job to its leg's tasks: every target of
// a fips step ends in :fips, and none of a standard step does, so a leg can
// never run the other build's tests; a step with no leg (leg "") may run no
// cryptoTasks target.
func legRunLine(line, leg string) string {
	toks := strings.Fields(line)
	if toks[0] == "sudo" {
		toks = toks[1:]
	}
	if leg == "" {
		for _, t := range toks[1:] {
			if toks[0] == "task" && has(cryptoTasks, t) {
				return fmt.Sprintf("task target %q builds one crypto variant: in a matrix job its step needs if: matrix.crypto == 'standard' or 'fips'", t)
			}
		}
		return ""
	}
	if toks[0] != "task" {
		return fmt.Sprintf("a step for the %s leg may run only task targets", leg)
	}
	for _, t := range toks[1:] {
		if strings.HasSuffix(t, ":fips") != (leg == "fips") {
			return fmt.Sprintf("task target %q does not belong to the %s leg (fips targets end in :fips, standard ones do not)", t, leg)
		}
	}
	return ""
}

func allowedRunLine(line string) string {
	if strings.TrimSpace(line) == systemdRunLine {
		return ""
	}
	if i := strings.IndexAny(line, runForbidden); i >= 0 {
		return fmt.Sprintf("character %q is not allowed in a run line", line[i])
	}
	toks := strings.Fields(line)
	if toks[0] == "sudo" {
		toks = toks[1:]
	}
	switch {
	case len(toks) >= 2 && toks[0] == "task":
		for _, t := range toks[1:] {
			if !allowedTasks[t] {
				return fmt.Sprintf("task argument %q is not an allowed target", t)
			}
		}
		return ""
	case len(toks) == 3 && toks[0] == "go" && toks[1] == "install" && toks[2] == taskInstall:
		return ""
	}
	return "command is not task TARGET or the pinned go install of Task"
}

// firstLine is the file line on which the content of scalar n starts. Block
// scalars start on the line after their indicator.
func firstLine(n *yaml.Node) int {
	if n.Style&(yaml.LiteralStyle|yaml.FoldedStyle) != 0 {
		return n.Line + 1
	}
	return n.Line
}

// An expression is ${{ ... }}.
var (
	expression = regexp.MustCompile(`(?s)\$\{\{(.*?)\}\}`)
	contextRef = regexp.MustCompile(`(?i)\b(secrets|vars)\b`)
	// concurrencyExpr are the expressions the workflow's concurrency group may use.
	concurrencyExpr = regexp.MustCompile(`^\s*github\.(workflow|ref)\s*$`)
)

// A references path holds "." plus the key for a mapping value, and these for
// the other two steps. Neither starts with ".", so no key can imitate them.
const (
	itemStep = "[]" // a sequence item
	keyStep  = "?"  // a mapping key
)

// maxDepth bounds how far references descends.
const maxDepth = 64

// references flags expressions in every key and value. Outside the two if:
// positions condition checks and the workflow's concurrency group, no
// expression is allowed: env, with and run values would carry
// workflow-triggering text into task variables. Any mention of the secrets or
// vars contexts, even bare (${{ secrets }}), is reported by name.
//
// path leads from the document root to n. The exceptions go by path, not by
// node, so a value shared through an alias is judged again everywhere it is
// used.
func (c *checker) references(n *yaml.Node, path []string) {
	n = deref(n)
	if n == nil {
		return
	}
	if len(path) > maxDepth {
		if !c.tooDeep {
			c.tooDeep = true
			c.add(n.Line, "unreadable", "nested more than %d levels deep, too deep to check for expressions", maxDepth)
		}
		return
	}
	switch n.Kind {
	case yaml.MappingNode:
		for i := 0; i+1 < len(n.Content); i += 2 {
			c.references(n.Content[i], append(path, keyStep))
			c.references(n.Content[i+1], append(path, "."+n.Content[i].Value))
		}
	case yaml.SequenceNode:
		for _, ch := range n.Content {
			c.references(ch, append(path, itemStep))
		}
	case yaml.ScalarNode:
		// jobs.<id>.if and jobs.<id>.steps[].if. condition reads only a
		// scalar; anything else there is walked like any other value.
		if len(path) >= 3 && path[0] == ".jobs" && strings.HasPrefix(path[1], ".") &&
			(slices.Equal(path[2:], []string{".if"}) || slices.Equal(path[2:], []string{".steps", itemStep, ".if"})) {
			return
		}
		// A string concurrency: is the group.
		group := slices.Equal(path, []string{".concurrency"}) || slices.Equal(path, []string{".concurrency", ".group"})
		for _, e := range expression.FindAllStringSubmatchIndex(n.Value, -1) {
			body := n.Value[e[2]:e[3]]
			line := firstLine(n) + strings.Count(n.Value[:e[0]], "\n")
			switch m := contextRef.FindString(body); {
			case strings.EqualFold(m, "vars"):
				c.add(line, "vars-ref", "references configuration variables: ${{%s}}", body)
			case m != "":
				c.add(line, "secret-ref", "references the secrets context: ${{%s}}", body)
			case group && concurrencyExpr.MatchString(body):
			default:
				c.add(line, "expression-not-allowed", "expression ${{%s}} is not allowed here (only in if:)", body)
			}
		}
	}
}
