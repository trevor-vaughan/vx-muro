// Command vx-muro is a PuppetDB replacement that stores catalogs as a graph.
package main

import (
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/voxpupuli/vx-muro/internal/config"
	"github.com/voxpupuli/vx-muro/internal/preflight"
	"github.com/voxpupuli/vx-muro/internal/server"
	"github.com/voxpupuli/vx-muro/internal/setup"
)

// exitCode is returned by commands that already printed their diagnostics and
// only need the process to exit with this status.
type exitCode int

func (e exitCode) Error() string { return fmt.Sprintf("exit status %d", int(e)) }

func main() {
	cmd, err := newRoot().ExecuteC()
	os.Exit(exitStatus(cmd, err))
}

// exitStatus is the exit status for what ExecuteC returned. preflight exits 1
// for "calls found", so its errors, usage errors included, exit 2.
func exitStatus(cmd *cobra.Command, err error) int {
	var code exitCode
	switch {
	case err == nil:
		return 0
	case errors.As(err, &code):
		return int(code)
	case cmd.Name() == "preflight":
		return 2
	}
	return 1
}

// oneArg requires the one argument called name; the error for any other count
// names it and quotes the first line of the command's example.
func oneArg(name string) cobra.PositionalArgs {
	return func(cmd *cobra.Command, args []string) error {
		var problem string
		switch len(args) {
		case 1:
			return nil
		case 0:
			problem = "missing argument " + name
		default:
			problem = fmt.Sprintf("takes one argument %s, received %d", name, len(args))
		}
		example, _, _ := strings.Cut(strings.TrimSpace(cmd.Example), "\n")
		return fmt.Errorf("%s, for example: %s", problem, example)
	}
}

func newRoot() *cobra.Command {
	root := &cobra.Command{Use: "vx-muro", SilenceUsage: true, Version: versionString(),
		Long: `vx-muro is a small stand-in for PuppetDB: it takes the facts and catalogs a
Puppet server sends, stores them as a graph in SQLite and answers exported
resource collection. It has no PQL and keeps no reports.`,
		// A FIPS build outside FIPS mode exits 1, as for a config error.
		// cobra answers --version and --help before this runs; the help
		// command is exempted by name.
		PersistentPreRunE: func(cmd *cobra.Command, _ []string) error {
			if cmd.Name() == "help" {
				return nil
			}
			module, mode := fipsState()
			err := fipsGuard(module, mode != "off")
			if err != nil && cmd.Name() == "serve" {
				path, _ := cmd.Flags().GetString("config") // serve defines it
				return serveStopped(cmd, newLogger(cmd.ErrOrStderr(), config.LogSettings(path, cmd.Flags())), err)
			}
			return err
		}}
	root.SetVersionTemplate("{{.Name}} {{.Version}}\n")
	root.AddCommand(newConfigCmd(), newServeCmd(), newSetupCmd(), newPreflightCmd())
	// cobra's help and completion commands exit 0 on a name they do not know.
	// They are added here, ahead of Execute, to be changed; the completion
	// scripts therefore go to the stdout of this moment.
	root.InitDefaultHelpCmd()
	root.InitDefaultCompletionCmd()
	for _, c := range root.Commands() {
		switch c.Name() {
		case "help":
			c.Args = helpTopic
		case "completion":
			// As for config: cobra checks Args only of a runnable command.
			c.RunE = func(cmd *cobra.Command, _ []string) error { return cmd.Help() }
		}
	}
	return root
}

// helpTopic requires the arguments of help to name a command.
func helpTopic(cmd *cobra.Command, args []string) error {
	_, rest, err := cmd.Root().Find(args)
	if err != nil || len(rest) > 0 {
		return fmt.Errorf("unknown help topic %q", strings.Join(args, " "))
	}
	return nil
}

func newConfigCmd() *cobra.Command {
	// Runnable, so that cobra checks Args: without RunE an unknown subcommand
	// prints help and exits 0.
	cfg := &cobra.Command{Use: "config", Short: "Inspect configuration", Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error { return cmd.Help() }}
	cfg.AddCommand(&cobra.Command{
		Use:     "defaults",
		Short:   "Print every key with its default and description",
		Example: "  vx-muro config defaults",
		Args:    cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			for _, s := range config.Settings() {
				if _, err := fmt.Fprintf(cmd.OutOrStdout(), "%s: %s\n    %s\n", s.Key, s.Default, s.Description); err != nil {
					return err
				}
			}
			return nil
		},
	})

	check := &cobra.Command{
		Use:     "check <file>",
		Short:   "Validate a config file and print the resolved values",
		Example: "  vx-muro config check /etc/vx-muro/vx-muro.yaml",
		Args:    oneArg("<file>"),
		RunE: func(cmd *cobra.Command, args []string) error {
			puppet := puppetDefaults(cmd)
			c, warnings, err := config.Load(args[0], cmd.Flags(), puppet)
			if err != nil {
				return err
			}
			for _, w := range warnings {
				_, _ = fmt.Fprintf(cmd.ErrOrStderr(), "WARN %s\n", w)
			}
			return printResolved(cmd.OutOrStdout(), c)
		},
	}
	config.RegisterFlags(check.Flags())
	cfg.AddCommand(check)
	return cfg
}

