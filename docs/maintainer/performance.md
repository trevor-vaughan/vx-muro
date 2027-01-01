# Performance: load test and SQLite driver comparison

For maintainers (start at the [README](../../README.md)). What the load test
does, the current numbers, which SQLite driver vx-muro uses and why, why
heavy reading slows writing, what the measurements decided, and what is still
open. Only the latest measurement of each figure is kept here.

## Targets

`task load` judges these. `test/load/report.go` owns the thresholds, and the
`load` task in `Taskfile.yml` the variables' defaults. The run interval is the
estate's Puppet run interval.

| Target | Why |
|---|---|
| Collection p99 for a 50-row result, while catalogs are written at the estate's rate, under 5 ms | A compile that collects waits for the answer, so writing must not slow it |
| Sustained ingest of at least hosts / run interval compiles a second with `CHANGE_PCT` percent of catalogs changing per run interval (default 1), no 503 | Anything slower falls behind the estate |
| Every catalog changed, absorbed within one run interval, no 503 | A change to code every host uses must be stored before the next runs, without failing compiles |
| Purge: every deactivated host (`PURGE_PCT` percent of the estate) purged, no 503, write timeout or purge error | Expiring hosts must not disturb the commands arriving meanwhile |

`task load`'s estate is the full mesh, every host collecting one resource from
every other (profile a), so the targets are judged on it. The latency of that
collect-every-`Sshkey` query and the store size are reported, not judged.

## Known limit: full mesh at 10,000 hosts

The load test's worst case is a full mesh: 10,000 hosts that each collect
every other host's `Sshkey` (profile a). It is a stress test, not a release
gate. vx-muro takes the load, but misses one target: a 50-row collection
while catalogs are written takes 9.6 ms at p99, against a target of 5 ms.
Avoid the pattern at that size; if you need it, expect that latency and a
slower first fill.

