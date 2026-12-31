# vx-muro reference

For operators of a running service ([project README](../../README.md)): the
metrics and suggested alerts, the log messages, what a `200` to a command means
(`command_ack`), memory and sizing.
What you do step by step, and troubleshooting, is in
[operations.md](operations.md); recovering the store, the CRL marks or the
spool is in [recovery.md](recovery.md).

## Metrics

All are on `metrics_listen`. The gauges read from the store and the
[spool](#acknowledging-commands-committed-or-queued) (the file that holds
queued commands), `vx_muro_hosts`, `vx_muro_resources`,
`vx_muro_store_age_seconds` and `vx_muro_command_queue_*`, are refreshed by
a scrape at most once a second, so scrapes closer together than that see the
same values.

| Metric | Type | What it tells you |
|---|---|---|
| `vx_muro_command_duration_seconds{command}` | histogram | Time to decode and commit one command (`replace_facts`, `replace_catalog`, ...); appears after the first command. With `command_ack: queued`, from its acceptance into the spool (just before the `200`) to the commit, so the wait in the queue is included. |
| `vx_muro_commands_refused_total{reason}` | counter | Commands refused with 4xx, by reason: `store_report`, `unsupported`, `invalid`, `too_large`, each there from the start, at 0. [Why it matters beside OpenVoxDB](#vx_muro_commands_refused_total). |
| `vx_muro_commands_ignored_total{command}` | counter | Commands answered `200` and [not applied, as older than what is stored](#commands-older-than-what-is-stored), by command: `replace_facts`, `replace_catalog`, `deactivate_node`, each there from the start, at 0. |
| `vx_muro_role_refusals_total{required_role}` | counter | Requests answered 403 because the client's certificate does not hold the role its path needs: `compiler` for `/pdb`, `reader` for `/v1`. Never labelled by client (the WARN `request refused: the certificate's role may not use this path` names it); both series are there from the start, at 0. |
| `vx_muro_write_timeouts_total` | counter | Commands answered 503 because they did not commit, or did not arrive in full, within `write_timeout` (or the read timeout of a minute, if that is shorter). |
| `vx_muro_command_memory_wait_seconds` | histogram | How long a command waited for [memory](#memory) held by other commands, before it was decoded (`command_ack: committed`) or spooled (`queued`). Only commands that had to wait are observed, so its count is how many did. |
| `vx_muro_command_memory_full_total` | counter | Commands answered 503 because that memory was not free within `write_timeout`. |
| `vx_muro_index_stale` | gauge | 1 once the export index has missed a committed write: a store after-hook panicked (log: `store: write job panicked` with `part` `after`). Stays 1 until restart; the first occurrence logs at ERROR `export index is stale: restart vx-muro to rebuild the export index from the store`. |
| `vx_muro_database_damaged{database}` | gauge | 1 once SQLite has found the file of the `store` or the `spool` (`command_ack: queued`) damaged while serving, else 0; both series are there from the start. Stays 1 until restart; the first occurrence logs what to do at ERROR (`the store is damaged; ...`, `the command spool is damaged; ...`). vx-muro keeps running and deletes nothing. Damage found at start stops `serve` instead. What to do: for the [store](recovery.md#deleting-the-store), for the [spool](recovery.md#a-damaged-spool). |
| `vx_muro_holders_index_rebuilds_total` | counter | Panics while updating the in-memory holders index (which hosts hold each resource body), each of which starts a rebuild. Should stay 0; any rise is a bug worth reporting ([what happens meanwhile](#vx_muro_holders_index_rebuilds_total)). |
| `vx_muro_purge_failures_total` | counter | Lifecycle sweep steps that failed: `node_ttl` expiries (log: `lifecycle: expiry failed`) and `node_purge_ttl` purges left incomplete (log: `lifecycle: purge incomplete, continuing next tick`). Both are retried on the next sweep; a steady rise means deactivated and expired hosts are piling up. |
| `vx_muro_collection_duration_seconds` | histogram | Time to answer one exported-resource collection. |
| `vx_muro_collection_errors_total` | counter | Collection queries refused or failed. |
| `vx_muro_collections_staged` | gauge | Collection records held in memory until their host's catalog arrives. [What a high value means](#vx_muro_collections_staged). |
| `vx_muro_export_index_encoded_bytes` | gauge | Bytes of collection rows the in-memory export index holds ready to send, one per exported resource of the active hosts (about 480 bytes each for typical exports). It grows with the number and size of exported resources, not with collections; a sudden rise means hosts started exporting more or larger resources. |
| `vx_muro_catalogs_unchanged_total` | counter | Catalogs identical to the stored one (only the check-in was recorded). Most should be, in a steady estate. |
| `vx_muro_build_info{version,commit,goversion,store_schema,spool_format,fips140_module,fips140_mode}` | gauge | Always 1; the labels identify the running build, the store schema and spool format it uses, and its FIPS 140-3 module (`none` for the standard build) and mode (`off`, `on` or `only`). `vx-muro --version` prints the same. |
| `vx_muro_tls_handshakes_total{version,group}` | counter | TLS handshakes on the API listener by negotiated version and key-exchange group, never by client. [Labels and caveats](#vx_muro_tls_handshakes_total). |
| `vx_muro_hosts{state}` | gauge | Hosts by `active`, `deactivated`, `expired`. |
| `vx_muro_resources` | gauge | Resource rows stored across all hosts. Collected resources that collection records stand for are not rows and do not count. |
| `vx_muro_store_age_seconds` | gauge | Seconds since the store was created. Below `run_interval` means a [cold store](recovery.md#deleting-the-store). |
| `vx_muro_crl_age_seconds` | gauge | Seconds since the CA issued the oldest CRL in use (its ThisUpdate). Normally days to months; it says how often the CA reissues, not whether vx-muro's refreshes work. |
| `vx_muro_crl_last_refresh_success_timestamp_seconds` | gauge | Unix time of the last successful CRL refresh (including the load at start). |
| `vx_muro_crl_refresh_failures_total` | counter | CRL refreshes that failed; the last good CRL stayed in use. |
| `vx_muro_crl_stale` | gauge | 1 while the CRL in use is past its next update. |
| `vx_muro_server_certificate_expiry_timestamp_seconds` | gauge | Unix time the certificate vx-muro serves expires. It is the one loaded at start: a renewed file counts only after a restart ([install.md](install.md#replace-the-certificate)). |
| `vx_muro_insecure_settings` | gauge | Number of [security-relaxing settings](configuration.md#security-relaxing-settings). |
| `vx_muro_command_queue_depth` | gauge | With `command_ack: queued`: commands answered `200` and not yet stored, read from the spool. 0 otherwise. |
| `vx_muro_command_queue_oldest_seconds` | gauge | With `command_ack: queued`: how long the oldest of them has waited. This is how far behind the store is. |
| `vx_muro_command_queue_bytes` | gauge | With `command_ack: queued`: what they take in the spool: certnames, senders, bodies as received (usually compressed) and each catalog's staged collection records; `command_queue_size` bounds it. |
| `vx_muro_command_queue_full_total` | counter | Commands answered 503 because the queue stayed full (`command_queue_size` bytes) for `write_timeout`. |
| `vx_muro_queued_commands_rejected_total{reason}` | counter | Commands answered `200` (queued) and then dropped, by reason, each counted once; every reason is there from the start, at 0. [The reasons and their log lines](#vx_muro_queued_commands_rejected_total). |
| `vx_muro_queued_command_retries_total` | counter | Attempts at queued writes that failed and are tried again; the command stays spooled and holds up the ones after it. Each is logged at WARN (`queued command not stored; retrying`); [what makes a write fail](#vx_muro_queued_command_retries_total). |
| `vx_muro_command_spool_read_failing` | gauge | With `command_ack: queued`: 1 while the spool cannot be read and queued commands are held, else 0. vx-muro has no health endpoint; alert on this. |
| `vx_muro_queued_commands_replayed_total` | counter | Commands found in the spool at start (answered `200` before the last stop, not yet stored), applied first. |

### vx_muro_commands_refused_total

It is labelled by reason rather than command name, so the label set stays
small and fixed. In the [beside-OpenVoxDB layout](operations.md#running-beside-openvoxdb)
the agent run does not show a refusal: only this counter and the WARN
`command refused` do.

### vx_muro_holders_index_rebuilds_total

The index is rebuilt from `host_resources` (log: ERROR `holders index update
panicked; rebuilding from host_resources`). The counter counts panics, not
attempts: if the rebuild fails, the next commit at least 1 s later retries it,
then 2 s, doubling per consecutive failure up to 1 min, and the retries are not
counted (log: ERROR `store: holders index rebuild failed; it is rebuilt again
after a later commit once the backoff has passed`). Until a rebuild succeeds,
`/v1` reads across hosts return 503 and purges fail (the body sweep refuses to
run), so `vx_muro_purge_failures_total` rises.

### vx_muro_collections_staged

A record is kept for each collection a compile made, until that host's catalog
arrives and stores it, or dropped once older than `collection_staging_timeout`
(checked every tenth of it). Normally there are about as many as the
collections of the compiles in flight. A value that stays high means compiles
failing after collecting (no catalog arrives), so their records wait out
`collection_staging_timeout`. All records together may take 64 MiB
([Memory](#memory)).

### vx_muro_tls_handshakes_total

Labels: `version` is `1.0` to `1.3`; `group` is a `tls_groups` name such as
`X25519MLKEM768`, `none` for TLS 1.2 without an ephemeral group, or `other`.
It counts before authorisation, so refused clients and resumed sessions
count too. Handshakes that fail earlier (untrusted CA, no client
certificate, no common version or group) are not counted; they appear in the
error log (`TLS handshake error from ...`). It is not a count of connection
attempts. See [TLS](operations.md#tls) for what the groups mean.

### vx_muro_queued_commands_rejected_total

The reasons:

- `invalid` and `too_large`: the document. Under `committed` these are a 400 or
  413, counted in `vx_muro_commands_refused_total`.
- `unreadable`: a damaged spool row.
- `internal`: preparing it, or its write job, panicked: the same code on the
  same document would again.
- `write_timeout`: it ran alone, in a transaction of its own, past
  `write_timeout` three times. Under `committed` this is a 503.

Logged at WARN (`queued command rejected`) for the document reasons, at ERROR
(`queued command dropped: its write failed and would fail again`) for
`internal` from the write job and `write_timeout`.

### vx_muro_queued_command_retries_total

A write is tried again when the store fails (disk full, I/O error, busy,
damaged), for as long as that lasts, or when it was not committed within `write_timeout`. In
the second case it is tried again alone, and dropped once it has run alone past
`write_timeout` three times.

### Suggested alerts

- `vx_muro_crl_stale == 1`.
- `time() - vx_muro_crl_last_refresh_success_timestamp_seconds` above a few
  times `crl_refresh_interval` in seconds (for example `> 3 * 900` for the
  default 15m: refreshes have been failing for that long; this is the CRL
  alert to page on).
- `increase(vx_muro_crl_refresh_failures_total[1h]) > 0` as information only:
  when `crl_source` is the CA's CRL endpoint, every CA restart fails the
  refreshes that fall while it is down, and the last good CRL stays in force.
- `vx_muro_server_certificate_expiry_timestamp_seconds - time() < 30 * 86400`:
  the certificate expires within 30 days, and compilers are locked out once
  it has.
- `increase(vx_muro_write_timeouts_total[15m]) > 0`.
- `increase(vx_muro_commands_ignored_total[15m]) > 0`: a host's data is not
  being updated, or a deactivation did nothing. See [Commands older than what
  is stored](#commands-older-than-what-is-stored).
- `increase(vx_muro_command_memory_full_total[15m]) > 0`.
- With `command_ack: queued`:
  - `vx_muro_command_queue_oldest_seconds` above a few minutes (the
    page-worthy one: queued commands are not reaching the store, whether
    retried, held by an unreadable spool, or the writer is behind).
  - `vx_muro_command_spool_read_failing == 1`.
  - `increase(vx_muro_queued_command_retries_total[15m]) > 0`.
  - `increase(vx_muro_queued_commands_rejected_total[1h]) > 0`.
  - `increase(vx_muro_command_queue_full_total[15m]) > 0`.
- `vx_muro_index_stale == 1` (restart vx-muro: it rebuilds the index from
  the store).
- `vx_muro_database_damaged == 1`: for `database="store"`, stop vx-muro and
  [delete the store](recovery.md#deleting-the-store); for `database="spool"`,
  see [A damaged spool](recovery.md#a-damaged-spool) before deleting it.
- `increase(vx_muro_purge_failures_total[1h]) > 0`.
- `vx_muro_commands_refused_total{reason!="store_report"}` rising.
- `increase(vx_muro_role_refusals_total[15m]) > 0`: a wrong `identity_map`, or a
  certificate used for what it is not meant for.
- `vx_muro_insecure_settings > 0`.

## Logs

`vx-muro serve` logs to stderr, one record per line, in the format of
`log_format` (`json` default, `text`). A failure that stops it is one ERROR
record, `msg="vx-muro stopped on an error"` with the cause in `error`, and
exit status 1; if the configuration cannot be loaded, the record still takes
`log_format` and `log_level` from the flags, else from whatever the file says
validly. A command line `serve` cannot parse (an unknown flag, a stray
argument) is reported as plain text, as are the other commands' errors and the
Go runtime's own crash output. At start every resolved setting is logged at
INFO (`msg=setting`) and every security-relaxing one at WARN. Lines worth
knowing:

`duration_seconds`, `waited_seconds` and `seconds` are JSON numbers of
seconds. `pause` and `retry_in` are strings such as `200ms`, and settings such
as `write_timeout` appear as configured (`20s`).

In the records about a command, `certname` is the host the command is for and
`sender` the certname of the client certificate that sent it (a compiler's). A
compiler may send commands for any host, so `sender` is what traces a command
to its source. It is empty for a command spooled by a version that did not
record it.

| Level | Message | Meaning |
|---|---|---|
| INFO | `stopped` | The last record of a clean stop: requests were drained (see any WARN after `shutting down`) and the store is closed. A stop on an error ends with the ERROR `vx-muro stopped on an error` instead; a log with neither was cut off. |
| WARN | `private key is accessible to other users; run chmod 0600 on it` | Logged at start: users other than the owner and group of the file at `path` can access it (`mode`). vx-muro serves anyway. |
| WARN | `store is younger than run_interval; collection may be incomplete` | Cold store. Logged on every collection until the store is `run_interval` old. |
| WARN | `request refused: the certificate's role may not use this path` | A 403 was sent, one record for each. `certname` is the client's, `required_role` the role the path needs and `remote` its address. Either `identity_map` gives it the wrong role, or someone uses the certificate for what it is not meant for. |
| INFO, DEBUG | `command applied`, `queued command applied` | The command is stored (`command_ack` `committed`, `queued`), and was not older than what was stored already. A redelivered command counts. INFO for `deactivate_node`; DEBUG for the others, so `log_level: debug` records them too. `duration_seconds` is how long the command took; `waited_seconds`, under `queued`, how long since it was accepted. |
| WARN | `command ignored: older than stored data`, `queued command ignored: older than stored data` | The command was answered `200` and changed nothing: its `producer_timestamp` is before `stored_producer_timestamp` (both UTC). Counted in `vx_muro_commands_ignored_total`. See [Commands older than what is stored](#commands-older-than-what-is-stored). |
| WARN | `deactivated a host vx-muro has never seen; check the certname` | The deactivation was recorded, but vx-muro held no facts, catalog or deactivation for `certname`: none was ever stored, or the host's data was purged. A mistyped certname leaves the host you meant active. Logged once, beside `command applied`. |
| WARN | `command refused` | A 400 or 413 was sent: `reason` is that of `vx_muro_commands_refused_total`, `error` what the client was told, `certname` the host the command is for. `store_report` is logged at DEBUG instead, since [beside OpenVoxDB](operations.md#running-beside-openvoxdb) every run sends one. |
| WARN | `command not committed within write_timeout` | A 503 was sent; the writer is saturated or the disk slow. |
| WARN | `command refused: the commands in progress left no memory for it within write_timeout` | A 503 was sent. See [Memory](#memory). |
| WARN | `collection refused: the staged collection records leave no room for its record` | A 503 was sent, and the compile fails or goes to another server. See [Memory](#memory). |
| WARN | `command not received in time` | A 503 was sent: the client stopped sending, or sent too slowly. `limit` says what ended it: `write_timeout`, or the server's read timeout of a minute if `write_timeout` is longer. Look at the client `sender` names (the compiler; `certname` is the host the command is for) and the network to it. |
| WARN | `command not queued: the command queue stayed full for write_timeout` | `command_ack: queued`: a 503 was sent; the writer has fallen behind by `command_queue_size` bytes of spooled commands. |
| WARN | `shutdown: commands answered 200 and not yet stored stay in the spool; they are applied at the next start` | `command_ack: queued`: the shutdown drain ran out with commands still spooled; `commands` is how many. |
| INFO | `replaying spooled commands answered 200 before the last stop` | `command_ack: queued`: the spool held commands at start; they are applied first. |
| ERROR | `spooled command unreadable; removed` | `command_ack: queued`: a spool row could not be read back; it was removed. The record does not say what it was. If it was a deactivation, nothing resends it: see [Deactivations the spool cannot show](recovery.md#deactivations-the-spool-cannot-show). |
| WARN | `queued command not stored; retrying` | `command_ack: queued`: a write failed (the error is in the record; `alone` tells a lone retry after a write_timeout); the command stays spooled and is applied again, in order, after a pause. |
| ERROR | `queued command dropped: its write failed and would fail again` | `command_ack: queued`: the write job panicked on this command (`reason` `internal`), or it ran alone past `write_timeout` three times (`reason` `write_timeout`); it was removed from the spool. A host's next run sends its facts and catalog again, but nothing resends a `deactivate_node`: re-issue it (`puppet node deactivate <certname>`, the certname is in the record). |
| WARN | `queued commands held: a write could not be stored; applying again from it, in order, after a pause` | `command_ack: queued`: the pause before a retry (`pause` doubles from 100 ms to 30 s while writes keep failing). |
| ERROR | `reading the command spool failed; queued commands are held until it reads again` | `command_ack: queued`: the spool cannot be read; logged when it starts and at most once a minute after; `vx_muro_command_spool_read_failing` is 1 meanwhile. |
| ERROR | `command not spooled` | `command_ack: queued`: the command could not be written to the spool (the error is in the record); it was answered 500, so the terminus fails it. Check the spool's disk. |
| ERROR | `removing a spooled command failed; trying again` | `command_ack: queued`: the spool row of a stored or dropped command could not be removed; removals stop there, in order, and are tried again. Logged when it starts and at most once a minute after; INFO `removing spooled commands works again` when it ends. |
| ERROR | `removing an unreadable spooled command failed` | `command_ack: queued`: the row logged as `spooled command unreadable; removed` (same `seq`) could not be removed after all. It is never applied and holds nothing up, but stays in the spool, its bytes still counted against `command_queue_size`; when the spool is read over it again (at the next start, or after a retried write before it) it is logged and tried again. |
| ERROR | `preparing a queued command panicked` | `command_ack: queued`: a bug in vx-muro that this command's document set off; report it with the `stack` in the record. Logged once per command, which is then dropped (WARN `queued command rejected` with `reason` `internal`). |
| WARN | `queued command rejected` | `command_ack: queued`: a command answered `200` was dropped: its document was malformed or too large, preparing it panicked (`internal`), or its spool row names a command, version or certname vx-muro does not accept (`unreadable`). `certname`, `sender` and `reason` are in the record. |
| INFO | `holders index built` | The in-memory index of which hosts hold each resource body was loaded from the store: at every start, before vx-muro listens, and again after a rebuild. `rows` is the `host_resources` rows read and `seconds` how long it took; a start is slower by that much. |
| ERROR | `holders index update panicked; rebuilding from host_resources` | A write left the holders index half-updated (a bug); it is marked unusable and rebuilt from the database. Cross-host reads return 503 meanwhile, and `vx_muro_holders_index_rebuilds_total` rises by one. |
| INFO | `graph read` | A `/v1` read was answered 200. `sender` is the reader's certname, `path` what it read (without the query) and `duration_seconds` how long it took, waiting included. |
| WARN | `graph read refused: too many in progress` | A `/v1` read from `sender` got no turn within 5 seconds and was answered 503 ([limits](operations.md#reading-the-graph)). |
| WARN | `graph read stopped: it took too long` | A `/v1` read from `sender` was not answered within `limit` and got a 503. |
| WARN | `graph read refused while the holders index is unusable` | A `/v1` read across hosts was answered 503 because the holders index is being rebuilt; `path` names the request. |
| ERROR | `store: holders index rebuild failed; it is rebuilt again after a later commit once the backoff has passed` | The rebuild failed (the error is in the record, with `retry_in`, the backoff). It is retried by the first commit after the backoff, which starts at 1 s and doubles per consecutive failure up to 1 min, and cross-host reads return 503 until one succeeds. Purges fail while it is unusable (the body sweep refuses to run), which raises `vx_muro_purge_failures_total`. A failed rebuild at start stops `serve`. |
| WARN | `CRL is past its next update; still enforcing it` | The CA's CRL needs refreshing at the source. |
| WARN | `CRL refresh failed; keeping the last good CRL` | See [CRLs](operations.md#crls). Until a refresh works again, new revocations are not applied. With `is older than the loaded one` or `older than the newest one vx-muro has accepted` in `err`, the CRL was rolled back or the CA restored from a backup: see [Resetting the CRL marks](recovery.md#resetting-the-crl-marks). |
| WARN | `CRL rollback protection not saved; trying again at the next refresh` | `crl-marks.json` (`path`) could not be written; `err` says why, often a full disk. The new CRL is enforced, but a restart before a save works would accept a CRL older than it. See [CRLs](operations.md#crls). |
| WARN | `closing live connection after CRL refresh` | A client's certificate was revoked; its connection was closed. |
| INFO | `lifecycle: hosts expired` / `purged` | `node_ttl` or `node_purge_ttl` acted; certnames are listed. |
| ERROR | `the store is damaged; stop vx-muro before deleting anything` | SQLite found `vx-muro.db` damaged while vx-muro was running. Logged once, in addition to the record of the request that met it; `error` is SQLite's error and the files to delete. `vx_muro_database_damaged{database="store"}` is 1. See [Deleting the store](recovery.md#deleting-the-store). |
| ERROR | `the command spool is damaged; stop vx-muro before deleting anything` | `command_ack: queued`: the same for the spool file, which `error` names. `vx_muro_database_damaged{database="spool"}` is 1. The deactivations in it are not resent: see [A damaged spool](recovery.md#a-damaged-spool). |
| ERROR | `reading the command spool at shutdown failed` | `command_ack: queued`: vx-muro stopped without knowing whether commands are left in the spool. Do not take it for empty. |
| ERROR | `command failed`, `query failed`, `graph read failed`, `handler panicked`, `store: ...` | Something returned 500; the error is in the record, and for a panic the `stack`. |

## Commands older than what is stored

As PuppetDB does, vx-muro answers a command `200` and does not apply it when
it is older, by `producer_timestamp`, than what it stores for the host:

- facts older than the stored facts, or a catalog older than the stored
  catalog;
- a deactivation older than the host's facts or catalog, or than its recorded
  deactivation.

A `200` therefore does not say that the command was newer. The log
(`command ignored: older than stored data`) and
`vx_muro_commands_ignored_total` do.

**If you have more than one compiler, keep their clocks in sync** (NTP or
chrony), and that of any machine you run `puppet node deactivate` on: the
`producer_timestamp` is the sender's clock.

- **How a fast clock shows.** What it sends is stored with a time in the
  future. Commands for the same host from the other machines are then ignored,
  although the agent runs succeed: `stored_producer_timestamp` in the WARN is
  ahead of the real time, and `sender` names a machine whose clock is behind
  that one. A deactivation from a fast clock is applied, and the host's next
  facts and catalog are stored but do not reactivate it until their
  `producer_timestamp` is later than the deactivation's.
- **How it heals.** Fix the clock. Each host recovers by itself at its first
  run after the real time passes what was stored. Then re-issue any
  `puppet node deactivate` that was ignored.

Under `command_ack: queued`, a command applied again after a failed write or a
restart can also be logged as ignored, when a newer one for its host was
stored meanwhile.

## Acknowledging commands: committed or queued

`command_ack` decides what a `200` to a command means.

- **`committed`** (the default): the command has been checked and stored, or
  [ignored as older than what is stored](#commands-older-than-what-is-stored).
  A malformed document gets its 400 and an oversized one its 413 before
  anything is stored. A command that cannot be stored within
  `write_timeout` gets a 503 and the terminus fails it. A successful agent
  run therefore means vx-muro has the run's data, or
  [newer data](#commands-older-than-what-is-stored) for that host.
- **`queued`**: the command has been received and queued, as PuppetDB and
  OpenVoxDB do it.
  - vx-muro answers after only the checks that do not need to look inside
    the document: the command name and version, the certname in the query
    string, the client's role (403), the content encoding, and the size as
    the headers and the received body give it (413).
  - It then queues the body as received and answers.
  - While the spool has room the answer does not wait for the writer: in a
    full change at 10,000 hosts, catalog p99 was 61 ms, against 374 ms under
    `committed`.

What `queued` changes:

- **A malformed document is accepted, then dropped.** vx-muro decodes and
  validates the document after the `200`. A document that fails them is
  dropped: not stored, logged at WARN (`queued command rejected`, with the
  certname from the query string and the reason, each string of the
  client's cut after 1,024 bytes) and counted in
  `vx_muro_queued_commands_rejected_total{reason}`. Reasons:
  - `invalid`: not valid JSON, not the command's format, over a
    [document limit](configuration.md#relationships-between-keys), or its certname
    differs from the query string's;
  - `too_large`: over `max_request_bytes` once decompressed, though its
    `X-Uncompressed-Length` header said otherwise.

  The agent run that sent it succeeded anyway. PuppetDB behaves the same
  way.
- **`200` no longer means stored.** Until the writer applies a command,
  queries (facts, `/v1`, and collection by other hosts' compiles) see the
  host's previous data, as they do with PuppetDB.
  `vx_muro_command_queue_oldest_seconds` says how far behind that is.
- **Answered commands wait in a spool file.** Before the `200`, vx-muro
  writes the command as received to the spool, a SQLite file of its own
  (`command_spool_path`, by default `spool.db` in `data_dir`). It removes
  the command once the store has committed it, or once its document is
  refused; rows are removed in the order the commands were answered.
  - **A crash or kill does not lose them.** At the next start vx-muro
    applies what the spool holds, in the order it was answered, before
    the commands it answers after (`vx_muro_queued_commands_replayed_total`,
    and an INFO line with the count). A command committed just before the
    crash, but not yet removed, is applied again to the same effect.
  - **A stop does not lose them either.** A graceful stop applies the
    spool for at most what is left of its drain (`write_timeout` + 30 s),
    then leaves the rest spooled and logs the count at WARN.
  - **Power loss can.** The spool is in WAL mode with
    `synchronous=NORMAL`, as the store is: a command spooled just before
    the machine loses power may be lost. Each host's next run
    (`run_interval`) sends its facts and catalog again, so the store, a
    cache of what agents send, catches up by itself. A deactivation is
    not sent again: a deactivated host does not run, and `puppet node
    deactivate` has already reported success. Re-issue it.
  - **Deleting the spool** (vx-muro stopped) drops the commands in it,
    with the same effect: facts and catalogs come back with their hosts'
    next runs, deactivations do not (list them first, as in
    [Listing the deactivations](recovery.md#listing-the-deactivations-in-the-spool)). Keep it when
    [deleting the store](recovery.md#deleting-the-store): it is applied to the new
    store, which is harmless. Backups need neither: both are rebuilt by the agents.
  - **Disk:** at most `command_queue_size` bytes of certnames, senders, bodies and
    staged collection records, plus SQLite's page and log overhead; under `committed` the file is never created.
  - **Drive wear:** every command is written to the spool and then to the
    store, so `queued` writes about 3 times as much as `committed` in
    normal running at 10,000 hosts, and more at 1,000 (see
    [Sizing](#sizing)).
  - A spooled command vx-muro cannot read back (a damaged row) is logged
    at ERROR (`spooled command unreadable; removed`), counted in
    `vx_muro_queued_commands_rejected_total{reason="unreadable"}`,
    removed, and does not hold up the others.
- **A write that fails is retried, by scope.** The command stays spooled:
  vx-muro pauses (100 ms, doubling to 30 s until the failing command is
  stored) and applies it and every command after it again, in order;
  the commands after it wait.
  - **The store failing** (disk full, an I/O error, the database busy,
    locked or damaged, any other error but those below) is retried for as long as it
    lasts. A store that stays unable to write fills the spool, and new
    commands then get 503: it fails closed. A spool that cannot be read
    holds the queue the same way (`vx_muro_command_spool_read_failing`).
  - **A write not committed within `write_timeout`** may be this command's
    own trouble (a huge catalog on a slow disk), so it is tried again
    alone, with nothing else in flight.
    - A lone attempt whose time ran out before it started running (the
      writer stalled: a stalled disk, a long checkpoint) is the store's
      trouble and is retried, with the pauses above, for as long as it lasts.
    - Once the command itself has run alone past `write_timeout` three
      times, it is dropped and counted (`reason="write_timeout"`), which is
      what `committed` would have done: a 503. Its host's next run sends
      facts and catalogs again; a dropped deactivation must be re-issued
      (see the ERROR line under [Logs](#logs)). The commands after it then
      go on.
  - **A write job that panics** on the command is dropped at once
    (`reason="internal"`), as the same code would panic on it again.
  - A refused document is dropped, as above.
  - **`write_timeout` at or below SQLite's `busy_timeout` (5 s) can drop a
    command for another process's lock.**
    - A lone attempt that waits on a lock held by another process (a backup
      tool writing to `vx-muro.db`) waits up to 5 s inside SQLite.
    - If `write_timeout` is 5 s or less, that wait alone ends the attempt as
      "ran alone past `write_timeout`", and three such attempts drop the
      command.
    - With the default 20 s the wait ends first, as a `database is locked`
      error, which is retried without limit. Keep `write_timeout` above 5 s
      under `queued`.

  Retries are counted in `vx_muro_queued_command_retries_total`. Alert on
  `vx_muro_command_queue_oldest_seconds` above a few minutes; see
  [A stuck spool](recovery.md#a-stuck-spool).
- **Order is kept.** Commands are applied in the order they were answered,
  so a host's facts, catalog and deactivation take effect in that order.
- **The spool is bounded in bytes, and so is the memory.**
  - `command_queue_size` (default 268435456, 256 MiB) caps the spooled
    commands: certnames, senders, bodies as received (usually gzip) and each catalog's staged
    collection records (about 100 bytes per resource its collections
    matched), shown in `vx_muro_command_queue_bytes`. A command arriving to a full spool
    waits for room up to `write_timeout`, then gets a 503 naming
    `command_queue_size`.
  - The same number caps, in memory, the commands read back from the
    spool and not yet stored (being decoded and prepared, or in the
    writer's hands). Each is counted, before it is decoded, as the most that
    decoding it can take, whatever its `X-Uncompressed-Length` said, and its
    staged records as spooled. An ordinary catalog counts as about 8 times
    its decompressed size; one that counts as more than the whole number runs
    alone. Records decoded are about their spooled size (measured
    1.0-1.4×), but decoding them allocates about 4× (measured 3.7-4.7×)
    in short-lived garbage.
  - Also held, beyond that: the bodies as received of up to 64 commands
    read from the spool at a time, until each is handed to preparation
    (at most `command_queue_size` more, as they are spooled); and, for
    commands being received and spooled, 64 MiB of bodies and 256 MiB of
    staged records, or the records of one catalog that count for more: up to
    0.6 GB at their [limit](configuration.md#relationships-between-keys)
    ([Memory](#memory)).
  - The garbage collector lets the heap grow to about twice what is live.
    Plan for roughly six times `command_queue_size` beyond what
    `committed` uses at the worst, much less in practice (below), or set
    [`memory_limit`](#memory).
  - Documents built to use the most memory, three of 32 MB spooled and
    replayed at a start with the default settings and a `memory_limit` of
    3200 MiB, peaked at under 0.4 GB (many tiny items, refused), 0.9 GB (as
    many resources or tags as are accepted) and 1.6 GB (one huge string of
    invalid UTF-8 each, stored).
    Forty more, refused behind a catalog of a million tags that took 18
    seconds to store, peaked at 0.6 GB.
  - `committed` bounds the commands in progress in the same way, by a fixed
    256 MiB ([Memory](#memory)).
  - Measured at a 1,000-host fill (1,500-resource catalogs, every host at
    once): the process peaked at 1.6 GB under `queued` against 0.75 GB
    under `committed`; the spool reached 122 MB on disk. The spool file
    keeps that size until vx-muro stops with it empty, which gives the
    space back.

When a queued command is stored, retried or dropped (a command still spooled
when vx-muro stops is applied at the next start):

```mermaid
%%{init: {'theme': 'base', 'themeVariables': {
  'primaryColor': '#2f6dab',
  'primaryTextColor': '#1e1e1e',
  'primaryBorderColor': '#7c8ba1',
  'lineColor': '#7c8ba1',
  'edgeLabelBackground': '#eef2f8',
  'tertiaryColor': 'transparent',
  'tertiaryTextColor': '#7c8ba1',
  'tertiaryBorderColor': '#7c8ba1',
  'clusterBkg': 'transparent',
  'clusterBorder': '#7c8ba1',
  'titleColor': '#7c8ba1',
  'noteBkgColor': '#eef2f8',
  'noteTextColor': '#1e1e1e',
  'fontFamily': 'system-ui, sans-serif'
}, 'themeCSS': '.node .nodeLabel{color:#ffffff!important;fill:#ffffff!important;}'}}%%
stateDiagram-v2
  state "Spooled, answered 200" as spooled
  state "Being applied" as applying
  state "Paused, later commands wait" as held
  state "Paused, then tried alone" as alone
  state "Stored, row removed" as stored
  state "Dropped, row removed" as dropped
  [*] --> spooled
  spooled --> applying : in answer order
  spooled --> dropped : unreadable row
  applying --> stored : committed
  applying --> dropped : document refused or job panicked
  applying --> held : store failing
  held --> applying : apply again
  applying --> alone : not committed in write_timeout
  alone --> stored : committed
  alone --> alone : store trouble, or fewer than 3 overruns
  alone --> dropped : third overrun running alone
  stored --> [*]
  dropped --> [*]
```

Choose `queued` when compiles must not wait for the store (many compilers
writing at once, a slow disk), and a malformed command being dropped after
the answer is acceptable. Keep `committed` when a successful agent run
must mean the data is stored, or when wear on a flash drive matters more
than answer times.

`queued` absorbs bursts; it does not make the store write faster. Commands
are answered in milliseconds only while the spool has room. When they keep
arriving faster than the store applies them, as in a fill of a large
estate, the spool fills, and from then on each answer waits for the
writer to free room. Answer times then rise toward those under
`committed`: in a 10,000-host fill, `queued` answers quickly for
the first 30 s, then at the store's pace. How large a burst the spool
absorbs is `command_queue_size` divided by the spooled size of a command
(its compressed body plus its staged collection records).

## Memory

`memory_limit` (bytes; `off`, the default, leaves Go's default) is a soft
limit on the process's memory, passed to Go's `runtime/debug.SetMemoryLimit`
at start. As the process nears it, the garbage collector runs more often,
trading CPU for memory.

- **It cannot make vx-muro crash by being too low.** The collector's CPU
  is capped at about half of it, so a limit below what vx-muro needs
  slows vx-muro down (more CPU on collection, slower commands) and the
  process goes past the limit rather than stopping.
- **It is not a ceiling.** The hard ceiling is the one your service manager
  enforces: systemd `MemoryMax=`, or a Kubernetes container's
  `resources.limits.memory`. Past that the kernel kills the process. Set
  `memory_limit` to about 80% of that ceiling, so the collector works
  harder before the kernel steps in.
- Setting it replaces the `GOMEMLIMIT` environment variable.
- **Commands wait for memory.** Under `command_ack: committed` those being
  decoded and stored share 256 MiB, each counted as the most that decoding it
  can take: room for about 38 catalogs of 1,500 resources at once. A catalog
  also counts 128 bytes for each resource each of its host's collections
  matched. Bodies being received share 64 MiB more, decompressed. Under
  `queued` commands not yet spooled share the same two, the 256 MiB for
  staged collections only; those spooled have
  [their own limit](#acknowledging-commands-committed-or-queued).
  - A command that does not fit waits, in order of arrival, up to
    `write_timeout`; then it gets a 503 with `Retry-After`. One that counts as
    more than the whole runs alone. The terminus on a Puppet server fails over
    or fails the compile, as for any 503; Puppet's own HTTP client, which
    `puppet node deactivate` uses, waits as `Retry-After` says and tries again.
  - A client that stops halfway through a command keeps the memory of what it
    sent until `write_timeout`, or for a minute if that is longer, then gets a
    503 and the WARN `command not received in time`;
    `vx_muro_write_timeouts_total` counts it.
    A few such clients can fill the 64 MiB, a few kilobytes of gzip being
    enough, and other commands then wait, and may get 503s, that long. The
    WARNs name the host each command was for, not its sender, which holds a
    certificate that `identity_map` makes a compiler.
  - Measured with `memory_limit` at 3200 MiB, 16 clients at once and the worst
    documents found, of up to 32 MB: the process peaked at 1.6 GB under
    `committed` and 2.0 GB under `queued`. Four hosts just under the
    [limit](configuration.md#relationships-between-keys) on collections peaked
    at 0.5 GB under `committed` (two million matches each) and 1.6 GB under
    `queued` (680,000 each), and under `queued` at 2.9 GB together with those
    16 clients: allow for that if you do not trust every compiler.
  - Waiting (`vx_muro_command_memory_wait_seconds`) with ordinary catalogs
    means the writer is behind, since a command holds its memory until it is
    stored: treat it like write timeouts. Otherwise look for a client sending
    very large documents.
- **Collection records are limited too.** What each compile collected is kept
  in memory until its catalog arrives, or for `collection_staging_timeout` if
  none does. All of it together may take 64 MiB: for each query 1 KiB, the
  certname, the type and a few times the filter's length, so some 40,000
  ordinary queries. This limit is fixed. Beyond it a collection query gets a
  503 with `Retry-After` and the WARN `collection refused: ...`; records already
  held are kept.
  Compiles in progress do not come near it. Very many compiles that fail after
  collecting can (`vx_muro_collections_staged` stays high): fix those, or lower
  `collection_staging_timeout`. So can a client that sends very long filters.
- What vx-muro uses: see [Sizing](#sizing), and under `command_ack:
  queued` what [the spool](#acknowledging-commands-committed-or-queued)
  adds.

## Sizing

From [the load tests](https://github.com/voxpupuli/vx-muro/blob/main/docs/maintainer/performance.md), estates of 1,000 and
10,000 hosts of about 1,500 resources each:

- **Disk: about 140 KB per host** of 1,500 resources, or 93 bytes per stored
  resource row, counting its share of edges and indexes: 1.4 GB at 10,000
  hosts and 0.15 GB at 1,000. Keep room for the 64 MiB WAL and SQLite's free
  pages on top (deleting hosts does not shrink the file). Rows are a host's
  own resources plus the collected resources that differ from their export.
- **Collecting every host's exports on every host** (`Sshkey <<| |>>`) is
  cheap when the collector is in the class that exports, the usual case:
  such copies are stored as one reference per host. A collector in a
  different class tags its copies differently, so each is a row, and the
  store grows as hosts squared. Keep large collect-all patterns in the class
  that exports.
- **Drive wear.** Bytes written at the estate's rate, 10,000 hosts on a
  30-minute `run_interval`, 10% of catalogs changing:

  | `command_ack` | Bytes per compile | A day |
  |---|---|---|
  | `committed` (default) | about 51,000 | **about 24 GB** |
  | `queued` | about 139,000 | **about 67 GB** |

  Compare the figure with your drive's rated endurance (TBW); the drive's own
  overhead comes on top
  ([measurements](https://github.com/voxpupuli/vx-muro/blob/main/docs/maintainer/performance.md#drive-wear-bytes-written-per-compile)).
  Filling a fresh 10,000-host store writes about 8 GB once.
- **Time to fill and to change:** at 10,000 hosts a fresh fill took 291 s and
  a full-estate change 247 s, compiling flat out on a 16-thread machine
  (`queued`: 267 s and 129 s).
- **Memory:** the live heap is about 100 MB at 1,000 hosts; at 10,000
  all-collect-all hosts it peaked at 1,030-1,060 MB. The export index lives
  in memory and is rebuilt from the store at start. vx-muro also
  keeps reusable decode buffers for the life of the process, up to
  GOMAXPROCS × 8,192 × 176 bytes (about 35 MB on 24 cores; more on machines
  with more cores when catalogs reach 8,192 resources); the garbage collector
  does not reclaim them and `memory_limit` does not reduce them.
- **Startup:** before it listens, vx-muro builds two indexes from the store.
  - The export index: about 1 s at 10,000 all-collect-all hosts.
  - The holders index (which hosts hold each resource body; about 4 bytes of
    memory per stored resource row, plus a small entry per body and host), by
    reading every `host_resources` row, `holders index built` in the log:
    3.0-3.1 s at 10,000 hosts (15.0 million rows) with the default
    `max_read_connections` of 4, which sets how many parts read it at once.
  - With `max_read_connections: 1` it reads in one part, which takes about
    twice as long: 6.1-6.2 s on the same store.
  - A slower 8-core machine took 6.7 s with the default, and 7.9 s from start
    to first answer.
- **A host that collects very many resources** (a monitoring server that
  collects every host's checks) takes seconds to store the first time: 4-8 s
  for 50,000 resources.
  - Other hosts' writes go in between, and wait under a second for it; under
    `queued`, commands already answered wait for all of it before they are
    stored.
  - Later runs write only what changed.
  - If such a catalog gets a 503, its next run continues from what was stored;
    if that does not get it in, raise `write_timeout`, keeping it under the
    terminus's `server_url_timeout` ([configuration](configuration.md)).
- **Throughput:** the targets are collection p99 under 5 ms at the estate's
  compile rate, a full-estate change inside one run interval, and no 503.
  - At 10,000 hosts where a few hosts collect (two monitoring servers and some
    load balancers) all passed, with collection p99 at 1.1 ms.
  - With nothing exported or collected and every catalog changed, ingest
    topped out at 40 compiles/s, 7 times the need (`queued`: 80, 14 times).
  - In a full mesh of 10,000 hosts, each collecting every other's exports,
    collection p99 under writes was 9.6 ms, and a fresh fill can answer a 503
    (one in four, measured under store schema 5). That is a [known
    limit](https://github.com/voxpupuli/vx-muro/blob/main/docs/maintainer/performance.md#known-limit-full-mesh-at-10000-hosts):
    avoid the pattern at that size.
- **Garbage collection (`GOGC`, `GOMEMLIMIT`).** vx-muro uses Go's
  default. Setting `GOGC=400` in the service's environment raised ingest by
  15-32% at 1,000 hosts and ~10% at 10,000, at the price of a larger heap
  (peak 332 to 866 MB at 1,000 hosts; resident memory ~3.5 GB at 10,000
  all-collect-all hosts). `GOGC=off GOMEMLIMIT=3GiB` did about the same at
  10,000 hosts. Neither brought collection latency under writes to its
  target, so neither is set for you.
- Heavy `/v1` reading slows writing, because both share the CPU.