// puppetDefaults returns the local Puppet settings, or none and a note on
// stderr when they cannot be read: flags and the config file can replace them.
func puppetDefaults(cmd *cobra.Command) config.PuppetDefaults {
	puppet, err := config.ResolvePuppet(cmd.Context())
	if err != nil {
		_, _ = fmt.Fprintf(cmd.ErrOrStderr(), "note: Puppet defaults unavailable: %v\n", err)
	}
	return puppet
}

func newServeCmd() *cobra.Command {
	var path string
	serve := &cobra.Command{
		Use:     "serve",
		Short:   "Run the vx-muro service",
		Example: "  vx-muro serve --config /etc/vx-muro/vx-muro.yaml",
		Args:    cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			// No note here: Load's error carries puppet.Err when a setting
			// needs it, and stderr otherwise holds only log records.
			puppet, _ := config.ResolvePuppet(cmd.Context())
			c, warnings, err := config.Load(path, cmd.Flags(), puppet)
			if err != nil {
				return serveStopped(cmd, newLogger(cmd.ErrOrStderr(), config.LogSettings(path, cmd.Flags())), err)
			}
			v, rev, _ := buildIdentity()
			module, mode := fipsState()
			log := newLogger(cmd.ErrOrStderr(), c)
			err = server.Run(cmd.Context(), c, warnings, log,
				server.BuildInfo{Version: v, Commit: rev, GoVersion: goVersion(), FIPSModule: module, FIPSMode: mode})
			if err != nil {
				return serveStopped(cmd, log, err)
			}
			return nil
		},
	}
	serve.Flags().StringVar(&path, "config", "", "YAML config file (optional; flags override it)")
	config.RegisterFlags(serve.Flags())
	return serve
}

// serveStopped logs why serve stops and returns the exit status in place of
// cobra's plain-text "Error:" line.
func serveStopped(cmd *cobra.Command, log *slog.Logger, err error) error {
	log.Error("vx-muro stopped on an error", "error", err)
	cmd.SilenceErrors = true
	return exitCode(1)
}

func newPreflightCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "preflight <dir>",
		Short: "Find Puppet code calling PuppetDB query functions vx-muro does not support",
		Long: `Scan a Puppet code directory (.pp, .epp, .erb, and .rb under lib/) for calls to
puppetdb_query, query_nodes, query_facts and query_resources.

Prints "file:line: function" for each call. .rb files outside lib/ are skipped
and counted on stderr. The last line on stderr counts the files scanned and the
calls found, or says that <dir> holds no file to scan.

Exit status:
  0  no calls found
  1  calls found
  2  error: a usage error, or a directory with no file to scan`,
		Example: "  vx-muro preflight /etc/puppetlabs/code",
		Args:    oneArg("<dir>"),
		RunE: func(cmd *cobra.Command, args []string) error {
			found, scanned, err := preflight.ScanWarn(args[0], cmd.ErrOrStderr())
			if err != nil {
				return err
			}
			if scanned == 0 {
				return fmt.Errorf("no .pp, .epp or .erb file, nor .rb under lib/, to scan in %s: is it a Puppet code directory?", args[0])
			}
			for _, f := range found {
				if _, err := fmt.Fprintf(cmd.OutOrStdout(), "%s:%d: %s\n", f.File, f.Line, f.Function); err != nil {
					return err
				}
			}
			files, calls := "files", "no calls"
			if scanned == 1 {
				files = "file"
			}
			switch n := len(found); {
			case n == 1:
				calls = "1 call"
			case n > 1:
				calls = fmt.Sprintf("%d calls", n)
			}
			_, _ = fmt.Fprintf(cmd.ErrOrStderr(), "scanned %d %s: %s found\n", scanned, files, calls)
			if len(found) > 0 {
				cmd.SilenceErrors = true
				return exitCode(1)
			}
			return nil
		},
	}
}

// aioPuppetDBConf is where puppetdb.conf lives on an All-In-One install.
const aioPuppetDBConf = "/etc/puppetlabs/puppet/puppetdb.conf"

// defaultPuppetDBConf places puppetdb.conf in Puppet's confdir when puppet
// reported one, so a non-AIO or relocated install is checked in the right place.
func defaultPuppetDBConf(p config.PuppetDefaults) string {
	if p.ConfDir == "" {
		return aioPuppetDBConf
	}
	return filepath.Join(p.ConfDir, "puppetdb.conf")
}

