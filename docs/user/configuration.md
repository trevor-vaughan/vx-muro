# Configuration

For operators; the [README](../../README.md) says what vx-muro is.
vx-muro reads one optional YAML file (`--config <file>`); every key can also
be given as a flag. A value comes from the first of:

1. the flag (`--node-ttl 3d`),
2. the YAML file (`node_ttl: 3d`),
3. the default: a built-in value, or, for six keys, a value derived from
   the local Puppet install with `puppet config print` (shown as `<from
   puppet: ...>` below). Without the `puppet` binary these six have no
   default and must be set, or startup stops and names the key.

Unknown keys, empty values and invalid values stop `serve`, `setup` and
`config check`, naming the key. A YAML null (`~` or `null`, also as a list
item or in a mapping) is an empty value; quote it (`"null"`) to mean the
text. A file holding more than one YAML document stops them too: any `---`
after the first document is refused, even with nothing after it.
`config check` reads only the configuration file: it does not open the
`cert`, `key`, `trust_bundle` or CRL files, so a certificate `serve` refuses
at start (an ML-DSA service certificate below TLS 1.3, or, in FIPS mode, a
key FIPS does not approve) still passes it.
Check a file without starting anything:

```
vx-muro config check /etc/vx-muro/vx-muro.yaml
```

`vx-muro setup --write-config <file>` writes the resolved Puppet-derived
keys and every key you set to such a file (mode 0600, never overwriting an
existing one), so the service needs no `puppet` binary at runtime; see
[install](install.md#write-the-service-configuration).

`config check` prints every resolved value, `key: value`, and a `WARN` line
for each security-relaxing setting. `vx-muro config defaults` prints every
key with its default and description. `serve` logs every resolved value at
INFO when it starts (`msg=setting`).

## Settings

<!-- Generated: `task docs:config` rewrites the rows between the markers. -->
<!-- config-table:start -->
| Key | Flag | Default | Description |
|---|---|---|---|
| `site` | `--site` | `<from puppet: certname>` | Site name: the site field of /v1 responses and the first part of every stable name. |
| `data_dir` | `--data-dir` | `/var/lib/vx-muro` | Directory holding the SQLite store. |
| `listen` | `--listen` | `127.0.0.1:8081` | mTLS listener for /pdb and /v1. |
| `metrics_listen` | `--metrics-listen` | `127.0.0.1:9150` | Plain-HTTP Prometheus listener. Non-loopback is insecure. |
| `cert` | `--cert` | `<from puppet: ssldir>/vx-muro/vx-muro.pem` | Server certificate (PEM). |
| `key` | `--key` | `<from puppet: ssldir>/vx-muro/vx-muro.key` | Server private key (PEM). |
| `trust_bundle` | `--trust-bundle` | `<from puppet: localcacert>` | CA bundle (PEM) that client certificates must chain to. |
| `crl_source` | `--crl-source` | `<from puppet: hostcrl>` | CRL file or URL checked for revoked clients. |
| `identity_map` | `--identity-map` | `{<from puppet: certname>: compiler}` | Mapping of client certname to role (compiler or reader). |
| `node_ttl` | `--node-ttl` | `7d` | A node with no commands for this long is expired. |
| `node_purge_ttl` | `--node-purge-ttl` | `14d` | A deactivated or expired node is purged after this long. Must not be below node_ttl. |
| `collection_staging_timeout` | `--collection-staging-timeout` | `10m` | How long staged collection records wait for their catalog. |
| `write_timeout` | `--write-timeout` | `20s` | A command not committed within this long gets 503. |
| `command_ack` | `--command-ack` | `committed` | When a command is answered 200: committed (checked and stored), or queued (received and written to the spool, command_spool_path, as PuppetDB does: the document is checked after the 200 and dropped if invalid; spooled commands survive a restart or crash, not necessarily a power loss). |
| `command_queue_size` | `--command-queue-size` | `268435456` | With command_ack queued: most bytes of spooled commands (bodies as received, with their certnames, senders and each catalog's staged collection records), and of commands held in memory until stored (as the most that decoding them can take, with those records); a command arriving to a full spool waits for room up to write_timeout, then gets 503. |
| `command_spool_path` | `--command-spool-path` | `<data_dir>/spool.db` | With command_ack queued: the SQLite file that holds commands answered 200 and not yet stored. Not used, nor created, under committed. |
| `memory_limit` | `--memory-limit` | `off` | Soft limit on the process's memory in bytes (Go's runtime/debug.SetMemoryLimit): near it the garbage collector works harder, using up to about half the CPU, rather than letting memory grow. off: none. |
| `crl_refresh_interval` | `--crl-refresh-interval` | `15m` | How often the CRL is reloaded. |
| `run_interval` | `--run-interval` | `30m` | Expected agent run interval. |
| `max_request_bytes` | `--max-request-bytes` | `33554432` | Largest accepted request body in bytes, compressed or decompressed. |
| `max_page_size` | `--max-page-size` | `1000` | Largest page a /v1 list returns. |
| `max_walk_depth` | `--max-walk-depth` | `10` | Deepest edge walk a /v1 request may ask for. |
| `max_read_connections` | `--max-read-connections` | `4` | Most SQLite connections open at once for /v1 and facts reads. |
| `tls_min_version` | `--tls-min-version` | `1.3` | Minimum TLS version of the listener and of vx-muro's own TLS clients (CRL fetch, setup's CA client; these never go below 1.2): 1.0, 1.1, 1.2 or 1.3. 1.2 is an opt-down for clients without TLS 1.3. Below 1.2 is insecure. |
| `tls_groups` | `--tls-groups` | `<X25519MLKEM768,SecP256r1MLKEM768,SecP384r1MLKEM1024,X25519,secp256r1,secp384r1,secp521r1; X25519 left out in FIPS mode>` | TLS key exchange groups offered by the listener and vx-muro's own TLS clients, as a list or comma-separated: X25519MLKEM768, SecP256r1MLKEM768, SecP384r1MLKEM1024, MLKEM1024, X25519, secp256r1, secp384r1, secp521r1. Order has no effect: Go prefers post-quantum hybrids, then a group the client already sent a key share for, then secp384r1, secp521r1, X25519 and secp256r1 (Go 1.27.5; GODEBUG=tlsdemote256ecc=0 restores X25519 first). A list with only post-quantum groups needs tls_min_version 1.3; one with none is insecure. |
| `log_level` | `--log-level` | `info` | debug, info, warn or error. |
| `log_format` | `--log-format` | `json` | json or text. |
<!-- config-table:end -->

