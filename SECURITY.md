# Security

## Reporting a vulnerability

Use GitHub private vulnerability reporting: open the repository's "Security"
tab and choose "Report a vulnerability". Do not open a public issue.

## Supported versions

vx-muro is pre-release. Only the latest `main` is supported.

## Threat model

### What is stored

Every host's whole catalog and facts, as sent, in a SQLite file in
`data_dir`. Under `command_ack: queued`, a second file holds commands not yet
stored. The stock terminus removes parameters marked `Sensitive` before it
sends a catalog. Any other secret, in a parameter or in a fact, is stored in
clear.

### Who can reach what

The API listener (`listen`, default loopback) requires a certificate from the
Puppet CA. The certificate's CN is its certname, and `identity_map` gives the
certname a role. vx-muro reads the map at start.

| Client | Can |
|---|---|
| `compiler` | Use `/pdb`: replace or deactivate **any** host's data, not only its own, and read every host's facts and exported resources. |
| `reader` | Use `/v1`, read-only: **every** host's whole catalog and facts. |
| Unmapped, revoked, other CA's, or no certificate | Nothing: the TLS handshake fails. |
| Anyone who can reach `metrics_listen` (default loopback: any local user) | Read the metrics: counts, timings, build versions, and CRL and certificate state. No certnames or catalog content. **No authentication and no TLS.** |

The Helm chart listens on all interfaces in its pod for both ports, and its
NetworkPolicy is off by default.

### What protects it

- **Mutual TLS** on every API connection, 1.3 by default.
- **Revocation.** Every client certificate chain is checked against the CA's CRL.
  vx-muro does not start without one, and closes open connections that a
  refresh finds revoked.
- **File modes.** The data directory is set to 0700 and the store's files to
  0600. `setup` writes the key and configuration as 0600, and `setup` and
  `serve` warn when a key is accessible to users other than its owner and group.
- **Sandbox.** The packaged systemd unit runs vx-muro as a transient user with
  no capabilities and a read-only file system outside its state and private
  temporary directories. It limits what a compromised vx-muro can do to the
  host, not who can read its data. It does not restrict outbound connections.
  Running by hand has no sandbox; [the container](docs/user/install.md#run-the-container)
  and the chart have their own limits.

### What it does not defend against

- **Root on the host** (or whoever controls the container or cluster): reads
  the store and the key, and can change the configuration.
- **A compromised CA.** It can issue a certificate for any mapped certname,
  and sign the CRL. The same applies to a CA that signs anyone's request for a
  mapped name, for example by autosigning.
- **A compromised compiler certificate.** Its holder has the `compiler` row
  above, including planting exported resources that agents then collect and
  apply. Remove it from `identity_map`, restart vx-muro, and revoke it.
  To trace what it sent, search vx-muro's logs for `sender` with its certname;
  `certname` in those records is the host each command was for. Of the
  commands stored, only deactivations are logged at the default level
  (`log_level: info`): set `log_level: debug` beforehand to record facts and
  catalogs too.
- **A stolen vx-muro key.** Whoever can also take over the address compilers
  connect to can pose as vx-muro to them.
- **Disk or backup theft.** Nothing is encrypted at rest. Purged and
  overwritten data may remain in the files: `secure_delete` is not enabled.
- **A late CRL.** A revocation applies only after `crl_source` has the new
  CRL and vx-muro has reloaded it (`crl_refresh_interval`, 15 minutes by
  default). That is the whole delay on the CA host, where Puppet's CA updates
  `hostcrl`, the default source, as it revokes; on other hosts the Puppet
  agent refreshes `hostcrl` about daily. A CRL past its next-update time is
  still enforced, not rejected. A CRL older than the newest one accepted from
  its CA is refused, after a restart too, from the record in `crl-marks.json`
  in `data_dir`. A new or emptied `data_dir` has no record, so its first start
  accepts any CRL the CA ever signed, as does a start after an operator
  deletes the file. A CRL whose record could not be written (logged at WARN)
  is protected only until vx-muro stops.
- **Overload.** There is no rate or connection limit. Reads of `/v1` are
  bounded in number and time, so a busy reader leaves compiles a read
  connection, but it still takes CPU from them.
- **A curious reader.** There is no per-host permission: a `reader` can read
  every host. Each read it is given is logged with its certname.

Details: [operations](docs/user/operations.md#crls) and
[architecture](docs/maintainer/architecture.md#tls-and-crl-design).