The usual pattern, a few hosts that collect (profile b: two monitoring hosts
collect every `Nagios_host`, 1% of hosts a group), meets every target at
10,000 hosts, with the same collection at 1.1 ms ([current
results](#current-results)).

The full mesh was last measured under schema 5, and has not been rerun under
the current schema 6:

| # | Target, full mesh, 10,000 hosts | Result | Last measured |
|---|---|---|---|
| 1 | Collection p99, 50-row result, writes at the estate's rate (< 5 ms) | **missed** | 9.62 ms (p50 0.59, max 15.62); schema 5, 2026-12-20 |
| 2 | Sustained ingest, 1% changing per run interval (≥ 5.56 compiles/s, no 503) | **PASS** | 22.2/s, 4.0×, 0 503; schema 5, 2026-12-20 |
| 3 | Full-estate change within one run interval (≤ 1,800 s, no 503) | **PASS** | 675 s, 14.8 catalogs/s, 0 503; schema 5, 2026-12-20 |
| 4 | Purge at that size (every host purged; no 503, write timeout or purge error) | **PASS** | 2,000 hosts in 1,103 s, 0 503; schema 4, 2026-12-16 ([purge](#purge-at-10000-hosts)) |
| 5 | Fresh-store fill (not a target) | **one 503** in 4 runs | 1,156-1,179 s, catalog p99 6.6-6.9 s; one catalog waited past `write_timeout` (max 23.1 s against 20 s); schema 5, 2026-12-20 |

Details: [full mesh at 10,000 hosts](#full-mesh-at-10000-hosts).

## Running it

```
task load                       # 1,000 hosts, modernc (the default build), ~10 min
task load HOSTS=10000           # the full run: ~10 GB free disk, about 50 minutes (measured under schema 5)
task load DRIVER=ncruces        # or mattn (needs gcc; builds with cgo)
task load MODE=llm              # print only missed targets and errors
task load HOSTS=200 PURGE_PCT=20  # populate, settle, then the purge phase (NODE_TTL 2m)
task load TRACE=1               # execution-trace the paced phase (not gate evidence; see below)
GOGC=400 task load              # GOGC and GOMEMLIMIT reach vx-muro, not the generator
```

Variables: `HOSTS` (1000), `RESOURCES` per host's own catalog (1500),
`CHANGE_PCT` of catalogs changing per run interval (1), `DURATION` of the
paced and steady phases (2m), `STEP` per reader count in the mixed phase
(30s), `DRIVER` (modernc, ncruces, mattn), `PURGE_PCT` (0: off; above 0
replaces the phases after settle with the purge phase) and `NODE_TTL` (2m;
with `PURGE_PCT`, vx-muro's `node_ttl` and `node_purge_ttl`; it must
outlast the longer of populate and settle, or hosts expire before the
purge phase keeps them alive: each host is silent for about one phase
(from its populate compile to its settle compile, then from its settle
compile to the start of the purge phase), not for both). Put `TEST_DIR` on a
disk with room, and on a filesystem with a real `fsync` if disk writes matter
(the build container's `/tmp` has none:
[why](#bytes-written-which-filesystem)).

`TRACE` (0: off) and `TRACE_SECONDS` (0: the whole paced phase) are for
finding out why a collection was slow: see [Tracing a run](#tracing-a-run).
`QUIET_WINDOW` (0: off), e.g. `15m`, makes `task load` wait before starting
vx-muro until `load quiet` has seen the host under the noise limits for that
long, and fail if it never does. `task bench` runs Go benchmarks for
before and after numbers: `task bench PKG=./internal/collect/ BENCH=Collect
COUNT=10` prints one line per benchmark (median ns/op, [min-max], median B/op
and allocs/op) and writes the raw output with the commit and the count of
changed paths to `.test-output/bench/<pkg>-<UTC time>.txt`; measure "before"
on the commit before the change, same machine, back to back.

`scripts/load.sh` builds vx-muro with the driver's build tag, has the
generator (`test/load`) mint a CA, a server certificate for localhost, a
`compiler` and a `reader` client certificate and a CRL with
`internal/testpki`, writes `.test-output/load/vx-muro.yaml`, starts
`vx-muro serve` on a fresh store under `.test-output/load/data` with
`GODEBUG=gctrace=1`, runs the generator, and stops vx-muro. Artifacts in
`.test-output/load/`: `report.json` (and a copy per run under `runs/`),
`generator.log`, `vx-muro.log`. The task fails when a judged target is
missed or any request fails other than with a 503. A phase's
`catalogs_unchanged` and `server_collect_over_5ms_share` come from scraping
vx-muro's metrics before and after it; when either scrape fails, both are
left out of the report, the phase has `metrics_missing: true` and the reason
is on stderr. The purge phase fails instead.

### Tracing a run

`task load TRACE=1` answers, request by request, whether a slow collection
coincided with garbage collection (mark phase, assists, stop-the-world),
a lock wait or a scheduling delay, which the gctrace lines and the p99
cannot say. `TRACE_SECONDS=N` traces only the first N seconds of the paced
phase. Execution traces show stop-the-world pauses, scheduling delay in the
mark phase, assists and root scanning, not the write barrier's cost
([GC guide](https://go.dev/doc/gc-guide)).

`TRACE=1` builds vx-muro with `-tags loadtrace`
(`internal/server/loadtrace.go`; release builds do not have it, and carry
only a nil `traceHook` variable) and starts it with `VX_MURO_TRACE_FILE`
set to `.test-output/load/trace.out`. The generator sends it SIGUSR1 as the
paced phase starts, the phase judged for the 5 ms collection target, and SIGUSR2 as the
phase ends (or after `TRACE_SECONDS`); vx-muro starts and stops
`runtime/trace` on them, creating the file 0600 and refusing to overwrite
one (`task load` deletes the old one first). A second start, or a stop when
none runs, is logged and ignored. A loadtrace build without
`VX_MURO_TRACE_FILE` still catches both signals, logs that tracing is not
configured and ignores them, so `load run -trace` cannot kill it. On
shutdown vx-muro stops and closes an active trace before it exits. Every request runs in a trace task named
by endpoint kind: `collect` (`/pdb/query/v4/resources`), `replace_catalog`,
`replace_facts`, `command_other`, `facts`, `nodes`, `graph` (`/v1/`) and
`other`; never the URL. The separate prober also appends each collection
slower than 5 ms, the item 1 target, to `slow-probes.tsv`: a header, then
the probe's wall-clock start (UTC) and its latency in ms, tab separated. Its
measurements are unchanged.

A traced run is not gate evidence: the trace costs CPU and adds
stop-the-world pauses of its own. `report.json` has `"trace": true` and
`"build_tag": "loadtrace"` (`"trace": false` otherwise), the console says
`traced: ... not valid as gate evidence`, and the 5 ms target's text ends in
`[traced: not valid as gate evidence]`, as a noisy run's ends in
`[noisy: ...]`. Compare a traced run's collection latency against an
untraced one's before reading anything into it. `TRACE=1` with `PURGE_PCT`
is refused: the purge run has no paced phase.

Size: measured 0.75 MB for 30 s at 200 hosts (25 KB/s) and 1.57 MB for the
first 40 s (`TRACE_SECONDS=40`) at 1,000 hosts (39 KB/s), where the two
probers make 40 collections a second and the generator 0.55 compiles a
second. It grows with the request rate and the number of garbage
collections, so a 10,000-host paced phase (5.56 compiles/s) will be larger
per second; that size has not been measured. Check `trace.out` after a
short run (`DURATION`, `TRACE_SECONDS`) before tracing the full phase:
`go tool trace` loads the whole file into memory.

Reading the trace:

1. `go tool trace .test-output/load/trace.out`, then "User-defined tasks"
   and the `collect` task type: its latency histogram is the distribution
   of every collection in the traced window, as vx-muro saw it (without
   the network and the client's decoding). Open the slowest bucket.
2. A task's page lists its time split into execution, scheduler wait,
   blocked on sync, syscalls and GC overlap, and links to its goroutine's
   timeline. In that timeline, GC shows as the "GC" and "STW" rows and the
   mark workers' and assists' slices on the processors; a lock wait is the
   goroutine blocked on a mutex or channel; scheduling delay is the time
   runnable but not running. Compare with a `collect` task in the fast
   buckets.
3. To find the probe behind a slow request: `slow-probes.tsv` gives each
   slow probe's wall-clock start. vx-muro logs the trace's start
   (`execution trace started`, `started_utc`) in `vx-muro.log`, at
   whatever `log_level` is set; the offset into the trace is the probe's
   start minus that time, to within the request's travel time. Sort the
   `collect` tasks by start time and look at the one at that offset.
   `go tool trace -d=parsed trace.out` prints every event, `TaskBegin`
   lines with their `Type`; `-pprof=sched` prints the scheduler-latency
   profile.

## What the generator sends

It talks to vx-muro as `openvoxdb-termini` does: commands are a
gzip body posted to
`/pdb/cmd/v1?version=…&certname=…&command=…&producer-timestamp=…`
with `X-Uncompressed-Length`; collections are `GET /pdb/query/v4/resources`
with the terminus's
`["and",["=","type",T],["=","exported",true],["not",["=","certname",HOST]],FILTER]`;
bodies are built from `internal/wire` types and encoded with
`wire.Canonical`.

One **compile** is what one agent run does through the Puppet server:
`replace_facts`, the compile's two collections, then `replace_catalog`
holding the collected resources, contained by `Class[main]`, as OpenVox
builds them: from the row's type, title and parameters in the collecting
class, so `exported` false, `file` and `line` null, and the collecting
class's tag instead of the exporting one's (checked against catalogs
compiled in the integration stack). Exports carry a manifest `file` and
`line`. The model assumes the two usual patterns: `Sshkey` exported and
collected by one class (`ssh_keys`), so its collected copy is the export's
collected form and is stored as a reference; `Nagios_host`
exported by `monitored` and collected by `monitor`, so its copies' tags
differ and stay rows.

The estate: each host's own catalog is about 1,500 resources from 40 of 120
shared classes (37 resources each, so most resource bodies are shared and
content addressing is exercised), with `contains` and `before` edges. Each
host exports five `Nagios_host` tagged with its group of ten hosts and one
`Sshkey`, each export also tagged with its own (host-specific) title as
Puppet tags a resource whose title is a valid tag, collects one other
group's `Nagios_host` (a 50-row result) and every other host's `Sshkey`
(all-collect-all). A changed catalog moves four of the host's classes to a
new revision: about 150 changed resources.
Facts change on every run (uptime).

Phases, in order, on one store:

| Phase | What runs | Measures |
|---|---|---|
| populate | every host's first compile, 16 at a time | fill rate, store size |
| settle | every host's second compile, 16 at a time: the first holds only the Sshkeys of hosts populated before it | completes every catalog |
| idle | 30 s of a separate-process prober (`load probe`) collecting a 50-row group 20 times a second, nothing else running | collection latency, idle |
| paced | compiles at the estate's own rate (hosts / `run_interval`, 1% changed) plus two probers collecting a 50-row group 20 times a second each, one in the generator's process and one in its own (`load probe`) | collection latency target, judged on the separate process |
| steady | compiles flat out, 16 at a time, 1% changed | sustained ingest target; collection under saturation |
| full change | every host once with a changed catalog, 16 at a time | full-estate change target; all-collect-all latency, store size |
| mixed | 4 compiles with changed catalogs flat out while 0, 1, 2, 4, 8 readers run facts lookups and `/v1` reads flat out | reading vs writing; WAL; GC |
| purge (only with `PURGE_PCT`, after settle, instead of idle to mixed) | deactivates `PURGE_PCT`% of hosts, spread over the estate, and waits for the lifecycle sweep to purge them (`node_purge_ttl` plus up to one tick of `node_ttl`/10), while 16 workers send `replace_facts` for every active host round robin, which also keeps them from expiring | purge time (first to last deactivated host gone, polled every 50 ms), writer stall (the facts commands' p99 and max), 503s, write timeouts, and the rise in `vx_muro_purge_failures_total`, failed expiries and incomplete purges (the phase runs on for `write_timeout` past the last host gone, so body garbage collection is inside it) |

Collection latency is timed at the client up to the last byte of the body
(decoding it is the generator's cost). The generator and vx-muro share one
machine, so client-side figures include the generator's CPU contention;
vx-muro's own `vx_muro_collection_duration_seconds` is reported alongside.
The in-process prober also carries the generator's own garbage collection
(it builds ~11,500-resource catalogs); the separate-process prober does not,
so the target is judged on it; the in-process figure is only reported.

The WAL is observed from outside without locks or statements: the `-wal`
file's size, its header's checkpoint sequence (it moves when a writer rewinds
the log), and the `-shm` index's `mxFrame` (log length) and `nBackfill`
(frames checkpointed) (`test/load/walprobe.go`). GC comes from the
`gctrace` lines, CPU from `/proc`.

## Current results

Run `final8`, 2026-12-28 and 29, schema 6: `task compare:full` with the
two vx-muro modes and OpenVoxDB. AMD Ryzen 7 5800H (16 threads), 28 GiB,
backend on CPUs 8-15, generator on 0-7, stores on xfs on a consumer NVMe drive
(QLC, no DRAM cache). External CPU load was at most 0.1 cores in every phase.
One repeat at 10,000 hosts, the median of three at 1,000. OpenVoxDB's figures,
and all those at 1,000 hosts, are in [the comparison](#results).

### 10,000 hosts, profile b

| | Committed | Queued |
|---|---|---|
| Fill, to all queryable | 291 s | 267 s |
| Fill, catalog answered, p50 / p99 | 352 / 471 ms | 14 / 171 ms |
| Settle (second pass), to all queryable | 64.3 s | 60.1 s |
| Full change, to all queryable (target: 1,800 s) | 247 s | 129 s |
| Full change, catalog answered, p99 | 374 ms | 61 ms |
| 50-row collection, idle, p50 / p99 | 0.28 / 0.36 ms | 0.28 / 0.37 ms |
| 50-row collection under writes, p50 / p99 (target: 5 ms) / max | 0.61 / 1.11 / 8.55 ms | 0.61 / 1.09 / 2.29 ms |
| Facts lookup under writes, p50 / p99 | 1.22 / 1.69 ms | 1.23 / 1.75 ms |
| Memory (PSS), steady / peak | 1.20 / 1.28 GB | 1.11 / 1.35 GB |
| Database file | 1.39 GB | 1.39 GB |
| Bytes written, fill | 7.66 GB | 8.05 GB |
| Bytes written, full change | 0.71 GB | 1.97 GB |
| Cold start to first answer | 7.9 s | 8.5 s |
| Commands answered 503 | 0 | 0 |

**Rate ceiling** (profile [c](#profiles), 10,000 hosts, every catalog
changed; a 10,000-host estate needs 5.56 compiles/s):

| | Sustained | Next rate, and why it topped out |
|---|---|---|
| Committed | 40/s, 7 times the need | 80/s: 98.3% of the compiles were offered (99% needed), all accepted, catalog p99 1.3 s |
| Queued | 80/s, 14 times the need | 160/s: 264 commands answered 503 |
| OpenVoxDB | 10/s, 1.8 times the need | 20/s: visibility lag still growing, 36 s at the step's end |

**The committed full change and rate ceiling above predate a fix.** They
are slower than the server of 2026-12-22 (run `final5`, same machine: 145 s,
80/s). [The cause](#an-idle-readers-pages-crowd-out-the-writer) was found and
fixed on 2026-12-30; these figures need a rerun
([open item 10](#open-items)).

The fill writes 5.5 times the database's size. The goal was at most 2; it is
not met.

### An idle reader's pages crowd out the writer

modernc's SQLite is built with `SQLITE_ENABLE_MEMORY_MANAGEMENT`, so every
connection of the process shares one page-cache budget and one eviction list.
A read connection past its own 2 MiB takes the least recently used pages, the
writer's included, and keeps them while it sits idle in the pool. The writer,
now under its own limit, allocates instead of recycling; the total is over the
budget, so SQLite drops each page as soon as the writer is done with it, and
the writer reads the same pages from the file for every catalog. The disk stays
idle (the kernel has the pages); the cost is CPU. Stores that fit in what the
writer has left (3,000 hosts) do not show it.

The large read was `newBodies`, which looks up a monitoring host's 50,000
digests before its catalog is stored (since 2026-12-22), but any large read
does it. In isolation, 20,000 lookups by a writer whose pages fit its cache:
163 file reads; after a large read on a connection left idle, 59,999; after one
on a connection then closed, 194.

So the pool closes a read connection idle for a second (`readIdleTime`). The
next read opens another: 0.45 ms median, 0.71 ms at most, the read included.
`PRAGMA shrink_memory` would not do: it empties the shared list, the writer's
pages too.

Full change of 10,000 hosts (profile b, committed), Ryzen 9 5900X, both
servers at once, each with its generator on one of the CPU's two chiplets, then
swapped:

| | Before | After |
|---|---|---|
| Run 1: to all queryable / server CPU / written | 316 s / 458 s / 1.20 GB | 199 s / 341 s / 1.10 GB |
| Run 2: to all queryable / server CPU / written | 235 s / 374 s / 0.86 GB | 155 s / 286 s / 0.78 GB |
| Written over fill, settle and full change, runs 1 / 2 | 9.84 / 9.44 GB | 9.68 / 9.39 GB |

### Drive wear: bytes written per compile

**The figure that matters for a flash drive** is what an ordinary day
writes, not the fill. The paced phase (5 minutes at the estate's rate, 10%
of catalogs changed by a small edit), `paced_backend_write_bytes` (the server
process's `write_bytes` in `/proc/PID/io`) over its compiles:

| | Committed | Queued | OpenVoxDB |
|---|---|---|---|
| Profile b, 10,000 hosts (1,666 compiles) | 50,600 | 139,000 | 1,386,000 |
| Profile b, 1,000 hosts (166 compiles, median of three) | 37,800 | 135,800 | 3,246,000 |
| Profile a, 1,000 hosts | 41,900 | 253,400 | 5,747,000 |
| Profile c, 1,000 hosts | 27,600 | 104,100 | 2,418,000 |
| **A day at 10,000 hosts, 48 runs each** (from the first row) | **24 GB** | **67 GB** | **665 GB** |

Queued mode writes each command to the spool before the store, so it costs
about 3 times as much at 10,000 hosts and 4 to 6 times at 1,000. One of the
three committed repeats of profile a wrote 124,500 bytes a compile, three times
the other two (40,600 and 41,900); why is not known. OpenVoxDB's figure
includes PostgreSQL's WAL and what its background processes write in those 5
minutes, which fewer compiles share at 1,000 hosts.

#### Bytes written: which filesystem

Compare builds only on one filesystem, and use one with a real `fsync`. The
same fill at 3,000 hosts wrote 1.83 GB on xfs and 0.53 GB on the build
container's overlay `/tmp`. That overlay is mounted `volatile`, which makes
`fsync` a no-op, and `write_bytes` charges a page when it is first dirtied:
without `fsync`, SQLite's repeated rewrites of a page are counted once. The
xfs figure is what a drive would take. The paced figure is the same on both,
because its writes are too sparse to coalesce.

### Startup: building the holders index

`Open` reads `host_resources` once to build the
[holders index](architecture.md#the-holders-index), before vx-muro listens.
It scans ranges of host ids, one worker per read connection
(`max_read_connections`, default 4, at most 8), and one goroutine feeds the
index. A 10,000-host store (profile b, 15.0 million rows), xfs, a 24-thread
machine, `holders index built` `seconds` over three restarts:

| `max_read_connections` | Restarts (s) |
|---|---|
| 4 (default) | 3.03, 3.09, 2.97 |
| 1 (one sequential scan) | 6.23, 6.15, 6.13 |

On `final8`'s slower machine the index took 6.7 s of the 7.9 s cold start, so
the 5 s goal is met on the first machine only. The time goes in SQLite
stepping through the rows and `database/sql`'s `Next` and `Scan`, not in the
index code. The index costs about 4 bytes a row (60 MB for 15 million rows,
by that count; not measured apart from the PSS above).

### Hosts by fact value

`/v1/hosts?fact=...&value=...` has no index to read: it walks the active hosts
in certname order and seeks each one's fact. At 10,000 hosts, five requests
each over TLS from `curl` on the same machine (so the times include the
connection), after a restart:

| Request (limit 100) | Time |
|---|---|
| `kernel=Linux`, every host matches: a page of 100 | 3.9-6.8 ms |
| `/v1/hosts` with no fact, a page of 100, for comparison | 3.3-3.7 ms |
| `networking.hostname` of the last host: one match, walks all 10,000 | 27.9-30.0 ms |
| `networking.hostname` that no host has: walks all 10,000 | 28.1-30.1 ms |

A common value costs what an unfiltered host list does; a rare one reads
every host, about 3 microseconds each.

### One large catalog holds the writer

Profile b's two monitoring hosts collect every `Nagios_host`, 50,000 at
10,000 hosts, in another class than the exporter's, so each copy is a new
body with its own tags. Stored in one transaction, the first full collection
held every other command for 4-6 s. Three quarters of
that was inserting bodies and their tags.

**So the new bodies are stored first, in batches**
([architecture](architecture.md#write-path)). The same 50,000-resource
catalog, with a second writer submitting an empty write every millisecond to
see how long it waits (xfs; one to three runs a row, on a machine with 26-37
runnable tasks on 24 threads, so read the times as indicative; the bytes
varied by under 5%):

| Bodies a batch, order | Longest wait of another write | Bytes written |
|---|---|---|
| one transaction (before) | 5.7-6.1 s | 235-240 MB |
| 2,000, digest order | 0.4-0.7 s | 905-944 MB |
| 5,000, digest order | 0.6 s | 542 MB |
| **10,000, digest order (chosen)** | **0.7 s** | **415 MB** |
| 2,000, by type and title | 0.8 s | 1,796 MB |
| 10,000, by type and title | 1.0 s | 634 MB |

Each batch rewrites index pages the others wrote, so small batches cost
drive wear; digest order keeps a batch on neighbouring pages. Below 10,000
the last transaction (the host's rows, 0.5-0.7 s) bounds the wait anyway.
A catalog of 10,000 resources or fewer takes none of this path.

At 10,000 hosts (profile b, committed, one run on a
machine with 15-20 cores of other load, so its times are not comparable
with `final8`'s): of 30,027 catalogs in the run, two took over 5 s in
`vx_muro_command_duration_seconds`, as many as there are monitoring hosts,
one took 2.5-5 s (in the fill) and the rest under 2.5 s. No facts command in
the second pass waited over 1.4 s. The second pass's **maximum** catalog
answer stays high, 10.3 s here: a monitoring host's own compile still waits
for its own catalog. Read the histogram, not the maximum, to see whether
others waited.

### Full mesh at 10,000 hosts

`task load HOSTS=10000` (profile a), schema 5,
2026-12-20, AMD Ryzen 7 5800H (16 threads), 28 GiB, the
generator on the same machine. The median of three runs, or the range where
one is given. Not rerun under schema 6.

| | Result |
|---|---|
| 50-row collection under writes, separate-process prober, p50 / p99 / max | 0.59 / **9.62** / 15.62 ms |
| 50-row collection, idle, p50 / p99 | 1.00 / 1.29 ms |
| 50-row collection, writes flat out, p50 / p99 | 1.42 / 23.97 ms |
| Sustained ingest | 22.2 compiles/s |
| Full change | 675 s, 14.8 catalogs/s |
| `Sshkey` all collect all, during the full change, p50 / p99 | 59.9-60.9 / 112.7-114.9 ms; 9,999 rows, 4.7 MB a query |
| Populate | 1,156-1,179 s; one 503 in four runs |
| Database file after the full change | 5.39-5.40 GB |
| Live heap peak | 1,030-1,060 MB |

Where vx-muro's CPU went in the paced phase (`perf`, by the function each
sample landed in, so attribution is partial): garbage collection 31%, catalog
digest 7%, catalog decode 7%, answering collections 4%. That shows where
cycles went, not what delayed the slowest 1%; tying the tail to garbage
collection or to the writer needs an execution trace ([open item
1](#open-items)). These figures do not include the allocation changes of
2026-12-21 (pooled decoder slices, parameters kept as canonical bytes).

**`GOGC` does not close it.** Under schema 5 on a 24-thread machine, before
the index's tag sets and encoded rows, cutting garbage collections 17-fold
moved p99 from 13.5 to 9.8 ms:

| vx-muro's setting | Collections in 300 s | Probe p50 / p99 (ms) | Peak RSS | Full change |
|---|---|---|---|---|
| default (`GOGC=100`) | 902 | 4.91 / 13.53 | not sampled (heap 1.25 GB) | 553 s |
| `GOGC=400` | 204 | 5.37 / 11.06 | 3.47 GB | 496 s |
| `GOGC=off GOMEMLIMIT=3GiB` | 53 | 5.72 / 9.78 | 3.28 GB | 493 s |

No setting met the target, so vx-muro ships none.

### Purge at 10,000 hosts

`task load HOSTS=10000 PURGE_PCT=20 NODE_TTL=130m`, schema 4, 2026-12-16;
not rerun since. Later schemas have far fewer rows to delete. 2,000 hosts and
22.7 million resource rows were gone 1,103 s from the first to the last, in
batches of at most 50,000 rows. The 36 million facts commands sent meanwhile
(3,914/s): p50 3.1 ms, p99 10.4 ms, max 8.25 s (41% of the 20 s
`write_timeout`), no 503, no write timeout, no purge error. The store file
does not shrink: SQLite reuses the freed pages.

## Store size

Profile b at 10,000 hosts, run `final8`, after a WAL checkpoint: **1,393 MB**
for 15.0 million `host_resources` rows and 29.0 million edges, **93 bytes a
resource row** counting everything, or 140 KB a host. From `dbstat`, indexes
included:

| Table | MB | Holds |
|---|---|---|
| `edges` | 944 | (host, source, target, relationship) as integers, and an index by target |
| `host_resources` | 229 | (host, resource, body), by integer id |
| `body_tags` | 114 | tags of each shared body |
| `bodies` | 53 | canonical JSON, shared between hosts |
| `facts` | 44 | each host's facts |
| `refs` | 6 | the (type, title) pairs the ids stand for |
| `collections`, `hosts`, `meta` | 4 | |

Edges are two thirds of the file, so they are where a smaller store would
have to come from.

Why it is laid out this way:

- **In `host_resources` and `edges`, keys are integers and rows are in host
  order only.** Text keys repeated
  in every index, and indexes ordered by body or by title, scattered each
  new host's inserts over the whole file. Dropping them made the file 3.9
  times smaller and the fill's writes 22 times fewer (3,000 hosts, xfs,
  against schema 5). Reads across hosts use the in-memory holders index
  instead ([architecture](architecture.md#the-holders-index)).
- **Bodies are shared.** A row points at its parameters, so 15 million rows
  share 129,000 bodies.
- **A collected copy that matches its export is a reference, not a row**
  ([architecture](architecture.md#collected-resources-the-metagraph)).
  Stored as rows, 10,000 hosts collecting each other's `Sshkey` took 37 GB
  (schema 4), 100 of its 115 million rows being copies, and grew with the
  square of the estate. As references they took 5.6 GB (schema 5). Copies
  collected in a class other than the exporter's carry different tags and
  stay rows; that cost is linear in the hosts that collect that way, unless
  every host does.

## SQLite drivers

The store's only driver-specific code is `driverName`, `dsn` and `damaged`
(which tells SQLite's corrupt and not-a-database errors from the rest), in
`internal/store/driver_*.go`, chosen by build tag: no tag gives
`modernc.org/sqlite` (`driver_modernc.go`), `-tags ncruces` gives
`github.com/ncruces/go-sqlite3`, `-tags mattn` (with `CGO_ENABLED=1`) gives
`github.com/mattn/go-sqlite3`. The default build links neither alternative
(`go version -m vx-muro` lists only `modernc.org/sqlite`), though both are
in `go.mod`.

### Vetting (dependency-vetting skill), 2026-12-16

| | modernc.org/sqlite (default) | github.com/ncruces/go-sqlite3 | github.com/mattn/go-sqlite3 |
|---|---|---|---|
| Version pinned | v1.62.0 | v0.39.0 (+ go-sqlite3-wasm/v6 v6.8.35500, julianday v1.0.0) | v1.14.55 |
| SQLite | 3.54.1 | 3.55.0 | 3.55.0 |
| How | C translated to Go | SQLite built to Wasm, translated to Go (wasm2go); no cgo | cgo |
| License | BSD-3-Clause | MIT | MIT |
| Maintenance | one maintainer | release 2026-12-09; 5 open issues; ~1,160 stars; one maintainer wrote ~95% of commits | release 2026-12-13; 149 open issues; ~9,300 stars; essentially one maintainer |
| Build | static, `CGO_ENABLED=0` | static, `CGO_ENABLED=0` | needs gcc and cgo; no static `task build` |
| Store tests | pass | **failed the `Files Private` spec** (`-wal` and `-shm` mode 0644); since fixed, not rerun | pass |
| Compiled with | `THREADSAFE=1`, `ENABLE_MEMORY_MANAGEMENT` | `THREADSAFE=0` (one Wasm instance per connection) | `THREADSAFE=1` |

Risk: every candidate is effectively single-maintainer. On its own, ncruces
creates `-wal` and `-shm` with 0666 minus umask; vx-muro pre-creates them
0600 and has ncruces copy the database file's mode. mattn costs the static
build. Both alternatives stay behind their build tags; modernc stays the
default.

### Read+write comparison, 1,000 hosts

`task load HOSTS=1000 DRIVER=…`, mixed phase: four compiles writing changed
catalogs flat out (the single writer saturated) while readers run facts
lookups and `/v1` reads flat out, 30 s per step. Same store code for all
three. Measured under schema 3: compare the drivers with each other, not
with today's rates. Catalogs committed per second:

| Readers | modernc | ncruces | mattn | modernc, `GOGC=400` |
|---|---|---|---|---|
| 0 | 17.1 | 17.2 | 17.9 | 19.7 |
| 1 | 15.1 | 15.6 | 16.0 | 18.7 |
| 2 | 13.5 | 14.1 | 14.6 | 17.0 |
| 4 | 11.8 | 12.2 | 12.5 | 14.7 |
| 8 | 9.0 (−47%) | 9.6 (−44%) | 9.9 (−45%) | 11.1 (−44%) |
| reads/s at 8 readers | 2,962 | 3,198 | 3,033 | 3,840 |

At 8 readers, every driver: WAL up to ~17,000 frames (65 MB, held by the
store's truncating checkpoint), 9-10 log restarts in 30 s against ~185 with
no readers, checkpoint backlog never above ~2,400 frames; vx-muro using
11-12 cores, the machine 14-15 of its 24 hardware threads (12 physical
cores); garbage collections up from ~1,300 to ~3,700 per 30 s.

Whole-run figures barely differ by driver either: populate 7.2 / 7.2 / 8.2
hosts/s, full change 25.4 / 26.4 / 26.8 catalogs/s (modernc / ncruces /
mattn). mattn is 5-10% faster
throughout; no driver is a clear win, so **modernc stays the default**.

The mattn figures in this document were measured with SQLite's memory
counter on; `DRIVER=mattn` now builds it off
(`-DSQLITE_DEFAULT_MEMSTATUS=0`, as modernc already is), so a new run is not
directly comparable with them.

## Why heavy reading slows writing

Full replacements can fall from about 12 to 2 a second with eight readers
running (measured by the benchmark run before vx-muro was written).
The cause is not SQLite's write-ahead log and not the driver. **The writer is
one CPU-bound goroutine, and readers take CPU from it**: their own work (TLS,
HTTP, JSON, SQLite page reads) and the garbage collection their allocation
drives, on a machine whose busy hardware threads share physical cores. modernc
adds a process-wide page-cache mutex on top.

Evidence:

1. **The WAL grows without bound under readers, but that is not what slows
   writes.** With continuous readers SQLite's automatic checkpoint can never
   rewind the log, because some reader always holds a snapshot in it. Without
   the bound (`fix(store): bound the write-ahead log`), 8 readers grow the
   `-wal` to 623 MB in 20 s with zero restarts (200 hosts). With the bound the
   log is truncated once it passes 64 MiB (about 67 MB), yet catalogs per
   second at 0/1/2/4/8 readers were 19.4/17.1/15.5/13.2/10.4 before and
   19.2/17.0/15.4/13.1/10.3 after. Checkpoints keep up throughout: the backlog
   stayed under ~2,900 frames.
2. **Every driver slows the same**: −47% (modernc), −44% (ncruces), −45%
   (mattn) at 8 readers (table above). So it is not modernc's translated C
   or its locking alone.
3. **CPU contention alone reproduces it.** `BenchmarkWriteUnderReaders`
   (`internal/store`, the in-process read+write phase) with no readers but
   unrelated busy-loop processes (`GOGC=off`): 8 busy loops slowed the
   write from 58 to 65 ms, 16 loops to 106 ms. The machine has 12 physical
   cores; in the
   load test vx-muro plus the generator kept 14-15 hardware threads busy at
   8 readers.
4. **Garbage collection is the largest part in-process.** Same benchmark,
   ms per changed-catalog write at 0 → 8 readers (measured before the
   `perf(store)` commits, so absolute times are higher than today's):

   | | GC on | `GOGC=off` |
   |---|---|---|
   | modernc | 55 → 119 | 58 → 80 |
   | ncruces | 54 → 104 | 57 → 64 |
   | mattn | 50 → 99 | 54 → 67 |

   - With GC off, ncruces and mattn lose 12-25%; modernc still loses ~40%.
   - Readers allocate; vx-muro's live heap is small (90-110 MB), so with the
     default `GOGC=100` it collected ~120 times a second at 8 readers, its
     idle-time mark workers filling otherwise idle cores.
   - End to end, `GOGC=400` cut collections fourfold and raised throughput
     15-26% at every reader count (table above), though the relative loss to
     readers stayed.
5. **modernc's remaining share is a global mutex.** modernc's SQLite is
   compiled with `SQLITE_ENABLE_MEMORY_MANAGEMENT` (`PRAGMA
   compile_options`), which puts every connection's page cache in one
   group behind one mutex: the mutex profile at 8 readers is dominated by
   `pcache1FetchWithMutex` / `pcache1Unpin` from readers and the writer
   alike. ncruces (`THREADSAFE=0`, one Wasm instance per connection) and
   mattn (separate caches) have no such shared lock, which is why they lose
   less with GC off.

So collection, which is how every compile
reads, must not touch SQLite, and it does not. `/v1` and facts reads cost
writes only through shared CPU.

## What the measurements decided

Choices in the code that came out of a measurement, and what was tried and
dropped. Times are from before schema 6
unless noted, so read them as ratios.

**The write path** ([architecture](architecture.md#write-path)):

- **One writer with group commit.** Half of the writer's time was the commit,
  so up to 128 queued commands (64 MiB) share one transaction. With the
  writer remembering committed ref and body ids, a 256 MiB page cache and a
  catalog decoder that reads tokens instead of building maps, a 1,000-host
  fill went from 86 to 48 s.
- **Parallel writers are not a way out:** SQLite has one writer per database
  file.
- **A catalog write prepares its statements once, not once per row.** Parsing
  was a fifth of the writer's CPU.
- **Tried and dropped:** savepoints per job inside a batch (92 s against 70:
  they journal every page a job touches); multi-row `INSERT`s (slower: they
  need a statement journal); `mmap_size` (no change); a 5 ms batching window
  (no gain); a passive checkpoint on a second connection after each commit
  (never finishes under continuous writes, so the log grows to its limit
  anyway); batches capped at 4 or 8 (59 and 64 s: smaller batches write more
  frames).
- **The write-ahead log is truncated behind a read gate.** With readers
  overlapping, SQLite can never rewind the log: it reached 623 MB in 20 s at
  8 readers. Past 64 MiB the writer closes the gate, waits for reads in
  flight and truncates (the `WALBounded Under Readers` spec). Without the gate,
  new readers starved the checkpoint and the writer stalled for the whole
  `busy_timeout`. The cost: one pathologically slow `/v1` read stalls writes
  and new reads for its duration.
- **Reads take their connection before the gate** (`store.readConn`). The
  other way round, reads queued for a connection held the gate and stalled
  the writer past `write_timeout`
  (the `Reads Queued For AConnection Do Not Hold The Gate` spec).

**Queued mode:**

- **Commands are spooled on disk, not held in memory.** In memory a
  1,000-host fill peaked at 3.5-3.9 GB, because prepared commands were held
  decoded; bounding them by decoded bytes gave 1.4 GB. The spool answers
  faster under load and settles sooner, for about 1.4 ms at p99 at the
  estate's rate, and for the extra disk writes above.
- The feeder prepares a bounded number of commands, and a stored command
  waiting for its row's in-order removal drops its prepared write. Each,
  when missing, cost 0.5-1.4 GB.

**Collections:**

- **Tag sets on the index's chunks and blocks**
  ([architecture](architecture.md#collection-index)) let a 50-row group
  collection skip the type's other exports: 412 → 11 µs over 50,000 exports.
  Puppet tags a resource with its title, so with 20 exports a host a chunk's
  set passes 1,024 tags and only block sets prune. Removing a host recomputes
  a chunk's set (under 0.2 ms); a sort-based recompute was 1.3-1.6 times
  faster here, but its worst case is not bounded by the 1,024 cap, so the
  merge stays.
- **Rows are encoded once per export**, not once per response: a 9,999-row
  collection's handler went from 19.0 to 4.1 ms, for 2-3 µs per stored export
  and about 480 bytes a row in memory (28.6 MB at 10,000 hosts;
  `vx_muro_export_index_encoded_bytes`).
- **A staged collection keeps its query and index view, not its rows.** Rows
  would have held about 5 GB (estimated) at 10,000 hosts collecting each
  other with failing compiles. The cost moves to `Staged.Take`, which reruns
  the filter when the host's catalog arrives.

**Allocation:**

- **The decoder's slices come from a free list in front of a `sync.Pool`.**
  The collector empties a pool about every four decodes under load, so the
  pool alone did not take. The free list **pins memory**: up to `GOMAXPROCS`
  x 8,192 x 176 bytes, about 35 MB at 24 cores.
- **Parameters are kept as canonical JSON bytes**, which the digest needs
  anyway, not rebuilt from a map: a third fewer allocations in the decoder,
  and a changed catalog's write 30% faster.
- **An unchanged catalog skips building its rows**: 3,142 → 179 allocations.
- `modernc.org/sqlite`'s per-statement `interruptOnDone` is 5% of allocated
  bytes and was left alone, being a driver internal.

## vx-muro versus OpenVoxDB

A repeatable head-to-head against stock OpenVoxDB with PostgreSQL, on the
same machine, estate, client and mTLS. vx-muro runs in both acknowledgement
modes: `committed` (the default: a command is answered 200 once it is
stored) and `queued` (`command_ack: queued`: answered once it is written to
the spool, as OpenVoxDB answers once a command is queued).

```
task compare                              # profile b at 1,000 hosts, 3 repeats per backend
VXMC_ALLOW_10K=1 task compare PROFILE=c HOSTS=10000   # any profile and size (10,000 hosts or more: gated)
task compare RUN=20261217T010000          # resume a run: finished units are skipped
task compare:full RUN=nightly             # the whole run in the background: the 1,000-host matrix, then b at 10,000 and the rate ceiling
VXMC_ALLOW_10K=1 task compare:matrix      # a, b, c at 1,000 x3; b at 10,000 once (refused whole if not allowed)
task compare MODE=llm                     # print only the summary tables and failures
```

The host needs rootless podman, Go, `jq`, `curl`, `git`, the `sqlite3` CLI (EL:
the `sqlite` package) and the usual coreutils, findutils, grep, sed, awk,
util-linux (Ubuntu has `fincore` in `util-linux-extra`) and procps-ng tools. As root, `scripts/compare.sh` exits 2 before the
first unit (the stores are measured and deleted under `podman unshare`). It also
lists any tool it cannot find and exits 2; the `sqlite3` CLI is otherwise first
needed only after a unit's load phases, so a host without it loses every vx-muro
unit's storage, cold start and recovery.

Variables: `PROFILE` (a, b, c), `HOSTS` (1000), `REPEATS` (3), `SCENARIOS`
(space-separated `PROFILE:HOSTS:REPEATS`, overriding the three), `BACKENDS`
(`vx-muro vx-muro-queued openvoxdb`; `vx-muro-queued` is vx-muro with
`command_ack: queued`, measured the same way, to visibility), `DURATION` of the
paced phase (5m), `IDLE` per idle probe (30s), `MEMORY_MB` budget per backend
(24576), `BACKEND_CPUS` and `CLIENT_CPUS` (default: the upper half of the
physical cores with their SMT siblings for the backends, the rest for the
generator), `DATA_DIR` for the stores (`.test-output/compare-data`, so on the
checkout's filesystem; each unit's data is deleted when it ends) and `RUN`.
`DATA_DIR` is created mode 0700 when absent; a symlink, a directory of another
user's or one writable by group or others is refused (exit 1), since it may be
in a shared directory such as `/tmp`. The run says where the stores go, and on
what filesystem, when it starts. `DATA_DIR` must be on a disk: on tmpfs
or ramfs the run warns, and its storage, cold-start and recovery figures do not
describe a disk.

Output: `.test-output/compare/<run>/`:
`summary.md` and `summary.json` (median, range and repeat count per metric;
`versions` is the latest invocation's `versions.json`, `unit_commits` the
distinct commits the units ran at), `commands.txt`, `versions.json`, and per unit (`<profile>-h<hosts>/<backend>/r<k>/`)
`compare.json` (generator), `ops.json` (storage, cold start, recovery,
footprint), `config/` (vx-muro's `vx-muro.yaml`; OpenVoxDB's
`/etc/puppetlabs/puppetdb` without `ssl/`, `/etc/sysconfig/puppetdb`,
PostgreSQL's `postgresql.conf`, `postgresql.auto.conf`, `pg_hba.conf` and every
non-default `pg_settings` row), `containers.txt` (the `podman run` command of
every container the unit started, in order), the containers' logs, `generator.log`,
`stderr.log`, `guard.json`, `versions.json` and its end marker (`done`,
`failed`, `guarded` or `skipped`); the run
directory also holds `bin/` and, after a quiet wait, `quiet.log`.

`summary.md` opens with "How this was run": the commands (`commands.txt`: the
one that started the driver, then each phase as a `task compare` with every
setting, defaults included), the commit, the versions, the machine and the
stores' directory and filesystem. Read it before publishing a report: the
directory and the run's name are yours.

Disk writes are `write_bytes` in `/proc/PID/io` over the backend's processes,
exited children included (the kernel adds them to their parent). OpenVoxDB's
and PostgreSQL's run as users of the containers, so theirs are read through
`podman unshare`. A phase with a process whose file could not be read is marked
`write_bytes_partial` in `compare.json`, and the summary leaves it out (`–`).
Runs up to `final7` could not read OpenVoxDB's at all; `final7`'s own
`summary.md` wrongly gave them as 0.

A unit marked `done`, `failed`, `guarded` or `skipped` is passed over when
the run is resumed, so freeing disk or memory does not rerun a guarded or
skipped one; delete a unit's directory to run it again.

A unit whose backend container stops before it answers is marked `failed` within
seconds, naming the container and its log.

Each unit is keyed on what its backend's results depend on
(`versions.json`, `test/load/provenance.go`): a vx-muro or vx-muro-queued unit
on the harness (a hash of the generator's Go sources with every module package
it imports, `internal/wire` among them, the script, the OpenVoxDB entrypoint and
image recipe), the machine and settings, and vx-muro's own sources (every
module package `cmd/vx-muro` imports) and the base image's ID; an OpenVoxDB
unit on the same harness, machine and settings and on OpenVoxDB's, Java's and
PostgreSQL's versions and image IDs. (The harness hash covers the image
recipes, the Containerfile, entrypoint and init SQL, not the images built from
them; the IDs do.) On resume, a finished unit whose key differs from the current one
moves to `superseded/` and runs again; so a change to vx-muro's server code
reruns only vx-muro's units, while a change to anything the generator builds
from reruns both.

Interrupting (send SIGTERM to `scripts/compare.sh` itself:
a SIGINT to the process group can stop `task` but not the script) stops the
unit under way, keeps its logs, removes the containers and deletes its data; it
reruns on resume.

### Results

Run `final8`, 2026-12-28 and 29: all three backends in one run, on the machine
under [Current results](#current-results). OpenVoxDB 8.19.0 on OpenJDK
21.0.12.1 with a 1,128 MB heap at 1,000 hosts and 10,128 MB at 10,000;
PostgreSQL 18.4, settings in [Fairness and settings](#fairness-and-settings);
vx-muro with its defaults, `log_level` info. At 1,000 hosts each cell is the
median of three repeats, with their range; at 10,000 hosts it is one run, so
it has none. No repeat was contaminated by host noise, and no request failed.

**What the numbers support** (ratios of medians; at 1,000 hosts over the three
profiles, at 10,000 profile b, with the rate ceiling on profile c):

| Metric | 1,000 hosts | 10,000 hosts |
|---|---|---|
| Storage | vx-muro: 9-13x less database; 24-30x less on disk with PostgreSQL's WAL and the queue | vx-muro: 9.4x less database, 12x less on disk |
| Fill, to 99% queryable | vx-muro, 2.8-3.4x sooner | vx-muro, 3.0x sooner committed, 3.3x queued |
| Fill, to all queryable | vx-muro: 25-31 s. OpenVoxDB put a catalog back on its queue for an hour in 8 of 9 runs (below), and took 84 s in the other | vx-muro: 291 s committed, 267 s queued, against 890 s. The rate ceiling's fill (profile c) hit the hour too |
| Full change, to all queryable | vx-muro, 3.7-5.3x sooner | vx-muro, 2.5x sooner committed, 4.9x queued |
| Sustained compiles, every catalog changed | not measured | vx-muro: 40/s committed, 80/s queued, against 10/s |
| A catalog command answered (the compile waits for it), fill, p50 | Both answering once queued: vx-muro, 5.9-7.3x sooner (11-12 ms against 68-85). Committed mode answers once stored: 336-344 ms (note 1) | Both queued: vx-muro, 7.0x sooner (14 ms against 98). Committed: 352 ms (note 1) |
| The same at full change, p99 | Both queued: vx-muro in profiles b and c (47-50 ms against 142-145); in a the ranges overlap (79 against 72). Committed: 233-256 ms (note 1) | vx-muro: 61 ms queued, 374 ms committed, against 696 ms |
| 50-row collection, p99 | vx-muro: 33-38x faster idle, 19-21x while catalogs change at the estate's rate | vx-muro: 240x idle, 87x under writes (1.1 ms against 96) |
| Facts lookup, p99 | vx-muro: 6.9-7.4x faster idle, 3.8-5.9x under writes | vx-muro: 9.3x idle, 9.1x under writes |
| Memory (PSS), steady | vx-muro, less by 6.9-8.0x committed, 6.0-6.8x queued | vx-muro, less by 9.7x committed, 10x queued |
| CPU per 1,000 compiles | vx-muro, 5.2-7.6x less | vx-muro, 4.9-5.9x less |
| Bytes written per compile at the estate's rate | vx-muro, 86-137x less committed, 23-24x less queued | vx-muro, 27x less committed, 10x less queued |
| Cold start on a populated store | vx-muro, 0.9-1.1 s against 5.4 s | OpenVoxDB, 5.4 s against 7.9-8.5 s (note 2) |
| Store lost to complete data | Not comparable (note 3): OpenVoxDB 14-19 s from a fresh backup; vx-muro 28-51 s committed, 25-42 s queued, from its hosts | Not comparable (note 3): OpenVoxDB 287 s; vx-muro 355 s committed, 328 s queued |

Three rows need reading with how each backend works:

1. **OpenVoxDB's 200 means queued, committed mode's means stored.** OpenVoxDB
   writes the command to its queue, answers, and stores it later. Committed
   mode answers after the commit, so its time includes the wait for the one
   writer (16 compiles at once queue for it). Queued mode is the like-for-like
   comparison. Its p99 in the 10,000-host fill is no better than OpenVoxDB's
   (171 ms against 164), since the spool fills and answers then wait for the
   writer.
2. **vx-muro builds its [holders index](#startup-building-the-holders-index)
   before it listens**: 6.7 s of the 7.9 s, growing with the store. It is what
   answers cross-host reads from memory. OpenVoxDB's 5.4 s is the same at both
   sizes. The difference is real, about 3 s a restart.
3. **OpenVoxDB restores a backup; vx-muro has none to restore.** OpenVoxDB's
   figure starts from a backup taken just before, whose own time is not in it
   (11-15 s at 1,000 hosts, 106 s at 10,000), and its data is as old as that
   backup. vx-muro's is derived: an empty start plus the fill, and the settle
   where catalogs need a second pass, flat out; in production it refills at the
   agents' pace, up to one run interval. Without a backup OpenVoxDB refills the
   same way, and the fill rows compare that: vx-muro is about 3x sooner.

Queued mode buys its fast answer with disk writes ([drive
wear](#drive-wear-bytes-written-per-compile)), with more memory at 1,000 hosts,
and with PuppetDB's meaning of a 200: an answered command may still fail to be
stored (it is then logged and dropped), where committed mode's 200 means stored.

**Caveats.**

- One machine, the generator beside the backends (on disjoint CPUs); CPU
  pinning, not cgroup caps, and a memory budget that sizes OpenVoxDB but is
  not enforced; the page cache warm except where evicted for cold starts.
- **One run per backend at 10,000 hosts**, OpenVoxDB included, so those figures
  have no range. An earlier run of the same server code (`final7`) gave
  vx-muro's fill, settle and full-change times within 3% of these.
- Collection latency is that of the separate-process prober. The generator's
  own prober, which carries its garbage collection, is reported beside it in
  `summary.md`.
- Reports are sent to neither backend (OpenVoxDB would store them in
  production). OpenVoxDB's access log is on, vx-muro logs at info.
- OpenVoxDB's delayed retry is stock behaviour on a fresh store with
  concurrent first catalogs, so "to all queryable" is what an operator
  rebuilding it sees, and "to 99%" the fairer throughput figure.

#### Profile b, 10,000 hosts

| Metric | vx-muro | vx-muro, queued | OpenVoxDB |
|---|---|---|---|
| Storage: database (GB) | 1.39 | 1.39 | 13.1 |
| Storage: total on disk, WAL and queue (GB) | 1.39 | 1.39 | 17.4 |
| Fill: to 99% queryable (s) | 291 | 265 | 883 |
| Fill: to all queryable (s) | 291 | 267 | 890 |
| Fill: catalog answered, p50 (ms) | 352 | 14.0 | 98.3 |
| Fill: catalog answered, p99 (ms) | 471 | 171 | 164 |
| Settle: to all queryable (s) | 64.3 | 60.1 | 298 |
| Full change: to all queryable (s) | 247 | 129 | 624 |
| Full change: catalog answered, p99 (ms) | 374 | 60.6 | 696 |
| Collection, 50 rows, idle: p50 / p99 (ms) | 0.279 / 0.364 | 0.283 / 0.369 | 66.1 / 87.3 |
| Collection, 50 rows, under writes: p50 / p99 (ms) | 0.613 / 1.11 | 0.614 / 1.09 | 73.5 / 96.1 |
| Collection, 50 rows, under writes: max (ms) | 8.55 | 2.29 | 155 |
| Facts lookup, idle: p50 / p99 (ms) | 0.460 / 0.563 | 0.466 / 0.573 | 4.08 / 5.25 |
| Facts lookup, under writes: p50 / p99 (ms) | 1.22 / 1.69 | 1.23 / 1.75 | 5.63 / 15.5 |
| Memory, steady state (PSS, GB) | 1.20 | 1.11 | 11.6 |
| Memory, peak (PSS, GB) | 1.28 | 1.35 | 11.7 |
| CPU per 1,000 compiles, fill (s) | 64.9 | 66.7 | 327 |
| CPU per 1,000 compiles, full change (s) | 43.5 | 36.1 | 213 |
| Bytes written, fill (GB) | 7.66 | 8.05 | 76.6 |
| Bytes written, full change (GB) | 0.709 | 1.97 | 45.8 |
| Bytes written per compile, at the estate's rate (kB) | 50.6 | 139 | 1,386 |
| Cold start to first answer (s) | 7.92 | 8.46 | 5.38 |
| Recovery to complete data (s; not like for like) | 355 | 328 | 287 |
| Processes / threads | 1 / 14 | 1 / 15 | 62 / 146 |

#### Profile a, 1,000 hosts

| Metric | vx-muro | vx-muro, queued | OpenVoxDB |
|---|---|---|---|
| Storage: database (GB) | 0.149 | 0.149 | 1.92 |
| Storage: total on disk, WAL and queue (GB) | 0.149 | 0.149 | 4.52 (4.31–4.53) |
| Fill: to 99% queryable (s) | 31.0 (30.3–31.2) | 25.5 (25.5–25.6) | 85.9 (84.9–103) |
| Fill: to all queryable (s) | 31.0 (30.3–31.2) | 25.5 (25.5–25.6) | 3,606 (3,605–3,606) |
| Fill: catalog answered, p50 (ms) | 344 (333–348) | 11.5 (11.0–11.5) | 68.2 (67.9–72.3) |
| Fill: catalog answered, p99 (ms) | 520 (517–545) | 47.1 (45.3–48.5) | 128 (121–854) |
| Settle: to all queryable (s) | 19.8 (19.6–20.4) | 15.8 (15.7–15.8) | 81.7 (78.9–87.1) |
| Full change: to all queryable (s) | 19.2 (18.8–19.2) | 14.6 (14.5–15.5) | 76.5 (76.4–76.7) |
| Full change: catalog answered, p99 (ms) | 256 (243–263) | 78.6 (71.4–79.3) | 71.5 (68.5–87.9) |
| Collection, 50 rows, idle: p50 / p99 (ms) | 0.272 (0.271–0.279) / 0.414 (0.413–0.444) | 0.269 (0.267–0.277) / 0.410 (0.400–0.427) | 9.21 (8.90–9.21) / 15.7 (15.2–16.8) |
| Collection, 50 rows, under writes: p50 / p99 (ms) | 0.493 (0.485–0.495) / 0.727 (0.722–0.732) | 0.493 (0.493–0.505) / 0.750 (0.733–0.774) | 9.08 (8.90–9.14) / 14.9 (12.8–15.4) |
| Collection, 50 rows, under writes: max (ms) | 1.88 (1.87–2.72) | 2.26 (1.92–2.50) | 18.4 (16.7–19.6) |
| Facts lookup, idle: p50 / p99 (ms) | 0.463 (0.456–0.464) / 0.713 (0.696–0.714) | 0.458 (0.456–0.463) / 0.720 (0.720–0.732) | 3.69 (3.65–3.70) / 5.29 (5.27–5.83) |
| Facts lookup, under writes: p50 / p99 (ms) | 1.20 (1.16–1.22) / 1.70 (1.69–1.73) | 1.23 (1.21–1.25) / 1.78 (1.71–1.78) | 5.27 (5.08–5.30) / 9.97 (7.35–10.5) |
| Memory, steady state (PSS, GB) | 0.469 (0.466–0.477) | 0.550 (0.539–0.555) | 3.67 (3.64–3.67) |
| Memory, peak (PSS, GB) | 0.481 (0.479–0.486) | 0.572 (0.571–0.575) | 3.85 (3.79–3.86) |
| CPU per 1,000 compiles, fill (s) | 72.1 (70.5–72.5) | 66.4 (66.2–66.8) | 379 (376–391) |
| CPU per 1,000 compiles, full change (s) | 48.5 (48.4–48.8) | 56.2 (56.2–56.4) | 368 (368–370) |
| Bytes written, fill (GB) | 0.562 (0.546–0.563) | 0.563 (0.561–0.566) | 8.94 (8.90–9.31) |
| Bytes written, full change (GB) | 0.148 (0.138–0.150) | 0.502 (0.502–0.503) | 3.98 (3.52–4.00) |
| Bytes written per compile, at the estate's rate (kB) | 41.9 (40.6–125) | 253 (253–254) | 5,747 (5,667–6,138) |
| Cold start to first answer (s) | 1.12 (1.12–1.13) | 1.14 (1.11–1.34) | 5.42 (5.27–5.43) |
| Recovery to complete data (s; not like for like) | 51.1 (50.2–51.9) | 41.7 (41.6–41.8) | 19.0 (18.9–19.0) |
| Processes / threads | 1 / 14 | 1 / 14 | 62 / 145 (144–146) |

#### Profile b, 1,000 hosts

| Metric | vx-muro | vx-muro, queued | OpenVoxDB |
|---|---|---|---|
| Storage: database (GB) | 0.146 | 0.146 | 1.33 |
| Storage: total on disk, WAL and queue (GB) | 0.146 | 0.146 | 3.54 |
| Fill: to 99% queryable (s) | 28.4 (28.3–28.5) | 25.0 | 82.0 (81.6–82.6) |
| Fill: to all queryable (s) | 28.5 (28.3–28.5) | 25.0 (25.0–25.1) | 3,604 (3,604–3,605) |
| Fill: catalog answered, p50 (ms) | 337 (326–337) | 12.4 (12.3–12.5) | 83.5 (79.5–87.1) |
| Fill: catalog answered, p99 (ms) | 533 (533–538) | 52.0 (51.7–57.1) | 139 (131–142) |
| Settle: to all queryable (s) | 6.55 (6.55–6.58) | 7.16 (7.13–7.16) | 25.1 (24.9–25.4) |
| Full change: to all queryable (s) | 14.3 (14.2–14.4) | 12.0 | 53.4 (53.2–53.5) |
| Full change: catalog answered, p99 (ms) | 233 (221–256) | 50.0 (49.8–51.3) | 142 (139–145) |
| Collection, 50 rows, idle: p50 / p99 (ms) | 0.277 (0.272–0.281) / 0.434 (0.408–0.441) | 0.275 (0.274–0.282) / 0.434 (0.428–0.446) | 11.6 (11.5–11.8) / 14.5 (14.4–14.5) |
| Collection, 50 rows, under writes: p50 / p99 (ms) | 0.492 (0.490–0.492) / 0.743 (0.721–0.747) | 0.497 (0.489–0.501) / 0.750 (0.725–0.757) | 10.6 (10.6–10.7) / 13.9 (13.7–14.3) |
| Collection, 50 rows, under writes: max (ms) | 2.29 (2.17–3.54) | 1.93 (1.69–2.25) | 32.2 (30.6–32.9) |
| Facts lookup, idle: p50 / p99 (ms) | 0.462 (0.460–0.468) / 0.705 (0.691–0.720) | 0.462 (0.457–0.467) / 0.713 (0.682–0.713) | 3.70 (3.70–3.73) / 5.23 (5.17–5.35) |
| Facts lookup, under writes: p50 / p99 (ms) | 1.24 (1.17–1.25) / 1.73 (1.70–1.77) | 1.24 (1.22–1.25) / 1.76 (1.75–1.78) | 5.19 (5.17–5.21) / 7.25 (6.74–8.14) |
| Memory, steady state (PSS, GB) | 0.438 (0.436–0.440) | 0.502 (0.496–0.502) | 3.03 (3.02–3.04) |
| Memory, peak (PSS, GB) | 0.459 (0.458–0.460) | 0.570 (0.569–0.572) | 3.15 (3.15–3.17) |
| CPU per 1,000 compiles, fill (s) | 63.8 (63.6–64.1) | 63.8 (63.5–63.9) | 334 (332–336) |
| CPU per 1,000 compiles, full change (s) | 32.5 (32.5–32.6) | 33.7 (33.6–33.7) | 202 (200–203) |
| Bytes written, fill (GB) | 0.539 (0.537–0.541) | 0.559 (0.558–0.561) | 8.84 (8.79–8.86) |
| Bytes written, full change (GB) | 0.145 (0.141–0.146) | 0.239 (0.238–0.241) | 3.39 (3.37–3.40) |
| Bytes written per compile, at the estate's rate (kB) | 37.8 (37.4–38.1) | 136 (131–136) | 3,246 (2,858–3,317) |
| Cold start to first answer (s) | 1.12 (0.692–1.12) | 1.01 (1.00–1.12) | 5.44 (5.42–5.45) |
| Recovery to complete data (s; not like for like) | 35.3 (35.1–35.3) | 32.4 (32.4–32.5) | 13.7 (13.6–14.2) |
| Processes / threads | 1 / 14 | 1 / 14 | 62 / 145 (145–146) |

#### Profile c, 1,000 hosts

| Metric | vx-muro | vx-muro, queued | OpenVoxDB |
|---|---|---|---|
| Storage: database (GB) | 0.138 | 0.138 | 1.33 |
| Storage: total on disk, WAL and queue (GB) | 0.138 | 0.138 | 3.53 (3.53–4.81) |
| Fill: to 99% queryable (s) | 28.2 (28.2–28.4) | 25.0 (24.9–25.0) | 82.6 (82.6–83.2) |
| Fill: to all queryable (s) | 28.2 (28.2–28.4) | 25.0 | 3,605 (83.7–3,605) |
| Fill: catalog answered, p50 (ms) | 336 (332–338) | 11.6 (11.1–12.4) | 85.1 (83.9–89.2) |
| Fill: catalog answered, p99 (ms) | 527 (527–538) | 49.1 (48.5–50.5) | 132 (132–144) |
| Settle: to all queryable (s) | 6.04 (6.02–6.11) | 7.02 (7.02–7.03) | 25.2 (24.4–25.9) |
| Full change: to all queryable (s) | 14.1 (14.0–14.2) | 11.9 | 52.8 (52.5–53.9) |
| Full change: catalog answered, p99 (ms) | 240 (227–256) | 46.9 (42.7–51.3) | 145 (142–151) |
| Facts lookup, idle: p50 / p99 (ms) | 0.460 (0.460–0.462) / 0.770 (0.747–0.781) | 0.458 (0.454–0.461) / 0.765 (0.755–0.767) | 3.79 (3.75–4.14) / 5.31 (5.28–6.39) |
| Facts lookup, under writes: p50 / p99 (ms) | 1.35 (1.34–1.35) / 1.76 (1.76–1.80) | 1.36 (1.35–1.36) / 1.77 (1.72–1.78) | 5.68 (5.66–5.74) / 6.65 (6.58–6.80) |
| Memory, steady state (PSS, GB) | 0.382 (0.378–0.388) | 0.446 (0.443–0.447) | 3.05 (3.00–3.05) |
| Memory, peak (PSS, GB) | 0.397 (0.394–0.402) | 0.510 (0.508–0.514) | 3.17 (3.14–3.22) |
| CPU per 1,000 compiles, fill (s) | 63.4 (63.4–63.6) | 63.2 (63.1–63.2) | 337 (334–338) |
| CPU per 1,000 compiles, full change (s) | 31.4 (31.4–31.5) | 32.8 (32.7–32.8) | 198 (197–202) |
| Bytes written, fill (GB) | 0.537 (0.536–0.540) | 0.557 (0.557–0.558) | 8.82 (7.59–8.82) |
| Bytes written, full change (GB) | 0.130 (0.108–0.130) | 0.215 (0.215–0.217) | 3.38 (3.38–4.78) |
| Bytes written per compile, at the estate's rate (kB) | 27.6 (27.5–28.2) | 104 (103–124) | 2,418 (2,239–6,358) |
| Cold start to first answer (s) | 0.902 (0.693–0.906) | 0.902 (0.895–0.906) | 5.43 (5.40–5.46) |
| Recovery to complete data (s; not like for like) | 28.5 (28.5–28.7) | 25.3 (25.2–25.3) | 14.0 (13.5–14.1) |
| Processes / threads | 1 / 14 | 1 / 14 | 62 / 143 (142–145) |

### Pausing, stopping and resuming

A long run can be paused, stopped and resumed from any shell, as often as needed:

```
task compare:full       # start a whole run (RUN=main unless given): 1,000 hosts, then 10,000 and the rate ceiling
task compare:pause
task compare:resume
task compare:stop       # end the run: driver, unit, containers
task compare:status     # run state, phase, unit under way, ETA
task compare:10k        # allow the 10,000-host part of a run started otherwise (refused while paused)
```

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
  state "Waiting at gate" as Gate
  [*] --> Running: compare full or resume
  Running --> Paused: compare pause
  Paused --> Running: compare resume
  Running --> Gate: small phase done, 10k not allowed
  Gate --> Running: compare 10k
  Gate --> Paused: compare pause
  Paused --> Gate: compare resume, 10k not allowed
  Running --> Waiting: machine held, provenance changed or retry due later
  Waiting --> Running: cleared or retried
  Waiting --> Paused: compare pause
  Running --> Stopped: compare stop
  Paused --> Stopped: compare stop
  Gate --> Stopped: compare stop
  Waiting --> Stopped: compare stop
  Stopped --> Running: compare full or resume
  Running --> Failed: seventh try unfinished
  Failed --> Running: compare resume
  Running --> Complete: all units finished
  Complete --> [*]
```

`compare:pause` marks the run paused, sends SIGTERM to its
`scripts/compare.sh` (whose trap stops the unit under way, removes its
containers and deletes its data; that unit runs again on resume), waits for
it to end and checks that no container or generator of the run is left.
`compare:stop` ends the run: it kills the driver, which a pause leaves waiting,
and the unit under way with its containers and data. The run is then stopped,
not paused (`compare:status`: "stopped: N of M units finished"), and another
run can start. Finished units stay on disk: `compare:full` or `compare:resume`
with the same `RUN` runs only the rest, a new `RUN` starts afresh.
`compare:resume` clears the mark and, if none is running, starts a driver in
the background (`scripts/compare-ctl.sh drive`, log
`.test-output/compare/<run>/ctl/driver.log`) that runs the matrix and then
the ceilings, skipping finished units, and waits whenever the run is paused.
The driver runs `compare:matrix`'s scenarios under 10,000 hosts first, then
waits for `task compare:10k` before its 10,000-host scenarios and the
ceilings. While it waits, `compare:status` reports "waiting at gate" and
gives no finish time: the estimate is the 10,000-host part's duration once
started ("10k part takes ~X - Y once started"). Otherwise it gives the ETA
and finish times. The ETA (`test/compareeta`) estimates each remaining unit from its finished
siblings' wall times (noisy reruns included), extrapolates a size not yet
run from the largest smaller one of the same profile and backend (ingest
scaled with hosts, hosts² for profile a; OpenVoxDB's retry wait fixed; the
rest fixed at best and scaled at worst), and guesses the ceilings per step,
using the steps and sizes the run recorded in `versions.json`.
The control script is outside the harness's provenance key, so pausing,
resuming and changing it never make finished units run again.

The background phases take `BACKENDS`, `DURATION`, `IDLE`, `MEMORY_MB`,
`BACKEND_CPUS`, `CLIENT_CPUS` and `DATA_DIR` as `compare` does, given to
`compare:full`, `compare:10k` or `compare:resume` as task variables (or set in
the environment):

```
task compare:full RUN=nightly DATA_DIR=/srv/bench MEMORY_MB=16384
task compare:resume RUN=nightly      # keeps both
```

The first of these commands records them in
`.test-output/compare/<run>/ctl/settings`, and later ones, the estimate of
`compare:status` included, use that record. A later command that names
another value, or a value for a variable the run left at its default, is
refused (exit 1); with `FORCE=1` (a task variable or exported; the variable
decides when both are given), `compare:resume` or `compare:10k` records the
new value instead. A driver that is running takes a new value from its next
phase. Finished units measured with another `DURATION`, `IDLE`, memory budget
or CPU list then count as a provenance change and run again: those of a phase
the driver has already passed are set aside without being measured again, so
the run ends incomplete and needs one more `compare:resume`. `BACKENDS` and
`DATA_DIR` set no unit aside. A change made during the last phase reaches no
phase at all: the run can end complete on the old value while the record names
the new one.

A run with a `versions.json` is also held to what it was measured with, record
or not (one started in the foreground, or before settings were recorded).
`compare:resume` and `compare:10k` refuse (exit 1), naming each difference,
when the `DURATION`, `IDLE`, memory budget or CPU lists the phases would use,
given, recorded or default, are not those in the file; so too for the
`VXMC_CEILING_*` and `VXMC_NOISE_*` variables when no driver is running (a
running one keeps its own). Give the measured values, or `FORCE=1`. A run
without the file resumes on what is given or the defaults. A value holding
`"`, `$`, a backquote, a backslash, a newline or `{{` is refused (exit 2),
because task or the shell would evaluate it; so is an unknown name in
`BACKENDS`, given or recorded, with the valid ones listed (replace a recorded
one with `BACKENDS=… FORCE=1`). In a task variable, though, `task`
expands `{{…}}` as a template before the script sees it: what is checked and
recorded is the result.

The guard's limits (`VXMC_GUARD_*`, see [The machine's
guard](#the-machines-guard)) are not recorded: a driver keeps those of
the environment it was started in, and a resume that finds it alive changes
nothing. To change them, `compare:stop` the run and give the new ones to
`compare:resume`, which then starts a new driver. A resume that starts a
driver refuses a limit the guard cannot read (exit 2, with `FORCE=1` too), and
starts nothing.

One run at a time: `scripts/compare.sh` runs itself under flock(1) on
`/tmp/vx-muro-compare.lock` (the containers' names, ports and CPUs are the
machine's), so a second one, of any run name, refuses with exit 75 and
names the holder; the driver holds `/tmp/vx-muro-compare-driver.lock` the
same way, and a phase that meets the run lock waits for it. `/tmp` is
shared, so both scripts refuse a lock or `.owner` file there that is a
symlink, not a regular file or another user's: its owner or root has to
remove it. A paused run
starts nothing: `compare.sh` checks the mark at start and before every unit,
so a pause that lands while a phase is starting still holds. Scenarios of
10,000 hosts or more run only once `task compare:10k` (or `compare:full`)
allowed them for the run, or with `VXMC_ALLOW_10K=1`, at every entry point;
`compare:10k` refuses while the run is paused.

A run's finished units count only while the checkout and toolchain they ran
with stay as they were: every phase start recomputes the provenance key,
and a change to vx-muro's sources, `test/load`, the scripts, the
OpenVoxDB recipe, Go, podman, the kernel, the machine's CPU model or memory
(in whole GiB) or the ID of one of the run's images would move the finished
units it covers to `superseded/`. So `compare:status` warns ("resume would
supersede N finished units (changed: …)"), `compare:resume` refuses unless
`FORCE=1`, and the driver waits before a phase while the key differs
(`compare:status`: "waiting: provenance changed since the run started").
A `FORCE=1` resume lets the next phase through only; the phase after it
checks again. When the key cannot be checked (a tool or `versions.json`
fails to read), `compare:resume` refuses, with `FORCE=1` too, the driver waits
("waiting: cannot check the provenance") and `compare:status` warns. Do not
edit, commit or check out in this repository, or update the toolchain, while a
run is unfinished; work in a separate worktree.

A phase counts as finished only when every unit of its scenarios has a
`done`, `failed`, `guarded` or `skipped` marker, whatever `compare.sh`'s
exit code (it ends 1 after a failed unit, because its summary reports the
failure; the run goes on). A phase that leaves units unfinished (its setup
failing before any unit, say) runs again after 1, 2, 4, 8, 15 and 30
minutes (`compare:status`: "waiting: retrying <phase> in N min, at …
(attempt k of 7; …)"; `compare:resume` retries at once); after the seventh
try the driver stops and the run is `failed: <phase>` (details in
`driver.log`; `compare:resume` tries again). A phase refused by the
machine's lock (exit 75) or stopped by a pause runs again without counting
as a try. The driver takes the phases' scenarios from `task --dry`; if that
gives none, it runs nothing and stops `failed: plan`.

The start of a run names each backend it targets, with what it is (vx-muro
in its default mode, vx-muro with `command_ack: queued`, stock OpenVoxDB with
PostgreSQL), and where the stores go; `driver.log` names each phase's
backends and scenarios, and the second line of `compare:status` the run's
backends.

The first line of `compare:status` names the run's state: "not started"
(with the `compare:full` command), running, paused, stopped, "waiting at gate",
"waiting: …" (for the machine, "another compare run holds the machine
(pid …, run …)", logged every 5 minutes while it lasts; for the
provenance; or to retry a phase), "driver not running" (after a crash or
reboot: `compare:resume`), `failed: <phase>`, or complete. "complete: 33
of 33 units finished" appears only with every unit finished, and adds how
many failed ("…, K failed"); a finished driver with unfinished units is
"incomplete", and one whose units cannot be listed is "state unknown", never
complete. It then shows the phase, the driver and the `compare.sh`
process, the unit under way (from the driver log), the provenance warning
above when the key differs, a warning when the units cannot be listed
(with "ETA unavailable"), and the estimate, with units counted and the
remaining ones listed. A run with nothing finished yet is estimated from
the newest other run's durations, labelled as a prior (`VXMC_CTL_PRIOR`
picks another). It runs its estimator (built once under
`.test-output/compare/.bin`) and its `task --dry` calls at the lowest
priority on the run's generator CPUs.

### The lean 10,000-host set

The matrix runs every profile at 1,000 hosts three times, but at 10,000
hosts only profile b once per backend, plus the rate ceiling (profile c,
10,000 hosts). The 1,000-host results settle fill, storage, memory, CPU and
idle latency; what 10,000 hosts adds is collection under writes at scale
(profile b) and where each backend tops out on ingest (the rate ceiling).
The set omits repeats at 10,000 hosts, profile a at 10,000 and the size
ceiling: they take hours per unit for figures the smaller runs already give.

### Profiles

Every host's own catalog is the load test's (about 1,500 resources, 40 of
120 shared classes). The profiles differ only in what is exported and who
collects it (`test/load/model.go`):

| Profile | Exports per host | Collectors |
|---|---|---|
| a, all collect all | 5 `Nagios_host` (tagged with a group of 10), 1 `Sshkey` | every host: one other group's `Nagios_host` (50 rows) and every `Sshkey` |
| b, typical | the same | 2 monitors collect every `Nagios_host`; 1% of hosts (load balancers) each collect one group's `Nagios_host` (50 rows) |
| c, regular catalogs | none (the same resources, exported false) | none |

### What runs

`scripts/compare.sh` runs each unit (scenario, repeat, backend) on a fresh
store, one at a time, alternating backends within a repeat:

1. Start the backend; the TCP ports that start listening are its ports.
2. The generator (`load compare`, `test/load/compare.go`), pinned to the
   client CPUs, runs these phases:
   - **fill**: every host's first compile, 16 at a time.
   - **settle**: every host again; all-collect-all and monitor catalogs are
     complete only on the second pass.
   - **idle** probes: back-to-back 50-row collections, then facts lookups,
     one client.
   - **paced**: compiles at hosts / 30 min for 5 minutes, with a facts prober
     and, in profiles a and b, two 50-row collection probers (one in a
     separate `load probe` process), each at 20 a second. Every 10th compile
     submits a small change, the rest their catalog unchanged. The summary
     scores collection latency under writes on the separate process's prober
     (the outlier reruns below use it too) and reports the in-process one.
   - **full change**: every host once with a changed catalog, 16 at a time.

   The paced phase is the estate at its normal pace: most agent runs
   produce the catalog they produced last time, and a change between runs
   is usually small (a template variable, a host setting). A small change
   gives three of the host's own resources new parameters (its
   `/etc/hostname` content and a `local_revision` on its first class's
   first two members), so the backend stores new bodies for them. Exactly
   every 10th compile, counted in the order compiles are offered (hosts in
   order), is a changed one: 16 of the window's 166 compiles at 1,000 hosts
   and 166 of 1,666 at 10,000, spread evenly over the 5 minutes and the
   same for every backend and repeat. That many is chosen so the window
   holds tens of changed catalogs: at the 1% per run interval of the
   [ingest target](#targets) it would hold one or two, or none. Each phase records `changed_catalogs`, the changed
   catalogs the backend **accepted** (answered 200): in committed mode that
   means stored; in vx-muro's queued mode and on OpenVoxDB it means
   queued, so a stored count needs the backend's own: vx-muro's
   `catalogs_unchanged` metric is recorded (the rest of its paced catalogs
   were stored as changed). OpenVoxDB's storage metrics (catalog hash
   match and miss) may be readable through its `/metrics/v2` endpoint;
   this has not been checked against the running image, so no OpenVoxDB
   count is reported. Full change is the other extreme: every catalog with
   four of its classes at a new revision (about 150 resources each).
3. Storage, two figures.
   - **Database** (scored): OpenVoxDB's `pg_database_size` after its queue
     drains, `VACUUM (ANALYZE)` and `CHECKPOINT`; vx-muro's `vx-muro.db`
     after it stops and a `sqlite3` `wal_checkpoint(TRUNCATE)`. Per table:
     `pg_total_relation_size` and `dbstat` (indexes included).
   - **Total on disk** (reported, not scored): OpenVoxDB's PostgreSQL data
     directory, `pg_wal` included (its retained size follows `min_wal_size`,
     which the harness sets), plus its vardir (command queue); vx-muro's data
     directory after the checkpoint.
   - vx-muro checkpoints its `-wal` on close, so the harness's own
     checkpoint is a no-op kept to measure both the same way; `ops.json`
     records the files as vx-muro left them.
4. Cold start: start again on the populated store, time until a facts
   lookup for a known host answers 200. Before it, the store's files are
   synced and evicted from the page cache one by one (`posix_fadvise`
   DONTNEED through `dd iflag=nocache`; dropping the whole cache needs
   root), and what stayed cached is measured with `fincore` and recorded
   (`cold_start_page_cache_bytes`). Shared libraries, the JVM's jars and the
   container images stay cached for both.
5. Recovery, **reported, not scored**: the two figures are not alike.
   - OpenVoxDB: `pg_dump -Fc` taken while running (timed, reported apart),
     then drop the database, create it, `pg_restore -j`, start OpenVoxDB until
     it answers; the restored database is checked to hold every host's
     catalog. Its data is then as stale as the backup: facts and catalogs
     changed since are wrong until each host runs again.
   - vx-muro: delete the store and start empty (measured); repopulation is
     derived from the unit's own passes, the fill (and settle for profiles a
     and b, whose catalogs are complete only on a second pass), timed with
     agents compiling flat out.
   - In production agents repopulate it at their own pace, so complete data
     takes up to one run interval (30 minutes by default) whatever the
     backend's ingest rate; collections meanwhile see only the hosts that have
     run (vx-muro's cold-store mode).

A compile is what an agent run sends: `replace_facts`, the profile's
collections, `replace_catalog`. Reports (`store_report`) are not sent to
either backend: vx-muro does not keep them, and leaving them out spares
OpenVoxDB work it does in production.

**Ingest is timed to visibility, not to HTTP 200.** OpenVoxDB answers a command
once it is queued. A poller asks `/pdb/query/v4/nodes` with the fact search
`["and",["=",["fact","kernel"],"Linux"]]` (both backends answer it) every
second; a pass ends when every host whose catalog was accepted in it shows facts
and a catalog timestamped since the pass began. HTTP accept latency is reported
apart, and so is the time until 99% of hosts were queryable: OpenVoxDB retries a
command that fails (for example on `duplicate key value violates unique
constraint "resource_params_cache_pkey"` when concurrent new catalogs share
parameters) four times at once and then puts it back on the queue an hour later
(`command-delay-ms` in `puppetlabs/puppetdb/command.clj`), so a few such
commands set the all-queryable time alone. The retries counted in its log are
reported. A 503 is not retried: the stock terminus fails over to its next
`server_urls` entry on a 5xx and, with one, fails the command
(`Puppet::Util::Puppetdb::Http.failover_action`); such hosts are left out of the
pass's expected set and the 503s are counted. Any other failed request (a query
answered with an error, for instance) is counted as a result ("Requests failed")
rather than ending the unit, and a failed visibility poll is retried until the
pass's timeout (12 h) and counted.

**Resource use** is read from `/proc` for every process descended from the
backend's containers' init processes (`test/load/proctree.go`): CPU is
user+system including reaped children, and CPU per 1,000 compiles is taken
from a pass's first command until 99% of its hosts are queryable (so
OpenVoxDB's hour of waiting on delayed retries is not counted); memory is
the sum of PSS, so
PostgreSQL's shared memory counts once. The kernel's page cache, which
both lean on, is in neither.

### Fairness and settings

- **CPU**: both backends are pinned to the same CPU set; the generator to a
  disjoint one.
  - `pg_dump` and `pg_restore` run in the PostgreSQL container pinned to the
    same set (they wait on a marker until the host has pinned them), and
    PostgreSQL is pinned again once each restart answers.
  - vx-muro and the JVM are started under `taskset`, so Go's `GOMAXPROCS` and
    the JVM's processor count see the set.
  - PostgreSQL's processes (no `taskset` in its image) are pinned from the
    host as it starts, and the processes it forks inherit it.
- **Memory is a budget, not an enforced cap.** Rootless podman here has no
  cgroup delegation (`crun: cannot set limits without cgroups`, and pod
  limits are dropped silently), so `--cpus`/`--memory` cannot be applied.
  - The budget sizes OpenVoxDB: JVM heap = 128 MB + 1 MB per node (OpenVoxDB's
    scaling guidance) but at most half the budget, `-Xms` = `-Xmx`. This
    deviates from sizing the heap to the cap: the heap follows the host count
    (1,128 MB at 1,000 hosts, 10,128 MB at 10,000).
  - PostgreSQL gets the rest of the budget, set as PgTune does for a web
    workload: `shared_buffers` 25%, `effective_cache_size` 75%,
    `maintenance_work_mem` 1/16 (at most 2 GB), `work_mem` (rest − shared) /
    300 (at least 4 MB), `max_connections` 100, `random_page_cost` 1.1,
    `effective_io_concurrency` 200, `min_wal_size` 1 GB, `max_wal_size` 4 GB,
    `checkpoint_completion_target` 0.9, `wal_buffers` 16 MB,
    `default_statistics_target` 100, parallel workers from the CPU set.
  - vx-muro runs with its defaults except `log_level` info and `memory_limit`
    set to the budget (24 GiB by default), which scripts/compare.sh writes
    into its `vx-muro.yaml`. Measured memory is reported for both.
- **Disk**: both stores under `DATA_DIR` on the same filesystem.
- **Network**: every container uses the host's network on loopback, so no
  proxy sits in either path.
- **TLS key exchange**: vx-muro negotiates hybrid post-quantum
  X25519MLKEM768 with the generator by default, which OpenVoxDB on JDK 21
  does not offer; so `load compare` and `load ceiling` offer X25519 only, to
  both backends, and record `tls_offered` and `tls_negotiated` in each
  unit's `compare.json` and `ceiling.json` (a unit that negotiated anything
  else shows in its report). Plain `task load` keeps vx-muro's defaults.
- **Versions**: OpenVoxDB from the integration image
  (`test/integration/Containerfile.openvoxdb`, which pins it), PostgreSQL from
  the digest-pinned `pg_src` in `scripts/compare-fingerprint.sh`, vx-muro built
  from the tree; each run records them in `versions.json`.
- **Images are the run's own**: on its first use a run tags the three images
  (the base image vx-muro runs in, OpenVoxDB's, PostgreSQL's) as
  `localhost/vxmc-run-<hash of the run name>:base`, `:openvoxdb` and
  `:postgres`, and every later unit uses those tags. A `task integration`
  rebuilding `localhost/vxmi-openvoxdb:latest`, or a pull moving a tag, then
  cannot change what the run runs in. Remove a finished run's tags by name
  (`podman rmi localhost/vxmc-run-<hash>:base`, the hash being
  `printf %s RUN | sha256sum | cut -c1-8`), never by pruning.

### The machine's guard

`load guard` runs beside every unit and samples the machine every 3 s. It
stops the unit, recorded as `guarded` with the reason ("stopped by guard:
disk/memory/swap ..."), not as a failure of either backend, when free space
on `DATA_DIR`'s filesystem would fall below 8 GB, MemAvailable below
12 GB, or the swap of the benchmark's own processes (the unit's shell and
the generator, and the unit's containers, found through their `conmon`,
each with every descendant; VmSwap summed) grows by more than 2 GB during
the unit (`VXMC_GUARD_MIN_FREE`, `VXMC_GUARD_MIN_AVAILABLE`,
`VXMC_GUARD_MAX_SWAP_GROWTH`: digits with an optional `K`, `M` or `G`).

`compare.sh` checks the three limits before its first unit and ends (exit 2)
on one the guard cannot read. When the guard itself fails, because it cannot
start or can no longer sample the machine (`error` in `guard.json`),
`compare.sh` stops the unit and the run ("the guard itself failed", exit 1) and
leaves that unit unfinished, so a resume runs it again; under the driver the
phase is retried like any other that leaves units unfinished.

The host's swap is recorded in `guard.json`, not enforced: on this machine
host processes outside the container grow it by about 0.7 GB an hour whatever
the benchmark does (measured with only a vx-muro unit running: 12 MB a
minute, while the container's processes, the backends included, held 0.26 GB
of the 10 GB in use), so a host-wide limit can stop a healthy unit (a
1,000-host OpenVoxDB unit, idle for most of its 43 minutes waiting for the
delayed retry, reaches 2.2 GB, with MemAvailable never below 35 GB).
MemAvailable and free space stay host-wide: they are what keeps the machine
up.

Before a unit, `load diskplan` estimates its
disk need from the run's units of the same backend and profile (the one
with the most hosts, scaled by hosts, by hosts² for profile a, plus 20%);
a unit that would cross the disk limit is `skipped`, recorded. The size
ceiling estimates disk need the same way before each larger estate.

Each unit's
`guard.json` records its peak disk use, least MemAvailable and swap growth.
Every backend runs with fixed memory settings from the budget: vx-muro's
`memory_limit` set to it; OpenVoxDB's heap and PostgreSQL's settings as
in [Fairness and settings](#fairness-and-settings).

### Host noise

The container shares the host with processes outside it. Every measured
phase (fill, settle, idle, paced, full change; each rate step and each
size's fill and paced phase) records, as means over the phase
(`test/load/noise.go`):

- **external cores**: the host's busy CPU from `/proc/stat` less the
  benchmark's own: the backends' process trees, the generator with its
  children (the separate prober among them), the containers' `conmon` and
  the guard, each counted once with their reaped children. Kernel work done
  for the benchmark (writeback, softirq) cannot be attributed and counts as
  external, so a phase heavy on I/O reads somewhat higher;
- **swap traffic**: the host's `pswpin` and `pswpout` (`/proc/vmstat`), MiB/s;
- **disk busy**: the busiest whole disk's share of time doing I/O
  (`/proc/diskstats`), reported only.

A unit whose phase means exceed 1 external core or 1 MiB/s of swap traffic
(`VXMC_NOISE_MAX_CORES`, `VXMC_NOISE_MAX_SWAP`) is contaminated: it is set
aside under `noisy/` and runs again after `load quiet` has seen a 2-minute
window under the limits (at most 60 minutes' wait), at most twice; a third
contaminated attempt is kept, flagged in the summary ("; n noisy" inside its
cell's parentheses). The attempts are counted from those set aside, so a pause
does not reset them. After a scenario's repeats, one still flagged and more
than 30% from its siblings' median fill time or paced p99 runs once more. The
limits come from a measured quiet host: 15 quiet minutes on a 24-thread
machine read 0.35 external cores (0.29–0.43 a minute) and 0.03 MiB/s of swap
traffic, while the machine in use read 1–13 cores; 1 core and 1 MiB/s are
about 3x and 30x the quiet figures. Do not use the machine while a run goes
on.

`load run` (so `task load`) records the same figures for each of its phases
(populate, settle, idle, paced, steady, full-change, mixed) under `noise` in
`report.json`, with the limits in `config` (`-noise-max-cores`,
`-noise-max-swap`, defaults as above) and the phases over them in
`contaminated`. When paced is among them, the text that reports the measured
result for the 5 ms collection target ends in `[noisy: ...]` (both paced probe
targets carry it; the separate-process one is the judged one; `MODE=llm`
prints a `noisy:` line too): do not take that run as the gate verdict. `load
run` does not re-run a contaminated run; `QUIET_WINDOW` is the way to start
from a quiet host.

### Ceilings on regular catalogs

`task compare:ceilings` (`rate:10000`; `load ceiling`) runs the rate ceiling
after the matrix, profile c, one unit per backend; it needs `RUN` set to a run
allowed its 10,000-host part, or `VXMC_ALLOW_10K=1` in the environment. The
size ceiling is not part of that task or of the lean set; `VXMC_ALLOW_10K=1
task compare SCENARIOS=size:10000` runs it.

- **Rate ceiling.** 10,000 hosts filled once; then compiles (facts and a
  changed catalog) offered open-loop at 5, 10, 20, 40, 80, 160 a second,
  each rate held 3 minutes, every catalog sent made queryable between
  rates.
  - A rate tops out on any of:
    - a 503 or other error (one in the initial fill ends the ceiling before
      any rate, since the estate is incomplete);
    - an estate not drained within 30 minutes after the step;
    - fewer than 99% of the offered compiles being sent (512 in flight: the
      backend answers too slowly);
    - the backend's memory passing the budget;
    - visibility lag still growing through the rate's second half (slope
      above 0.05 s/s with the last lag above 10 s);
    - the generator offering fewer than 99% of the compiles the rate asks for
      (it was too late for the rest), so the backend was not tested at that rate.
  - The highest rate that did not top out is the ceiling; at a 30-minute run
    interval it serves rate × 1,800 hosts.
  - The share of time that the generator's CPUs are busy is recorded per rate;
    at 0.9 or more, or when it did not keep the rate, the top-out is marked
    generator-bound, not a backend ceiling.
- **Size ceiling.** The estate grows 10,000 → 20,000 → … → 640,000 hosts in
  one store: at each size the new hosts are filled, then the paced phase
  runs 5 minutes at the estate's own rate with a facts prober.
  - Hard gates end the growth: a 503 or other error (one while filling a
    size's new hosts skips its paced phase), more than 1% of paced
    compiles waiting for a slot, visibility lag growing, memory over the
    budget, the estimated disk space needed for the next size crossing the
    guard.
  - A size also ends the growth when a visibility poll failed and its lag was
    not measured: too few readings to give a slope, or none in the paced
    phase's second half. The size table counts the failed polls.
  - Facts p99 over 5 ms (the collection [target](#targets), applied to facts here) is
    recorded per size and the first size over it named, but does not end the
    growth; every size's p99 is reported.
  - A size whose disk use cannot be read is kept, without that figure, and
    the unit fails.

The visibility poller asks for every host, so above 20,000 hosts it polls
every hosts / 20,000 seconds; that query is load on both backends alike.

### What OpenVoxDB does that vx-muro does not

OpenVoxDB stores reports and serves the full PQL and query API (`/pdb/query/v4`
for any entity), which Puppetboard and `puppet query` use; vx-muro serves
only what the terminus needs for collection and facts, plus its own `/v1`
graph API. The comparison is on that shared surface.

## Open items

1. **Collection p99 under writes misses 5 ms in a 10,000-host full mesh.**
   A [known limit](#known-limit-full-mesh-at-10000-hosts), not a release
   blocker: 9.6 ms under schema 5 ([figures](#full-mesh-at-10000-hosts)).
   - Each catalog still arrives with every collected copy, so ~11,500
     resources are decoded and digested per compile, and every `Collect`
     copies its matches into a slice.
   - To take it further, first rerun it under schema 6. If it still fails,
     take an execution trace of the paced phase ([how](#tracing-a-run)) before
     choosing what to change: the CPU profile does not say what delays the
     slowest 1%.
2. **A fill writes 5.5 times the database's size at 10,000 hosts** (goal: 2).
   Ordinary running is what wears a drive, and that is small
   ([drive wear](#drive-wear-bytes-written-per-compile)).
3. **A very large catalog still holds up some work.** Its last transaction,
   the host's rows and edges, grows with the catalog (0.5-0.7 s at 50,000
   resources). Under `command_ack: queued`, commands spooled behind it wait
   for all of it (their answers do not).
4. **Filling a fresh 10,000-host full-mesh store can answer a 503.** One
   in four runs under schema 5; not rerun under schema 6, whose profile b fill
   had none. Advice: a larger `write_timeout`, fewer JRuby
   instances while rebuilding.
5. **Reads can take the writer's CPU.** Eight flat-out readers halved write
   throughput ([why](#why-heavy-reading-slows-writing)). Since then `/v1` runs
   at most `max_read_connections` minus one reads at a time (3 by default),
   their JSON encoding included but not TLS or sending; facts reads are bounded
   only by clients and the read pool. The effect on write throughput has not
   been measured. Not needed for any target today.
6. **Garbage collection settings are left to the operator.** `GOGC=400` gave
   15-32% more throughput at 1,000 hosts and about 10% at 10,000, for 2.6-2.8
   times the memory (before schema 6).
7. **A disk-full write logs a misleading second error.** On `SQLITE_FULL`
   SQLite has already rolled the transaction back, so `store` then logs
   `rollback failed: cannot rollback - no transaction is active`. The 500
   and the first error are right; the second line is noise.
8. **modernc's shared page-cache mutex** (`SQLITE_ENABLE_MEMORY_MANAGEMENT`)
   shows under readers with garbage collection removed: modernc still lost
   about 40% at 8 readers, ncruces and mattn 12-25%. It is a build option of
   the driver; nothing in vx-muro can turn it off. Revisit if mattn's
   static-build cost changes, or to adopt ncruces (item 9).
9. **ncruces's file modes need a rerun.** vx-muro now pre-creates
   `vx-muro.db`, `-wal` and `-shm` 0600 and passes ncruces `modeof`;
   the `Files Private` spec has not been rerun under
   `-tags ncruces` since. Rerun it before adopting the driver.
10. **Committed mode's 10,000-host figures need a rerun** with the fix of
    2026-12-30 ([why](#an-idle-readers-pages-crowd-out-the-writer)): the
    published full change (247 s) and rate ceiling (40/s) were measured
    without it.
