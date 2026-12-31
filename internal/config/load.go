package config

import (
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"math"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/spf13/pflag"
	"go.yaml.in/yaml/v3"
)

const identityMapKey = "identity_map"

// RegisterFlags adds one flag per setting. Flags have empty defaults so that
// Load can tell "set on the command line" from "not set".
func RegisterFlags(fs *pflag.FlagSet) {
	for _, s := range settings {
		if s.Key == identityMapKey {
			fs.StringToString(flagName(s.Key), nil, s.Description+" Format: certname=role,...")
			continue
		}
		fs.String(flagName(s.Key), "", fmt.Sprintf("%s (default %s)", s.Description, s.Default))
	}
}

// Load resolves each setting from, in order: flag, YAML file (path may be
// empty), Puppet-derived or built-in default. It never runs puppet itself;
// the caller supplies puppet so tests stay hermetic. The returned strings are
// warnings about security-relaxing values.
func Load(path string, flags *pflag.FlagSet, puppet PuppetDefaults) (Config, []string, error) {
	file, err := readFile(path)
	if err != nil {
		return Config{}, nil, err
	}
	known := make(map[string]bool, len(settings))
	for _, s := range settings {
		known[s.Key] = true
	}
	for key := range file {
		if !known[key] {
			return Config{}, nil, fmt.Errorf("%s: unknown config key %q", path, key)
		}
	}

	var c Config
	for _, s := range settings {
		v, explicit, err := explicitValue(s, file, flags)
		if err != nil {
			return Config{}, nil, fmt.Errorf("config key %q: %w", s.Key, err)
		}
		if !explicit {
			v = s.Default
			if s.derive != nil {
				v = s.derive(puppet)
				if isEmpty(v) {
					// The PATH advice only helps when no puppet was found.
					var reason, instead string
					switch {
					case errors.Is(puppet.Err, exec.ErrNotFound):
						reason, instead = ": "+puppet.Err.Error(), ", or put puppet on PATH (packages install it in /opt/puppetlabs/bin, which sudo's secure_path often leaves out)"
					case puppet.Err != nil:
						reason, instead = ": "+puppet.Err.Error(), ", or fix the puppet error above"
					}
					return Config{}, nil, fmt.Errorf("config key %q: no value set and the Puppet default (%s) is unavailable%s; set it%s", s.Key, s.needs, reason, instead)
				}
			}
		}
		if err := s.parse(&c, v); err != nil {
			return Config{}, nil, fmt.Errorf("config key %q: %w", s.Key, err)
		}
	}
	// Command bodies are read one byte past the limit to see that one is over
	// it; at MaxInt64 that sum wraps and nothing is read.
	if c.MaxRequestBytes > math.MaxInt64-1 {
		return Config{}, nil, fmt.Errorf("config key %q: %d is above %d", "max_request_bytes", c.MaxRequestBytes, int64(math.MaxInt64-1))
	}
	if c.CommandSpoolPath == "" {
		c.CommandSpoolPath = filepath.Join(c.DataDir, "spool.db")
	}
	// By absolute path here; the store opens the spool refusing a symlink,
	// or the store's file by another name (os.SameFile).
	store, errS := filepath.Abs(filepath.Join(c.DataDir, "vx-muro.db"))
	marks, errM := filepath.Abs(filepath.Join(c.DataDir, CRLMarksFile))
	spool, errP := filepath.Abs(c.CommandSpoolPath)
	if err := errors.Join(errS, errM, errP); err != nil {
		return Config{}, nil, fmt.Errorf("config key %q: %w", "command_spool_path", err)
	}
	if spool == store || spool == store+"-wal" || spool == store+"-shm" {
		return Config{}, nil, fmt.Errorf("config key %q: %s is the store's own file; the spool needs a file of its own", "command_spool_path", c.CommandSpoolPath)
	}
	// Saving the marks would truncate a spool under the temporary name.
	if spool == marks || spool == marks+CRLMarksTempSuffix {
		return Config{}, nil, fmt.Errorf("config key %q: %s is the file of the CRL marks; the spool needs a file of its own", "command_spool_path", c.CommandSpoolPath)
	}
	if c.TLSMinVersion < tls.VersionTLS13 && countPQ(c.TLSGroups) == len(c.TLSGroups) {
		return Config{}, nil, fmt.Errorf("config key %q: every group is post-quantum, which needs TLS 1.3, so every %s client would fail; set tls_min_version: 1.3 or add a classical group", "tls_groups", tls.VersionName(c.TLSMinVersion))
	}
	if c.NodePurgeTTL < c.NodeTTL {
		return Config{}, nil, fmt.Errorf("config key %q: %v is below node_ttl %v", "node_purge_ttl", c.NodePurgeTTL, c.NodeTTL)
	}

	if addrsCollide(c.Listen, c.MetricsListen) {
		return Config{}, nil, fmt.Errorf("config key %q: %s and listen %s cannot both be bound; give them different ports or addresses", "metrics_listen", c.MetricsListen, c.Listen)
	}

	var warnings []string
	for _, s := range settings {
		if s.Insecure != nil && s.Insecure(c) {
			warnings = append(warnings, fmt.Sprintf("insecure setting: %s: %s relaxes security (%s)", s.Key, s.Value(c), s.Description))
		}
	}
	return c, warnings, nil
}

