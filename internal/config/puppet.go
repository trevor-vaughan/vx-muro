package config

import (
	"bytes"
	"context"
	"fmt"
	"os/exec"
	"strings"
)

// PuppetDefaults holds the Puppet settings that vx-muro defaults derive from.
type PuppetDefaults struct {
	Certname, LocalCACert, HostCRL, SSLDir, ConfDir string
	// Err is why the settings are unavailable; nil when they were read.
	Err error
}

// ResolvePuppet asks the local puppet binary for its settings (no shell).
func ResolvePuppet(ctx context.Context) (PuppetDefaults, error) {
	out, err := PrintPuppet(ctx, "", "certname", "localcacert", "hostcrl", "ssldir", "confdir")
	var p PuppetDefaults
	if err == nil {
		p, err = parsePuppetOutput(out)
	}
	p.Err = err
	return p, err
}

// PrintPuppet returns the output of `puppet config print` for the named
// server settings (no shell). notFoundHint is added to the error for a
// missing binary.
func PrintPuppet(ctx context.Context, notFoundHint string, names ...string) ([]byte, error) {
	bin, err := exec.LookPath("puppet")
	if err != nil {
		return nil, fmt.Errorf("puppet binary not found in PATH%s: %w", notFoundHint, err)
	}
	var stderr bytes.Buffer
	cmd := exec.CommandContext(ctx, bin, append([]string{"config", "print", "--section", "server"}, names...)...)
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		return nil, fmt.Errorf("puppet config print: %w: %s", err, strings.TrimSpace(stderr.String()))
	}
	return out, nil
}

// PuppetSettings reads the "name = value" lines `puppet config print` emits
// when several settings are requested.
func PuppetSettings(out []byte) map[string]string {
	vals := map[string]string{}
	for _, line := range strings.Split(string(out), "\n") {
		if name, value, ok := strings.Cut(line, " = "); ok {
			vals[strings.TrimSpace(name)] = strings.TrimSpace(value)
		}
	}
	return vals
}

// parsePuppetOutput is PuppetDefaults from the output of `puppet config print`.
func parsePuppetOutput(out []byte) (PuppetDefaults, error) {
	vals := PuppetSettings(out)
	for _, name := range []string{"certname", "localcacert", "hostcrl", "ssldir", "confdir"} {
		if vals[name] == "" {
			return PuppetDefaults{}, fmt.Errorf("puppet config print returned no value for %s", name)
		}
	}
	return PuppetDefaults{Certname: vals["certname"], LocalCACert: vals["localcacert"], HostCRL: vals["hostcrl"], SSLDir: vals["ssldir"], ConfDir: vals["confdir"]}, nil
}
