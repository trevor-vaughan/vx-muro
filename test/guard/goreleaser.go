package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"

	"go.yaml.in/yaml/v3"
)

// goreleaserChecked is the GoReleaser release that goreleaserKeys,
// goreleaserConfigNames and syftDefaultArgs were checked against. A spec fails
// when tools/goreleaser/go.mod pins another: check all three again (see
// "Updating pins" in docs/maintainer/release.md), then change it.
const goreleaserChecked = "v2.20.6"

// goreleaserKeys are the top-level sections of GoReleaser
// (`goreleaser jsonschema`) this project may use. Every other section is
// refused: publishers (brews, blobs, uploads, ...), announce, mcp, notarize,
// docker_signs and the like either upload or run something on a real release.
var goreleaserKeys = map[string]bool{
	"version": true, "project_name": true, "dist": true, "env": true, "env_files": true,
	"before": true, "git": true, "gomod": true, "report_sizes": true, "source": true,
	"builds": true, "universal_binaries": true, "archives": true, "nfpms": true,
	"checksum": true, "sboms": true, "signs": true, "binary_signs": true,
	"changelog": true, "release": true, "snapshot": true, "metadata": true, "dockers_v2": true,
}

// goreleaserConfigNames are the files GoReleaser searches for when no -f is
// given (cmd/config.go), in this order. The first that exists wins, so a
// second file next to the checked one can silently replace it.
var goreleaserConfigNames = []string{
	".config/goreleaser.yml", ".config/goreleaser.yaml",
	".goreleaser.yml", ".goreleaser.yaml", "goreleaser.yml", "goreleaser.yaml",
}

// CheckGoreleaser checks the GoReleaser config: no competing config file,
// only allow-listed sections, release disabled, every signing entry offline,
// and no publishing command in the hooks and SBOM commands it runs.
func CheckGoreleaser(file string) []violation {
	docs, vs := parseYAML(file)
	if len(docs) == 0 {
		if len(vs) == 0 { // an empty file: GoReleaser's defaults, which release
			vs = append(vs, violation{file, 1, "release-enabled", "release.disable: true is missing"})
		}
		return vs
	}
	if len(docs) > 1 {
		return append(vs, violation{file, docs[1].Line, "unreadable", "want exactly one YAML document"})
	}
	root := docs[0]
	c := checker{file: file}

	dir := filepath.Dir(file)
	for _, name := range goreleaserConfigNames {
		other := filepath.Join(dir, name)
		if _, err := os.Stat(other); err == nil && !sameFile(other, file) {
			c.add(1, "goreleaser-config", "%s exists: GoReleaser would load it instead of %s", name, filepath.Base(file))
		}
	}
	if k, v := get(root, "release"); k == nil {
		c.add(1, "release-enabled", "release.disable: true is missing")
	} else if _, d := get(v, "disable"); d == nil || d.Tag != "!!bool" || d.Value != "true" {
		c.add(k.Line, "release-enabled", "release.disable must be true")
	}
	for i := 0; i+1 < len(root.Content); i += 2 {
		k := root.Content[i]
		switch {
		case k.Value == "docker_signs":
			c.add(k.Line, "docker-signs", "docker_signs signs and attests pushed images")
		case !goreleaserKeys[k.Value]:
			c.add(k.Line, "publisher", "section %s is not allowed (it can publish or run unreviewed commands)", k.Value)
		}
	}
	for _, section := range []string{"signs", "binary_signs"} {
		if _, entries := get(root, section); entries != nil {
			for _, e := range entries.Content {
				if !offlineCosign(e) {
					c.add(deref(e).Line, "signs-offline", "%s entry must run cosign sign-blob (its first argument) with --key and exactly one --signing-config %s and no --tlog-upload", section, offlineSigningConfig)
				}
			}
		}
	}
	c.goreleaserCommands(root, false)
	if _, images := get(root, "dockers_v2"); images != nil {
		for _, img := range images.Content {
			if _, flags := get(img, "flags"); flags != nil {
				for _, f := range flags.Content {
					if !has(dockerFlags, deref(f).Value) {
						c.add(f.Line, "docker-flags", "docker build flag %q is not allowed (allowed: %s)", deref(f).Value, strings.Join(dockerFlags, ", "))
					}
				}
			}
		}
	}
	return append(vs, c.vs...)
}