// addrsCollide reports whether two validated host:port listen addresses cannot
// both be bound: the same port, and either host a wildcard (Go opens 0.0.0.0
// dual-stack, so it covers IPv6 too), or both the same address or name.
// "localhost" counts as 127.0.0.1, which Go's listener picks for it; no other
// name is resolved.
func addrsCollide(a, b string) bool {
	hostA, portA, errA := net.SplitHostPort(a)
	hostB, portB, errB := net.SplitHostPort(b)
	if errA != nil || errB != nil || strings.TrimLeft(portA, "0") != strings.TrimLeft(portB, "0") {
		return false
	}
	if strings.EqualFold(hostA, "localhost") {
		hostA = "127.0.0.1"
	}
	if strings.EqualFold(hostB, "localhost") {
		hostB = "127.0.0.1"
	}
	ipA, ipB := net.ParseIP(hostA), net.ParseIP(hostB)
	return hostA == "" || hostB == "" || ipA.IsUnspecified() || ipB.IsUnspecified() ||
		(ipA != nil && ipA.Equal(ipB)) || strings.EqualFold(hostA, hostB)
}

func isEmpty(v any) bool {
	switch t := v.(type) {
	case string:
		return t == ""
	case map[string]string:
		return len(t) == 0
	}
	return false
}

