package systemd

import (
	"bufio"
	"os"
	"path/filepath"
	"strings"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

// parseUnit returns section -> key -> values in file order. Comment and blank
// lines are skipped; a repeated key (SystemCallFilter=) keeps every value.
func parseUnit(path string) map[string]map[string][]string {
	GinkgoHelper()
	f, err := os.Open(path)
	Expect(err).NotTo(HaveOccurred())
	defer func() { _ = f.Close() }() // read-only
	unit := map[string]map[string][]string{}
	section := ""
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		switch {
		case line == "" || strings.HasPrefix(line, "#") || strings.HasPrefix(line, ";"):
		case strings.HasPrefix(line, "["):
			section = strings.Trim(line, "[]")
			if unit[section] == nil { // systemd merges repeated sections
				unit[section] = map[string][]string{}
			}
		default:
			k, v, ok := strings.Cut(line, "=")
			Expect(ok && section != "").To(BeTrue(), "unparseable line %q", line)
			unit[section][k] = append(unit[section][k], v)
		}
	}
	Expect(sc.Err()).NotTo(HaveOccurred())
	return unit
}

// wantUnit is every directive the shipped unit sets, with its values in file order.
var wantUnit = map[string]map[string][]string{
	"Unit": {
		"Description":           {"vx-muro: facts and exported resources for OpenVox Server"},
		"Documentation":         {"file:///usr/share/vx-muro/docs/user/operations.md", "https://github.com/voxpupuli/vx-muro/blob/main/docs/user/operations.md"},
		"Wants":                 {"network-online.target"},
		"After":                 {"network-online.target"},
		"AssertPathExists":      {"/etc/vx-muro/vx-muro.yaml"},
		"StartLimitIntervalSec": {"300"},
		"StartLimitBurst":       {"5"},
	},
	"Service": {
		"Type":                    {"exec"},
		"ExecStart":               {"/usr/bin/vx-muro serve --config ${CREDENTIALS_DIRECTORY}/config --cert ${CREDENTIALS_DIRECTORY}/cert --key ${CREDENTIALS_DIRECTORY}/key"},
		"LoadCredential":          {"config:/etc/vx-muro/vx-muro.yaml", "cert:/etc/puppetlabs/puppet/ssl/vx-muro/vx-muro.pem", "key:/etc/puppetlabs/puppet/ssl/vx-muro/vx-muro.key"},
		"DynamicUser":             {"yes"},
		"StateDirectory":          {"vx-muro"},
		"StateDirectoryMode":      {"0700"},
		"UMask":                   {"0077"},
		"Restart":                 {"on-failure"},
		"RestartSec":              {"10s"},
		"TimeoutStopSec":          {"120"},
		"NoNewPrivileges":         {"yes"},
		"CapabilityBoundingSet":   {""},
		"AmbientCapabilities":     {""},
		"ProtectSystem":           {"strict"},
		"ProtectHome":             {"yes"},
		"PrivateTmp":              {"yes"},
		"PrivateDevices":          {"yes"},
		"PrivateIPC":              {"yes"},
		"PrivateUsers":            {"yes"},
		"ProtectHostname":         {"yes"},
		"ProtectClock":            {"yes"},
		"ProtectKernelTunables":   {"yes"},
		"ProtectKernelModules":    {"yes"},
		"ProtectKernelLogs":       {"yes"},
		"ProtectControlGroups":    {"yes"},
		"ProtectProc":             {"invisible"},
		"ProcSubset":              {"pid"},
		"RestrictAddressFamilies": {"AF_INET AF_INET6"},
		"RestrictNamespaces":      {"yes"},
		"RestrictRealtime":        {"yes"},
		"RestrictSUIDSGID":        {"yes"},
		"LockPersonality":         {"yes"},
		"MemoryDenyWriteExecute":  {"yes"},
		"RemoveIPC":               {"yes"},
		"SystemCallArchitectures": {"native"},
		"SystemCallFilter":        {"@system-service", "~@privileged @resources"},
		"SystemCallErrorNumber":   {"EPERM"},
	},
	"Install": {"WantedBy": {"multi-user.target"}},
}

var _ = Describe("vx-muro.service", func() {
	// systemd merges repeated sections, so a directive in an earlier block
	// counts and must reach the allow-list.
	It("keeps the directives of a repeated section", func() {
		path := filepath.Join(GinkgoT().TempDir(), "x.service")
		Expect(os.WriteFile(path, []byte("[Service]\nUser=root\nExecStart=a\n[Install]\nWantedBy=x\n[Service]\nExecStart=b\n"), 0o600)).To(Succeed())
		Expect(parseUnit(path)["Service"]).To(Equal(map[string][]string{"User": {"root"}, "ExecStart": {"a", "b"}}))
	})

	It("sets every reviewed directive", func() {
		unit := parseUnit("vx-muro.service")
		for section, keys := range wantUnit {
			for key, values := range keys {
				got := unit[section][key]
				// The slices, not their text: an absent key (nil) joins to the
				// same "" as an empty directive.
				Expect(got).To(Equal(values), "[%s] %s", section, key)
			}
		}
	})

	// The unit is an allow-list: a directive nobody reviewed (User=, ReadWritePaths=,
	// KillMode=, a weakened sandbox) fails here instead of slipping in.
	It("has no unlisted directives", func() {
		unit := parseUnit("vx-muro.service")
		for section, keys := range unit {
			for key := range keys {
				_, ok := wantUnit[section][key]
				Expect(ok).To(BeTrue(), "[%s] %s is not in the reviewed directive list", section, key)
			}
		}
	})
})