func sameFile(a, b string) bool {
	ia, errA := os.Stat(a)
	ib, errB := os.Stat(b)
	return errA == nil && errB == nil && os.SameFile(ia, ib)
}

// offlineCosign reports whether a signs entry runs cosign sign-blob with
// offlineSign args. sign-blob must come first: other subcommands (sign, attest)
// take the same flags and write to the registry.
func offlineCosign(entry *yaml.Node) bool {
	if _, cmd := get(entry, "cmd"); cmd == nil || cmd.Value != "cosign" {
		return false
	}
	_, args := get(entry, "args")
	if args == nil || args.Kind != yaml.SequenceNode {
		return false
	}
	var toks []string
	for _, a := range args.Content {
		toks = append(toks, deref(a).Value)
	}
	return len(toks) > 0 && toks[0] == "sign-blob" && offlineSign(toks)
}

// signingConfigMediaType is the media type of the committed offline signing
// config (sigstore protobuf-specs SigningConfig v0.2).
const signingConfigMediaType = "application/vnd.dev.sigstore.signingconfig.v0.2+json"

// CheckSigningConfig checks the offline signing config that every allowed
// cosign sign-blob names. cosign v3 deprecates --tlog-upload and offlineSign
// refuses it, so this file alone keeps signing off Rekor: the services it
// lists are the ones cosign contacts. Only the committed shape passes, an
// object with exactly mediaType (v0.2), rekorTlogConfig: {} and tsaConfig: {}.
// Any service list (rekorTlogUrls, tsaUrls, caUrls, oidcUrls, in either JSON
// or proto field spelling), selector, other key, duplicate key or trailing
// document fails.
func CheckSigningConfig(file string) []violation {
	data, err := os.ReadFile(file)
	if err != nil {
		return []violation{{file, 1, "unreadable", err.Error()}}
	}
	if msg := offlineSigningShape(data); msg != "" {
		return []violation{{file, 1, "signing-config-online", msg + ": only {mediaType: " + signingConfigMediaType + ", rekorTlogConfig: {}, tsaConfig: {}} keeps signing offline"}}
	}
	return nil
}

// offlineSigningShape returns why data is not the offline signing config, or
// "" if it is.
func offlineSigningShape(data []byte) string {
	dec := json.NewDecoder(bytes.NewReader(data))
	if tok, err := dec.Token(); err != nil || tok != json.Delim('{') {
		return "not a JSON object"
	}
	seen := map[string]bool{}
	for dec.More() {
		tok, err := dec.Token()
		if err != nil {
			return "not valid JSON"
		}
		key, _ := tok.(string)
		if seen[key] {
			return "key " + key + " appears twice"
		}
		seen[key] = true
		var raw json.RawMessage
		if err := dec.Decode(&raw); err != nil {
			return "not valid JSON"
		}
		switch key {
		case "mediaType":
			var mt string
			if json.Unmarshal(raw, &mt) != nil || mt != signingConfigMediaType {
				return "mediaType is not " + signingConfigMediaType
			}
		case "rekorTlogConfig", "tsaConfig":
			var cfg map[string]json.RawMessage
			if json.Unmarshal(raw, &cfg) != nil || cfg == nil || len(cfg) != 0 {
				return key + " is not {}"
			}
		default:
			return "key " + key + " is not allowed"
		}
	}
	if tok, err := dec.Token(); err != nil || tok != json.Delim('}') {
		return "not valid JSON"
	}
	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		return "data after the JSON object"
	}
	if len(seen) != 3 {
		return "mediaType, rekorTlogConfig or tsaConfig is missing"
	}
	return ""
}

// goreleaserEnv are the environment variables the config may set, anywhere:
// the Go build switches, and syft's offline switches for SBOM generation.
// Anything else (PATH, DOCKER_HOST, GOFLAGS, ...) changes what hooks and tools
// run or where they talk to.
var goreleaserEnv = []string{
	"CGO_ENABLED", "GOFIPS140",
	"SYFT_GOLANG_SEARCH_LOCAL_MOD_CACHE_LICENSES", "SYFT_GOLANG_SEARCH_REMOTE_LICENSES", "SYFT_CHECK_FOR_APP_UPDATE",
}