## Value syntax

- **`site`**: a name, not a URL part: `/v1` paths do not contain it. It is
  the `site` field of `/v1` responses and the first part of every stable
  `name` (`<site>/<certname>`, `<site>/<certname>/<Type[title]>`).
- **Durations** (`node_ttl`, `write_timeout`, ...): Go syntax (`20s`,
  `15m`, `36h`) or whole or fractional days with a `d` suffix (`7d`). Must
  be positive.
- **Integers** (`max_request_bytes`, `command_queue_size`, `max_page_size`,
  `max_walk_depth`, `max_read_connections`): positive decimal.
  `max_request_bytes` is at most 9223372036854775806, one below the largest
  64-bit integer.
- **`memory_limit`**: `off` (the default) or a positive number of bytes
  (`3221225472`, not `3GiB`). See [Memory](reference.md#memory).
- **`command_ack`**: `committed` or `queued`.
- **`command_spool_path`**: a file path. It must not be the store's own
  file (`vx-muro.db`, `-wal` or `-shm`) nor `crl-marks.json` or
  `crl-marks.json.tmp` in `data_dir`; the default is `spool.db` in
  `data_dir`.
- **Addresses** (`listen`, `metrics_listen`): `host:port`, port a number
  from 1 to 65535; the host may be empty.
  The two must not collide, and `config check` refuses a pair that does: the
  same port with either host a wildcard (empty, `0.0.0.0` or `::`; `0.0.0.0`
  takes IPv6 addresses too), or with the same address or name. `localhost`
  counts as `127.0.0.1`; other names are compared as text, not resolved.
- **`identity_map`**: in YAML a mapping of client certname to role; as a
  flag, `--identity-map name=role,name=role`. Roles are `compiler` (may
  use `/pdb`) and `reader` (may use `/v1`). Setting it replaces the
  default, which maps the Puppet server's own certname to `compiler`, so
  keep that entry when you add readers. It must not be empty, and no
  certname may be empty or blank. A certificate that is not in the map is
  refused in the TLS handshake; a mapped one using the other role's paths
  gets 403.
- **`crl_source`**: a file path or an `https://` URL (see
  [CRLs](operations.md#crls)); any other `scheme://`, `file://` included, is
  refused, by `config check` too, and so is a value that starts with `http:`
  or `https:` without `//` after it. Credentials in a URL are hidden in logs
  and in `config check`: user and password show as `xxxxx`, and any query or
  fragment shows as `?…` or `#…`. A URL that cannot be shown safely shows as
  `<unparseable URL>`, and a failed fetch from it omits the cause: one that is
  malformed (no scheme, as in `https//…`), or has an `@` anywhere but after
  the user and password. Percent-encode `/`, `?`, `#` and `@` in a password. A
  valid URL with an `@` in its path or query is still used, only not shown.
- **`tls_min_version`**: `1.0`, `1.1`, `1.2` or `1.3`; default `1.3`. It
  applies to the listener and to vx-muro's own TLS clients (the HTTPS CRL
  fetch and `setup`'s Puppet CA client), except that those clients never go
  below `1.2`: `1.0` and `1.1` are for legacy listener clients only. Set
  `1.2` only for a client that cannot do TLS 1.3 (see
  [TLS](operations.md#tls)).
- **`tls_groups`**: the TLS key exchange groups vx-muro offers, on the
  listener and in its own TLS clients. In YAML a list
  (`tls_groups: [X25519MLKEM768, secp256r1]`) or a comma-separated string;
  as a flag, `--tls-groups X25519MLKEM768,secp256r1`. Names are the IANA
  names OpenSSL's `-groups` also takes, spelled exactly so:

  | Name | Kind |
  |---|---|
  | `X25519MLKEM768` | post-quantum hybrid (X25519 + ML-KEM-768) |
  | `SecP256r1MLKEM768` | post-quantum hybrid (P-256 + ML-KEM-768) |
  | `SecP384r1MLKEM1024` | post-quantum hybrid (P-384 + ML-KEM-1024) |
  | `MLKEM1024` | post-quantum, ML-KEM-1024 alone; not in the default |
  | `X25519`, `secp256r1`, `secp384r1`, `secp521r1` | classical |

  - **Default:** the three hybrids and the four classical groups. In FIPS
    mode (`GODEBUG=fips140=on`) it leaves out `X25519`, which FIPS does not
    approve. `GODEBUG=tlsmlkem=0` in the environment cannot remove the
    hybrids.
  - **Which group is used:** the order you write does not affect it. Go
    takes the first of these that both sides support:
    1. a hybrid;
    2. a group the client already sent a key share for (a TLS 1.3 client
       such as JDK 21 or OpenSSL 3.0 sends an `X25519` share, so it gets
       `X25519`);
    3. its own order: `secp384r1`, `secp521r1`, `X25519`, `secp256r1`.
  - **Who gets to the third step,** and so negotiates `secp384r1`: TLS 1.2
    clients, which send no key shares, and TLS 1.3 clients whose shares are
    all refused (a HelloRetryRequest, as with a client that sends only an
    `X25519` share while vx-muro runs in FIPS mode).
  - **Older order:** `GODEBUG=tlsdemote256ecc=0` in the environment restores
    `X25519`, `secp256r1`, `secp384r1`, `secp521r1` for the third step.
  - **Refused:** an unknown name (the error lists the valid ones), an empty
    list and a repeated name.
- **`log_level`**: `debug`, `info`, `warn` or `error`, in any case; offsets
  such as `error+4` are refused. **`log_format`**: `json` or `text`. Logs go to
  stderr.

## Relationships between keys

- `node_purge_ttl` must not be below `node_ttl`.
- `write_timeout` should stay under the terminus's `server_url_timeout`
  (30 s unless `puppetdb.conf` on the Puppet server sets it), so vx-muro
  answers 503 before the terminus gives up. It also sets how long a stop can take, at most twice it plus 30 s
  ([Stopping vx-muro](operations.md#stopping-vx-muro)), and under
  `command_ack: queued` it should stay above SQLite's 5 s `busy_timeout`
  ([why](reference.md#acknowledging-commands-committed-or-queued)).
- `run_interval` should match your agents' `runinterval`. It sets how long
  a new store logs a warning on each collection (see
  [Deleting the store](recovery.md#deleting-the-store)).
- `max_request_bytes` bounds a request body both compressed and after
  decompression; larger ones get 413, except that under
  `command_ack: committed` a `deactivate_node` whose headers do not announce
  its size gets 400. What a document holds has fixed limits too, and one over
  them gets 400:
  - a resource parameter or fact may nest at most 100 objects and arrays;
  - a host's facts may take at most 128 MiB in memory, each value counted as
    its path (which repeats the name of everything that encloses it), its text
    and 160 bytes. That is over 500,000 ordinary values;
  - a catalog's items may take at most 256 MiB in memory besides their text:
    480 bytes for a resource, 384 for an edge, 64 for a tag, 96 for a
    parameter or a key within one. A catalog of 50,000 resources and 100,000
    edges (27 MB) counts as 86 MB. The size of a file's content does not
    matter. Only a catalog of several times that, with `max_request_bytes`
    raised to let it in, can reach the limit;
  - the collections of one compile may take at most 256 MiB in memory: 128
    bytes for each resource each query matched, and 1 KiB and its filter's
    text for each query. That is some two million matches, where a host that
    collects one type from 10,000 others has 10,000. Under
    `command_ack: queued` they must also take at most 64 MiB, and at most
    `command_queue_size`, in the spool: 75 bytes a
    match besides its type and title, so some 600,000 matches with short
    titles. A catalog repeats the type and title of all it collected, so with
    the default `max_request_bytes` only collections that match the same
    resources again and again reach 64 MiB; with `max_request_bytes` raised
    well above that, one very large catalog can too. The catalog is refused,
    and what was collected for it forgotten;
  - a `deactivate_node` document may take at most 64 KiB;
  - a command's certname may take at most 255 bytes, the longest a file name
    can be: Puppet names files after the host.
- Under `command_ack: committed` the commands in progress share 256 MiB of
  memory, each counted as the most that decoding it can take (an ordinary
  catalog about 8 times its decompressed size) and what its host's
  collections matched, and 64 MiB for bodies being received, decompressed.
  Under `queued` the same holds for commands until they are spooled, with
  bodies as sent and no decoding. These are fixed. A command that does not fit
  waits its turn up to `write_timeout`, then gets 503; one larger than all of
  it runs alone ([Memory](reference.md#memory)).
- `write_timeout` also ends a command that has not arrived in full by then.
- `command_queue_size` (bytes, like `max_request_bytes`) and
  `command_spool_path` apply only with `command_ack: queued`; under
  `committed` the spool file is never created. In that mode a malformed
  command is answered 200 and dropped afterwards, as PuppetDB does; what
  else the mode trades away is in
  [Acknowledging
  commands](reference.md#acknowledging-commands-committed-or-queued).
  `command_queue_size` also bounds the memory queued commands hold; plan
  for up to about six times its value beyond what `committed` uses.
- `memory_limit` is a soft limit, not a ceiling: set it to about 80% of
  the memory limit your service manager enforces
  ([Memory](reference.md#memory)).
- `tls_groups` with only post-quantum groups needs `tls_min_version: 1.3`
  (hybrids exist only in TLS 1.3, so every TLS 1.2 client would fail). Such
  a list with a lower `tls_min_version` is refused at start.
- A service `cert` with an ML-DSA key needs `tls_min_version: 1.3` (ML-DSA
  has no TLS 1.2 signature scheme) and is refused at start otherwise.
  vx-muro accepts ML-DSA-signed client certificates, CA certificates and
  CRLs but never requests or issues them. [The FIPS
  build](install.md#the-fips-build) supports ML-DSA too, on its module
  v1.26.0; a binary you build yourself on the older v1.0.0 does not, and
  refuses a certificate or trust bundle holding one.
- In FIPS mode (the FIPS build, or any build run with `GODEBUG=fips140=on`)
  these are refused at start:
  - an explicit `X25519` in `tls_groups`, rather than silently dropped by
    Go. The default list already leaves it out there; use
    [the NIST-only recipe](#restricting-tls-key-exchange) for the same
    intent.
  - `tls_min_version` below `1.2`.
  - a service certificate or trust-bundle CA whose key FIPS does not approve
    (approved: RSA of 2048 bits or more, ECDSA P-256, P-384 or P-521,
    Ed25519, ML-DSA). Only `serve` checks this: `config check` does not read
    those files.
- `listen` and `metrics_listen` default to loopback. The metrics listener is
  plain HTTP.

## Security-relaxing settings

These are allowed, but logged at WARN when the service starts, shown as
`WARN` by `config check` and `setup`, and counted in the gauge
`vx_muro_insecure_settings`:

- `tls_min_version` below `1.2`.
- `tls_groups` with no post-quantum group (traffic recorded now could be
  decrypted later by a quantum computer).
- `metrics_listen` on a non-loopback address (metrics are unauthenticated
  plain HTTP).

Alert on `vx_muro_insecure_settings > 0` to hear when someone sets one.

## Restricting TLS key exchange

The default suits most sites: every peer that can do a post-quantum hybrid
gets one, and every other peer still connects with a classical group. Two
restrictions are common:

- **Post-quantum only.** Refuses every classical peer, which today
  includes the Puppet server's own compilers (their JVM does not offer a
  hybrid; see [TLS](operations.md#tls)), so vx-muro would receive no
  commands:

  ```yaml
  tls_groups: [X25519MLKEM768, SecP256r1MLKEM768, SecP384r1MLKEM1024]
  tls_min_version: "1.3"
  ```

- **NIST curves only**, for FIPS assessors who do not accept an X25519
  hybrid:

  ```yaml
  tls_groups: [SecP256r1MLKEM768, SecP384r1MLKEM1024, secp256r1, secp384r1]
  ```

## Example

This example passes `vx-muro config check`. Every key here has a default;
keep only what you change.

```yaml
site: puppet.example.com
data_dir: /var/lib/vx-muro
listen: 127.0.0.1:8081
metrics_listen: 127.0.0.1:9150
identity_map:
  puppet.example.com: compiler
  grapher.example.com: reader
node_ttl: 7d
node_purge_ttl: 14d
run_interval: 30m
log_format: json
```
