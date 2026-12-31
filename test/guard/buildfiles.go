package main

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"

	"go.yaml.in/yaml/v3"
)

// proseKeys are the fields of a task whose values are prose, not commands.
var proseKeys = map[string]bool{"desc": true, "summary": true, "prompt": true, "label": true}

// CheckTaskfile scans every command in the Taskfile (cmd, cmds, vars sh,
// status, preconditions, ...) for publishing commands, whether or not a
// workflow can reach the task: a task someone can run is a task that can
// publish. Included Taskfiles are scanned the same way, recursively, once
// each; an include the guard cannot resolve statically to a file inside the
// directory of file is refused (taskfile-includes) rather than skipped.
func CheckTaskfile(file string) []violation {
	root, err := filepath.EvalSymlinks(filepath.Dir(file))
	if err != nil {
		return []violation{{file, 1, "unreadable", err.Error()}}
	}
	real, err := filepath.EvalSymlinks(file)
	if err != nil {
		return []violation{{file, 1, "unreadable", err.Error()}}
	}
	return scanTaskfile(file, root, map[string]bool{scanKey(file, real): true})
}

// scanKey identifies one way Task can load a Taskfile. Task resolves a file's
// includes relative to the directory of the path it was reached by, not of
// the symlink-free file, so one physical file reached through two directories
// can include different files: the key is the pair.
func scanKey(file, real string) string {
	return real + "\x00" + filepath.Dir(filepath.Clean(file))
}

// maxIncludeContexts bounds the distinct (file, directory) pairs scanned, so a
// symlink loop (each lap a longer path) cannot make the scan endless.
const maxIncludeContexts = 1000

// scanTaskfile scans file and the Taskfiles it includes. root is the resolved
// directory no include may leave; seen holds the scanKeys already scanned.
func scanTaskfile(file, root string, seen map[string]bool) []violation {
	docs, vs := parseYAML(file)
	if len(docs) == 0 {
		return vs
	}
	if len(docs) > 1 {
		return append(vs, violation{file, docs[1].Line, "unreadable", "want exactly one YAML document"})
	}
	c := checker{file: file}
	c.taskfileEnv(docs[0])
	for i := 0; i+1 < len(docs[0].Content); i += 2 {
		k, v := docs[0].Content[i], deref(docs[0].Content[i+1])
		if k.Value != "tasks" || v.Kind != yaml.MappingNode {
			c.scanValues(v)
			continue
		}
		for j := 1; j < len(v.Content); j += 2 {
			c.scanTask(v.Content[j])
		}
	}
	if k, v := get(docs[0], "includes"); k != nil {
		if v.Kind != yaml.MappingNode {
			c.add(k.Line, "taskfile-includes", "includes must be a mapping of name to Taskfile")
		}
		for i := 0; v.Kind == yaml.MappingNode && i+1 < len(v.Content); i += 2 {
			vs = append(vs, c.followInclude(root, v.Content[i+1], seen)...)
		}
	}
	return append(vs, c.vs...)
}

// includePath is the only spelling of an include path the guard resolves
// statically. Task passes the path through shell expansion ($VAR, ~, globs,
// quoting) and templating ({{ }}) before loading it, and treats URLs, git
// remotes and "-" (stdin) as non-files; a path of plain characters is none of
// those.
var includePath = regexp.MustCompile(`^[A-Za-z0-9_.][A-Za-z0-9._/-]*$`)

// followInclude resolves one includes: entry (a path, or a mapping whose
// taskfile: is the path; dir:, optional: and the rest do not change which file
// is loaded) and returns the violations of the Taskfile it names. Problems
// with the entry itself are added to c.
func (c *checker) followInclude(root string, entry *yaml.Node, seen map[string]bool) []violation {
	entry = deref(entry)
	path := entry
	if entry.Kind == yaml.MappingNode {
		_, path = get(entry, "taskfile")
	}
	if path == nil || path.Kind != yaml.ScalarNode || !includePath.MatchString(path.Value) {
		c.add(entry.Line, "taskfile-includes", "include path must be a plain relative path (no URL, absolute path, template, variable, ~ or glob): the guard cannot resolve it statically")
		return nil
	}
	target := filepath.Join(filepath.Dir(c.file), path.Value)
	target, real, err := resolveTaskfile(target)
	if err != nil {
		c.add(path.Line, "taskfile-includes", "include %s not loadable: %v", path.Value, err)
		return nil
	}
	if rel, err := filepath.Rel(root, real); err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		c.add(path.Line, "taskfile-includes", "include %s resolves outside the repository", path.Value)
		return nil
	}
	key := scanKey(target, real)
	if seen[key] {
		return nil
	}
	if len(seen) >= maxIncludeContexts {
		c.add(path.Line, "taskfile-includes", "include %s: more than %d distinct include contexts (symlink loop?)", path.Value, maxIncludeContexts)
		return nil
	}
	seen[key] = true
	return scanTaskfile(target, root, seen)
}

