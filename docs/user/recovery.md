# Recovering vx-muro

Use this guide when vx-muro's state is at fault: a store to delete, CRL marks
to reset, or commands stuck in the spool. Everything else you do to a running
service is in the [operations guide](operations.md).

Commands marked **[Puppet host]** need a real Puppet install.

## Deleting the store

The store is one SQLite database, `vx-muro.db`, with its `-wal` and `-shm`
files, and is disposable by design: when in doubt, delete it instead of
repairing it.

**Cost of an empty store.** Collection does not fail, but it returns
incomplete results, for up to one run interval (`run_interval`, 30 minutes
by default) until each exporting host has checked in again. A host that
compiles in that window gets a partial set of collected resources. Where a
manifest purges unmanaged resources or builds a file from collected
fragments (Nagios checks collected with purging, `known_hosts` built from
`sshkey`, load-balancer members), entries **disappear from the
managed hosts until their exporters check in again**. Time the deletion for
when that is acceptable, or delete `vx-muro.db`, `-wal` and `-shm`, then put a
copy of the store back.

To delete it:

```
# stop vx-muro first, then:
rm -f /var/lib/vx-muro/vx-muro.db /var/lib/vx-muro/vx-muro.db-wal /var/lib/vx-muro/vx-muro.db-shm
# start vx-muro; collections are incomplete for up to run_interval
```

