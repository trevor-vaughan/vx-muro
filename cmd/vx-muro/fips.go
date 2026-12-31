package main

import (
	"crypto/fips140"
	"fmt"
	"runtime/debug"
)

// fipsState returns the FIPS 140-3 Go Cryptographic Module this binary was
// built against (the GOFIPS140 build setting, such as v1.26.0, or "none")
// and the mode it runs in: "only" (non-approved algorithms fail), "on" or
// "off".
func fipsState() (module, mode string) {
	module = "none"
	if info, ok := debug.ReadBuildInfo(); ok {
		for _, s := range info.Settings {
			if s.Key == "GOFIPS140" {
				module = s.Value
			}
		}
	}
	switch {
	case fips140.Enforced():
		mode = "only"
	case fips140.Enabled():
		mode = "on"
	default:
		mode = "off"
	}
	return module, mode
}

// fipsGuard refuses to run a FIPS build outside FIPS 140-3 mode. A FIPS build
// pins fips140=on (fips140.go), so only GODEBUG=fips140=off in the
// environment turns it off.
func fipsGuard(module string, enabled bool) error {
	if module != "none" && !enabled {
		return fmt.Errorf("this is a FIPS build (FIPS 140-3 Go Cryptographic Module %s) but FIPS 140-3 mode is off; "+
			"remove GODEBUG=fips140=off from the environment, or run the standard build", module)
	}
	return nil
}
