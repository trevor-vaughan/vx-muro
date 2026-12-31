package main

import (
	"net/url"
	"path"
	"regexp"
	"slices"
	"strings"
	"unicode"

	"go.yaml.in/yaml/v3"
)

// This file is the deny-list half: text of build files (Taskfile, scripts,
// composite actions, GoReleaser hooks) is split into commands and each is
// matched against known publishing commands. It cannot see through variables
// ("${args[@]}", $CMD push), other interpreters (python, perl, node), compiled
// programs, or text a program generates. See docs/maintainer/architecture.md,
// "No-publish guard", for the limits and the backstops.

type logicalLine struct {
	line int
	text string
}

// logicalLines splits shell text into commands as the shell would read them:
// backslash continuations join, a quoted newline is kept as part of its line,
// and unquoted # comments (at a word start) are dropped. Quote characters are
// kept. Heredoc bodies are read as commands, which can only over-report; only
// withoutHeredocs skips them, so that their quotes do not reach what follows.
//
// Unless how is asWritten, a substitution is part of the word it stands in:
// each one is replaced with the substituted placeholder and its text returned
// in subs, to be read as a script of its own. That holds inside quotes too:
// the quoted text may be a script (sh -c '...'). One with no end is left as it
// is, and so are all from the first one nested too deep, or the first with no
// end past maxUnclosed, whose line is tooDeep (else 0).
//
// Without strictEnds a line that ends in a backslash always goes on. With it,
// one whose backslash is escaped or in a comment ends its command, as in the
// shell. What looks like a comment may be none (${x:-a # b}), so strictEnds
// must only add to the findings made without it, never replace them.
func logicalLines(text string, first int, how reading, strictEnds bool) (out, subs []logicalLine, tooDeep int) {
	var cur strings.Builder
	rs := []rune(text)
	line, start := first, first
	var quote rune
	wordStart := true
	literal := -1      // the last character read in a comment or after a backslash
	var heredoc string // the word that ends the heredoc the line starts
	unclosed := 0      // the $(, <( and >( with no end so far
	substitution := func(i int) int {
		end := substitutionEnd(rs, i, quote, how, 0)
		// Looking for an end that is not there reads all the rest of the
		// text, so how often that may happen is bounded too.
		if end == -1 && how != asWritten && i+1 < len(rs) && rs[i+1] == '(' && strings.ContainsRune("$<>", rs[i]) {
			if unclosed++; unclosed > maxUnclosed {
				end = nestedTooDeep
			}
		}
		if end == nestedTooDeep {
			tooDeep, how = line, asWritten
		}
		return end
	}
	flush := func() {
		out = append(out, logicalLine{start, cur.String()})
		cur.Reset()
	}
	put := func(r rune) {
		if cur.Len() == 0 {
			start = line
		}
		cur.WriteRune(r)
	}
	for i := 0; i < len(rs); i++ {
		r := rs[i]
		end, body := substitution(i), ""
		switch escaped := escapedBackticks(rs, i, quote, how); {
		case escaped > 0:
			end, body = escaped, string(rs[i+2:escaped-1])
		case end > 0 && r == '`':
			body = backtickEscapes.Replace(string(rs[i+1 : end]))
		case end > 0:
			body = string(rs[i+2 : end])
		}
		if end > 0 {
			subs = append(subs, logicalLine{line, body})
			for _, p := range substituted {
				put(p)
			}
			line += strings.Count(body, "\n")
			i = end
			wordStart = false
			continue
		}
		if how == withoutHeredocs && quote == 0 && startsWith(rs, i, "<<") && (i == 0 || rs[i-1] != '<') {
			if word := heredocWord(window(rs, i)); word != "" {
				heredoc = word
			}
		}
		if r == '\n' && heredoc != "" && quote == 0 {
			end := heredocEnd(rs, i, heredoc)
			heredoc = ""
			if end > i {
				flush()
				line += strings.Count(string(rs[i:end]), "\n")
				i = end // the newline after it comes next
				continue
			}
		}
		switch {
		case r == '\n':
			line++
			wordStart = true
			switch {
			case quote != 0:
				put(r)
			case i > 0 && rs[i-1] == '\\' && (!strictEnds || literal != i-1):
				s := strings.TrimSuffix(cur.String(), "\\")
				cur.Reset()
				cur.WriteString(s + " ")
			default:
				flush()
			}
			continue
		case quote == 0 && r == '#' && wordStart:
			for i+1 < len(rs) && rs[i+1] != '\n' {
				i++
			}
			literal = i
			continue
		case r == '\\' && quote != '\'' && i+1 < len(rs) && rs[i+1] != '\n' && (rs[i+1] != '$' || substitution(i+1) < 0):
			put(r)
			i++
			put(rs[i])
			literal = i
			wordStart = false
			continue
		case quote == 0 && (r == '\'' || r == '"'):
			quote = r
		case quote != 0 && r == quote:
			quote = 0
		}
		put(r)
		wordStart = quote == 0 && (unicode.IsSpace(r) || strings.ContainsRune(";&|(", r))
	}
	flush()
	return out, subs, tooDeep
}