func newSetupCmd() *cobra.Command {
	var (
		path, caURL, certname, puppetDBConf, writeConfig string
		wait                                             time.Duration
	)
	cmd := &cobra.Command{
		Use:   "setup",
		Short: "Get vx-muro's certificate from the Puppet CA and print the Puppet-side configuration",
		Long: `Generate a key and a CSR (with subject alternative names "localhost" and the
certname), submit it to the Puppet CA, wait for it to be signed, then print the
puppetdb.conf, routes.yaml and puppet.conf settings that point the Puppet server
at vx-muro. An existing key or certificate is never overwritten: a file at the
certificate path that is not the certificate for the key stops setup before it
contacts the CA or writes anything. A private key that users other than its
owner and group can access is warned about.

With --write-config <file>, also write the resolved configuration (the
Puppet-derived keys plus every key set by flag or --config) to <file> as
mode 0600, so that "vx-muro serve --config <file>" needs no puppet. An
existing file is kept; a symlink is refused.

Exit status:
  0  done
  1  usage or other error, including a file at the certificate path that is
     not the certificate for the key (nothing is changed)
  2  the CA refused the "localhost" subject alternative name (the remedy is printed)
  3  puppetdb.conf sets include_catalog_edges = false
  4  CSR submitted but not signed within --wait; sign it on the CA, then re-run
     (if the CA refuses to sign it, see the printed message). The command to
     sign is printed as soon as setup starts to wait.`,
		Example: "  vx-muro setup --write-config /etc/vx-muro/vx-muro.yaml",
		Args:    cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			puppet := puppetDefaults(cmd)
			c, warnings, err := config.Load(path, cmd.Flags(), puppet)
			if err != nil {
				return err
			}
			for _, w := range warnings {
				_, _ = fmt.Fprintf(cmd.ErrOrStderr(), "WARN %s\n", w)
			}
			if certname == "" {
				if puppet.Certname == "" {
					return errors.New("cannot derive the certname without puppet; pass --certname")
				}
				certname = "vx-muro." + puppet.Certname
			}
			if puppetDBConf == "" {
				puppetDBConf = defaultPuppetDBConf(puppet)
			}
			if caURL == "" {
				if caURL, err = setup.ResolveCAURL(cmd.Context()); err != nil {
					return err
				}
			}
			_, port, err := net.SplitHostPort(c.Listen)
			if err != nil {
				return fmt.Errorf("listen %q: %w", c.Listen, err)
			}
			var configYAML []byte
			if writeConfig != "" {
				if configYAML, err = config.Render(path, cmd.Flags(), puppet); err != nil {
					return err
				}
			}
			code := setup.Run(cmd.Context(), setup.Options{
				CAURL: caURL, CACert: c.TrustBundle, Certname: certname,
				CertPath: c.Cert, KeyPath: c.Key, PuppetDBConf: puppetDBConf,
				ListenPort: port, Wait: wait, PollInterval: 2 * time.Second,
				TLSGroups: c.TLSGroups, TLSMinVersion: c.TLSMinVersion,
				WriteConfig: writeConfig, ConfigYAML: configYAML,
			}, cmd.OutOrStdout(), cmd.ErrOrStderr())
			if code != setup.ExitOK {
				cmd.SilenceErrors = true
				return exitCode(code)
			}
			return nil
		},
	}
	cmd.Flags().StringVar(&path, "config", "", "YAML config file (optional; flags override it; its listen port is printed in server_urls)")
	cmd.Flags().StringVar(&caURL, "ca-url", "", "Puppet CA base URL, https only (default: https://<ca_server>:<ca_port> from puppet)")
	cmd.Flags().StringVar(&certname, "certname", "", "certificate name to request (default: vx-muro.<this host's certname>)")
	cmd.Flags().DurationVar(&wait, "wait", 60*time.Second, "how long to wait for the CA to sign the request")
	cmd.Flags().StringVar(&puppetDBConf, "puppetdb-conf", "", "existing puppetdb.conf to check for include_catalog_edges = false (default: <puppet confdir>/puppetdb.conf, or "+aioPuppetDBConf+" when puppet is unavailable)")
	cmd.Flags().StringVar(&writeConfig, "write-config", "", "after success, write the resolved service configuration to this file (mode 0600; an existing file is kept)")
	config.RegisterFlags(cmd.Flags())
	return cmd
}

// newLogger writes structured logs to w in the configured format and level.
func newLogger(w io.Writer, c config.Config) *slog.Logger {
	opts := &slog.HandlerOptions{Level: c.LogLevel}
	if c.LogFormat == "text" {
		return slog.New(slog.NewTextHandler(w, opts))
	}
	return slog.New(slog.NewJSONHandler(w, opts))
}

// printResolved writes "key: value" for every setting.
func printResolved(w io.Writer, c config.Config) error {
	for _, s := range config.Settings() {
		if _, err := fmt.Fprintf(w, "%s: %s\n", s.Key, s.Value(c)); err != nil {
			return err
		}
	}
	return nil
}
