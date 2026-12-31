package setup

import (
	"context"
	"fmt"

	"github.com/voxpupuli/vx-muro/internal/config"
)

// ResolveCAURL asks the local puppet binary for ca_server and ca_port.
func ResolveCAURL(ctx context.Context) (string, error) {
	out, err := config.PrintPuppet(ctx, " (pass --ca-url)", "ca_server", "ca_port")
	if err != nil {
		return "", err
	}
	return parseCAURL(out)
}

// parseCAURL is the CA's URL from the output of `puppet config print`.
func parseCAURL(out []byte) (string, error) {
	vals := config.PuppetSettings(out)
	if vals["ca_server"] == "" || vals["ca_port"] == "" {
		return "", fmt.Errorf("puppet config print returned no ca_server/ca_port")
	}
	return "https://" + vals["ca_server"] + ":" + vals["ca_port"], nil
}