// reading is how logicalLines treats substitutions and heredocs. The readings
// after asWritten each see an ordinary command that no other one does, named
// beside it; one that only text made to look like shell needs does not belong
// here (docs/maintainer/architecture.md, "Where the parser stops").
type reading int

const (
	asWritten reading = iota // substitutions are left in the line
	// byShellRules ends a substitution where the shell does (case patterns and
	// heredocs do not count) and reads heredoc bodies as commands:
	//	bash <<EOF
	//	docker build -t "r/app:$(git describe)" --push .
	//	EOF
	byShellRules
	// withoutHeredocs is byShellRules with heredoc bodies dropped, so that an
	// apostrophe in one does not quote what follows:
	//	cat >notes <<EOF
	//	it's
	//	EOF
	//	docker build --label "a;b" --push .
	withoutHeredocs
)

// maxNesting bounds how deep substitutions and scripts within scripts are
// read. Deeper text is refused.
const maxNesting = 20

// maxUnclosed bounds how many substitutions with no end one text may hold.
// Text with more is refused.
const maxUnclosed = 100

// nestedTooDeep is substitutionEnd's answer past maxNesting, and
// logicalLines' past maxUnclosed.
const nestedTooDeep = -2

// substituted stands for a substitution in the command around it. It is
// spelled as a variable, which is what it is to the rules: text they cannot
// see. The private-use character keeps it apart from anything a file holds.
const substituted = "$\uE000"

// backtickEscapes undoes the escapes the shell removes from the text between
// backticks before it runs it.
var backtickEscapes = strings.NewReplacer("\\`", "`", `\$`, `$`, `\\`, `\`)

// substitutionEnd returns the index of the character that closes the
// substitution starting at rs[i] ($(...), <(...), >(...) or `...`), or -1 if
// none starts there or it has no end. quote is the quote rs[i] stands in: a
// single-quoted substitution must end before the closing quote, and one in
// backticks before the end of the line, or a stray character would take the
// commands after it for its own. depth is the number of substitutions around
// it; past maxNesting the answer is nestedTooDeep.
func substitutionEnd(rs []rune, i int, quote rune, how reading, depth int) int {
	if how == asWritten || !strings.ContainsRune("`$<>", rs[i]) {
		return -1
	}
	if quote == '\'' {
		if n := slices.Index(rs[i:], '\''); n >= 0 {
			rs = rs[:i+n]
		}
	}
	switch {
	case rs[i] == '`':
		for i++; i < len(rs) && rs[i] != '\n'; i++ {
			switch rs[i] {
			case '\\':
				i++
			case '`':
				return i
			}
		}
		return -1
	case i+1 >= len(rs) || rs[i+1] != '(':
		return -1
	}
	if depth >= maxNesting {
		return nestedTooDeep
	}
	parens := 0
	var cases []int    // the parens open around each open case
	var heredoc string // the word that ends the heredoc the line starts
	var inner rune     // the quote open inside the substitution
	wordStart := false
	for i++; i < len(rs); i++ {
		r := rs[i]
		switch {
		case inner == '\'':
			if r == '\'' {
				inner = 0
			}
		case r == '\\':
			i++
		case r == '"' && inner == '"':
			inner = 0
		case inner == 0 && (r == '"' || r == '\''):
			inner = r
		case r == '`' || r == '$' && i+1 < len(rs) && rs[i+1] == '(':
			if i = substitutionEnd(rs, i, 0, how, depth+1); i < 0 {
				return i
			}
		case inner != 0:
		case r == '\n' && heredoc != "":
			i = heredocEnd(rs, i, heredoc)
			heredoc = ""
		case r == '<' && rs[i-1] != '<' && startsWith(rs, i, "<<"):
			if word := heredocWord(window(rs, i)); word != "" {
				heredoc = word
			}
		case wordStart && startsWith(rs, i, "case") && caseStart.MatchString(window(rs, i)):
			cases = append(cases, parens)
		case wordStart && len(cases) > 0 && startsWith(rs, i, "esac") && caseEnd.MatchString(window(rs, i)):
			cases = cases[:len(cases)-1]
		case r == ')' && len(cases) > 0 && parens == cases[len(cases)-1]: // ends a pattern
		case r == '#' && wordStart:
			for i+1 < len(rs) && rs[i+1] != '\n' {
				i++
			}
		case r == '(':
			parens++
		case r == ')':
			if parens--; parens == 0 {
				return i
			}
		}
		wordStart = inner == 0 && (unicode.IsSpace(r) || strings.ContainsRune(";&|(", r))
	}
	return -1
}

var (
	caseStart    = regexp.MustCompile(`^case\s+\S[^\n]*?\s+in(\s|$)`)
	caseEnd      = regexp.MustCompile(`^esac\b`)
	heredocStart = regexp.MustCompile(`^<<-?\s*["'\\]?([\w.-]+)`)
)