// dockerFlags are the only extra `docker buildx build` flags dockers_v2 may
// pass (GoReleaser appends flags verbatim, also in snapshot mode).
var dockerFlags = []string{"--pull", "--no-cache", "--progress=plain"}

// goreleaserCommands walks the whole config for everything GoReleaser runs in
// a snapshot, wherever it sits: hooks (before, builds, universal_binaries,
// dockers_v2, ...), command+args pairs (signs, binary_signs, sboms), build
// tools, docker build flags and environment.
func (c *checker) goreleaserCommands(n *yaml.Node, inHooks bool) {
	n = deref(n)
	switch n.Kind {
	case yaml.SequenceNode:
		for _, e := range n.Content {
			if e.Kind != yaml.AliasNode {
				c.goreleaserCommands(e, inHooks)
			}
		}
	case yaml.MappingNode:
		if _, cmd := get(n, "cmd"); cmd != nil && !inHooks {
			toks := []string{cmd.Value}
			if _, args := get(n, "args"); args != nil {
				for _, a := range args.Content {
					toks = append(toks, deref(a).Value)
				}
			}
			c.command(cmd.Line, toks)
		}
		for i := 0; i+1 < len(n.Content); i += 2 {
			k, v := n.Content[i], deref(n.Content[i+1])
			switch k.Value {
			case "hooks":
				c.scanValues(v)
				c.goreleaserCommands(v, true)
				continue
			case "sboms":
				c.goreleaserSboms(v)
				c.goreleaserCommands(v, true)
				continue
			case "signs", "binary_signs", "docker_signs":
				// cmd and args are checked by offlineCosign; env still below.
				c.goreleaserCommands(v, true)
				continue
			case "tool", "gobinary", "builder":
				if v.Value != "go" {
					c.add(k.Line, "build-tool", "%s %q: builds must use the go tool", k.Value, v.Value)
				}
			case "env":
				c.goreleaserEnvNames(v)
			}
			c.goreleaserCommands(v, inHooks)
		}
	}
}

// syftDefaultArgs are GoReleaser's sboms args for syft when args is
// empty (internal/pipe/sbom setConfigDefaults); --enrich all is not the scan
// form syftScan allows.
var syftDefaultArgs = []string{"$artifact", "--output", "spdx-json=$document", "--enrich", "all"}

// goreleaserSboms scans each sboms entry as the command GoReleaser runs,
// with its defaults: cmd syft when empty, and syftDefaultArgs for syft
// without args.
func (c *checker) goreleaserSboms(sboms *yaml.Node) {
	if sboms.Kind != yaml.SequenceNode {
		return
	}
	for _, e := range sboms.Content {
		if e = deref(e); e.Kind != yaml.MappingNode {
			continue
		}
		toks := []string{"syft"}
		if _, cmd := get(e, "cmd"); cmd != nil && cmd.Value != "" {
			toks[0] = cmd.Value
		}
		if _, args := get(e, "args"); args != nil && len(args.Content) > 0 {
			for _, a := range args.Content {
				toks = append(toks, deref(a).Value)
			}
		} else if toks[0] == "syft" {
			toks = append(toks, syftDefaultArgs...)
		}
		c.command(e.Line, toks)
	}
}

// goreleaserEnvNames checks an env value, a list of NAME=value strings or a
// mapping.
func (c *checker) goreleaserEnvNames(env *yaml.Node) {
	check := func(name string, line int) {
		if !has(goreleaserEnv, name) {
			c.add(line, "env-not-allowed", "env %s is not allowed (allowed: %s)", name, strings.Join(goreleaserEnv, ", "))
		}
	}
	switch env.Kind {
	case yaml.SequenceNode:
		for _, e := range env.Content {
			name, _, _ := strings.Cut(deref(e).Value, "=")
			check(name, e.Line)
		}
	case yaml.MappingNode:
		for i := 0; i+1 < len(env.Content); i += 2 {
			check(env.Content[i].Value, env.Content[i].Line)
		}
	}
}