// defaultTaskfileNames are the names Task loads by default, in the order it
// tries them inside an included directory (taskfile.DefaultTaskfiles at
// taskChecked).
var defaultTaskfileNames = []string{
	"Taskfile.yml", "taskfile.yml", "Taskfile.yaml", "taskfile.yaml",
	"Taskfile.dist.yml", "taskfile.dist.yml", "Taskfile.dist.yaml", "taskfile.dist.yaml",
}

// taskChecked is the Task release defaultTaskfileNames was checked against.
const taskChecked = "v3.55.0"

// resolveTaskfile returns the file Task would load for path (path itself, or
// for a directory its first default-named Taskfile) and its symlink-free path.
func resolveTaskfile(path string) (file, real string, err error) {
	fi, err := os.Stat(path)
	if err != nil {
		return "", "", err
	}
	if fi.IsDir() {
		dir := path
		path = ""
		for _, name := range defaultTaskfileNames {
			if _, err := os.Stat(filepath.Join(dir, name)); err == nil {
				path = filepath.Join(dir, name)
				break
			}
		}
		if path == "" {
			return "", "", errors.New("directory holds no default Taskfile")
		}
	}
	real, err = filepath.EvalSymlinks(path)
	if err != nil {
		return "", "", err
	}
	if fi, err := os.Stat(real); err != nil || !fi.Mode().IsRegular() {
		return "", "", errors.New("not a regular file")
	}
	return path, real, nil
}

// riskyEnv are variables that change what a command resolves or runs. A
// Taskfile has no reason to set them; defence in depth only, since a script
// can export anything.
var riskyEnv = regexp.MustCompile(`^(BASH_ENV|ENV|PATH|LD_.*|GOFLAGS|GOPROXY|GOSUMDB|GONOSUMDB|GONOSUMCHECK|GOPRIVATE|GONOPROXY|GOINSECURE|GOTOOLCHAIN|GOBIN|GOROOT|GOEXPERIMENT|DOCKER_.*|CONTAINER.*|GORELEASER_.*|COSIGN_.*|SIGSTORE_.*|REKOR_.*)$`)

// taskfileEnv refuses dotenv files (their contents would go unscanned) and
// risky variable names in env: at any level.
func (c *checker) taskfileEnv(n *yaml.Node) {
	n = deref(n)
	switch n.Kind {
	case yaml.SequenceNode:
		for _, e := range n.Content {
			if e.Kind != yaml.AliasNode {
				c.taskfileEnv(e)
			}
		}
	case yaml.MappingNode:
		for i := 0; i+1 < len(n.Content); i += 2 {
			k, v := n.Content[i], deref(n.Content[i+1])
			switch k.Value {
			case "dotenv":
				c.add(k.Line, "taskfile-dotenv", "dotenv files are not scanned")
			case "env":
				if v.Kind == yaml.MappingNode {
					for j := 0; j+1 < len(v.Content); j += 2 {
						if riskyEnv.MatchString(v.Content[j].Value) {
							c.add(v.Content[j].Line, "env-not-allowed", "env %s changes how commands resolve or run", v.Content[j].Value)
						}
					}
				}
			}
			c.taskfileEnv(v)
		}
	}
}

// scanTask scans every string value of one task except its prose fields. Only
// a task has those: elsewhere (tasks:, vars:, env:) the same word is a name
// the author chose, and its value can be a command.
func (c *checker) scanTask(task *yaml.Node) {
	task = deref(task)
	if task.Kind != yaml.MappingNode {
		c.scanValues(task) // the short forms: a command or a list of them
		return
	}
	for i := 0; i+1 < len(task.Content); i += 2 {
		if k, v := task.Content[i], task.Content[i+1]; !proseKeys[k.Value] || !isProse(k.Value, v) {
			c.scanValues(v)
		}
	}
}

// isProse reports whether v has the kind Task gives the prose field key: a
// string or, for prompt, also a list of them.
func isProse(key string, v *yaml.Node) bool {
	v = deref(v)
	if key == "prompt" && v.Kind == yaml.SequenceNode {
		return !slices.ContainsFunc(v.Content, func(e *yaml.Node) bool { return deref(e).Kind != yaml.ScalarNode })
	}
	return v.Kind == yaml.ScalarNode
}