// heredocWord returns the word that ends the heredoc text starts, or "" if it
// starts none.
func heredocWord(text string) string {
	m := heredocStart.FindStringSubmatch(text)
	if m == nil {
		return ""
	}
	return m[1]
}

// window returns the text at rs[i], cut to a length that holds any case or
// heredoc start worth reading, so that looking at each stays cheap.
func window(rs []rune, i int) string {
	return string(rs[i:min(i+256, len(rs))])
}

func startsWith(rs []rune, i int, word string) bool {
	return i+len(word) <= len(rs) && string(rs[i:i+len(word)]) == word
}

// heredocEnd returns the index of the last character of the heredoc whose
// text starts after the newline at rs[i] and which the line word ends, or i
// if no line does: then it was none (a shift, 1<<n).
func heredocEnd(rs []rune, i int, word string) int {
	for at := i + 1; at < len(rs); {
		for at < len(rs) && rs[at] == '\t' {
			at++
		}
		end := at + len(word)
		if startsWith(rs, at, word) && (end == len(rs) || rs[end] == '\n') {
			return end - 1
		}
		n := slices.Index(rs[at:], '\n')
		if n < 0 {
			break
		}
		at += n + 1
	}
	return i
}

// escapedBackticks returns the index of the last character of a \`...\` pair
// starting at rs[i], or -1 if none does. In double quotes that is a
// substitution for the shell the text is passed to, which need not be one whose
// -c command reads: ssh host "docker build -t \`git describe\` --push .".
func escapedBackticks(rs []rune, i int, quote rune, how reading) int {
	if how == asWritten || quote == '\'' || rs[i] != '\\' || i+1 >= len(rs) || rs[i+1] != '`' {
		return -1
	}
	for i += 2; i+1 < len(rs) && rs[i] != '\n' && rs[i] != '`'; i++ {
		if rs[i] == '\\' {
			if i++; rs[i] == '`' {
				return i
			}
		}
	}
	return -1
}

// rawSplit matches whatever may separate shell commands.
var rawSplit = regexp.MustCompile("&&|\\|\\||\\$\\(|[;|&()`]")

// segmentSplit matches what separates shell commands (operators, subshells, an
// unclosed substitution) as its submatch, and, without one, the redirections
// that hold the same characters (2>&1, <&3, &>log, >|log).
var segmentSplit = regexp.MustCompile("[<>]&|&>|>\\||(&&|\\|\\||\\$\\(|[;|&()`])")

// attached matches a redirection attached to the word before it (git push>log).
// A digit before it is the file descriptor.
var attached = regexp.MustCompile(`([^\s0-9&<>])([<>])`)

// segments splits one logical line into simple commands at every separator,
// quoted or not: the quoted text may be a script. The redirections &> and >|
// become the > they are to the rules.
func segments(text string) []string {
	var out []string
	start := 0
	for _, m := range segmentSplit.FindAllStringSubmatchIndex(text, -1) {
		if m[2] >= 0 {
			out = append(out, text[start:m[0]])
			start = m[1]
		}
	}
	out = append(out, text[start:])
	for i := range out {
		out[i] = strings.NewReplacer("&>", " >", ">|", ">").Replace(out[i])
	}
	return out
}

// shellCommands splits one logical line into simple commands and their words
// as the shell would: quoted text is one word, without its quotes, and
// separates nothing. Nor does a Task or GoReleaser template ({{...}}), which
// is replaced before the shell reads the line.
func shellCommands(text string) [][]string {
	var out [][]string
	var cmd []string
	var word strings.Builder
	inWord := false
	put := func(s string) {
		word.WriteString(s)
		inWord = true
	}
	endWord := func() {
		if inWord {
			cmd = append(cmd, word.String())
			word.Reset()
			inWord = false
		}
	}
	rs := []rune(text)
	templates := true // until one has no end: then none after it has
	var quote rune
	for i := 0; i < len(rs); i++ {
		r, next := rs[i], rune(0)
		if i+1 < len(rs) {
			next = rs[i+1]
		}
		if templates && r == '{' && next == '{' {
			end := i + 2
			for end < len(rs) && !startsWith(rs, end, "}}") {
				end++
			}
			if templates = end < len(rs); templates {
				put(string(rs[i : end+2]))
				i = end + 1
				continue
			}
		}
		switch {
		case quote != 0 && r == quote:
			quote = 0
		case quote == '"' && r == '\\' && next == '\n':
			i++
		case quote == '"' && r == '\\' && strings.ContainsRune("$`\"\\", next), quote == 0 && r == '\\' && next != 0:
			put(string(next))
			i++
		case quote != 0:
			put(string(r))
		case r == '"' || r == '\'':
			quote = r
			inWord = true
		case unicode.IsSpace(r):
			endWord()
		case r == '<' || r == '>' || r == '&' && next == '>':
			if w := word.String(); w != "" && !strings.ContainsRune("0123456789&<>", rune(w[len(w)-1])) {
				endWord()
			}
			switch {
			case r == '&': // &> is > to the rules
			case r == '>' && next == '|':
				put(">")
				i++
			case next == '&' || next == '>':
				put(string(r) + string(next))
				i++
			default:
				put(string(r))
			}
		case strings.ContainsRune(";|&()`", r):
			endWord()
			out = append(out, cmd)
			cmd = nil
		default:
			put(string(r))
		}
	}
	endWord()
	return append(out, cmd)
}

