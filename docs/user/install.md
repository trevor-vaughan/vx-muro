# Installing vx-muro

For operators. vx-muro runs on the Puppet server host, listens on
loopback, and takes the place of PuppetDB for facts and exported resources.
Read the [README](../../README.md) first for what it does and does not
replace. Links to files outside `docs/user/` and `docs/api/` refer to the
source tree. Packages and tarballs carry few such files: the README,
`vx-muro.yaml.example` beside it, the systemd unit, `LICENSE` and
`THIRD_PARTY_LICENSES`.

Steps that need a real Puppet host (a Puppet install, a Puppet CA, the
`openvoxdb-termini` package) are marked **[Puppet host]**. The rest can be
run anywhere.

| Method | Artifact | Section |
|---|---|---|
| Package (EL9, EL10, Debian 13, Ubuntu 22.04 and 24.04) | `vx-muro_<version>_linux_<arch>.rpm` or `.deb` | [Install the package](#install-the-package) |
| Tarball and systemd | `vx-muro_<version>_linux_<arch>.tar.gz` | [Run under systemd](#run-under-systemd) |
| Tarball, no systemd | the same | [Run by hand](#run-by-hand) |
| Container | `vx-muro_<version>_image_linux_<arch>.tar` | [Run the container](#run-the-container) |
| Kubernetes | `vx-muro-<chart version>.tgz` and the image | [Install on Kubernetes (Helm)](#install-on-kubernetes-helm) |

Each also comes as a FIPS build ([The FIPS build](#the-fips-build) names
the files and what it guarantees). Removal is in
[operations.md](operations.md#uninstalling).

## Before you start

1. **Find manifests that cannot work.** vx-muro has no PQL. Scan your code
   directories (all environments and modules) for the query functions:

   ```
   bin/vx-muro preflight /etc/puppetlabs/code
   ```

   `bin/vx-muro` is the binary [Build](#build) writes; with a package it is
   `vx-muro`.

   - It scans `.pp`, `.epp`, `.erb`, and `.rb` files under a `lib` path
     component (Ruby functions and templates) for `puppetdb_query`,
     `query_nodes`, `query_facts` and `query_resources`, including the
     Puppet method-call form `$q.puppetdb_query` and, in `.erb` and `.rb`
     files, the old form `scope.function_query_nodes([...])`.
   - Comments are skipped: lines starting with `#` in `.pp` and `.rb` files
     (but not with `#{` in `.rb` files, which is interpolation), and
     `/* ... */` in `.pp` files when `/*` is the first thing on its line.
     Code after the closing `*/` is scanned, and so is everything after a
     `/*` that is never closed. A call in any other comment is still
     reported. A line of a string or heredoc that starts with `/*` is taken
     for the start of a comment, so a call before the next `*/` would be
     missed.
   - It prints `file:line: function` for each call on stdout, then one stderr
     line counting what it did: `scanned 412 files: no calls found`. A file
     skipped for its size or as a symlink is not counted.
   - Exit status: 0 no calls found, 1 calls found, 2 error (a missing
     directory or argument, a path that is not a directory, a directory with
     no file to scan, an unreadable file, an unknown flag).
   - A directory with no file to scan is an error, so that a wrong path does
     not pass for clean code: `preflight` then ends with `no .pp, .epp or .erb
     file, nor .rb under lib/, to scan in <dir>: is it a Puppet code directory?`
     instead of the count. Symlinks are not followed, so name the directory
     that holds the files.
   - `.rb` files outside a `lib` path component are not scanned, because
     Puppet loads Ruby functions only from `lib/`; when there are any, one
     stderr line says how many were skipped (the exit status is unchanged).
   - The directory you name may be a symlink; symlinks inside it are not
     followed, and each one is named in a warning on stderr so you can scan
     its target separately.
   - Files over 10 MiB are not scanned. Each is named in a warning on stderr,
     and the exit status is unchanged, so check those yourself.

   Every call it prints would fail the compile once the server uses vx-muro.
   Remove or replace them first, or use the
   [beside-OpenVoxDB layout](operations.md#running-beside-openvoxdb), which
   still fails those calls but keeps reports and PQL clients working.
2. **Check the stock terminus is installed** on the Puppet server
   (`openvoxdb-termini`) **[Puppet host]**. vx-muro adds nothing to the
   server.
3. **Check `puppetdb.conf`** does not set `include_catalog_edges = false`
   **[Puppet host]**. vx-muro needs the catalog's edges, and `setup` refuses to continue if it
   finds that setting. `setup` looks for the file at
   `<puppet confdir>/puppetdb.conf` (from `puppet config print confdir`), or
   `/etc/puppetlabs/puppet/puppetdb.conf` when puppet is unavailable;
   `--puppetdb-conf` overrides both.

## Build

No packages are published yet; build from source. You need
[Task](https://taskfile.dev) and Go, at least the version in the `go`
directive of [`go.mod`](https://github.com/voxpupuli/vx-muro/blob/main/go.mod) at the root of the source tree.

`SKIP_IMAGE=1 task release:snapshot` also builds the `.tar.gz` tarballs and
the RPM and DEB packages (unsigned, snapshot versions) into `dist/`; see
[Install the package](#install-the-package). It needs a git clone, and `git`,
`jq` and `curl` too (the last to download a build tool). It also needs Go's
`LICENSE` file; if your Go has it neither in `GOROOT` nor in
`/usr/share/licenses/golang`, set `VXM_GO_LICENSE_DIR` to its directory. Without
`SKIP_IMAGE=1` it builds the container images too, which needs more: see
[Running and inspecting a
snapshot](https://github.com/voxpupuli/vx-muro/blob/main/docs/maintainer/release.md#running-and-inspecting-a-snapshot) in
`docs/maintainer/release.md` of the source tree, and [Run the
container](#run-the-container).

```
task build
```

This writes a static binary, `bin/vx-muro` (no cgo). Copy it where you keep
local binaries, for example `/usr/local/bin/vx-muro`. `vx-muro --help`
lists the commands: `serve`, `setup`, `preflight`, `config defaults|check`,
`completion`.

For shell completion, `vx-muro completion <shell>` prints a script for `bash`,
`zsh`, `fish` or `powershell`. In bash, with the `bash-completion` package:

```
source <(vx-muro completion bash)                              # this shell
vx-muro completion bash > /etc/bash_completion.d/vx-muro       # every new one, as root
```

`vx-muro completion <shell> --help` shows the same for the other shells.

`task build` makes the standard build (`GOFIPS140=off`, upstream Go's
default): it does not switch to FIPS mode on its own, even on a host running
in FIPS mode. `task build FIPS=1` makes the FIPS build described in [The FIPS
build](#the-fips-build).

### Check what you built

After `task release:snapshot` (`task build` makes no `dist/`), run this on the
build host, at the root of the checkout, before you install a package or unpack
a tarball. `task tools`, which the snapshot build runs, puts
[cosign](https://github.com/sigstore/cosign) at `.tools/bin/cosign`, not on
`PATH`.

```
.tools/bin/cosign verify-blob --key .test-output/release/cosign.pub \
  --bundle dist/checksums.txt.sigstore.json --rekor-threshold=0 dist/checksums.txt
(cd dist && sha256sum -c --ignore-missing checksums.txt)
```

The signing key is a throwaway made by the same build, so a passing check
proves that the files are intact, not who made them.

To install on another host, copy `dist/checksums.txt` there with the package
or tarball, and check the copy in the directory that holds both. The file you
are about to install must be listed as `OK`:

```
sha256sum -c --ignore-missing checksums.txt
```

## Install the package

The RPM and DEB packages install the binary and the [systemd
unit](#run-under-systemd), so they need systemd 248 or later. They are
tested on EL9, EL10, Debian 13, Ubuntu 22.04 and Ubuntu 24.04. There is no
EL8 package: on EL8 use the binary with a unit of your own. The only dependency is
`systemd`; the Puppet server may be installed any way.
[Check the package](#check-what-you-built), then, as root:

```
dnf install ./vx-muro_<version>_linux_amd64.rpm        # EL9, EL10
apt-get install ./vx-muro_<version>_linux_amd64.deb    # Debian, Ubuntu
```

| Path | Mode | |
|---|---|---|
| `/usr/bin/vx-muro` | 0755 root | the binary |
| `/usr/lib/systemd/system/vx-muro.service` | 0644 root | the unit; change it with drop-ins, never in place |
| `/etc/vx-muro/` | 0700 root | empty; `setup --write-config` writes the configuration |
| `/usr/share/doc/vx-muro/` (`vx-muro-fips/` for [the FIPS build](#the-fips-build)) | files 0644 root | `vx-muro.yaml.example`, `README.md`, `LICENSE`, `THIRD_PARTY_LICENSES`, `docs/` |
| `/usr/share/vx-muro` | symlink | to the documentation directory above, whichever package is installed; the unit's `Documentation=` uses it |

The package does not enable or start the service, because there is no
certificate yet. It prints the next steps, all as root:

1. `vx-muro preflight /etc/puppetlabs/code` (see [Before you
   start](#before-you-start)).
2. `vx-muro setup --write-config /etc/vx-muro/vx-muro.yaml` gets the
   certificate and writes the configuration **[Puppet host]** (see [Get a
   certificate](#get-a-certificate-puppet-host) and [Write the service
   configuration](#write-the-service-configuration)).
3. Apply the Puppet settings `setup` printed and restart the Puppet server
   (see [Configure Puppet](#configure-puppet-puppet-host)).
4. `systemctl enable --now vx-muro`, then [check that it
   works](#check-that-it-works).

Sites whose certificate or key is not under
`/etc/puppetlabs/puppet/ssl/vx-muro/`, whose `data_dir` is outside
`/var/lib/vx-muro`, or whose CRL file the service cannot read (set
`crl_source` to the CA's CRL URL instead) change the unit as [Run under
systemd](#run-under-systemd) shows.

**Upgrades do not restart the service.** An upgrade reloads systemd's unit
files and leaves the configuration and the store alone. If the service is
running, the old version keeps running and the upgrade says so: compare
`vx-muro --version` with the `vx_muro_build_info` metric, read the
release notes for a store-schema or spool-format change, and run
`systemctl restart vx-muro` when that cost is acceptable. No release is
published yet; until then, commits with `!` before the colon in `git log`
mark changes that need operator action.

**Removing** (`dnf remove vx-muro`, `apt-get remove vx-muro`) disables and
stops the service (the stop drains within `TimeoutStopSec`; under
`command_ack: queued` what is left stays in the spool) and keeps
`/etc/vx-muro` and the store. `apt-get purge vx-muro` also deletes
`/etc/vx-muro` and the state directory, `/var/lib/private/vx-muro` and
its `/var/lib/vx-muro` link: the store and the spool, irreversibly (see
[Uninstall](#uninstall)). RPM has no purge; delete them by hand. A
`data_dir` you moved elsewhere is never deleted by the package, and neither
is the certificate and private key `setup` wrote under
`/etc/puppetlabs/puppet/ssl/vx-muro/`: delete them, and revoke the
certificate on the CA, when vx-muro is gone for good.

### The FIPS build

Choose it when your site requires FIPS 140-3 cryptography; otherwise use
the standard build. It has its own files, `vx-muro-fips_<version>_linux_<arch>.rpm`,
`.deb` and `.tar.gz`, and an image tarball,
`vx-muro_<version>-fips_image_linux_<arch>.tar`. The package is named
`vx-muro-fips`, ships the same binary path and unit, and conflicts with
`vx-muro`: only one is installed at a time. To switch an installed build,
on EL use `dnf swap vx-muro ./vx-muro-fips_<version>_linux_<arch>.rpm` (and back
the same way, naming `vx-muro-fips`). The swap keeps the service running
and enabled; it still runs the old binary until you `systemctl restart
vx-muro`. On Debian and Ubuntu:

- `dpkg -i <other build's .deb>` removes the installed build in its favour
  and keeps the service running and enabled. It still runs the old binary
  until you `systemctl restart vx-muro`.
- `apt-get install ./<other build's .deb>` removes the installed build first,
  as an ordinary removal: the service is **stopped and disabled** and the
  new package says it is neither enabled nor started. Run `systemctl enable
  --now vx-muro`. The configuration and the store are kept either way.

The FIPS build is in FIPS mode by itself, on any host:
`vx-muro --version` ends `fips140 v1.26.0-cd900eea on`; the `-cd900eea`
suffix is the snapshot of the module that Go records. It refuses to run outside
that mode: with `GODEBUG=fips140=off` in the environment (a unit drop-in,
say) every command except `--version`, `--help` and `help` exits 1 naming FIPS
(`preflight` exits 2, keeping 1 for calls found).
`GODEBUG=fips140=only` is allowed. In FIPS mode vx-muro also refuses
settings FIPS would silently ignore (`X25519` in `tls_groups`, `tls_min_version`
below `1.2`; see [configuration.md](configuration.md)).

The cryptography is Go's FIPS 140-3 Go Cryptographic Module **v1.26.0**.
That module is in process with NIST's CMVP, not validated. Certification
status belongs to that module; vx-muro does not claim any of its own. Check
the module's CMVP status before you rely on it in an audit.

## Get a certificate **[Puppet host]**

vx-muro authenticates with a certificate from the Puppet CA, and the
terminus connects to `https://localhost:<port>`, so the certificate must be
valid for `localhost`. Run `setup` as the user that will run `vx-muro
serve`, so that user owns the key:

```
vx-muro setup
```

`setup` generates a key (mode 0600) and a certificate request naming
`vx-muro.<this host's certname>` with the subject alternative names
`localhost` and that name, submits it to the CA, waits up to a minute for
it to be signed, checks the returned certificate, and then prints the
Puppet-side configuration. An existing key or certificate is never
overwritten, so it is safe to re-run: a file at the `cert` path that is not the
certificate for the key makes `setup` exit 1 and change nothing
([below](#use-a-certificate-and-key-you-already-have)). `--certname` must be lowercase
letters, digits, `-` and `.`, and must not start or end with `.`. It reads
the CA address, certname, SSL directory and trust bundle from `puppet
config print`. The directories of `cert` and `key` must be on a file system
that supports hard links: `setup` links the new key and the signed certificate
into place, so that it never replaces a file.

The CA URL must be `https`, whether it comes from Puppet or `--ca-url`:
`setup` verifies the CA against the trust bundle, and refuses a redirect to a
URL that is not `https`.

If the CA does not sign automatically, `setup` prints the command to run on
the CA host (`puppetserver ca sign --certname ...`) as soon as it starts to
wait. Sign within the wait and it carries on; otherwise it exits 4, and you
sign, then run `vx-muro setup` again. If the CA refuses to sign, see [If the
CA refuses `localhost`](#if-the-ca-refuses-localhost-exit-2-or-4).

### Write the service configuration

Add `--write-config <file>` to also save the resolved configuration, for a
host where `vx-muro serve` runs from a packaged install under its own
service user instead of as the Puppet user. Run `setup` as root:

```
sudo env PATH=/usr/local/bin:/usr/bin:/bin:/opt/puppetlabs/bin \
  vx-muro setup --write-config /etc/vx-muro/vx-muro.yaml
```

`setup` finds `puppet` only on `PATH`, and sudo's `secure_path` usually
omits `/opt/puppetlabs/bin`.

The file holds the six keys derived from Puppet (`site`, `cert`, `key`,
`trust_bundle`, `crl_source`, `identity_map`) and every key you set by flag
or `--config`, so `vx-muro serve --config /etc/vx-muro/vx-muro.yaml`
needs no `puppet` binary. It is written only after the certificate step succeeds (never on
exit 2 to 4), as mode 0600, and checked with the same loader as `vx-muro
config check` before it appears. An existing file is kept and setup says so
on stderr; delete it first to regenerate. A symlink at that path is refused
(exit 1). [Run by hand](#run-by-hand), as the user that owns the key, needs
no flag.

### Exit codes

| Code | Meaning |
|---|---|
| 0 | Done: certificate in place, configuration printed. |
| 1 | Usage or other error (message on stderr). This includes a file at the `cert` path that is not the certificate for the key: nothing is changed ([below](#use-a-certificate-and-key-you-already-have)). |
| 2 | The CA refused the `localhost` alternative name. The remedy is printed (below). |
| 3 | `puppetdb.conf` sets `include_catalog_edges = false`. Remove the setting or set it to `true`. |
| 4 | Request submitted but not signed within `--wait` (default 60s; `0` does not wait). Sign it on the CA, then re-run. If the CA refuses to sign it, see [below](#if-the-ca-refuses-localhost-exit-2-or-4). |

### If the CA refuses `localhost` (exit 2 or 4)

By default a Puppet CA refuses a request whose alternative names go beyond
its own subject (`allow-subject-alt-names: false`). Set
`allow-subject-alt-names: true` in the CA's `ca.conf`
(`/etc/puppetlabs/puppetserver/conf.d/ca.conf`), restart puppetserver,
and re-run `vx-muro setup`. If it then exits 4, sign the request and run it
again. Once the certificate is signed, you should set `allow-subject-alt-names`
back to `false` and restart puppetserver again: left on, it lets later requests
carry extra names, which with autosigning could name another host.

- A CA that does not sign automatically takes the request, so `setup` exits
  4, and refuses at `puppetserver ca sign` instead, giving the reason only in
  `puppetserver.log`. Set the setting, restart puppetserver and sign again.
- `puppetserver ca generate --subject-alt-names localhost` on the CA host is
  no way round it: the CA refuses that request too.
- `setup` knows this refusal by the CA's wording. If a CA words it otherwise,
  `setup` exits 1 instead of 2, shows the CA's message and, when the CA holds
  neither a certificate nor a request for the name, names this setting as a
  possible cause.

`setup` never changes CA settings.

### Use a certificate and key you already have

Copy the pair to the configured `cert` and `key` paths (by default
`<ssldir>/vx-muro/vx-muro.pem` and `vx-muro.key`; `puppet config print
ssldir`). The key should be mode 0600, and owned by the user that runs
vx-muro, or by root with the packaged unit. `setup` and `serve` warn, and carry
on, when users other than its owner and group can access the key; group access
is not warned about, since systemd credentials and Kubernetes `fsGroup` use it.
Under the packaged unit `serve` sees systemd's copy of the key, so only `setup`
checks the file itself.

Then run `vx-muro setup`. It finds the pair, requests nothing from the CA
and prints the Puppet configuration. With `--write-config` it also writes
the service configuration. If the pair would not work, `setup` prints a
warning with the reason and still exits 0
([Replace the certificate](#replace-the-certificate)).

A file at the `cert` path that is not the certificate for the key (another
key's, no key at the `key` path, or not readable as a certificate) is refused:
`setup` exits 1 without contacting the CA or writing anything, since the path
may name another service's certificate. Correct `--cert` or `--key`. To
request a new certificate instead, remove that file and re-run; if the CA
already signed one for another key, first run `puppetserver ca clean
--certname vx-muro.<host>` on the CA host.

### Replace the certificate

An expired certificate, or one `setup` warns about, is not replaced by
re-running `setup` alone: it matches the key, so nothing is requested, and
the CA would hand out the same one again.

1. Make sure the CA accepts the new request **before** you revoke anything:
   its `ca.conf` must set `allow-subject-alt-names: true` (the default is
   `false`; restart puppetserver after changing it). With `false` the CA
   refuses the `localhost` name ([above](#if-the-ca-refuses-localhost-exit-2-or-4)),
   and vx-muro is left with a revoked certificate.
2. On the CA host, revoke the certificate and remove it from the CA. From
   then on Puppet can refuse the one still being served, so do the remaining
   steps at once:

   ```
   puppetserver ca clean --certname vx-muro.<host>
   ```

3. Remove the certificate file (`cert`, by default
   `<ssldir>/vx-muro/vx-muro.pem`). Keep the key, also one copied from the
   CA host; `setup` uses it again.
4. Re-run `vx-muro setup` with the flags used the first time. If it exits 4,
   sign the request and run it again.
5. Restart vx-muro, which loads the certificate only at start. You should
   then set `allow-subject-alt-names` back to `false` and restart puppetserver
   again.

### Without Puppet on the host

If the `puppet` binary is not on `PATH`, `setup` and `serve` cannot derive
their defaults. Pass the CA address and certname, and set every setting
that has a Puppet-derived default (`site`, `cert`, `key`, `trust_bundle`,
`crl_source`, `identity_map`) in a config file or as flags. A missing one
stops startup and names the key. A flag-only invocation looks like this (if
the CA is unreachable, it fails at the CSR step with exit 1, having written
only the key):

```
vx-muro setup --ca-url https://ca.example.com:8140 --certname vx-muro.example.com \
  --site puppet.example.com --cert /path/vx-muro.pem --key /path/vx-muro.key \
  --trust-bundle /path/ca.pem --crl-source /path/crl.pem \
  --identity-map puppet.example.com=compiler
```

## Configure Puppet **[Puppet host]**

`vx-muro setup` prints these; apply them to the server. The port is that
of the effective `listen` setting (`--listen`, the `--config` file, or the
default 8081). The paths below are those of an All-In-One install; `setup`
names the files in the directory of the `puppetdb.conf` it checked
(`<puppet confdir>`, or that of `--puppetdb-conf`).

1. `/etc/puppetlabs/puppet/puppetdb.conf`:

   ```
   [main]
   server_urls = https://localhost:8081
   ```

2. `/etc/puppetlabs/puppet/routes.yaml`:

   ```
   ---
   server:
     facts:
       terminus: puppetdb
       cache: yaml
   ```

3. `/etc/puppetlabs/puppet/puppet.conf`, in the `[server]` section:

   ```
   storeconfigs = true
   storeconfigs_backend = puppetdb
   ```

4. **Remove `puppetdb` from the server's `reports` setting.** vx-muro keeps
   no reports and answers each `store report` command with 400, which the
   terminus logs as an error on every agent run. (The one exception is the
   [beside-OpenVoxDB layout](operations.md#running-beside-openvoxdb), where
   `puppetdb` stays.)

## Write a configuration file

vx-muro runs with no file, using the Puppet-derived defaults. Most sites
add one to map [reader
certificates](operations.md#a-reader-certificate) and tune lifetimes. For
example:

```yaml
# /etc/vx-muro/vx-muro.yaml
site: puppet.example.com
data_dir: /var/lib/vx-muro
identity_map:
  puppet.example.com: compiler      # the Puppet server's own certificate
  grapher.example.com: reader       # a client that may read /v1
```

Every key is in [configuration.md](configuration.md). Give every file
setting (`cert`, `key`, `trust_bundle`, `crl_source` when it is a file,
`data_dir`, `command_spool_path`) as an absolute path: a service manager
starts vx-muro in a working directory of its own, not yours. Unknown keys or
invalid values stop the service, naming the key. Check a file without
starting anything:

```
vx-muro config check /etc/vx-muro/vx-muro.yaml
```

It prints every resolved value, and a WARN line for each security-relaxing
setting.

The `compiler` role may use `/pdb`; the `reader` role may use `/v1`. A
reader sees **every host's whole catalog**, including any secret a manifest
did not wrap in `Sensitive`: granting it equals granting read access to
PuppetDB. A certificate whose certname is not in `identity_map` (valid
agent certificates included) or that is revoked is refused during the TLS
handshake; a mapped certificate using the other role's paths gets 403.

## Run under systemd

The unit `packaging/systemd/vx-muro.service` runs vx-muro as a transient
user (`DynamicUser=yes`) in a sandbox, and needs systemd 248 or later (EL9
and later, Debian 12, Ubuntu 22.04; not EL8). The service user does not need
to read the configuration file, certificate or key where they are: systemd
copies the configuration file, certificate and key into the unit's private credentials directory
(`$CREDENTIALS_DIRECTORY`) when it starts, and vx-muro is
started with `--config`, `--cert` and `--key` pointing there. The `cert` and
`key` in the configuration file keep their real paths, so root can still run
`vx-muro config check`. `data_dir` (default `/var/lib/vx-muro`) is
created by systemd under `/var/lib/private/vx-muro`, mode 0700.

Install from the release tarball or a source build, as root **[Puppet
host]**. In the tarball, `vx-muro` and `systemd/vx-muro.service` sit in the
directory it unpacks to; in a source tree they are `bin/vx-muro` and
`packaging/systemd/vx-muro.service`.

1. From a tarball, [check it](#check-what-you-built), unpack it
   (`tar -xzf vx-muro_<version>_linux_<arch>.tar.gz`) and
   `cd` into the directory that makes. Then
   install the binary and the unit. `ExecStart` is the only line to change if
   the binary lives elsewhere:

   ```
   install -m 0755 vx-muro /usr/local/bin/vx-muro
   sed 's#/usr/bin/vx-muro#/usr/local/bin/vx-muro#' systemd/vx-muro.service \
     > /etc/systemd/system/vx-muro.service
   install -d -m 0700 /etc/vx-muro
   ```

2. Get the certificate and write the configuration ([Write the service
   configuration](#write-the-service-configuration);
   [`packaging/vx-muro.yaml.example`](https://github.com/voxpupuli/vx-muro/blob/main/packaging/vx-muro.yaml.example)
   shows the keys), then [configure Puppet](#configure-puppet-puppet-host):

   ```
   vx-muro setup --write-config /etc/vx-muro/vx-muro.yaml
   ```

3. Start the service. The unit starts only when
   `/etc/vx-muro/vx-muro.yaml` exists (`AssertPathExists=`):

   ```
   systemctl daemon-reload
   systemctl enable --now vx-muro
   ```

4. Check it, then [check that it works](#check-that-it-works):

   ```
   systemctl status vx-muro
   journalctl -u vx-muro
   ```

**After renewing or reissuing the certificate or key, run `systemctl
restart vx-muro`.** systemd copies them when the unit starts and vx-muro
loads them once, so it keeps serving the old pair until then, and compilers
are locked out once the old certificate expires or is revoked. This applies
to package installs too. To see when the certificate being served expires
(use your `listen` address):

```
openssl s_client -connect 127.0.0.1:8081 </dev/null 2>/dev/null \
  | openssl x509 -noout -enddate
```

The metric `vx_muro_server_certificate_expiry_timestamp_seconds` and the
`tls` record logged at start give the same date. [Replace the
certificate](#replace-the-certificate) has the steps to get a new one.

The same `openssl x509 -noout -enddate` with `-in <cert>` reads the file on
disk; if the two dates differ, the service has not been restarted.

Site changes go in a drop-in (`systemctl edit vx-muro`) or, where noted, a
full copy; never edit the shipped file:

- A certificate or key at another path: change its `LoadCredential=` line
  with `systemctl edit --full vx-muro`, which edits a full copy of the unit.
- A `data_dir` or `command_spool_path` outside `/var/lib/vx-muro`: the
  service user is transient and `ReadWritePaths=` does not make a path
  writable for it. Add a directory under `/var/lib` with
  `StateDirectory=vx-muro <name>` (systemd creates `/var/lib/private/<name>`
  with a `/var/lib/<name>` symlink) and set `data_dir: /var/lib/<name>`. Put
  the data on another disk by mounting it at `/var/lib/private/<name>`.
- A CRL file or CA bundle the service cannot read: both are read in place,
  and the sandbox hides only `/home`, `/root`, `/run/user`, `/tmp` and
  `/var/tmp` (the last two are private to the service) and files that are not
  world-readable. Make the file world-readable, move it, or point
  `crl_source` at the CA's CRL URL.
- systemd itself inside a container whose PID 1 lacks `CAP_SYS_PTRACE`
  (podman's or Docker's default capabilities): the start fails with
  `status=217/USER` ("Failed to set up user namespacing"), because
  `ProtectProc=invisible` hides the process systemd must configure. Add a
  drop-in with `[Service]` and `ProtectProc=default`. Hosts and VMs need no
  change.
- A larger `write_timeout`: raise `TimeoutStopSec=` above `2 x write_timeout
  + 30` seconds plus queue stop and store close. The unit sets 120 (the
  default `write_timeout` needs 70).

After a failed start, systemd retries every 10 s and gives up after five
failures in 300 s (a bad configuration, a schema mismatch or a taken port
should not loop). Fix the cause, then `systemctl reset-failed vx-muro` and
start it again.

## Run the container

### Get the image

No image is published yet. `task release:snapshot` builds one per platform
(linux/amd64, linux/arm64) from the release binaries and saves it to
`dist/vx-muro_<version>_image_linux_<arch>.tar`, with an SPDX SBOM beside
it (`.sbom.json`); building needs Docker Buildx or podman's `docker`
command (`podman-docker`). `dist/image-checksums.txt` lists their sha256
sums and is signed like `checksums.txt`, with nothing sent to a transparency
log. Check a tarball before loading it, on the build host, at the root of the
checkout ([what this proves](#check-what-you-built)):

```
.tools/bin/cosign verify-blob --key .test-output/release/cosign.pub \
  --bundle dist/image-checksums.txt.sigstore.json --rekor-threshold=0 dist/image-checksums.txt
(cd dist && sha256sum -c --ignore-missing image-checksums.txt)
```

To load it on another host, copy `dist/image-checksums.txt` with the tarball
and check the copy there with `sha256sum -c --ignore-missing
image-checksums.txt`. Load it (drop `dist/` for a copy):

```
podman load -i dist/vx-muro_<version>_image_linux_amd64.tar
```

### Write the configuration

The image is `ghcr.io/voxpupuli/vx-muro:<version>-amd64` (or `-arm64`): a
distroless base with no shell, running `vx-muro serve --config
/etc/vx-muro/vx-muro.yaml` as UID and GID 65532. There is no `puppet`
command in it, so the configuration must set all six Puppet-derived keys
(`site`, `cert`, `key`, `trust_bundle`, `crl_source`, `identity_map`), or
vx-muro exits naming the first one missing. `vx-muro setup
--write-config` on the Puppet host writes them (see [Write the service
configuration](#write-the-service-configuration)); point the paths at the
mounts below. `listen` must not be loopback, or nothing outside the
container reaches it:

```yaml
site: puppet.example.com
listen: 0.0.0.0:8081
metrics_listen: 0.0.0.0:9150
cert: /etc/vx-muro/tls/vx-muro.pem
key: /etc/vx-muro/tls/vx-muro.key
trust_bundle: /etc/vx-muro/tls/ca.pem
crl_source: /etc/vx-muro/tls/crl.pem   # or the CA's https:// CRL URL
identity_map:
  puppet.example.com: compiler
```

`metrics_listen` on all interfaces is logged as insecure: metrics have no
authentication. Publish that port only to loopback or a trusted network,
as below.

| Path | Mount | Holds |
|---|---|---|
| `/etc/vx-muro/vx-muro.yaml` | file, read-only | the configuration |
| `/etc/vx-muro/tls` | directory, read-only | certificate, key, CA bundle, CRL file |
| `/var/lib/vx-muro` | volume, writable | the store, the CRL marks, and the spool under `command_ack: queued` |
| `/tmp` | tmpfs | SQLite's temporary files when the root file system is read-only |

### Set ownership

UID 65532 must be able to read the key and the configuration: make them
mode 0600 (or 0400) and owned by 65532, not world-readable. With rootless
podman, `podman unshare chown 65532:65532 <file>` sets the owner as the
container sees it. A new named volume at `/var/lib/vx-muro` takes the
owner of the image's directory there (65532); a host directory must be
owned by 65532 itself (with rootless podman, `podman unshare chown
65532:65532 <dir>`). The store is written mode 0600.

### Run and stop

```
podman run -d --name vx-muro \
  --read-only --tmpfs /tmp --cap-drop=ALL --security-opt=no-new-privileges \
  --stop-timeout 120 \
  -p 8081:8081 -p 127.0.0.1:9150:9150 \
  -v /srv/vx-muro/vx-muro.yaml:/etc/vx-muro/vx-muro.yaml:ro \
  -v /srv/vx-muro/tls:/etc/vx-muro/tls:ro \
  -v vx-muro-data:/var/lib/vx-muro \
  ghcr.io/voxpupuli/vx-muro:<version>-amd64
```

Stop it with `podman stop -t 120 vx-muro` (`docker stop -t 120`); the
`--stop-timeout` above makes 120 s the default. The default of 10 s kills
vx-muro while it drains: it needs about twice `write_timeout` plus 30 s
(70 s by default, plus queue stop and store close; see [Stopping
vx-muro](operations.md#stopping-vx-muro)). TLS defaults are those of
any other install (TLS 1.3, hybrid post-quantum key exchange preferred).
Then [configure Puppet](#configure-puppet-puppet-host) and [check that it
works](#check-that-it-works).

## Install on Kubernetes (Helm)

The chart in `charts/vx-muro` runs that image as one pod (a single writer)
behind a ClusterIP Service that compilers reach on 8081 (mTLS) and
Prometheus on 9150. Every value is in its
[README](https://github.com/voxpupuli/vx-muro/blob/main/charts/vx-muro/README.md); running it is in
[kubernetes.md, "Kubernetes"](kubernetes.md#kubernetes). Helm 4 is what the
chart is tested with (`task tools` installs the pinned one into
`.tools/bin`).

1. **Get the image into the cluster.** Nothing is published: load the
   snapshot tarball ([Get the image](#get-the-image)) into the nodes, for
   example on minikube:

   ```
   minikube image load dist/vx-muro_<version>_image_linux_amd64.tar
   ```

2. **Pick the release name and namespace.** They make the Service name the
   certificate must carry: the release name when it contains `vx-muro`,
   else `<release>-vx-muro`. With release `vx-muro` in namespace
   `puppet`, the names are `vx-muro`, `vx-muro.puppet.svc` and
   `vx-muro.puppet.svc.cluster.local`.

3. **Issue the certificate on the Puppet CA [Puppet host]** with those
   names, and store it with the CA bundle in a Secret. The CA's `ca.conf`
   must set `allow-subject-alt-names: true`, or it refuses the names with HTTP
   409, "which are disallowed"
   ([why](#if-the-ca-refuses-localhost-exit-2-or-4)). Restart puppetserver
   after changing it:

   ```
   # on the CA host
   puppetserver ca generate --certname vx-muro.puppet.svc \
     --subject-alt-names vx-muro,vx-muro.puppet.svc,vx-muro.puppet.svc.cluster.local
   # against the cluster; skip the first command if the namespace exists
   kubectl create namespace puppet
   kubectl -n puppet create secret generic vx-muro-tls \
     --from-file=tls.crt=<ssldir>/certs/vx-muro.puppet.svc.pem \
     --from-file=tls.key=<ssldir>/private_keys/vx-muro.puppet.svc.pem \
     --from-file=ca.crt=<ssldir>/certs/ca.pem
   ```

   Once the certificate is signed, set `allow-subject-alt-names` back to `false`
   and restart puppetserver again. Delete the key from the CA host once it is in
   the Secret if nothing else needs it there.

4. **Write the values** (`vx-muro-values.yaml`): the site, every compiler
   certname (and any reader), the CA's CRL URL, the Secret, and the image you
   loaded:

   ```yaml
   site: puppet.example.com
   identityMap:
     compiler1.example.com: compiler
     compiler2.example.com: compiler
   crl:
     source: https://puppet-ca.puppet.svc:8140/puppet-ca/v1/certificate_revocation_list/ca
   tls:
     existingSecret: vx-muro-tls
   image:
     tag: <version>-amd64
     pullPolicy: Never
   ```

5. **Install:**

   ```
   helm install vx-muro charts/vx-muro -n puppet -f vx-muro-values.yaml
   kubectl -n puppet rollout status deployment/vx-muro
   ```

   A missing or refused value fails here, before anything is created,
   naming it (for example `missing property 'site'`, or `at
   '/config/listen': false schema` for a key the chart sets itself).

6. **Point the compilers at it [Puppet host]**: `server_urls =
   https://vx-muro.puppet.svc:8081` in `puppetdb.conf` (a name in the
   certificate), then continue at [Configure Puppet](#configure-puppet-puppet-host)
   and [check that it works](#check-that-it-works), reaching the metrics with
   `kubectl -n puppet port-forward service/vx-muro 9150`.

## Run by hand

From a tarball, [check it](#check-what-you-built) first.

```
vx-muro serve --config /etc/vx-muro/vx-muro.yaml
```

Outside the shipped unit, vx-muro is a plain foreground process that logs to stderr; run it under
your service manager as the user that owns the key and `data_dir`, and
restart it after changing configuration. On `SIGTERM` or `SIGINT` it
finishes in-flight commands and exits, which takes about twice
`write_timeout` plus 30 s (70 s by default, plus queue stop and store
close): set systemd's `TimeoutStopSec`
or Kubernetes' `terminationGracePeriodSeconds` above that (see [Stopping
vx-muro](operations.md#stopping-vx-muro)).

It refuses to start if the first CRL load fails (see
[CRLs](operations.md#crls)), if the store was written by another schema
version, or if a port is taken. `data_dir` is created with mode 0700.

## Check that it works

This applies to every install method.

1. Restart the Puppet server so it reads the new configuration **[Puppet
   host]**.
2. Run an agent.
3. Check that vx-muro is receiving data:

   ```
   curl -s http://127.0.0.1:9150/metrics | grep -E '^vx_muro_(hosts|resources)'
   ```

`vx_muro_hosts{state="active"}` counts hosts that have checked in. An
empty store logs a WARN on every collection for its first `run_interval`;
that is expected (see [recovery](recovery.md#deleting-the-store)).

## Uninstall

Restore `puppetdb.conf`, `routes.yaml` and `puppet.conf`, restart the
Puppet server **[Puppet host]**, then remove vx-muro for the way you
installed it. What each method keeps, and what deleting the store costs, is in
[operations.md](operations.md#uninstalling).