// readFile returns the top-level YAML mapping, or nil for an empty path or
// file. A second YAML document is refused: Decode reads one, so the rest of
// the file would be silently ignored. Unknown keys are refused by Load, not
// here.
func readFile(path string) (map[string]yaml.Node, error) {
	if path == "" {
		return nil, nil
	}
	f, err := os.Open(path)
	if err != nil {
		return nil, fmt.Errorf("open config: %w", err)
	}
	defer func() { _ = f.Close() }() // read-only: nothing to flush
	dec := yaml.NewDecoder(f)
	var m map[string]yaml.Node
	if err := dec.Decode(&m); err != nil && !errors.Is(err, io.EOF) {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	var next yaml.Node
	switch err := dec.Decode(&next); {
	case errors.Is(err, io.EOF):
		return m, nil
	case err != nil:
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	return nil, fmt.Errorf("%s: holds more than one YAML document; only one is read, so merge them", path)
}

// explicitValue returns the flag or file value for s. ok is false when neither is set.
func explicitValue(s Setting, file map[string]yaml.Node, flags *pflag.FlagSet) (v any, ok bool, err error) {
	if flags != nil && flags.Changed(flagName(s.Key)) {
		if s.Key == identityMapKey {
			m, err := flags.GetStringToString(flagName(s.Key))
			return m, true, err
		}
		str, err := flags.GetString(flagName(s.Key))
		return str, true, err
	}
	node, present := file[s.Key]
	if !present {
		return nil, false, nil
	}
	// yaml keeps a null's spelling as the node's value, and drops a null list
	// item or mapping key when decoding.
	isNull := func(n *yaml.Node) bool { return n.ShortTag() == "!!null" }
	if slices.ContainsFunc(node.Content, isNull) {
		return nil, false, errors.New("must not be empty")
	}
	switch node.Kind {
	case yaml.ScalarNode:
		if isNull(&node) {
			return "", true, nil
		}
		return node.Value, true, nil
	case yaml.MappingNode:
		var m map[string]string
		if err := node.Decode(&m); err != nil {
			return nil, false, err
		}
		return m, true, nil
	case yaml.SequenceNode:
		var l []string
		if err := node.Decode(&l); err != nil {
			return nil, false, err
		}
		return l, true, nil
	}
	return nil, false, errors.New("must be a scalar, a mapping or a list")
}

// LogSettings returns a Config with only LogFormat and LogLevel set, each
// from its flag, then the file, then the built-in default, so a failure to
// Load can still be logged as asked. It never fails: a file that cannot be
// read counts as empty, and an invalid value takes the default.
func LogSettings(path string, flags *pflag.FlagSet) Config {
	file, err := readFile(path)
	if err != nil {
		file = nil // Load reports it.
	}
	var c Config
	for _, s := range settings {
		if s.Key != "log_format" && s.Key != "log_level" {
			continue
		}
		v, explicit, err := explicitValue(s, file, flags)
		if err != nil || !explicit || s.parse(&c, v) != nil {
			_ = s.parse(&c, s.Default) // a built-in default always parses
		}
	}
	return c
}

// Render returns the YAML a later `serve --config` needs to resolve the same
// values without Puppet: every key with a Puppet-derived default, resolved
// now, plus every key set by flag or file. Values are written raw (a CRL URL
// keeps its credentials), so the result is as sensitive as the file or flags
// they came from.
func Render(path string, flags *pflag.FlagSet, puppet PuppetDefaults) ([]byte, error) {
	file, err := readFile(path)
	if err != nil {
		return nil, err
	}
	doc := &yaml.Node{Kind: yaml.MappingNode, HeadComment: "Written by vx-muro setup; values were resolved at that time. See docs/user/configuration.md."}
	for _, s := range settings {
		v, explicit, err := explicitValue(s, file, flags)
		if err != nil {
			return nil, fmt.Errorf("config key %q: %w", s.Key, err)
		}
		if !explicit {
			if s.derive == nil {
				continue
			}
			if v = s.derive(puppet); isEmpty(v) {
				return nil, fmt.Errorf("config key %q: no value set and the Puppet default (%s) is unavailable", s.Key, s.needs)
			}
		}
		if !validUTF8(v) {
			return nil, fmt.Errorf("config key %q: value is not valid UTF-8, which YAML cannot carry as text", s.Key)
		}
		val := &yaml.Node{}
		switch t := v.(type) {
		case string:
			*val = yaml.Node{Kind: yaml.ScalarNode, Value: t}
			// Unquoted, text such as "null" would load as a null.
			if val.ShortTag() == "!!null" {
				val.Style = yaml.DoubleQuotedStyle
			}
		default:
			if err := val.Encode(t); err != nil {
				return nil, fmt.Errorf("config key %q: %w", s.Key, err)
			}
		}
		doc.Content = append(doc.Content, &yaml.Node{Kind: yaml.ScalarNode, Value: s.Key}, val)
	}
	return yaml.Marshal(doc)
}

// validUTF8 reports whether a raw setting value (a string, a list of strings
// or a mapping of strings) is valid UTF-8; yaml would store anything else as
// base64.
func validUTF8(v any) bool {
	switch t := v.(type) {
	case string:
		return utf8.ValidString(t)
	case []string:
		for _, s := range t {
			if !utf8.ValidString(s) {
				return false
			}
		}
	case map[string]string:
		for k, val := range t {
			if !utf8.ValidString(k) || !utf8.ValidString(val) {
				return false
			}
		}
	}
	return true
}