// controlAction matches the template actions of Task and GoReleaser that put
// no text of their own in the command: control flow, comments and assignments.
// With a trim marker ({{- or -}}) it takes the space on that side too.
var controlAction = regexp.MustCompile(`(?:\s*\{\{-\s|\{\{)\s*` +
	`(?:/\*(?s:.*?)\*/|(?:(?:if|else|end|range|with|block|define|break|continue)\b|\$\w+\s*:?=)` +
	"(?:\"(?:\\\\.|[^\"\\\\])*\"|'(?:\\\\.|[^'\\\\])*'|`[^`]*`|[^\"'`])*?)" +
	`(?:\s-\}\}\s*|\s*\}\})`)

// withoutControlActions replaces each control action with a space, so the
// text of every branch is read as one: a flag may stand in any of them. The
// newlines it takes along become continuations, which keeps the line count.
func withoutControlActions(text string) string {
	return controlAction.ReplaceAllStringFunc(text, func(action string) string {
		return " " + strings.Repeat("\\\n", strings.Count(action, "\n"))
	})
}

// script scans shell text (a script, a Taskfile command, a hook) for
// publishing commands. The line as written is always scanned; every other
// reading of it only adds to that.
func (c *checker) script(text string, first int) {
	key := logicalLine{first, text}
	if c.scanned[key] {
		return // readings share most of their substitutions
	}
	if c.scanned == nil {
		c.scanned = map[logicalLine]bool{}
	}
	c.scanned[key] = true
	if c.nesting >= maxNesting {
		c.nestedTooDeep(first)
		return
	}
	c.nesting++
	c.scriptAsWritten(text, first)
	c.scriptAsRead(text, first, false)
	c.scriptAsRead(text, first, true)
	if plain := withoutControlActions(text); plain != text {
		c.scriptAsWritten(plain, first)
		c.scriptAsRead(plain, first, false)
		c.scriptAsRead(plain, first, true)
	}
	c.nesting--
}

func (c *checker) nestedTooDeep(line int) {
	c.add(line, "unreadable", "commands nested more than %d levels deep, or more than %d substitutions with no end: too much to check", maxNesting, maxUnclosed)
}

// scriptAsWritten splits text at everything that may separate commands,
// inside quotes, substitutions and templates as well. Nothing may come before
// this pass or take from it: what it refuses stays refused.
func (c *checker) scriptAsWritten(text string, first int) {
	lines, _, _ := logicalLines(text, first, asWritten, false)
	for _, l := range lines {
		for _, seg := range rawSplit.Split(l.text, -1) {
			c.command(l.line, strings.Fields(seg))
		}
	}
}

// scriptAsRead finds what scriptAsWritten cuts apart: a flag after a
// substitution or a redirection (segments), or after a quoted separator
// (shellCommands). strictEnds is logicalLines'.
func (c *checker) scriptAsRead(text string, first int, strictEnds bool) {
	for _, how := range []reading{byShellRules, withoutHeredocs} {
		lines, subs, tooDeep := logicalLines(text, first, how, strictEnds)
		if tooDeep > 0 {
			c.nestedTooDeep(tooDeep)
		}
		for _, l := range lines {
			read := checker{file: c.file, scanned: c.scanned, nesting: c.nesting}
			for _, seg := range segments(l.text) {
				read.command(l.line, strings.Fields(seg))
				read.command(l.line, strings.Fields(attached.ReplaceAllString(seg, "$1 $2")))
			}
			for _, words := range shellCommands(l.text) {
				read.command(l.line, words)
			}
			// A rule already reported in the lines l spans is the same command.
			last := l.line + strings.Count(l.text, "\n")
			for _, v := range read.vs {
				if !slices.ContainsFunc(c.vs, func(o violation) bool { return o.rule == v.rule && l.line <= o.line && o.line <= last }) {
					c.vs = append(c.vs, v)
				}
			}
		}
		for _, s := range subs {
			c.script(s.text, s.line)
		}
	}
}

// scriptScalar scans a YAML string as shell.
func (c *checker) scriptScalar(n *yaml.Node) {
	if n = deref(n); n != nil && n.Kind == yaml.ScalarNode {
		c.script(n.Value, firstLine(n))
	}
}

type cmdRule struct {
	rule string
	// tool reports whether a token names the command the rule is about.
	tool func(tok string) bool
	// hit reports whether the tokens after the tool publish.
	hit func(args []string) bool
	msg string
}

