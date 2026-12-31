package main

import (
	"fmt"
	"runtime"
	"runtime/debug"
	"strings"

	"github.com/voxpupuli/vx-muro/internal/store"
)

// Set at link time: -ldflags "-X main.version=... -X main.commit=... -X main.date=...".
// Unset (go build, go install), versionString falls back to the build info
// the Go toolchain embeds.
var (
	version string
	commit  string
	date    string
)

// shortRevision is how many characters of a VCS revision identify a commit.
const shortRevision = 12

// buildIdentity is identityFrom the build info embedded in this binary.
func buildIdentity() (v, c, d string) {
	var settings []debug.BuildSetting
	if info, ok := debug.ReadBuildInfo(); ok {
		settings = info.Settings
	}
	return identityFrom(settings)
}

// identityFrom returns the version, commit and build time, from the link-time
// values or, for any unset, the VCS settings; "dev" and "unknown" stand in
// when neither has one. A commit taken from the settings of a modified tree
// is marked "-dirty".
func identityFrom(settings []debug.BuildSetting) (v, c, d string) {
	v, c, d = version, commit, date
	var modified bool
	for _, s := range settings {
		switch s.Key {
		case "vcs.revision":
			if c == "" {
				c = s.Value[:min(len(s.Value), shortRevision)]
			}
		case "vcs.time":
			if d == "" {
				d = s.Value
			}
		case "vcs.modified":
			modified = s.Value == "true"
		}
	}
	if v == "" {
		v = "dev"
	}
	if c == "" {
		c = "unknown"
	} else if modified && commit == "" {
		c += "-dirty"
	}
	if d == "" {
		d = "unknown"
	}
	return v, c, d
}

// goVersion is the toolchain release, without the vendor suffix distribution
// toolchains append (for example "go1.27.4 (Red Hat 1.27.4-3.el10)").
func goVersion() string { return strings.Fields(runtime.Version())[0] }

// versionString describes this build: version, commit, build time, Go
// toolchain, the on-disk formats it reads and writes (a store or spool from
// another schema or format is refused at start), and the FIPS 140-3 module
// and mode (fipsState).
func versionString() string {
	v, c, d := buildIdentity()
	module, mode := fipsState()
	return fmt.Sprintf("%s (commit %s, built %s, %s, store schema %s, spool format %d, fips140 %s %s)",
		v, c, d, goVersion(), store.SchemaVersion, store.SpoolFormat, module, mode)
}
