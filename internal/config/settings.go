// Package config defines vx-muro's settings table and loads them from
// Puppet-derived defaults, a strict YAML file and command-line flags.
package config

import (
	"crypto/fips140"
	"crypto/tls"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"net"
	"net/url"
	"path"
	"reflect"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"
)

// Role is what a client certificate is allowed to do.
type Role string

// Roles a client certificate can hold.
const (
	RoleCompiler Role = "compiler"
	RoleReader   Role = "reader"
)

// Ack is when a command is answered: once committed, or once queued for
// the writer.
type Ack string

// Acks a command can be answered with.
const (
	AckCommitted Ack = "committed"
	AckQueued    Ack = "queued"
)

// spoolDefault is command_spool_path's default: the file spool.db beside
// the store, in data_dir.
const spoolDefault = "<data_dir>/spool.db"

// CRLMarksFile is the file in data_dir that records the newest CRL accepted
// from each CA (internal/tlsauth). It is written as CRLMarksFile +
// CRLMarksTempSuffix first. Load keeps command_spool_path off both.
const (
	CRLMarksFile       = "crl-marks.json"
	CRLMarksTempSuffix = ".tmp"
)

// MemoryLimit is a soft limit on the process's memory, in bytes
// (runtime/debug.SetMemoryLimit); MemoryLimitOff means none, Go's default.
type MemoryLimit int64

// MemoryLimitOff is memory_limit: off.
const MemoryLimitOff = MemoryLimit(math.MaxInt64)

// String is how config check and the start-up log show it.
func (m MemoryLimit) String() string {
	if m == MemoryLimitOff {
		return "off"
	}
	return strconv.FormatInt(int64(m), 10)
}

// Config is the fully resolved, validated configuration.
type Config struct {
	Site, DataDir, Listen, MetricsListen, Cert, Key, TrustBundle, CRLSource string
	CommandSpoolPath                                                        string
	IdentityMap                                                             map[string]Role
	NodeTTL, NodePurgeTTL, CollectionStagingTimeout                         time.Duration
	WriteTimeout, CRLRefreshInterval, RunInterval                           time.Duration
	MaxRequestBytes, CommandQueueSize                                       int64
	MaxPageSize, MaxWalkDepth, MaxReadConnections                           int
	CommandAck                                                              Ack
	MemoryLimit                                                             MemoryLimit
	TLSMinVersion                                                           uint16
	TLSGroups                                                               []tls.CurveID
	LogLevel                                                                slog.Level
	LogFormat                                                               string
}

// Setting describes one configuration key.
type Setting struct {
	Key, Default, Description string
	// Insecure reports whether the resolved config relaxes security for this key.
	Insecure func(Config) bool

	field  string                   // Config field this key populates
	parse  func(*Config, any) error // value is a string, map[string]string for mappings, or []string for lists
	derive func(PuppetDefaults) any // non-nil: Puppet-derived default, used when no explicit value is set
	needs  string                   // Puppet setting(s) named in errors when derive yields nothing
	url    bool                     // value may be a URL carrying credentials; Value shows it through RedactURL
}

// Settings returns the table of every key, in display order.
func Settings() []Setting { return append([]Setting(nil), settings...) }

var dayDuration = regexp.MustCompile(`^(\d+(?:\.\d+)?)d$`)

func parseDuration(input string) (time.Duration, error) {
	s := input
	if m := dayDuration.FindStringSubmatch(s); m != nil {
		days, err := strconv.ParseFloat(m[1], 64)
		if err != nil {
			return 0, fmt.Errorf("invalid duration %q (use Go syntax or a d suffix, e.g. 7d)", input)
		}
		s = strconv.FormatFloat(days*24, 'f', -1, 64) + "h"
	}
	d, err := time.ParseDuration(s)
	if err != nil {
		return 0, fmt.Errorf("invalid duration %q (use Go syntax or a d suffix, e.g. 7d)", input)
	}
	if d <= 0 {
		return 0, fmt.Errorf("duration %q must be positive", input)
	}
	return d, nil
}

func str(v any) (string, error) {
	s, ok := v.(string)
	if !ok {
		return "", fmt.Errorf("must be a single value, not a mapping or list")
	}
	if s == "" {
		return "", fmt.Errorf("must not be empty")
	}
	return s, nil
}