// scanValues runs the command scanner over every string value in a YAML tree.
// Aliases are followed: the anchor may stand where nothing is scanned.
// parseYAML bounds what they expand to.
func (c *checker) scanValues(n *yaml.Node) {
	n = deref(n)
	switch n.Kind {
	case yaml.ScalarNode:
		c.scriptScalar(n)
	case yaml.SequenceNode:
		for _, e := range n.Content {
			c.scanValues(e)
		}
	case yaml.MappingNode:
		for i := 1; i < len(n.Content); i += 2 {
			c.scanValues(n.Content[i])
		}
	}
}

// CheckScripts scans every *.sh in dir. A missing dir is no violation. A file
// of another kind is: its interpreter is one this guard cannot read.
func CheckScripts(dir string) []violation {
	entries, err := os.ReadDir(dir)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		return []violation{{dir, 1, "unreadable", err.Error()}}
	}
	var vs []violation
	for _, e := range entries {
		file := filepath.Join(dir, e.Name())
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".sh") {
			vs = append(vs, violation{file, 1, "unscanned-script", "only shell scripts (*.sh) can live here: other interpreters are not scanned"})
			continue
		}
		text, err := os.ReadFile(file)
		if err != nil {
			vs = append(vs, violation{file, 1, "unreadable", err.Error()})
			continue
		}
		c := checker{file: file}
		c.script(string(text), 1)
		vs = append(vs, c.vs...)
	}
	return vs
}

// CheckActions scans local composite actions (action.yml/yaml under dir): the
// steps' run lines as build scripts, their uses against the action allow-list,
// and refuses node and docker actions, whose code is not shell.
func CheckActions(dir string) []violation {
	var vs []violation
	err := filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			if os.IsNotExist(err) && p == dir {
				return nil
			}
			vs = append(vs, violation{p, 1, "unreadable", err.Error()})
			return nil
		}
		if d.IsDir() || (d.Name() != "action.yml" && d.Name() != "action.yaml") {
			return nil
		}
		docs, dv := parseYAML(p)
		vs = append(vs, dv...)
		for _, root := range docs {
			c := checker{file: p}
			_, runs := get(root, "runs")
			if _, using := get(runs, "using"); using == nil || using.Value != "composite" {
				c.add(root.Line, "action-not-allowed", "only composite actions can be scanned")
			}
			if _, steps := get(runs, "steps"); steps != nil {
				for _, s := range steps.Content {
					if _, u := get(s, "uses"); u != nil {
						c.uses(u)
					}
					if _, r := get(s, "run"); r != nil {
						c.scriptScalar(r)
					}
				}
			}
			vs = append(vs, c.vs...)
		}
		return nil
	})
	if err != nil {
		vs = append(vs, violation{dir, 1, "unreadable", err.Error()})
	}
	return vs
}

// selfFixtures holds this guard's own violating examples; it is the one place
// CheckTree does not look.
const selfFixtures = "test/guard/fixtures"

// skipDirs are not scanned at the repository root: VCS and tool state, build
// and test output. A directory of the same name deeper in the tree
// (packaging/dist) is scanned like any other.
var skipDirs = []string{".git", ".tools", "dist", ".test-output", ".superpowers", "node_modules"}

// isDefaultTaskfile reports whether name is one of defaultTaskfileNames, in
// any case so a case-insensitive file system is covered too. `task -t` with
// any other name is refused (taskfileFlag).
func isDefaultTaskfile(name string) bool {
	return slices.ContainsFunc(defaultTaskfileNames, func(def string) bool { return strings.EqualFold(def, name) })
}

// venomExecutor matches a top-level executor key, which makes a YAML file a
// Venom user executor. Venom finds the key by its text too, before it fills in
// the file's templates, so a file that is not YAML yet is recognised as well
// (and refused as unreadable).
var venomExecutor = regexp.MustCompile(`(?m)^\x{FEFF}?executor:`)