var majorVersion = regexp.MustCompile(`^v[0-9]+$`)

// toolName is the command a token names: the last path element, with a
// version suffix (pkg@v1) and a trailing Go major-version element (/v2) removed.
func toolName(tok string) string {
	tok, _, _ = strings.Cut(strings.Trim(tok, `"'`), "@")
	base := path.Base(tok)
	if majorVersion.MatchString(base) {
		base = path.Base(path.Dir(tok))
	}
	return base
}

// taggedImage matches an image reference with a tag, and maybe a digest. Its
// submatch is the last path element without them. Only a registry may have a
// port, and any part may be a ${variable:-default} or a template.
var taggedImage = regexp.MustCompile(`^(?:[^/:@]+:[0-9]+/)?(?:` + imagePart + `/)*(` + imagePart + `):` + imagePart + `(?:@.*)?$`)

const imagePart = `(?:\$\{[^}]*\}|\{\{.*?\}\}|[^/:@])+`

// pairFlags are the flags of a container run whose value is a name:value pair,
// which looks like a tagged image.
var pairFlags = []string{"-u", "--user", "--add-host", "--link", "--network", "--net", "-l", "--label", "--security-opt",
	"-v", "--volume", "--volumes-from"}

// flagAlone matches a flag of a container run that takes nothing from the next
// word: the common ones without a value, and any with its value attached by =.
// One it does not know may have a value, so the image is looked for further on.
var flagAlone = regexp.MustCompile(`(?s)^(?:-[ditP]+|--(?:rm|init|detach|interactive|tty|privileged|read-only|publish-all)|--[^=]+=.*)$`)

// beforeCommand matches the words that may stand before the command word of a
// simple command: shell keywords, assignments, and wrappers with their flags
// and times (sudo -E, timeout 60s).
var beforeCommand = regexp.MustCompile(`(?s)^(?:if|then|elif|else|while|until|do|!|\{|[A-Za-z_][A-Za-z0-9_]*\+?=.*|` +
	`sudo|env|exec|eval|command|time|timeout|nohup|nice|xargs|-.*|[0-9.]+[smhd]?)$`)

// engine returns the index of the container engine in toks, or -1: docker,
// podman or nerdctl anywhere, or a variable or template ("$ENGINE" run) as the
// command word. As a later argument a variable is any value.
func engine(toks []string) int {
	for i, tok := range toks {
		tok = controlAction.ReplaceAllString(tok, "")
		if tok == "" || beforeCommand.MatchString(tok) {
			continue
		}
		if strings.Contains(tok, "$") || strings.Contains(tok, "}}") {
			return i
		}
		break
	}
	return slices.IndexFunc(toks, func(tok string) bool {
		return has([]string{toolName(tok)}, "docker", "podman", "nerdctl")
	})
}

// imageTool returns the tool that toks[i] names as the tagged image of a
// container run (podman run --rm registry/cosign:v3 sign ...), or "". Anywhere
// else name:value is a message, an address or a script name, not a tool.
func imageTool(toks []string, i int) string {
	m := taggedImage.FindStringSubmatch(toks[i])
	if m == nil || has(toks[max(i-1, 0):i], pairFlags...) {
		return ""
	}
	before := toks[:i]
	e := engine(before)
	if e < 0 {
		return ""
	}
	run := slices.Index(before[e+1:], "run")
	if run < 0 {
		return ""
	}
	value := false // whether the next word may be the value of the flag before it
	for _, tok := range before[e+1+run+1:] {
		flag := strings.HasPrefix(tok, "-")
		// An expansion may hold flags: docker run $FLAGS image.
		expansion := strings.HasPrefix(tok, "$") || strings.HasPrefix(tok, "{{")
		if !flag && !value && !expansion {
			return "" // the image, or the script of an npm run, came before
		}
		value = flag && !flagAlone.MatchString(tok)
	}
	return m[1]
}