func stringSetting(key, field, def, desc string, dst func(*Config) *string) Setting {
	return Setting{Key: key, Default: def, Description: desc, field: field,
		parse: func(c *Config, v any) error {
			s, err := str(v)
			*dst(c) = s
			return err
		}}
}

func addrSetting(key, field, def, desc string, dst func(*Config) *string) Setting {
	return Setting{Key: key, Default: def, Description: desc, field: field,
		parse: func(c *Config, v any) error {
			s, err := str(v)
			if err != nil {
				return err
			}
			_, port, err := net.SplitHostPort(s)
			if err != nil {
				return fmt.Errorf("%q is not host:port", s)
			}
			if n, err := strconv.ParseUint(port, 10, 16); err != nil || n == 0 {
				return fmt.Errorf("%q has port %q; want a number from 1 to 65535", s, port)
			}
			*dst(c) = s
			return nil
		}}
}

func durationSetting(key, field, def, desc string, dst func(*Config) *time.Duration) Setting {
	return Setting{Key: key, Default: def, Description: desc, field: field,
		parse: func(c *Config, v any) error {
			s, err := str(v)
			if err != nil {
				return err
			}
			*dst(c), err = parseDuration(s)
			return err
		}}
}

func intSetting(key, field, def, desc string, bits int, set func(*Config, int64)) Setting {
	return Setting{Key: key, Default: def, Description: desc, field: field,
		parse: func(c *Config, v any) error {
			s, err := str(v)
			if err != nil {
				return err
			}
			n, err := strconv.ParseInt(s, 10, bits)
			if err != nil || n <= 0 {
				return fmt.Errorf("%q must be a positive integer", s)
			}
			set(c, n)
			return nil
		}}
}