Delete only these three, not the whole directory: `crl-marks.json` beside them
is what makes vx-muro refuse a rolled-back CRL at its next start
([CRLs](operations.md#crls)), and it is never the cause of a store fault.

vx-muro starts on the empty directory, logs the WARN
`store is younger than run_interval; collection may be incomplete` on each
collection, and `vx_muro_store_age_seconds` shows the store's age. Facts
and catalogs are stored as agents check in. Reads of a host that has not
yet checked in are 404 (`/v1`) or facts-not-found, as for any unknown host.

Reasons you may be told to delete it:

- **Schema mismatch.** After an upgrade, `serve` stops with
  `schema_version is "N", this vx-muro uses "M"; delete <path>, <path>-wal
  and <path>-shm (not the spool) to rebuild the store (see
  docs/user/recovery.md)`, where `<path>` is the store's `vx-muro.db`. The
  store is not migrated: delete those files (same cost as above), or start
  the previous version. Keep the spool (`spool.db*`): it holds commands
  already answered `200` and not yet stored.
- **Damaged store.** `serve` stops with SQLite's own error, whose wording
  varies (`file is not a database`, `database disk image is malformed` and
  `malformed database schema (...)` are some), followed by `the store is
  damaged: delete <path>, <path>-wal and <path>-shm (not the spool) to rebuild
  it (see docs/user/recovery.md)`. Delete all three files first (same cost
  as above). Only then, if you have a copy taken while vx-muro was stopped,
  put back its `vx-muro.db` and, if it has one, its `vx-muro.db-wal`: a
  restored database beside the old `-wal` can be damaged again. Keep the
  current spool (`spool.db*`) and `crl-marks.json`.
- **Disk full or damaged file while serving.** SQLite failures answer requests
  500 and are logged; under `command_ack: queued` a command already answered
  `200` stays in the spool and is retried. If the disk is full, free space:
  that needs no deletion. Only if the file itself is damaged:
  - `vx_muro_database_damaged{database="store"}` goes to 1 and stays there until
    a restart. The ERROR `the store is damaged; stop vx-muro before deleting
    anything` is logged once, with the files to delete in `error`.
  - vx-muro keeps running, serves what it can still read, and deletes nothing.
  - Stop vx-muro and delete the three files as above (same cost). Keep the
    spool: its commands are applied to the new store. A restart without
    deleting them does not cure the damage, even if `serve` starts.
  - Check the disk: failing storage, or something else writing to the file,
    can damage it again.

  With `{database="spool"}` it is the command spool that is damaged, and the
  store is not to be deleted: see [A damaged spool](#a-damaged-spool).

**The `vx_muro_resources` gauge can go stale across builds.** The store
keeps its resource row count in its `meta` table, and each write moves it.
If the store is opened by an earlier build that does not keep the count
(one that accepts the same schema), then by this one again, writes made in
between are missing from it and the gauge stays wrong; vx-muro recounts
only when the count is absent, not on every start. Nothing else is
affected. To correct it without rebuilding, stop vx-muro, remove the
count with the `sqlite3` command-line tool (install it if the host lacks
it), and start it; the next start counts once (17 s for 91 million rows)
and records it:

```
sqlite3 /var/lib/vx-muro/vx-muro.db "DELETE FROM meta WHERE key = 'resource_count'"
```

A file-level copy taken while vx-muro is stopped, or with a tool such as
Litestream, restores without this cost. vx-muro neither ships nor tests a
backup method.

Under `command_ack: queued` the command spool (`command_spool_path`,
`spool.db` in `data_dir` by default) is a separate file. Deleting the
store leaves it, and what it holds is applied to the new store at start,
which is harmless; deleting the spool (`<command_spool_path>` with its
`-wal` and `-shm`, vx-muro stopped) drops the commands answered and not yet stored: facts
and catalogs come back with their hosts' next runs, deactivations do not
([list them first](#listing-the-deactivations-in-the-spool)). A spool
written by another spool format makes `serve` stop, naming the file:
delete it. The one exception is format 1, which is migrated
([Upgrading](operations.md#upgrading)).

## Resetting the CRL marks

Do this in one of these cases:

- **The CA was restored from a backup.** It issues CRLs again from the number
  it had then, so vx-muro refuses its current CRL: while running, with the
  WARN `CRL refresh failed; keeping the last good CRL` and `is older than the
  loaded one`; at start, with `older than the newest one vx-muro has
  accepted`. A running vx-muro keeps enforcing the last CRL from before the
  restore, but **applies no revocation made since**.
- **vx-muro does not start because the CRL marks file `cannot be used`**, and
  its owner or mode is not the cause. Skip step 2.

If you did not restore the CA, treat an older CRL as a fault or an attack on
`crl_source`, and find its cause first.

After a restore, start at once, even if vx-muro has not complained yet. The
restored CA's CRL number rises with every revocation. Once it reaches the
recorded one, vx-muro accepts the CRL without a message, and with it every
certificate whose revocation the restore lost.

1. **Stop vx-muro and keep it stopped until step 5** (compiles that need it
   fail meanwhile). It must not load the restored CA's CRL before
   `identity_map` is corrected.
2. **Keep a certname in `identity_map` only if you are certain that no
   certificate under it was revoked since the backup.** Otherwise give that
   client a certname never used before, map that, and take the old one out.
   When unsure, do it.
   - **If a certificate that can administer the CA may have been revoked since
     the backup, and its key may have been stolen, stop here.** These are the
     certificates with the `pp_cli_auth` extension: the CA host's own, and any
     made with `--ca-client`. Its holder can obtain a certificate for any name
     you map, so renaming does not help. Keep vx-muro stopped and replace the
     CA.
   - What `puppetserver ca revoke` answers proves nothing here: it revokes
     only the certificate the CA has on record, not one issued under the same
     name after the backup.
   - Do not map the old name again until every certificate issued under it
     has expired.
   - If `identity_map` is not set, it maps this host's own Puppet certname:
     set it.
   - If the client is the Puppet server that is also the CA, rename it: see
     [below](#renaming-the-puppet-server).
3. Check that the CRL at `crl_source` is the CA's current one: its number and
   date must be those of the CA's own copy (`ca_crl.pem` in the CA
   directory). If `crl_source` is a URL, download it first. For a file with
   the CRLs of several CAs, check each; this command shows only the first.

   ```
   openssl crl -in <crl file> -noout -issuer -crlnumber -lastupdate
   ```

   **If they differ, do not go on**: vx-muro would accept the CRL from before
   the restore and refuse the restored CA's again. Copy the CA's `ca_crl.pem`
   over the file (in a file that also holds other CAs' CRLs, replace only this
   CA's; on Kubernetes, update the CRL Secret), or correct the URL. Then check
   again.

4. Delete the file. For a package or tarball install:

   ```
   rm /var/lib/vx-muro/crl-marks.json
   ```

   For [the container](install.md#run-the-container), whose image has no
   shell, delete it from the volume with another image (or `docker` for
   `podman`; for a host directory, give its path in place of `vx-muro-data`):

   ```
   podman run --rm -v vx-muro-data:/data \
     docker.io/library/busybox:1.37.0@sha256:5b0da975d434fb4475a57a353c505122dffbe8b066b7414a3a4391e20bc41028 \
     rm /data/crl-marks.json
   ```

   On Kubernetes, see [Kubernetes](kubernetes.md#kubernetes).
5. Start vx-muro. It reads the edited `identity_map` and the CRL at the same
   time, and writes the file again.

This forgets the marks of every CA, so the next start accepts whatever CRLs
it finds.

Other revocations lost at the CA are outside this guide: Puppet Server still
accepts those certificates until they are revoked or expire. The exception is a
certificate that can administer the CA: see step 2.

### Renaming the Puppet server

**[Puppet host]** For step 2, when the Puppet server is its own CA and its
certificate may have been revoked since the backup (if its key may have been
stolen, replace the CA instead, as step 2 says):

1. Stop the Puppet server. Create the new certificate, with every name agents
   reach the server by as an alternative name:

   ```
   puppetserver ca generate --ca-client --certname <new certname> \
     --subject-alt-names <old certname>,<other names>
   ```

2. Set `certname = <new certname>` in `puppet.conf`, leave `server` as it is,
   and start the Puppet server.
3. In vx-muro's configuration, replace the old certname in `identity_map` with
   the new one, as `compiler`. If vx-muro runs on the renamed host and `site`
   is not set, set it to the old certname: it follows the certname, and is
   part of every name in `/v1`. Go on with step 3 above.

To Puppet the host is now a new node: adapt node definitions that name it, and
once vx-muro runs again, `puppet node deactivate <old certname>`.

## A stuck spool

Under [`command_ack:
queued`](reference.md#acknowledging-commands-committed-or-queued), commands
answered `200` and not stored yet wait in the spool. When
`vx_muro_command_queue_oldest_seconds` keeps rising past a few minutes,
they are not reaching the store.

Symptoms and causes:

- **`vx_muro_command_spool_read_failing` is 1**, and the ERROR `reading
  the command spool failed` is in the log. The spool file itself cannot be
  read. Check its disk and permissions (`command_spool_path`).
- **`vx_muro_database_damaged{database="spool"}` is 1**, and the ERROR `the
  command spool is damaged; stop vx-muro before deleting anything` is in the
  log, once. SQLite finds the spool file itself damaged, and it stays so until
  you delete it: vx-muro keeps running and does not. Stop vx-muro, list the
  deactivations in it, since nothing resends them, and only then delete it, as
  described [below](#a-damaged-spool). Do not delete the store.
- **`vx-muro serve` exits at start** with `the command spool <path> is
  damaged`. The same damage, found before vx-muro listens: follow the same
  steps. Do not delete the store.
- **ERROR `spooled command unreadable; removed`.** One damaged command was
  dropped and the queue goes on. The record has only its `seq`, not what it
  was or for which host. It may have been a deactivation: [work out the
  list](#deactivations-the-spool-cannot-show) and re-issue what is on it.
- **`vx_muro_queued_command_retries_total` rises**, with WARN `queued
  command not stored; retrying` and WARN `queued commands held: ...` with
  the row's `seq` and the error. The store cannot write.
  - `database or disk is full`: free space on the store's disk.
  - `disk I/O error`: check the disk.
  - `database disk image is malformed`, or `file is not a database`: the store
    is damaged, and `vx_muro_database_damaged{database="store"}` is 1. The
    commands wait in the spool until you [delete the
    store](#deleting-the-store); keep the spool.
  - `database is locked`: another process holds `vx-muro.db`, for
    example a backup tool writing to it. (With `write_timeout` of 5 s or
    less this can also end in a drop; see the [`busy_timeout`
    note](reference.md#acknowledging-commands-committed-or-queued).)

  vx-muro goes on by itself once the store writes again.
- **The same command times out repeatedly.** The WARN carries
  `"alone":true` and a `write_timeout` error.
  - The error ends with `the job ran alone past its deadline`: the command's
    own write is too slow. After three of these it is dropped (ERROR
    `queued command dropped`, `rejected{reason="write_timeout"}`) and the
    queue goes on. Each such drop loses a command answered `200`; a
    dropped deactivation must be re-issued. If drops repeat, the store is
    too slow for `write_timeout`: raise `write_timeout`, or fix the disk
    and look for heavy `/v1` readers.
  - The error is plain `write not committed within write_timeout`: the
    writer is stalled (a stalled disk, a long checkpoint). The command is
    held, not dropped, and retried until the writer moves again.
- **`vx_muro_command_queue_full_total` rises.** The spool is full and
  agents get 503. That is the consequence of any of the above, not a
  cause.

**Do not switch `command_ack` to `committed` while commands are
spooled.** `committed` never opens the spool. Its commands
stay in the file unapplied (stranded: nothing reports them), and they
are applied, late, whenever `queued` is turned on again; the
`producer_timestamp` checks keep them from overwriting newer data, but a
late deactivation still deactivates a host that has not run since.

To leave `queued` instead:
1. Fix the cause and let the spool drain (`vx_muro_command_queue_depth`
   at 0), or stop vx-muro after its drain (in a container, [save the log
   first](kubernetes.md#the-spools-files-in-a-container)).
2. With vx-muro stopped, [list the deactivations still
   spooled](#listing-the-deactivations-in-the-spool).
3. Delete the spool: `<command_spool_path>` and its `-wal` and `-shm`
   files (`spool.db` in `data_dir` by default), vx-muro stopped
   ([in a container](kubernetes.md#the-spools-files-in-a-container)). Leave the `.lock`
   file. This drops the commands still in it. Facts and catalogs come back
   with each host's next run.
4. Restart with `committed`.
5. Re-issue each deactivation listed in step 2: `puppet node deactivate
   <certname>`. **Leave out a host that has come back into use**: it would be
   deactivated, and its exported resources not collected, until its next run.

### Listing the deactivations in the spool

Nothing resends them: a deactivated host does not run, and `puppet node
deactivate` already reported success. With vx-muro stopped, as root (the
shipped unit's `DynamicUser` is not an account you can switch to) or as the
fixed user vx-muro runs as, with the `sqlite3` shell:

1. Check the file. For a container, [copy it
   out](kubernetes.md#the-spools-files-in-a-container) first.

   ```sh
   sqlite3 -readonly <command_spool_path> "PRAGMA integrity_check"
   ```

2. List them, whatever step 1 printed, and keep the certnames
   (`received_utc` is when vx-muro answered the command):

   ```sh
   sqlite3 -readonly <command_spool_path> \
     "SELECT seq, datetime(received_at / 1000, 'unixepoch') AS received_utc, certname
      FROM spool WHERE command = 'deactivate_node' ORDER BY seq"
   ```

3. The list is complete only if step 1 printed exactly `ok`, step 2 printed no
   error, and you have the log and it does not show the ERROR `spooled command
   unreadable; removed`. Otherwise add those of [the other
   list](#deactivations-the-spool-cannot-show): a damaged spool can leave out
   rows without an error.

### A damaged spool

1. Stop vx-muro, also if it keeps failing to start (in a container, [save the
   log first](kubernetes.md#the-spools-files-in-a-container)), and [list the deactivations
   in the spool](#listing-the-deactivations-in-the-spool).
2. **Always add** those of [the other
   list](#deactivations-the-spool-cannot-show), even if the first looks
   complete.
3. Delete the spool, as in step 3 of "To leave `queued`" under [A stuck
   spool](#a-stuck-spool).
4. Start vx-muro, still with `queued`. It creates an empty spool.
5. Re-issue each deactivation on the lists with `puppet node deactivate
   <certname>`, which needs vx-muro running. **Leave out a host that has come
   back into use**: it would be deactivated, and its exported resources not
   collected, until its next run.

### Deactivations the spool cannot show

Work the list out from your own records of `puppet node deactivate`:

1. Find the last time the spool was certainly empty before the first sign of
   this fault in the log: the ERROR `reading the command spool failed`,
   `spooled command unreadable; removed` or `the command spool is damaged`, or
   a start that failed with `the command spool <path> is damaged`. Either of
   these shows it:
   - a scrape of `vx_muro_command_queue_depth` with the value 0, taken under
     `command_ack: queued` (under `committed` it is always 0). Do not use one
     from after that sign: the gauge keeps its last value while the spool
     cannot be read;
   - a start with `command_ack: queued` and `log_level` `info` or `debug` that
     logged `serving` and did not log `replaying spooled commands answered 200
     before the last stop`.

   If the log shows no such sign, and only `PRAGMA integrity_check` found the
   damage, nothing dates it and the gauge may have missed commands: list all
   you have.
2. Go back a few minutes more, and further if the clocks may differ. List every
   deactivation made since then. If you found no such time, list all you have.
3. If `log_level` was `info` or `debug`, leave out each one that the log shows
   as stored after you issued it: `queued command applied` with `command`
   `deactivate_node` and its `certname`.
4. **Leave out a host that has come back into use**: re-issuing would
   deactivate it, and its exported resources would not be collected, until its
   next run.

If in doubt whether a deactivation was stored, keep it: for a host that is
still gone, a second one only makes `node_purge_ttl` count from the new one.