// unquote removes the quoting a shell would: do\cker and "dock"er name docker.
var unquote = strings.NewReplacer(`"`, "", `'`, "", `\`, "")

// command applies cmdRules to one simple command. A package reference
// (pkg@version) names a tool only as the argument of `go run` (go run -v
// pkg@v): `go install` and for-loops list packages without running them.
//
// A shell started with -c (sh -c, bash -ec, env X=1 /bin/sh -c) runs its
// script argument as shell text, which a GoReleaser cmd+args pair passes as one
// token: every argument after the -c is scanned as a script too.
func (c *checker) command(line int, toks []string) {
	raw := append([]string(nil), toks...)
	for i := range toks {
		toks[i] = unquote.Replace(toks[i])
	}
	names := make([]string, len(toks))
	for i, tok := range toks {
		if names[i] = imageTool(toks, i); names[i] == "" {
			names[i] = toolName(tok)
		}
	}
	for i := range toks {
		if has(names[i:i+1], shells...) {
			for j := i + 1; j < len(toks); j++ {
				if a := toks[j]; strings.HasPrefix(a, "-") && !strings.HasPrefix(a, "--") && strings.ContainsRune(a, 'c') {
					for _, script := range raw[j+1:] {
						c.script(script, line)
					}
					break
				}
			}
		}
	}
	for _, r := range cmdRules {
		for i, tok := range toks {
			if strings.Contains(tok, "@") && !runsPackage(toks[:i]) {
				continue
			}
			if r.tool(names[i]) && r.hit(toks[i+1:]) {
				c.add(line, r.rule, "%s", r.msg)
				break
			}
		}
	}
}

// runsPackage reports whether the tokens before a package reference are
// `run` followed only by flags and their values.
func runsPackage(before []string) bool {
	for i := len(before) - 1; i >= 0; i-- {
		if before[i] == "run" {
			return true
		}
		prev := ""
		if i > 0 {
			prev = before[i-1]
		}
		if !strings.HasPrefix(before[i], "-") && !strings.HasPrefix(prev, "-") {
			return false
		}
	}
	return false
}

func named(names ...string) func(string) bool {
	return func(name string) bool {
		for _, n := range names {
			if name == n {
				return true
			}
		}
		return false
	}
}

func has(args []string, words ...string) bool {
	for _, a := range args {
		for _, w := range words {
			if a == w {
				return true
			}
		}
	}
	return false
}

func hasPrefix(args []string, prefixes ...string) bool {
	for _, a := range args {
		for _, p := range prefixes {
			if strings.HasPrefix(a, p) {
				return true
			}
		}
	}
	return false
}

func contains(args []string, subs ...string) bool {
	for _, a := range args {
		for _, s := range subs {
			if strings.Contains(a, s) {
				return true
			}
		}
	}
	return false
}

// firstNonFlag returns the subcommand: the first argument not starting with -.
func firstNonFlag(args []string) string {
	for _, a := range args {
		if !strings.HasPrefix(a, "-") {
			return a
		}
	}
	return ""
}

// impliedRelease reports whether GoReleaser's args start with a flag other
// than its standalone ones: without a subcommand it runs release
// (shouldPrependRelease in its cmd/root.go). A subcommand after a flag
// (--verbose check) is reported too, as the word may be that flag's value.
func impliedRelease(args []string) bool {
	return len(args) > 0 && strings.HasPrefix(args[0], "-") && !has(args[:1], "-h", "--help", "-v", "--version")
}

// snapshotSafe reports whether args carry --snapshot as a real flag: first,
// right after the subcommand or after a flag known to take no value. A --snapshot
// that follows a value-taking flag (--release-notes --snapshot) is that
// flag's value, not the switch.
func snapshotSafe(args []string) bool {
	for i, a := range args {
		if (a == "--snapshot" || a == "--snapshot=true") &&
			(i == 0 || has(args[i-1:i], "release", "r", "--clean", "--fail-fast", "--draft")) {
			return true
		}
	}
	return false
}

// offlineSign reports whether a cosign argument list signs with a given key
// and exactly one --signing-config, the offline one, with no --tlog-upload.
// A second --signing-config would win over the first (last flag value wins).
func offlineSign(args []string) bool {
	configs, key := 0, false
	for i, a := range args {
		switch {
		case a == "--signing-config":
			configs++
			if i+1 >= len(args) || args[i+1] != offlineSigningConfig {
				return false
			}
		case strings.HasPrefix(a, "--signing-config="):
			configs++
			if strings.TrimPrefix(a, "--signing-config=") != offlineSigningConfig {
				return false
			}
		case strings.HasPrefix(a, "--tlog-upload"):
			return false
		case a == "--key" || strings.HasPrefix(a, "--key="):
			key = true
		}
	}
	return configs == 1 && key
}

// curlValueOptions are curl's short options that take a value (curl --help
// all, 8.12.1).
const curlValueOptions = "AbcCdDeEFhHKmoPQrtTuUwxXyYz"

// httpUpload reports a curl or wget that sends a body or uses PUT/POST-like
// methods to anything but a loopback address (or to no recognisable URL).
func httpUpload(args []string) bool {
	upload, body, get := false, false, false
	for i, a := range args {
		method := ""
		switch {
		case a == "--get":
			get = true
		case a == "--request":
			if i+1 < len(args) {
				method = args[i+1]
			}
		case strings.HasPrefix(a, "--request="):
			method = strings.TrimPrefix(a, "--request=")
		case strings.HasPrefix(a, "--method="):
			method = strings.TrimPrefix(a, "--method=")
		case strings.HasPrefix(a, "--upload-file"):
			upload = true
		case a == "--json", strings.HasPrefix(a, "--data"), strings.HasPrefix(a, "--form"),
			strings.HasPrefix(a, "--post-"), strings.HasPrefix(a, "--body-"):
			body = true
		case strings.HasPrefix(a, "-") && !strings.HasPrefix(a, "--"):
			// A cluster of short options such as -fsST. A value-taking option
			// ends the cluster, and the rest is its value: X takes the method
			// from there or from the next argument.
			for j, r := range a[1:] {
				switch r {
				case 'G':
					get = true
				case 'T':
					upload = true
				case 'd', 'F':
					body = true
				case 'X':
					method = a[j+2:]
					if method == "" && i+1 < len(args) {
						method = args[i+1]
					}
				}
				if strings.ContainsRune(curlValueOptions, r) {
					break
				}
			}
		}
		if has([]string{strings.ToUpper(method)}, "PUT", "POST", "PATCH", "DELETE") {
			upload = true
		}
	}
	// curl -G turns --data* into query parameters of a GET.
	if !upload && (!body || get) {
		return false
	}
	sawURL := false
	for _, a := range args {
		if !strings.HasPrefix(a, "http://") && !strings.HasPrefix(a, "https://") {
			continue
		}
		sawURL = true
		// A substituted port is still a port of the host before it.
		u, err := url.Parse(strings.ReplaceAll(a, substituted, "0"))
		if err != nil || !has([]string{u.Hostname()}, "localhost", "127.0.0.1", "::1") {
			return true
		}
	}
	return !sawURL
}

// ghAPIWrites reports a `gh api` call that is not a plain GET: an explicit
// write method, or a field or --input (which make gh send a POST). The
// graphql endpoint is always a POST; there a call writes when it has --input,
// mentions "mutation" anywhere, or its query is not a literal on the command
// line (absent, read from a file with @, or built from a variable).
func ghAPIWrites(args []string) bool {
	if !has(args, "api") {
		return false
	}
	var fields []string
	write, input := false, false
	for i, a := range args {
		next := ""
		if i+1 < len(args) {
			next = args[i+1]
		}
		switch {
		case a == "-X" || a == "--method":
			write = write || strings.ToUpper(next) != "GET"
		case strings.HasPrefix(a, "--method="):
			write = write || strings.ToUpper(strings.TrimPrefix(a, "--method=")) != "GET"
		case strings.HasPrefix(a, "-X"):
			write = write || strings.ToUpper(a[2:]) != "GET"
		case a == "-f" || a == "-F" || a == "--field" || a == "--raw-field":
			fields = append(fields, next)
		case strings.HasPrefix(a, "--field=") || strings.HasPrefix(a, "--raw-field="):
			_, f, _ := strings.Cut(a, "=")
			fields = append(fields, f)
		case strings.HasPrefix(a, "-f") || strings.HasPrefix(a, "-F"):
			fields = append(fields, a[2:])
		case strings.HasPrefix(a, "--input"):
			input = true
		}
	}
	if !has(args, "graphql") {
		return write || input || len(fields) > 0
	}
	query := false
	for _, f := range fields {
		if v, ok := strings.CutPrefix(f, "query="); ok {
			query = v != "" && !strings.HasPrefix(v, "@") && !strings.Contains(v, "$")
		}
	}
	return input || !query || contains(args, "mutation")
}

// taskfileFlag reports a `task -t/--taskfile FILE` whose FILE is not one of
// the names Task loads by default (all scanned wherever they are in the
// tree), is remote, or holds a variable or substitution, which can name a
// directory outside the tree.
func taskfileFlag(args []string) bool {
	for i, a := range args {
		file, ok := "", true
		switch {
		case a == "--":
			return false
		case a == "-t" || a == "--taskfile":
			if i+1 < len(args) {
				file = args[i+1]
			}
		case strings.HasPrefix(a, "--taskfile="):
			file = strings.TrimPrefix(a, "--taskfile=")
		case strings.HasPrefix(a, "-t"):
			file = strings.TrimPrefix(a[2:], "=")
		default:
			ok = false
		}
		if ok && (!isDefaultTaskfile(path.Base(file)) || strings.Contains(file, "://") || strings.Contains(file, "$")) {
			return true
		}
	}
	return false
}

func pushes(args []string) bool {
	return has(args, "push") || hasPrefix(args, "--push") ||
		contains(args, "type=registry", "push=true") ||
		(has(args, "imagetools") && has(args, "create"))
}

// shells are the interpreters whose -c argument command scans as a script.
var shells = []string{"sh", "bash", "dash", "ash", "ksh", "mksh", "zsh"}

// syftScan reports whether syft arguments are the scan form the repository
// uses (.goreleaser.yaml's sboms, release-snapshot.sh): an optional `scan`,
// exactly one source, and no flag but -o or --output with a separate value.
// Everything else is refused: attest signs through cosign, which writes to
// Rekor, and pushes to the image registry; login stores registry credentials;
// other flags (--config, --enrich) could change what syft reads or contacts.
// Redirections (>log, 2>, > log) are the shell's, not syft's.
func syftScan(args []string) bool {
	if len(args) > 0 && args[0] == "scan" {
		args = args[1:]
	}
	sources := 0
	for i := 0; i < len(args); i++ {
		switch a := args[i]; {
		case redirect.MatchString(a):
			if redirect.ReplaceAllString(a, "") == "" {
				i++ // the target is the next word
			}
		case a == "-o" || a == "--output":
			if i+1 >= len(args) {
				return false
			}
			i++
		case strings.HasPrefix(a, "-"):
			return false
		default:
			sources++
		}
	}
	return sources == 1
}

// redirect matches a shell redirection operator at the start of a word: an
// optional fd, then <, > or >>, optionally duplicating (>&).
var redirect = regexp.MustCompile(`^[0-9]*(<|>>|>)&?`)

var cmdRules = []cmdRule{
	{"goreleaser-config", named("goreleaser"), func(a []string) bool { return has(a, "-f", "--config") || hasPrefix(a, "--config=", "-f") },
		"goreleaser -f/--config: only .goreleaser.yaml is checked by this guard"},
	{"goreleaser-release", named("goreleaser"), func(a []string) bool {
		return (has(a, "release", "r", "publish", "continue", "announce") || impliedRelease(a)) && !snapshotSafe(a)
	}, "goreleaser release (also implied, with no subcommand)/publish/continue/announce without --snapshot as a flag"},
	{"docker-push", named("docker", "podman", "buildah", "nerdctl", "buildctl", "docker-compose", "podman-compose"), pushes, "image push (push, --push, type=registry, push=true, imagetools create)"},
	{"docker-push", named("docker", "podman"), func(a []string) bool { return has(a, "compose") && has(a, "publish") }, "docker/podman compose publish"},
	{"docker-push", named("buildah"), func(a []string) bool { return has(a, "commit") && hasPrefix(a, "docker://") }, "buildah commit to a docker:// destination pushes to a registry"},
	{"docker-push", named("docker-compose", "podman-compose"), func(a []string) bool { return has(a, "publish") }, "docker-compose/podman-compose publish"},
	{"task-taskfile", named("task"), taskfileFlag, "task -t/--taskfile with a name Task does not load by default, a URL or a $ in the path: that file may not be scanned"},
	{"registry-push", named("oras", "crane", "regctl"), func(a []string) bool {
		return has(a, "push", "copy", "cp", "append", "mutate", "tag", "rebase", "flatten", "attach", "put", "mod", "import", "create")
	}, "registry write (oras/crane/regctl)"},
	{"registry-push", named("notation"), func(a []string) bool { return has(a, "sign") }, "notation sign writes to the registry"},
	{"chart-publish", named("cr"), func(a []string) bool { return has(a, "upload") || (has(a, "index") && has(a, "--push", "--push=true")) }, "chart-releaser upload/index --push"},
	{"gh-release", named("gh"), ghAPIWrites, "gh api with a write method or fields"},
	{"registry-push", named("skopeo"), func(a []string) bool { return has(a, "copy", "sync") }, "skopeo copy/sync"},
	{"registry-push", named("ko"), func(a []string) bool { return !has(a, "--push=false") }, "ko pushes images unless --push=false"},
	{"helm-push", named("helm"), func(a []string) bool { return has(a, "push", "cm-push") }, "helm push"},
	{"gh-release", named("gh"), func(a []string) bool { return has(a, "release") }, "gh release"},
	{"gh-gist", named("gh"), func(a []string) bool { return has(a, "gist") && has(a, "create", "new", "edit") }, "gh gist create/new/edit uploads files to a gist"},
	{"syft-subcommand", named("syft"), func(a []string) bool { return !syftScan(a) },
		"syft may only scan: syft [scan] SOURCE [-o|--output FORMAT=FILE]; attest signs to Rekor and pushes to the registry"},
	{"git-push", named("git"), func(a []string) bool { return has(a, "push") }, "git push"},
	{"rekor-upload", named("rekor-cli"), func(a []string) bool { return has(a, "upload") }, "rekor-cli upload writes to a public log"},
	{"package-publish", named("npm", "yarn", "pnpm", "cargo"), func(a []string) bool { return has(a, "publish") }, "package publish"},
	{"package-publish", named("twine"), func(a []string) bool { return has(a, "upload") }, "twine upload"},
	{"package-publish", named("gem", "nuget"), func(a []string) bool { return has(a, "push") }, "package push"},
	{"http-upload", named("curl", "wget"), httpUpload, "HTTP upload to a non-loopback host"},
	{
		// Key generation and verification are offline and allowed. Signing is
		// allowed only with the offline signing config; anything else (sign,
		// attest, upload, copy) may reach a registry or the Rekor log.
		rule: "cosign-tlog",
		tool: named("cosign"),
		hit: func(a []string) bool {
			switch firstNonFlag(a) {
			case "generate-key-pair", "verify-blob", "verify", "version":
				return false
			case "sign-blob":
				return !offlineSign(a)
			}
			return true
		},
		msg: "cosign subcommand other than generate-key-pair, verify-blob, verify, or sign-blob with the offline signing config",
	},
}