func isLoopback(addr string) bool {
	host, _, err := net.SplitHostPort(addr)
	if err != nil {
		return false
	}
	if host == "localhost" {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

var tlsVersions = map[string]uint16{
	"1.0": tls.VersionTLS10, "1.1": tls.VersionTLS11,
	"1.2": tls.VersionTLS12, "1.3": tls.VersionTLS13,
}

type tlsGroup struct {
	name string
	id   tls.CurveID
	pq   bool
}

// tlsGroups maps each tls_groups name, the IANA TLS Supported Groups name
// OpenSSL also accepts, to its Go key exchange, in Go's fixed preference
// order. pq marks the post-quantum (hybrid or pure ML-KEM) groups.
var tlsGroups = []tlsGroup{
	{"X25519MLKEM768", tls.X25519MLKEM768, true},
	{"SecP256r1MLKEM768", tls.SecP256r1MLKEM768, true},
	{"SecP384r1MLKEM1024", tls.SecP384r1MLKEM1024, true},
	{"MLKEM1024", tls.MLKEM1024, true},
	{"X25519", tls.X25519, false},
	{"secp256r1", tls.CurveP256, false},
	{"secp384r1", tls.CurveP384, false},
	{"secp521r1", tls.CurveP521, false},
}

// defaultTLSGroups is what tls_groups defaults to outside FIPS mode.
var defaultTLSGroups = []tls.CurveID{tls.X25519MLKEM768, tls.SecP256r1MLKEM768, tls.SecP384r1MLKEM1024,
	tls.X25519, tls.CurveP256, tls.CurveP384, tls.CurveP521}

// tlsGroupsDefault is tls_groups' default as shown; parse resolves it
// through DefaultTLSGroups, which depends on FIPS mode.
var tlsGroupsDefault = func() string {
	names := make([]string, len(defaultTLSGroups))
	for i, id := range defaultTLSGroups {
		names[i] = TLSGroupName(id)
	}
	return "<" + strings.Join(names, ",") + "; X25519 left out in FIPS mode>"
}()

// DefaultTLSGroups returns the key exchanges vx-muro offers when tls_groups
// is not set: Go's default set, made explicit so GODEBUG=tlsmlkem=0 cannot
// drop the hybrids. In FIPS mode X25519, which FIPS does not approve, is
// left out.
func DefaultTLSGroups() []tls.CurveID {
	ids := slices.Clone(defaultTLSGroups)
	if fips140.Enabled() {
		return slices.DeleteFunc(ids, func(id tls.CurveID) bool { return id == tls.X25519 })
	}
	return ids
}

// TLSGroupName returns id's tls_groups name, "none" for 0 (no key exchange
// group, such as TLS 1.2 RSA key exchange), or "other".
func TLSGroupName(id tls.CurveID) string {
	if id == 0 {
		return "none"
	}
	for _, g := range tlsGroups {
		if g.id == id {
			return g.name
		}
	}
	return "other"
}

// countPQ returns how many of ids are post-quantum groups.
func countPQ(ids []tls.CurveID) (pq int) {
	for _, g := range tlsGroups {
		if g.pq && slices.Contains(ids, g.id) {
			pq++
		}
	}
	return pq
}

// ParseTLSGroups reads a tls_groups value, a list of names or one
// comma-separated string, into at least one distinct group.
func ParseTLSGroups(v any) ([]tls.CurveID, error) {
	var names []string
	switch t := v.(type) {
	case string:
		if strings.TrimSpace(t) != "" {
			names = strings.Split(t, ",")
		}
	case []string:
		names = t
	default:
		return nil, fmt.Errorf("must be a list of group names")
	}
	if len(names) == 0 {
		return nil, fmt.Errorf("must name at least one group, or no TLS handshake can succeed")
	}
	ids := make([]tls.CurveID, 0, len(names))
	for _, name := range names {
		name = strings.TrimSpace(name)
		i := slices.IndexFunc(tlsGroups, func(g tlsGroup) bool { return g.name == name })
		if i < 0 {
			valid := make([]string, len(tlsGroups))
			for j, g := range tlsGroups {
				valid[j] = g.name
			}
			return nil, fmt.Errorf("%q is not a TLS group (want any of %s)", name, strings.Join(valid, ", "))
		}
		// Go's FIPS 140-3 mode drops X25519 silently; refuse it instead.
		if tlsGroups[i].id == tls.X25519 && fips140.Enabled() {
			return nil, fmt.Errorf("%q is not FIPS-approved, and FIPS 140-3 mode is on", name)
		}
		if slices.Contains(ids, tlsGroups[i].id) {
			return nil, fmt.Errorf("duplicate group %q", name)
		}
		ids = append(ids, tlsGroups[i].id)
	}
	return ids, nil
}

var settings = []Setting{
	{Key: "site", Default: "<from puppet: certname>", Description: "Site name: the site field of /v1 responses and the first part of every stable name.",
		field: "Site", needs: "certname",
		derive: func(p PuppetDefaults) any { return p.Certname },
		parse: func(c *Config, v any) error {
			s, err := str(v)
			c.Site = s
			return err
		}},
	stringSetting("data_dir", "DataDir", "/var/lib/vx-muro", "Directory holding the SQLite store.",
		func(c *Config) *string { return &c.DataDir }),
	addrSetting("listen", "Listen", "127.0.0.1:8081", "mTLS listener for /pdb and /v1.",
		func(c *Config) *string { return &c.Listen }),
	{Key: "metrics_listen", Default: "127.0.0.1:9150", Description: "Plain-HTTP Prometheus listener. Non-loopback is insecure.",
		field:    "MetricsListen",
		parse:    addrSetting("", "", "", "", func(c *Config) *string { return &c.MetricsListen }).parse,
		Insecure: func(c Config) bool { return !isLoopback(c.MetricsListen) }},
	{Key: "cert", Default: "<from puppet: ssldir>/vx-muro/vx-muro.pem", Description: "Server certificate (PEM).",
		field: "Cert", needs: "ssldir",
		derive: func(p PuppetDefaults) any { return derivedPath(p.SSLDir, "vx-muro.pem") },
		parse: func(c *Config, v any) error {
			s, err := str(v)
			c.Cert = s
			return err
		}},
	{Key: "key", Default: "<from puppet: ssldir>/vx-muro/vx-muro.key", Description: "Server private key (PEM).",
		field: "Key", needs: "ssldir",
		derive: func(p PuppetDefaults) any { return derivedPath(p.SSLDir, "vx-muro.key") },
		parse: func(c *Config, v any) error {
			s, err := str(v)
			c.Key = s
			return err
		}},
	{Key: "trust_bundle", Default: "<from puppet: localcacert>", Description: "CA bundle (PEM) that client certificates must chain to.",
		field: "TrustBundle", needs: "localcacert",
		derive: func(p PuppetDefaults) any { return p.LocalCACert },
		parse: func(c *Config, v any) error {
			s, err := str(v)
			c.TrustBundle = s
			return err
		}},
	{Key: "crl_source", Default: "<from puppet: hostcrl>", Description: "CRL file or URL checked for revoked clients.",
		field: "CRLSource", needs: "hostcrl", url: true,
		derive: func(p PuppetDefaults) any { return p.HostCRL },
		parse: func(c *Config, v any) error {
			s, err := str(v)
			if err != nil {
				return err
			}
			scheme, rest, _ := strings.Cut(s, ":")
			if (strings.EqualFold(scheme, "http") || strings.EqualFold(scheme, "https")) && !strings.HasPrefix(rest, "//") {
				// Taken as a file path it would be printed in full, and it
				// may hold a password, so it is not quoted.
				return errors.New("a value starting with http: or https: must be a URL of the form https://host/path, with two slashes after the colon")
			}
			if strings.Contains(s, "://") {
				u, err := url.Parse(s)
				// In an opaque URL the "scheme" may be a username, so it is not
				// quoted below.
				if err != nil || u.Opaque != "" {
					// url.Parse's error quotes the raw value, so it is not wrapped.
					return fmt.Errorf("%s is not a valid URL", RedactURL(s))
				}
				if u.Scheme != "https" {
					return fmt.Errorf("%s: scheme %q is not supported (use a file path or https://)", RedactURL(s), u.Scheme)
				}
			}
			c.CRLSource = s
			return nil
		}},
	{Key: "identity_map", Default: "{<from puppet: certname>: compiler}", Description: "Mapping of client certname to role (compiler or reader).",
		field: "IdentityMap", needs: "certname",
		derive: func(p PuppetDefaults) any {
			if p.Certname == "" {
				return map[string]string(nil)
			}
			return map[string]string{p.Certname: string(RoleCompiler)}
		},
		parse: func(c *Config, v any) error {
			m, ok := v.(map[string]string)
			if !ok {
				return fmt.Errorf("must be a mapping of certname to role")
			}
			if len(m) == 0 {
				return fmt.Errorf("must contain at least one certname: role entry, or no client can connect")
			}
			c.IdentityMap = make(map[string]Role, len(m))
			for name, role := range m {
				// An empty name would match a certificate without a CN.
				if strings.TrimSpace(name) == "" {
					return fmt.Errorf("a certname is empty or blank (role %q)", role)
				}
				if r := Role(role); r != RoleCompiler && r != RoleReader {
					return fmt.Errorf("%q has unknown role %q (want %s or %s)", name, role, RoleCompiler, RoleReader)
				}
				c.IdentityMap[name] = Role(role)
			}
			return nil
		}},
	durationSetting("node_ttl", "NodeTTL", "7d", "A node with no commands for this long is expired.",
		func(c *Config) *time.Duration { return &c.NodeTTL }),
	durationSetting("node_purge_ttl", "NodePurgeTTL", "14d", "A deactivated or expired node is purged after this long. Must not be below node_ttl.",
		func(c *Config) *time.Duration { return &c.NodePurgeTTL }),
	durationSetting("collection_staging_timeout", "CollectionStagingTimeout", "10m", "How long staged collection records wait for their catalog.",
		func(c *Config) *time.Duration { return &c.CollectionStagingTimeout }),
	durationSetting("write_timeout", "WriteTimeout", "20s", "A command not committed within this long gets 503.",
		func(c *Config) *time.Duration { return &c.WriteTimeout }),
	{Key: "command_ack", Default: string(AckCommitted), Description: "When a command is answered 200: committed (checked and stored), or queued (received and written to the spool, command_spool_path, as PuppetDB does: the document is checked after the 200 and dropped if invalid; spooled commands survive a restart or crash, not necessarily a power loss).",
		field: "CommandAck",
		parse: func(c *Config, v any) error {
			s, err := str(v)
			if err != nil {
				return err
			}
			if a := Ack(s); a != AckCommitted && a != AckQueued {
				return fmt.Errorf("%q is not committed or queued", s)
			}
			c.CommandAck = Ack(s)
			return nil
		}},
	intSetting("command_queue_size", "CommandQueueSize", "268435456", "With command_ack queued: most bytes of spooled commands (bodies as received, with their certnames, senders and each catalog's staged collection records), and of commands held in memory until stored (as the most that decoding them can take, with those records); a command arriving to a full spool waits for room up to write_timeout, then gets 503.", 64,
		func(c *Config, n int64) { c.CommandQueueSize = n }),
	{Key: "command_spool_path", Default: spoolDefault, Description: "With command_ack queued: the SQLite file that holds commands answered 200 and not yet stored. Not used, nor created, under committed.",
		field: "CommandSpoolPath",
		parse: func(c *Config, v any) error {
			s, err := str(v)
			if err != nil {
				return err
			}
			if s == spoolDefault {
				s = "" // resolved against data_dir once every key is read
			}
			c.CommandSpoolPath = s
			return nil
		}},
	{Key: "memory_limit", Default: "off", Description: "Soft limit on the process's memory in bytes (Go's runtime/debug.SetMemoryLimit): near it the garbage collector works harder, using up to about half the CPU, rather than letting memory grow. off: none.",
		field: "MemoryLimit",
		parse: func(c *Config, v any) error {
			s, err := str(v)
			if err != nil {
				return err
			}
			if s == "off" {
				c.MemoryLimit = MemoryLimitOff
				return nil
			}
			n, err := strconv.ParseInt(s, 10, 64)
			if err != nil || n <= 0 {
				return fmt.Errorf("%q must be off or a positive number of bytes", s)
			}
			c.MemoryLimit = MemoryLimit(n)
			return nil
		}},
	durationSetting("crl_refresh_interval", "CRLRefreshInterval", "15m", "How often the CRL is reloaded.",
		func(c *Config) *time.Duration { return &c.CRLRefreshInterval }),
	durationSetting("run_interval", "RunInterval", "30m", "Expected agent run interval.",
		func(c *Config) *time.Duration { return &c.RunInterval }),
	intSetting("max_request_bytes", "MaxRequestBytes", "33554432", "Largest accepted request body in bytes, compressed or decompressed.", 64,
		func(c *Config, n int64) { c.MaxRequestBytes = n }),
	intSetting("max_page_size", "MaxPageSize", "1000", "Largest page a /v1 list returns.", 31,
		func(c *Config, n int64) { c.MaxPageSize = int(n) }),
	intSetting("max_walk_depth", "MaxWalkDepth", "10", "Deepest edge walk a /v1 request may ask for.", 31,
		func(c *Config, n int64) { c.MaxWalkDepth = int(n) }),
	intSetting("max_read_connections", "MaxReadConnections", "4", "Most SQLite connections open at once for /v1 and facts reads.", 31,
		func(c *Config, n int64) { c.MaxReadConnections = int(n) }),
	{Key: "tls_min_version", Default: "1.3", Description: "Minimum TLS version of the listener and of vx-muro's own TLS clients (CRL fetch, setup's CA client; these never go below 1.2): 1.0, 1.1, 1.2 or 1.3. 1.2 is an opt-down for clients without TLS 1.3. Below 1.2 is insecure.",
		field: "TLSMinVersion",
		parse: func(c *Config, v any) error {
			s, err := str(v)
			if err != nil {
				return err
			}
			ver, ok := tlsVersions[s]
			if !ok {
				return fmt.Errorf("%q is not one of 1.0, 1.1, 1.2, 1.3", s)
			}
			// Go's FIPS 140-3 mode never negotiates below TLS 1.2.
			if ver < tls.VersionTLS12 && fips140.Enabled() {
				return fmt.Errorf("%q is below 1.2, which FIPS 140-3 mode does not allow", s)
			}
			c.TLSMinVersion = ver
			return nil
		},
		Insecure: func(c Config) bool { return c.TLSMinVersion < tls.VersionTLS12 }},
	{Key: "tls_groups", Default: tlsGroupsDefault, Description: "TLS key exchange groups offered by the listener and vx-muro's own TLS clients, as a list or comma-separated: X25519MLKEM768, SecP256r1MLKEM768, SecP384r1MLKEM1024, MLKEM1024, X25519, secp256r1, secp384r1, secp521r1. Order has no effect: Go prefers post-quantum hybrids, then a group the client already sent a key share for, then secp384r1, secp521r1, X25519 and secp256r1 (Go 1.27.5; GODEBUG=tlsdemote256ecc=0 restores X25519 first). A list with only post-quantum groups needs tls_min_version 1.3; one with none is insecure.",
		field: "TLSGroups",
		parse: func(c *Config, v any) error {
			if v == tlsGroupsDefault {
				c.TLSGroups = DefaultTLSGroups()
				return nil
			}
			ids, err := ParseTLSGroups(v)
			c.TLSGroups = ids
			return err
		},
		Insecure: func(c Config) bool { return countPQ(c.TLSGroups) == 0 }},
	{Key: "log_level", Default: "info", Description: "debug, info, warn or error.", field: "LogLevel",
		parse: func(c *Config, v any) error {
			s, err := str(v)
			if err != nil {
				return err
			}
			for _, l := range []slog.Level{slog.LevelDebug, slog.LevelInfo, slog.LevelWarn, slog.LevelError} {
				if strings.EqualFold(s, l.String()) {
					c.LogLevel = l
					return nil
				}
			}
			return fmt.Errorf("%q is not debug, info, warn or error", s)
		}},
	{Key: "log_format", Default: "json", Description: "json or text.", field: "LogFormat",
		parse: func(c *Config, v any) error {
			s, err := str(v)
			if err != nil {
				return err
			}
			if s != "json" && s != "text" {
				return fmt.Errorf("%q is not json or text", s)
			}
			c.LogFormat = s
			return nil
		}},
}

func derivedPath(sslDir, file string) string {
	if sslDir == "" {
		return ""
	}
	return path.Join(sslDir, "vx-muro", file)
}

// flagName turns a settings key into its flag, e.g. node_ttl -> node-ttl.
func flagName(key string) string { return strings.ReplaceAll(key, "_", "-") }

// Value formats c's value for this setting as config check prints it: TLS
// versions by name, the identity map as sorted certname=role pairs, URLs
// redacted.
func (s Setting) Value(c Config) string {
	f := reflect.ValueOf(c).FieldByName(s.field)
	if s.url {
		return RedactURL(f.String())
	}
	if f.Type() == reflect.TypeFor[uint16]() {
		return tls.VersionName(uint16(f.Uint()))
	}
	if ids, ok := f.Interface().([]tls.CurveID); ok {
		names := make([]string, len(ids))
		for i, id := range ids {
			names[i] = TLSGroupName(id)
		}
		return strings.Join(names, ",")
	}
	if f.Kind() == reflect.Map {
		var pairs []string
		for _, k := range f.MapKeys() {
			pairs = append(pairs, fmt.Sprintf("%s=%v", k, f.MapIndex(k)))
		}
		sort.Strings(pairs)
		return strings.Join(pairs, ",")
	}
	return fmt.Sprint(f.Interface())
}

// HiddenURL is what RedactURL shows for a URL it cannot show any part of.
const HiddenURL = "<unparseable URL>"

// RedactURL returns source fit for logs and output: a URL's userinfo
// becomes "xxxxx", and its query and fragment, either of which may carry a
// credential in its keys or values, are dropped and shown as "?…" and "#…".
// A file path (no "://") is returned unchanged. A URL is shown as HiddenURL if
// it does not parse, has no scheme or an opaque part, or holds any "@" but the
// one ending a recognised userinfo: an unencoded "/", "?", "#" or "@" in a
// password makes url.Parse read part of it as host, path, query or fragment.
// That also hides a valid URL with "@" in its path or query.
func RedactURL(source string) string {
	if !strings.Contains(source, "://") {
		return source
	}
	u, err := url.Parse(source)
	if err != nil || u.Scheme == "" || u.Opaque != "" {
		return HiddenURL
	}
	ats := 0
	if u.User != nil {
		ats = 1
		u.User = url.User("xxxxx")
	}
	if strings.Count(source, "@") > ats {
		return HiddenURL
	}
	hasQuery, hasFragment := u.RawQuery != "" || u.ForceQuery, u.Fragment != ""
	u.RawQuery, u.ForceQuery, u.Fragment, u.RawFragment = "", false, "", ""
	shown := u.String()
	if hasQuery {
		shown += "?…"
	}
	if hasFragment {
		shown += "#…"
	}
	return shown
}