// CheckTree scans the files Taskfile tasks reach by path, under root:
//   - every Taskfile with a default name (`task -d DIR` and `task -t FILE`
//     can run any of them);
//   - every YAML file in a .taskfiles directory, included or not (the module
//     home; `task -t FILE` can run any of them);
//   - every cliff.toml (checkCliff);
//   - every *.sh (a task can run `bash packaging/x.sh`, a script can source one);
//   - the exec steps (checkVenom) of Venom suites (any YAML under a suites directory,
//     and any *.venom.yml elsewhere, e.g. test/release) and of Venom user
//     executors anywhere (venomExecutor, e.g. test/integration/k8s/lib), which
//     `task integration`, `task integration:k8s`, `task artifacts:test` and
//     `task release:test` execute.
func CheckTree(root string) []violation {
	var vs []violation
	err := filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			vs = append(vs, violation{p, 1, "unreadable", err.Error()})
			return nil
		}
		rel, _ := filepath.Rel(root, p)
		if d.IsDir() {
			if has(skipDirs, rel) || filepath.ToSlash(rel) == selfFixtures {
				return filepath.SkipDir
			}
			return nil
		}
		switch {
		case strings.HasSuffix(d.Name(), ".sh"):
			text, err := os.ReadFile(p)
			if err != nil {
				vs = append(vs, violation{p, 1, "unreadable", err.Error()})
				return nil
			}
			c := checker{file: p}
			c.script(string(text), 1)
			vs = append(vs, c.vs...)
		case d.Name() == "cliff.toml":
			vs = append(vs, checkCliff(p)...)
		case isDefaultTaskfile(d.Name()),
			filepath.Base(filepath.Dir(p)) == ".taskfiles" && (strings.HasSuffix(d.Name(), ".yml") || strings.HasSuffix(d.Name(), ".yaml")):
			// `task -d DIR` / `task -t FILE` run any Taskfile in the tree.
			vs = append(vs, CheckTaskfile(p)...)
		case strings.HasSuffix(d.Name(), ".venom.yml") || strings.HasSuffix(d.Name(), ".venom.yaml") ||
			strings.Contains(filepath.ToSlash(rel), "/suites/") && (strings.HasSuffix(d.Name(), ".yml") || strings.HasSuffix(d.Name(), ".yaml")):
			vs = append(vs, checkVenom(p)...)
		case strings.HasSuffix(d.Name(), ".yml") || strings.HasSuffix(d.Name(), ".yaml"):
			text, err := os.ReadFile(p)
			if err != nil {
				vs = append(vs, violation{p, 1, "unreadable", err.Error()})
				return nil
			}
			if venomExecutor.Match(text) {
				vs = append(vs, checkVenom(p)...)
			}
		}
		return nil
	})
	if err != nil {
		vs = append(vs, violation{root, 1, "unreadable", err.Error()})
	}
	return dedupe(vs)
}

// dedupe drops repeated violations: a module under .taskfiles is reached both
// by the walk and by the include of the Taskfile that names it.
func dedupe(vs []violation) []violation {
	seen := make(map[violation]bool, len(vs))
	out := vs[:0]
	for _, v := range vs {
		if !seen[v] {
			seen[v] = true
			out = append(out, v)
		}
	}
	return out
}

// cliffCommand is the key git-cliff runs through the shell; release:test runs
// git-cliff in CI. It is matched anywhere in the file, comments and quoted
// keys included, so no comment or string parsing can be bypassed.
const cliffCommand = "replace_command"

// cliffEscape matches a TOML \u or \U escape. Such an escape can spell
// replace_command inside a quoted key without the literal text appearing.
var cliffEscape = regexp.MustCompile(`\\[uU]`)

// checkCliff refuses replace_command and any \u or \U escape in a git-cliff
// config. It is a text match, not a TOML parse: mentions in comments and
// strings are refused too.
func checkCliff(file string) []violation {
	text, err := os.ReadFile(file)
	if err != nil {
		return []violation{{file, 1, "unreadable", err.Error()}}
	}
	var out []violation
	if i := strings.Index(string(text), cliffCommand); i >= 0 {
		line := 1 + strings.Count(string(text[:i]), "\n")
		out = append(out, violation{file, line, "cliff-command", "replace_command runs a shell command under git-cliff; the guard refuses it anywhere in cliff.toml, comments included"})
	}
	if loc := cliffEscape.FindIndex(text); loc != nil {
		line := 1 + strings.Count(string(text[:loc[0]]), "\n")
		out = append(out, violation{file, line, "cliff-escape", "a \\u or \\U escape can spell replace_command past the guard; it is refused anywhere in cliff.toml"})
	}
	return out
}

// checkVenom scans the values of every script: key in a Venom file and refuses
// every command: key, the exec executor's other way to run a process. Venom
// decodes a step without regard to the case of its keys.
func checkVenom(file string) []violation {
	docs, vs := parseYAML(file)
	c := checker{file: file}
	var walk func(n *yaml.Node)
	walk = func(n *yaml.Node) {
		n = deref(n)
		for i, ch := range n.Content {
			if n.Kind == yaml.MappingNode && i%2 == 0 && strings.EqualFold(ch.Value, "command") {
				c.add(ch.Line, "venom-command", "%s: is not scanned: use script: instead", ch.Value)
			}
			if n.Kind == yaml.MappingNode && i%2 == 1 && strings.EqualFold(n.Content[i-1].Value, "script") {
				c.scanValues(ch)
			} else if ch.Kind == yaml.AliasNode {
				continue // walked where it is anchored
			} else if n.Kind != yaml.MappingNode || i%2 == 1 {
				walk(ch)
			}
		}
	}
	for _, d := range docs {
		walk(d)
	}
	return append(vs, c.vs...)
}
