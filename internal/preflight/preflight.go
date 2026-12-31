// Package preflight finds Puppet code that calls PuppetDB query functions,
// which vx-muro does not support.
package preflight

import (
	"bufio"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
)

// maxFileSize is the largest file ScanWarn reads; bigger files are skipped with a warning.
const maxFileSize = 10 << 20

// Finding is one call to an unsupported query function.
type Finding struct {
	File     string
	Line     int
	Function string
}

var functions = []string{"puppetdb_query", "query_nodes", "query_facts", "query_resources"}

var names = strings.Join(functions, "|")

// call matches `name (` and Ruby `call_function('name'`.
var call = regexp.MustCompile(`\b(` + names + `)\s*\(|call_function\(\s*['"](` + names + `)['"]`)

// rubyCall is call plus the old form of calling a function from Ruby and
// templates, function_name, with or without parentheses.
var rubyCall = regexp.MustCompile(call.String() + `|\bfunction_(` + names + `)\b`)

// puppetCall is call plus the Puppet method-call form, `$x.name` with or
// without arguments, for .pp and .epp files.
var puppetCall = regexp.MustCompile(call.String() + `|\.(` + names + `)\b`)

// ScanWarn reports calls under the directory root, writing a warning to warn for each file
// or symlink it skips, and one line counting the .rb files outside lib/. It
// scans .pp, .epp, .erb, and .rb files under a lib/ directory, skipping
// comments as scanFile describes. root itself may be a symlink; symlinks
// under it are never followed. Findings are ordered by file, then line;
// scanned is the number of files read. Writes to warn are best-effort
// diagnostics: their errors are ignored.
func ScanWarn(root string, warn io.Writer) (found []Finding, scanned int, err error) {
	resolved, err := filepath.EvalSymlinks(root)
	if err != nil {
		return nil, 0, err
	}
	info, err := os.Stat(resolved)
	if err != nil {
		return nil, 0, err
	}
	// The walk would skip it and report a clean result.
	if !info.IsDir() {
		return nil, 0, fmt.Errorf("%s is not a directory", root)
	}
	root = resolved
	var skippedRuby int
	err = filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.Type()&fs.ModeSymlink != 0 {
			_, _ = fmt.Fprintf(warn, "warning: skipping %s: symlinks are not followed\n", path)
			return nil
		}
		if !d.Type().IsRegular() {
			return nil
		}
		rel, err := filepath.Rel(root, path)
		if err != nil {
			return err
		}
		pattern, skipComments, ok := scannable(rel)
		if !ok {
			if filepath.Ext(rel) == ".rb" {
				skippedRuby++
			}
			return nil
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		if info.Size() > maxFileSize {
			_, _ = fmt.Fprintf(warn, "warning: skipping %s: larger than %d MiB\n", path, maxFileSize>>20)
			return nil
		}
		f, err := scanFile(path, pattern, skipComments)
		if err != nil {
			return err
		}
		scanned++
		found = append(found, f...)
		return nil
	})
	if err != nil {
		return nil, 0, err
	}
	if skippedRuby > 0 {
		_, _ = fmt.Fprintf(warn, "skipped %d .rb files outside a lib/ directory (Puppet loads Ruby functions only from lib/)\n", skippedRuby)
	}
	sort.SliceStable(found, func(i, j int) bool {
		if found[i].File != found[j].File {
			return found[i].File < found[j].File
		}
		return found[i].Line < found[j].Line
	})
	return found, scanned, nil
}

// scannable reports whether rel (relative to the scan root) is a file type
// to scan, the pattern to scan it with, and whether `#` comment lines are
// skipped in it.
func scannable(rel string) (pattern *regexp.Regexp, skipComments, ok bool) {
	switch filepath.Ext(rel) {
	case ".pp":
		return puppetCall, true, true
	case ".epp":
		return puppetCall, false, true
	case ".erb":
		return rubyCall, false, true
	case ".rb":
		for _, part := range strings.Split(filepath.Dir(rel), string(filepath.Separator)) {
			if part == "lib" {
				return rubyCall, true, true
			}
		}
	}
	return nil, false, false
}

// scanFile reports the matches of pattern in the file at path. skipComments
// skips lines starting with `#`, except `#{` in a .rb file, where it is
// interpolation in a string or heredoc. In a .pp file, a comment opened by `/*` as
// the first non-blank text of a line is skipped up to the next `*/`, and the
// rest of that line is scanned. Anywhere else `/*` is likely a glob or part
// of a string, and a comment never closed hides nothing: a missed call is
// worse than a false alarm.
func scanFile(path string, pattern *regexp.Regexp, skipComments bool) ([]Finding, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }() // read-only
	var found []Finding
	blockComments := filepath.Ext(path) == ".pp"
	interpolates := filepath.Ext(path) == ".rb"
	// While a /* comment is open, held is the number of findings before it,
	// else -1. Its own findings are dropped only once it closes.
	held := -1
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 0, 64<<10), maxFileSize+1)
	for line := 1; sc.Scan(); line++ {
		text := sc.Text()
		trimmed := strings.TrimSpace(text)
		comment := trimmed // where to look for the closing */
		if blockComments && held < 0 {
			if after, ok := strings.CutPrefix(trimmed, "/*"); ok {
				held, comment = len(found), after
			}
		}
		closed := false
		if held >= 0 {
			var after string
			if _, after, closed = strings.Cut(comment, "*/"); closed {
				found, held, text = found[:held], -1, after
			}
		}
		// What follows */ does not start its line, so # is no comment there.
		interpolation := interpolates && strings.HasPrefix(trimmed, "#{")
		if !closed && skipComments && !interpolation && strings.HasPrefix(trimmed, "#") {
			continue
		}
		for _, m := range pattern.FindAllStringSubmatch(text, -1) {
			// Exactly one alternative's group matched; the others are empty.
			found = append(found, Finding{File: path, Line: line, Function: strings.Join(m[1:], "")})
		}
	}
	if err := sc.Err(); err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	return found, nil
}
