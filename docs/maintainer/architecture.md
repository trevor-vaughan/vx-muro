# Architecture

For maintainers. How vx-muro is built, why, and how it is tested; back to the
[README](../../README.md). Operators want [docs/user/](../user/); measurements
are in [performance.md](performance.md); the `/v1` contract is
[docs/api/openapi.yaml](../api/openapi.yaml).

## What it is

One static Go binary, `vx-muro`, that serves one site, however many compilers
it has, and answers what the stock `openvoxdb-termini` sends (facts, catalogs,
exported-resource collection). Catalogs are stored as a graph in one SQLite
file (collected copies that match their export are derived, not stored); a
walkable read-only `/v1` HAL API exposes the graph. Scale target: 10,000 hosts
of about 1,500 resources per site.

Constraints:

- **The input contract is the stock terminus.** Nothing of ours runs inside
  the Puppet server. vx-muro accepts PuppetDB's formats and refuses the
  rest.
- **Trust root is the Puppet CA.** No second PKI.
- **Unknown config keys or invalid values stop startup.**
- **Facts and catalogs are untrusted input.** They are decoded with numbers
  kept exact, validated, and size-limited before and after
  gunzip.
- **Names are stable and hierarchical** (`site` / certname / `Type[title]`);
  no internal id appears in the API.

## Components

```
cmd/vx-muro            cobra commands: serve, setup, preflight, config defaults|check, completion
internal/config       settings table (key, default, validator, insecure predicate), loader
internal/wire         command decoding/validation; canonical JSON and digests
internal/store        SQLite: single writer, read pool, schema, diff writes, lifecycle
internal/collect      query parser/evaluator, in-memory export index, staging of collection records
internal/pdbapi       /pdb/cmd/v1 and the three /pdb/query/v4 queries the terminus uses
internal/graphapi     /v1 HAL read API
internal/tlsauth      mTLS config, CRL store, identity map, live-connection revalidation
internal/metrics      every Prometheus collector
internal/server       wiring, listeners, router, lifecycle sweep, shutdown
internal/setup        `vx-muro setup`: CSR to the Puppet CA, Puppet-side config printout
internal/preflight    `vx-muro preflight`: scanner for PQL-function calls
internal/httperr      the one-line JSON error body every endpoint but PQL writes
internal/testpki      throwaway CA/CRL/certs for tests and the load generator
internal/testenv      fences test binaries off the developer's home directory, and says how long a spec waits
test/                 integration, artifact, chart and comparison tests; load
                      generator; no-publish guard
```

`server.Run` is the only place that wires them together. It opens the store,
loads the export index from it, loads the CRL (failing if that fails),
builds the TLS config, and serves two listeners: the mTLS API and a plain
HTTP metrics port. A router sends `/pdb/` to the compiler-role handler and
`/v1/` to the reader-role handler; prefix routing, not `http.ServeMux`,
because the mux redirects unclean paths and resource titles can contain
`//`. A panic in a handler becomes a logged 500 for that request.

On SIGINT or SIGTERM it shuts both listeners down within `write_timeout` + 30
s, closing connections if that runs out. Closing does not stop handlers, so it
then waits up to `write_timeout` more for `/pdb` and `/v1` handlers still
running (the `inFlight` counter) and logs at WARN how many it abandons.

Under `command_ack: queued` it then drains the command queue within what is
left of the first period (below), and only then closes the store. The worst
case is therefore about 2 x `write_timeout` + 30 s (70 s by default, plus
queue stop and store close), which the user docs give as the floor for
systemd's `TimeoutStopSec` and Kubernetes' `terminationGracePeriodSeconds`
([operations](../user/operations.md#stopping-vx-muro)). A second SIGINT or
SIGTERM kills the process at once.

## Write path

```
 POST /pdb/cmd/v1 (gzip JSON)
   |  command, version, certname, role, encoding, size
   v
 command_ack committed                  command_ack queued
   |  request goroutine: wait for memory, |  body as received -> pdbapi.Queue
   |  decode + validate,                  |  (bounded in bytes, spooled)
   |  catalogs: take staged               |  catalogs: take staged collections
   |  collections, PrepareCatalog         |  200 {"uuid":...} now
   |  (digests, elision plan,             |  preparer: decode + validate +
   |  canonical bodies)                   |  PrepareCatalog, several at once,
   |                                      |  in order; refused -> dropped
   |                                      |  dispatcher: answer order
   v                                      v
 store job  --->  writer queue  --->  one writer goroutine, one SQLite write connection
                                       |  take up to 128 queued commands (64 MiB)
                                       |  apply each: diff against stored rows,
                                       |  write only the differences
                                       |  one COMMIT for the batch
                                       |  after-hooks in queue order:
                                       |  export delta -> collect.Index.Apply
   <--- result                         v
 200 {"uuid":...}     (or 503 if not committed, or no memory, within write_timeout)
```

- **Single writer.** Every write is a job run on one goroutine
  (`store.Submit`, and `submitCommand` for commands).
  - Commits are serialised, so the export index, which is updated by the
    after-hook on that same goroutine, sees every commit in order.
  - If an after-hook (which updates the index) panics, the index has missed
    that write: `vx_muro_index_stale` goes to 1 and an ERROR asks for a
    restart, which rebuilds the index from the store (`store.OnAfterPanic`).
  - A job returns `ErrWriteTimeout` if it has not committed by its deadline
    (`ErrTimeoutAlone`, which wraps it, when the job had started in a
    transaction of its own by then, so the time went on the job, not on
    waiting behind the writer); the job is then abandoned and never commits (a
    job moves `pending -> committing` or `pending -> abandoned`, whichever
    happens first wins).
  - The job function gets a context that ends at the deadline and runs every
    statement with it (`ExecContext`, `QueryContext`), so the SQLite driver
    interrupts a statement still running then instead of holding the writer
    until it finishes.
  - Commands are applied before the response unless `command_ack` is `queued`
    (below).
- **Group commit.** The writer takes the command jobs queued behind the
  one it picks up, up to 128 or 64 MiB of bodies, and applies them in one
  transaction (`store.runBatch`). A new host's catalog still touches pages
  spread over the store (a new body's `digest` index entry and `body_tags`
  rows, and `refs`); one commit writes each to the log once however many
  catalogs touched it, which is most of what batching saves. Its
  `host_resources` and `edges` rows are in host order only, so they land on
  a few adjacent pages. Each job keeps its own guarantees: all of its writes or
  none, its after-hook post-commit in queue order, its caller answered
  after the shared commit. None is held past its own deadline and none
  fails because of the others:
  - The transaction is cancelled at the earliest deadline among the jobs
    applied so far, and a job joins only while the batch's mean time per
    job plus the last commit's duration fits before that and its own
    deadline; otherwise the batch
    commits without it and the rest form the next batch.
  - If that deadline passes anyway, the batch is rolled back and the jobs
    still in time are applied one per transaction. (Re-forming a batch there
    would time out one job per attempt, all the way down; the
    `Group Commit Staggered Deadlines All Commit` spec.)
  - A job whose function fails splits the batch: the jobs before it are
    applied, then it alone (its function runs twice; every command is
    held to that by the `Command Jobs Safe To Run Twice` spec), then the jobs
    after it.
  - A caller giving up on a job already applied stops the batch there; it
    is rolled back and runs again without it. A failed commit is retried
    one job per transaction.

  Maintenance jobs (expiry, purge, sweeps) go through `Submit`
  and always have a transaction to themselves. Per-job savepoints would
  avoid the second run on failure but journal every page each job touches;
  that costs more than batching saves.
- **A large catalog's bodies go first.** A catalog with more than 10,000 new
  bodies (a monitoring host's first collection of every host's checks) would
  hold the writer for seconds.
  - `ApplyCatalog` stores those bodies ahead of it, 10,000 to a command job in
    digest order, and other writes go in between; the catalog's own
    transaction then writes the host's rows (`store.storeBodiesEarly`).
  - A host holds an early body only from then, so a read of the host sees its
    old catalog or its new one, and the body sweep may remove one at any time:
    the catalog's transaction stores what is missing.
  - Batches stay stored when the command times out, so its next attempt has
    less to write.
  - `OnQueued` fires for the catalog's own job only, which keeps each host's
    order under `queued`; the commands spooled behind the catalog wait for all
    of it.
  - A reader across hosts looks up a resource's bodies one at a time in the
    [holders index](#the-holders-index) and can meet a host under both its old
    and its new body, so it lists each host once.
- **What the writer remembers.** Every new catalog names refs and bodies
  that earlier hosts already stored. The writer keeps the ids of refs and
  the digests of bodies it has seen committed (`store.knownRows`, up to
  about 64 MiB, counting titles' lengths) and skips looking them up. What a
  transaction finds is kept
  only once it commits; the body and ref sweeps make it forget everything
  when they delete a row (`forgetIfDeleted`).
- **`command_ack: queued`.** The handler checks only what it can without
  looking inside the document (command, version, query certname, role, content
  encoding, size from the headers and the body as received), takes a catalog's
  staged collections (they are this compile's now), adds the command as
  received to the spool and answers 200, as PuppetDB does.
  - **One process per store** (`store/lock.go`). `store.Open` takes a
    non-blocking `flock` on `<data_dir>/vx-muro.lock` before touching the
    database, `store.OpenSpool` on `<path>.lock`, and each holds it until
    `Close`; if the lock is already held, the call does not wait but refuses
    with a named error (no new key; the kubelet's backoff retries).
    - It is a separate file because on NFS `flock` is emulated with fcntl
      byte-range locks, which would collide with SQLite's own locks on the
      database and `-wal`/`-shm`.
    - The file is never deleted: a deleted file lets a second process lock a
      new inode.
    - The kernel drops the lock at process exit, so a crash needs no cleanup.
    - The lock files, like the database and spool files with their `-wal` and
      `-shm`, are opened with `O_NOFOLLOW` (`openPrivate`), so a symlink
      planted at one is refused instead of followed.
    - `scripts/compare.sh` and `test/load` open the database files after
      stopping vx-muro or read-only, so they do not lock; the integration
      suites run `sqlite3` on the live database, which only SQLite's own
      locking covers.
  - **The spool** (`store.Spool`) is a SQLite file of its own
    (`command_spool_path`), with its own connection, so adding to it never
    waits on the store's writer. One row per command: sequence number,
    time, command, version, certname, encoding, decompressed size, the staged
    collection records, the body and the sender (the client certificate's
    certname, clipped, for the log; empty when unknown). The file's format is
    its `user_version` (`store.SpoolFormat`, 2). Format 1, without the sender,
    is migrated in place in one transaction, since its commands were answered
    200; any other format is refused. WAL, `synchronous=NORMAL`: it
    survives a crash of the process, not necessarily a power loss.
  - **Removal after commit, in order.** A row is removed only after the store
    has committed the command, or its document was refused, and only once
    every row before it is done (`advance`), so a crash never leaves an older
    command to replay after a newer one.
    - Two files, so a crash between the commit and the removal applies the
      command again at the next start, which every command is safe to (the
      `Command Jobs Safe To Run Twice` and
      `replays a command already committed to the same effect` specs).
    - A write abandoned at shutdown stays spooled.
  - **Retry in order, by scope.** `classify` sorts a result:
    - a `rejection` (the document), or the write job panicking
      (`store.ErrJobPanicked`: the same code would panic again), is
      dropped;
    - an after-hook panic (`store.ErrAfterPanicked`, which is how an index
      update fails) had committed:
      stored (the index-stale marker asks for the restart);
    - shutdown is kept for the next start;
    - `store.ErrWriteTimeout` may be the row's own: the row is tried again
      alone (everything else waited out first, so its write has its own
      transaction). Only `store.ErrTimeoutAlone` (it ran alone past its
      deadline) counts: after `soloAttempts` (3) of those it is dropped as
      `write_timeout`, which is what committed mode answers (503). A
      timeout before it ran (a stalled writer) is the store's, retried for
      as long as it lasts;
    - anything else the writer reports (a full disk, I/O, busy, another
      internal error) is the store's and is retried for as long as it
      lasts.

    On a retry the queue waits for what is in flight, pauses (100 ms
    doubling to 30 s, reset only when the row that failed is done) and
    reads again from the first row not done, applying it and every row
    after it again (some already committed, which is safe; their outcomes
    are counted once, `counted`). Head-of-line blocking is intended: a
    store that cannot write fills the spool and new commands get 503. No
    preparation starts while a retry is pending.
  - **Unreadable spool.** A read error holds the queue (fail closed),
    sets `vx_muro_command_spool_read_failing` and logs an ERROR when it
    starts and at most once a minute; a single row that cannot be decoded
    is removed and counted.
  - **Bounds.** `command_queue_size` bounds the spool's rows: certnames,
    senders, bodies as received and each catalog's staged collection records
    as spooled (`store.SpoolRow.Size`; an all-collect-all host's matched sets
    outweigh its gzipped catalog).
    - A command arriving to a full spool waits for room up to `write_timeout`,
      then gets a 503.
    - The same number bounds, in memory, the commands read back and not yet
      stored. Each is charged, before it is decoded, a bound on what decoding
      and preparing it takes (`preparedSize`), and its records. The declared
      size is not trusted. A command over the whole bound runs alone.
    - The bound comes from reading the document through once, keeping nothing
      (`internal/wire/size.go`), on the feeding goroutine. Facts are counted by
      their decoder (`wire.FactsSize`; 0.9 ms for a 90 KB document). A
      catalog is not tokenised, which would cost as much as decoding it:
      `wire.CatalogSize` counts the commas and brackets that precede every
      item, 0.9 ms for a 600 KB catalog that takes 11 ms to prepare. A replay
      of 900 such catalogs took as long as when the declared size was charged.
    - Each charge adds seven times the longest string: the token buffer, the
      unquoted and the canonical text of one are live together, and each
      grows by doubling. The names, values and canonical object of a
      resource's parameters are too, so a catalog adds seven times its largest
      resource if that is more, on top of three times all its text. Facts add
      seven times the longest path if that is more, since the names enclosing
      a value are held together as well, on top of their leaves, the second
      copy of each name that encloses others (`factMembers` keeps one to find
      a repeated name) and an eighth for the allocator's rounding. An
      ordinary catalog is charged about eight times its size, so the default
      queue has room for 38 of 1,500 resources at once.
    - The charge covers what is live, not garbage: over the shapes tried, each
      of about 33 MB, the live heap peaked at no more than 0.97 of it. The
      closest were facts and resources of long names in invalid UTF-8.
    - A command is charged until it is stored or refused, and one whose write
      timed out until the writer lets go of it, but tracked until
      its row and all before it are removed, which a slow write can hold up.
      So `finish` drops all it held but its names, and errors quote client
      text through `wire.Clip` (at most 1,024 bytes of each string).
    - Records are charged at their encoded JSON length. Decoded, they measured
      0.96-1.42× that once built (1,000-50,000 refs, 20-character titles,
      `store.decodeRecords`), and decoding allocates 3.7-4.7× that in
      short-lived garbage.
    - `planElision` drops each record's matched set once the plan is made, so
      prepared catalogs waiting for the writer keep none, and the feeder drops
      each spooled entry from its batch once handed to its preparer.
  - **Feeding.** One goroutine (`run`) reads the spool in sequence order, rows
    left by
    an earlier run first, and prepares each command (`prepareQueued`: the
    same decode, validation and `PrepareCatalog` as the default mode) on
    its own goroutine, ahead of dispatch within the memory bound. A
    document refused there is a `rejection` with the refusal's reason:
    removed, logged at WARN, counted by reason. A row that cannot be read
    back is removed and counted as `unreadable`. A panic while preparing
    is recovered and counted as a rejection (`internal`).
  - **Dispatching.** The same goroutine hands prepared writes to the store in
    sequence order, each once the previous is in the writer's queue
    (`store.OnQueued`), so they stay in order and the writer still
    batches them.
  - **Shutdown.** The queue gets what is left of the drain period
    (`write_timeout` + 30 s from the signal) to empty the spool; then it
    cancels writes not yet committed, logs how many commands stay spooled
    and closes the spool. Only then does the store close.
  - Under `committed` the spool is never opened or created.
- **Memory of commands in progress.** The limits below bound one command, not
  how many arrive at once, so `internal/pdbapi/memory.go` bounds their sum:
  under `committed` until a command is stored, under `queued` until it is
  spooled, after which the queue's own bound (above) holds.
  - Under `committed` a command goes through two pools. `bodies` (64 MiB)
    holds bodies, decompressed, until they are decoded: gunzipping twice would
    slow every catalog. `work` (256 MiB, as much as `command_queue_size` gives
    `queued` by default) holds the same charge as `queued` makes, found while
    the body arrives and taken before it is decoded. `X-Uncompressed-Length`
    only refuses; it is never what is charged. A deactivation is read no
    further than `wire.MaxDeactivateBytes`, and one over it is refused
    uncharged.
  - A catalog's charge includes its host's staged collection records.
    What `collect.Staging` keeps for them is small and has its own limit
    (`maxStagedBytes`, below), but taking the records builds a map of every
    resource each query matched. A record notes how many rows its query matched
    and their encoded size; the view it was answered from never changes, so
    neither does what `Staged.Take` builds from it. Records staged after the
    charge was found are left for the next catalog. A command refused for want
    of memory leaves its records staged.
  - Under `queued` a body stays in `bodies` as sent, not decompressed, until
    its row is in the spool, and a second time while it is joined into the one
    slice SQLite takes. `work` holds the staged records and their JSON
    (`store.SpoolRowSize`).
  - **No deadlock.** A command takes `bodies` before `work` and never the
    other way round, and `work` in one piece, holding none while it waits for
    any. (A queued one holds both while it waits for room in the spool, which
    the queue makes without either.)
    `bodies` grows as a body arrives (an announced length costs nothing), so
    there commands do wait holding a part; the oldest body may therefore
    always grow, past the limit if it must.
  - **No starvation.** `work` is given strictly in the order asked. A small
    command behind a large one waits for it, though it would fit. A command
    charged more than the whole pool runs when nothing else holds any.
  - Measuring facts runs their decoder, which holds long strings itself, so
    that is charged too (`wire.FactsScanSize`), and given back for the facts'
    own charge. A command that must wait for that goes ahead of the line it
    has already stood in (`turns.retake`). The queue does this one document
    at a time on its feeding goroutine, not charged: up to 190 MB measured,
    for 28 MB of names nested in each other.
  - A command waits until its `write_timeout` deadline, then gets a 503 with
    `Retry-After`, or until its client leaves. `net/http` notices a client
    leave an HTTP/1.1 connection only once the body has been read, so one that
    waits for `bodies` halfway through can stay until the deadline.
  - Reading a body ends at the same deadline (`limitRead`), or at the server's
    read timeout (a minute) if that is sooner, so a client that stalls does not
    keep its part of `bodies` longer than others wait for it. It gets a 503.
    HTTP/1.1 closes the connection then, HTTP/2 only the stream.
    `net/http` ends the request's context when a read fails, and answers 200
    for a handler that wrote nothing, so an ended context does not mean that
    nobody reads: every command that is not stored is answered with an error.
  - **Given back when free.** The writer holds a write its caller gave up on
    until it gets to it, so the charge is then given back only when
    `store.OnAbandoned` says so, after the answer. The queue does the same
    with a write it will try again. A panic gives back too.
  - **Worst case, `committed`.** `bodies` and one body over it (64 MiB +
    `max_request_bytes`), and `work` or one command larger than that (about
    0.6 GB for 32 MB of invalid UTF-8, and `maxStaged` for its records): some
    1 GB live, and garbage on top as `GOGC` and `memory_limit` allow.
  - **Worst case, `queued`.** `bodies` and twice one body (0.13 GB); `work`,
    or one catalog's staged records if they are charged more: twice their size
    and five times their text, up to 0.6 GB at `maxStagedText`, where they are
    some 700,000 matches of 128 bytes; and what the queue holds:
    `command_queue_size` or one larger command, and the batch it read, whose
    records take up to 1.4 times their text again once decoded (some 1.2 GB).
    All of that at once is some 1.9 GB live, and garbage on top as for
    `committed`.
  - Measured resident peaks: [reference.md](../user/reference.md#memory).
  - Not charged: a decompressor and a copy buffer for each request being
    received (about 100 KB), the staged queries themselves
    (`maxStagedBytes`, below), the rows of a query being answered, what the
    writer reads and the database driver copies for the one transaction each
    of the store and the spool runs, and garbage.
- **Decode in parallel, write serially.** The CPU-heavy work (gunzip, JSON,
  canonical encoding, digesting) happens off the writer: in the request
  goroutine, or in the queue's preparer under `queued`. A catalog is
  decoded token by token (`wire.DecodeCatalog`, `encoding/json/jsontext`)
  straight into the fields it checks; resource parameters are written
  as canonical JSON bytes (`wire.Params`). It accepts exactly what
  `encoding/json` with `UseNumber` accepted and refuses with the same messages
  (the `DecodeCatalog golden corpus` specs, `FuzzDecodeCatalog`), except for
  the nesting limit below.
- **Bounded expansion.** `max_request_bytes` bounds a document, not the work
  it causes, so more limits refuse one (400, or dropped as `invalid` under
  `queued`):
  - `wire.MaxNesting` (100 objects and arrays within one parameter or fact).
    Canonicalising a parameter copies a value once per enclosing object, so
    the cost is depth times size. Bodies read back from the store are exempt.
  - `wire.MaxFactsBytes` (128 MiB per facts document, each leaf charged its
    path, its value and 160 bytes). Two things expand: a leaf's path repeats
    every enclosing name, so one 1 MB name over 100,000 leaves is 2 MB of JSON
    and 100 GB of paths; and a leaf of two bytes takes over a hundred in the
    map (measured: at most 108 besides its text).
  - `wire.MaxCatalogOverhead` (256 MiB per catalog besides its text: 480
    bytes for a resource, 384 an edge, 64 a tag, 96 a member of any object in
    parameters). An item of five bytes takes ten or more times that decoded
    and prepared. The live heap peaked, its text included, at 519 bytes for
    each of the smallest resources, 338 for edges, 55 for tags and 117 for
    parameters. The load generator's catalogs are charged 105 MB per 32 MB of
    document: 2.5 MB for 1,500 resources, 86 MB for 50,000.
  - `maxStaged` (256 MiB for the staged collection records a catalog takes: 128
    bytes for each resource each query matched, and 1 KiB and its filter's
    text for each query). They are not in the document, so its other limits say
    nothing of them. That is some two million matches. A catalog holds every
    resource its host collected, so within `wire.MaxCatalogOverhead` at most
    560,000: only queries that match the same resources over and over get there.
    Under `queued` their text, 75 bytes a match besides its type and title, must
    also fit in `maxStagedText` (64 MiB) and in `command_queue_size`; the client
    is refused before the 200. The first is lower than `maxStaged`
    because the text is held up to five times while it is encoded
    (`store.SpoolRowSize`). The number of resources does not keep a host below
    it, since long titles take more, but `max_request_bytes` does: the catalog
    repeats the type and title of every resource collected, in at least about
    as much text, so the default of 32 MiB keeps it well under 64 MiB. The
    exception is titles full of `<`, `>` and `&`: the spool's JSON escapes each
    as six bytes, where the catalog has one. Only very many of those, such
    overlapping queries, or `max_request_bytes` raised well above its default,
    get there. Over the second the row might wait for ever for an empty spool.
    The records refused are dropped, not left to count against the host's next
    compile.
  - `wire.MaxDeactivateBytes` (64 KiB): the document is a name and a time.
  - `maxCertname` (255 bytes in the query string, so in the document too).
    `net/http` would allow about 1 MB. It is checked before anything is read
    or spooled; commands already in a spool are applied whatever their
    certname's length.

  Queries have limits too, refused with 400 but for the last:
  - `maxFactTerms` (100 terms in one facts search), checked before any operand
    is parsed: `1e131072` is eight bytes of query and 54 KB as an exact
    number, and each fact named is read for every host.
  - `maxStagedBytes` (64 MiB for all collection records in `collect.Staging`:
    each its certname and type, three times its filter's text, 48 bytes for
    each `[` in that, and 1 KiB). That is room for some 40,000 ordinary
    records. A query whose record does not fit, once the expired ones are
    dropped, gets a 503 with `Retry-After`; no unexpired record is evicted (why:
    [below](#collected-resources-the-metagraph)). Measured, an ordinary record
    held half of what it counts for, one with a 900 KB title all of it, and
    filters of thousands of tiny terms 0.3 to 0.9. The rows a record's view
    pins (below) are not in it.

  A collection filter has no limit of its own on length, which a real manifest
  can make long, nor on nesting: the terminus nests a chain of `or` once per
  term. `encoding/json` reads 10,000 levels, and a deeper query gets a 400. So
  every pass over an expression must cost its size, not its size once per level:
  `appendCanon` writes the whole of it into one buffer. Evaluating a
  collection costs up to the filter's size times the rows of its type (2.8 s
  measured for a 990 KB filter over 10,000 rows), so `/pdb/query/v4/resources`
  and the `/v1` reads that evaluate stored filters stop once their request
  ends. `Staged.Take` runs to the end, as it serves a stored command.

  The document limits hold while the document is read. A catalog's resources
  and edges are validated one by one as they are read; after the first invalid
  one the rest are only checked for syntax, since a repeated key further on
  would replace the array, and a syntax error is reported first. Kept until the
  end of the document instead, 32 MB of `"resources":[0,0,...]` took 11 GB.

  `wire.DecodeFacts` flattens facts straight from the token stream, with no
  tree in between, so a document over a limit is refused before the memory is
  used: 32 MB of `[0,0,...]` or `[{"":0},...]` allocates about 170 MB in all,
  where decoding it to a tree first peaked at 1.8 to 3.1 GB.

  The worst found for one 32 MB request is a string of invalid UTF-8, each
  byte of which becomes three: 0.48 GB of heap in facts, 0.55 GB as the
  certname of `replace_catalog_inputs`, 0.62 GB in a catalog. Writing facts
  adds the host's stored leaves, at most 128 MiB, one job at a time.
  Concurrent requests are bounded together, above. A query is bounded by
  the 1 MB `net/http` allows a request's headers: 73 MB at most.

  Repeated names are charged each time, though only the last is kept: it
  makes the charge independent of what is kept, which `FactsSize` relies on.
- **Diff writes.** A catalog whose content digest equals the stored one only
  records a check-in (`vx_muro_catalogs_unchanged_total`). The digest
  leaves out fields that differ on every compile (`producer_timestamp`,
  `transaction_uuid`, `catalog_uuid`, `version`, `code_id`, `job_id`).
  Otherwise the stored resources are compared by `(type, title)` and only
  added, removed and changed rows and edges are written. Facts are stored as
  leaves (a path and a scalar each) and diffed the same way. Full
  replacement is too slow to be the normal write.
- **Content-addressed bodies.** A resource's parameters, tags and metadata
  are canonical JSON stored once in `bodies`, keyed by sha256. Hosts
  reference bodies from `host_resources`. Most resources are shared across
  hosts, so this saves space and makes "same resource" a digest compare.
  Bodies no host references are deleted after purges.
- **Out-of-order commands** (a `producer_timestamp` older than the stored
  one for that host and kind; for a deactivation, older than the facts, the
  catalog or the recorded deactivation) are answered 200 and not applied, as
  PuppetDB does. An equal one is a redelivery and counts as applied. The
  store's write methods return this (`store.CommandResult`), set afresh by
  each run of the write job and read only once the writer has answered;
  `logDone` then logs and counts an ignored command instead of logging it as
  applied, in both `command_ack` modes. `replace_catalog_inputs` is accepted
  and discarded. `store_report` is refused.
- **Unchanged catalogs still carry collection records** (below), which the
  same transaction replaces.
- **WAL bound.** Under steady reads SQLite's automatic checkpoint can never
  rewind the log. After a commit that leaves the log past 64 MiB, the writer
  closes a read gate, waits for reads in flight, runs a TRUNCATE checkpoint
  and reopens it. A read takes its pool connection before the gate
  (`store.readConn`), so reads queued for one of `max_read_connections`
  are not in flight and the checkpoint never waits for them. Details and
  cost in [performance.md](performance.md).

## Collection index

Collection (`GET /pdb/query/v4/resources` with the terminus's fixed query
form) is the one read every collecting compile makes, and it is answered
**from memory, never SQLite**.

- `collect.Index` holds every exported resource of every active host,
  grouped by type and sorted by `(certname, title)`, behind an atomic
  pointer. Readers load an immutable snapshot and never block each other or
  the writer. `Apply` and `RemoveHost` come from the store's
  after-hooks and publish a new snapshot, copying the type map and
  rebuilding only the touched types; `Load`, at startup, builds them all.
- A type's exports are blocks (one host's rows of that type, sorted by title)
  held in **chunks** (`collect/chunks.go`): sorted, non-empty runs of block
  pointers whose concatenation is the type's blocks in certname order, so
  iteration order, rows and digests do not depend on how the blocks are cut.
  - `Load` cuts them into chunks of `chunkTarget` (64); a publish (`setBlock`)
    splits a chunk grown above 128 blocks into halves and merges a changed one
    left below 16 with a neighbour.
  - A publish that changes one host's block of a type copies the type's
    chunk-pointer slice (B/64 pointers for B exporting hosts, at most B/16)
    and the one or two chunks it touches (at most 128 block pointers each);
    every other chunk and block is shared with the previous snapshot.
  - At 10,000 exporting hosts that is about 2 KB a publish instead of an 80 KB
    block list.
  - The constants are fixed, not configuration: the cost curve is flat around
    them.
- **Tag sets** (`collect/tags.go`) let a tag-filtered collection skip exports
  that cannot match. Each block and chunk carries the sorted set of tags its
  rows hold, exactly as stored (no case folding), or "over" (may hold any tag)
  past `maxTagSet` (1024) distinct tags.
  - A publish that can only add tags to a chunk (an insert, or a replacement
    keeping every tag of the block it replaces) merges the new block's set
    into the old chunk's, or reuses the old chunk's set when it already holds
    them; any other change (a removal, a replacement dropping a tag, a split)
    recomputes the set from the blocks.
  - `View.each` asks the filter whether it may match a set (`Expr.mayMatch`: a
    `tag` term needs its lower-cased value in the set, `and` every operand,
    `or` any; `title`, `parameter`, `not` and an over set always may), skips
    chunks and then blocks that cannot, and decides the remaining rows with
    the same `eval` as a full scan.
  - This is sound because a matching row holds every tag the filter requires,
    so every set containing its tags may match; pruning removes only blocks
    without a match, and rows, order and digest are the full scan's (the
    `pruned collection equals a scan` specs check this against a scan without
    the index).
  - A 50-row group collection at 10,000 hosts reads 157 chunk sets and one or
    two chunks' blocks instead of 50,000 rows.
  - When exports carry host-specific tags (Puppet tags a resource with its
    title), a chunk's set grows with its hosts' exports; past 1,024 tags it is
    over and only block sets prune (every block set is read, still only the
    matching blocks' rows: [performance](performance.md)).
  - `Staged.Take` and the graph API's recorded filters (except
    `collected-by`) use the same path.
- **Encoded rows** (`collect/encode.go`). Each entry carries its
  `/pdb/query/v4/resources` row as the response sends it (`Row.JSON`,
  `encoding/json` with `SetEscapeHTML(false)`, trailing newline included),
  encoded once on the writer when the entry is built (`Apply`, `Load` at
  startup).
  - The handler writes `[`, the rows' bytes joined by `,`, then `]\n`, and
    encodes nothing; the bytes are those the per-request encoder wrote (the
    `is the old encoder's output byte for byte` spec keeps that encoder as its
    reference).
  - A row depends on the exporter's certname and environment and the resource,
    so an environment change re-encodes that host's entries and nothing else
    changes a row without a new entry.
  - Memory is one encoding per indexed export, freed with its entry, about 480
    bytes a row in the load generator's model (`test/load/model.go`; 29 MB for
    its 60,000 exports at 10,000 hosts); superseded blocks a staged view still
    pins hold theirs until released.
  - `Index.EncodedBytes()` (a running total kept under the writer mutex) feeds
    `vx_muro_export_index_encoded_bytes`, which counts only these encoded
    bytes.
  - Estimate of the whole index per export: `Row.JSON` (~477 B in that model)
    plus the writer's `host.entries` entry (~216 B) plus the snapshot's copy
    in its block, with block and chunk tag sets adding ~2-3 MB in total with
    title tags: about 60-70 MB, snapshot and writer record together, at 10,000
    hosts (an estimate, not a measurement).
- It is rebuilt from the `bodies`/`host_resources` rows (`Store.Exports`)
  when the service starts, before any command can arrive.
- The parser accepts exactly the forms the terminus emits: `and` of
  `type`, `exported = true`, `not certname = HOST`, and an optional filter
  of `tag`, `title` and `parameter` equality, with `not`, `and`, `or`.
  Anything else is a 400. Parameter equality is exact canonical-JSON
  equality of the value (so `"a"` does not match `["a","b"]`), like
  OpenVoxDB. Tag equality is membership in the resource's tags.
- **Collected resources inside the collecting host's own catalog are not
  re-exported** as the collector's: only resources flagged `exported` by
  their owner are indexed, so collection does not duplicate.
- **Collection records.** Every collection a host makes is recorded as host,
  type, canonical filter and a digest of the matched rows.
  - Records are held in `collect.Staging` (memory) until that host's next
    `replace_catalog` arrives, then replace the host's rows in the
    `collections` table in the same transaction.
  - Unreplaced records expire after `collection_staging_timeout`, which is
    what a failed compile leaves. `server.sweepStaging` drops them, every tenth
    of that timeout (at least a second, at most an hour).
  - The catalog command takes the staged records before its write, so if the
    write is answered 503 (not committed within `write_timeout`) or the
    catalog is older than the stored one, they are discarded and the host
    keeps its previously stored rows: the same effect as a failed compile.
  - In `/v1`, `collected-from` evaluates recorded filters against the index
    and `collected-by` matches them against the host's stored exports, so
    members are not stored per host.
- A deactivated or expired host's exports are removed from the index.
- **Cold store.** While the store is younger than `run_interval`, collection
  still succeeds (failing would stop hosts that both export and collect from
  ever compiling, so the store would never fill) and logs a WARN.

## Collected resources: the metagraph

A collected resource is part of the collecting host's catalog. Storing it
as that host's row made the store grow with hosts² when every host collects
every host's export (`Sshkey <<| |>>`): ~100 million of 115 million rows at
10,000 hosts ([performance.md](performance.md#store-size)). Since
schema 5 the copies a collection record stands for are not stored; the
record is, and `/v1` materialises its members from the current export
index. Semantics: a host's collected resources
in `/v1` reflect current exports, not its last compiled catalog. Puppet is
eventually consistent; the next compile makes the catalog agree.

**What OpenVox puts in the collecting catalog.** It rebuilds each collected
row as a new resource from its type, title and parameters in the collector's
scope (`indirector/resource/puppetdb.rb`, `exported_collector.rb`): `exported`
false, `file` and `line` null, tags derived again (type, title, explicit tags,
the collecting class). `wire.Resource.Collected` is that copy with the
export's tags, which equal Puppet's when the collector is in the exporter's
class: the all-collect-all pattern. This matches catalogs compiled in the
integration stack.

**Write side: elide only on an exact match** (`store.planElision`, pure,
run before the write job):

1. `collect.Staging` keeps each collection's query and the view of the index
   it was answered from (`collect.View`: the type's immutable chunk list, so a
   record's cost does not grow with the rows matched, and it pins only
   chunks and blocks replaced since). An ordinary record costs under 1 KiB;
   one with a long filter costs a few times the filter's text. All of them
   together are held to `maxStagedBytes`.
   - `Take` re-runs the query on that view, so every record's matched set,
     (type, title) → digest of the collected copy (computed once per export in
     the index), is exactly what the host was sent.
   - Exporters whose copies of one (type, title) differ leave it unmatched.

   *What staged views pin.* A view is the type's chunk slice at the moment of
   the query.
   - It keeps that slice and, of that type, whatever publishes replaced since:
     per publish, the chunk slice it copied, the one or two chunks it changed
     and the block it superseded.
   - Per distinct view (at most the smaller of the staged records and that
     type's publishes while its records stay staged; an expired one stays
     until the host's next catalog or the staging sweep, a tenth of the
     timeout later) that is at most 8·⌈B/16⌉ + 2·8·128 bytes plus one
     superseded block (one host's rows of that type), not counting the replaced
     chunks' tag sets, typically about 2.5 KB at B = 10,000 exporting hosts.
   - A record is normally taken seconds after its query, when its catalog
     arrives; the bound is reached only when records wait out the timeout
     (failing compiles) while other hosts' catalogs keep changing the type.
   - Estimate, not measured: 10,000 exporting hosts, a 30-minute run interval
     and the default 10-minute timeout allow about 3,300 publishes of one type
     in the window, so about 8 MB plus the superseded blocks.
   - `vx_muro_collections_staged` shows how many records are held.
   - Records are not evicted under a memory budget: eviction would change what
     a successful compile stores (its collected copies written as rows, `/v1`
     losing `collected-by` until the next compile) for a term that chunking
     makes about 30 times smaller and that the writer's throughput bounds.
2. A catalog resource is a candidate of the first record (in (type, filter)
   order) whose matched set holds its (type, title), and only if its body
   digest equals the copy's. Overrides (`<<| |>> { ... }`), a local resource
   of the same type and title, a different class's tags, or no staged record
   (timed out, failed compile) do not match: ordinary row.
3. Edges: a candidate with an edge to another candidate is a row.
   - The rest are grouped by their edges with themselves left out; the largest
     group (ties to the lowest encoding) is elided and its edge list stored
     once in `collections.member_edges`.
   - Containment (the class or stage the collector ran in) is one such edge;
     so is `Sshkey <<| |>> -> File['x']`.
   - Every other end is one of the host's stored rows, so the `edges` and
     `refs` invariant (every stored edge joins two stored resources of its
     host) and the ref sweep are unchanged.
4. A record that elided at least one resource *materialises*
   (`member_edges` not NULL); one that elided none never does, so a record
   whose copies are overridden or tagged differently keeps showing exactly
   its stored rows.
5. The stored `catalog_digest` is the content digest hashed with the plan,
   so an unchanged catalog is skipped only when its elision is unchanged
   too; a catalog whose records timed out writes its copies back as rows.
6. `(*Store).PrepareCatalog` compares that stored digest with the one the
   store last committed for the host (an in-memory hint, filled as catalogs
   commit and dropped on purge). When equal it leaves the bodies and edges
   to store unbuilt, since the writer will only record the check-in.
   `ApplyCatalog` still compares under the write transaction and builds
   them itself if the hint was stale or the host is reactivated, so the
   hint can only cost time, never change what is stored.

Why a column on the record and not per-member rows: per-member rows of any
kind are the hosts² term. Why the record's edges and not each member's:
members are derived from the index at read time, so only edges common to
all of them can be derived; a member with edges of its own stays a row
(store what cannot be derived, derive the rest). Cost that stays: copies
collected in another class (tags differ) are rows, which is linear in the
few collectors that do it (monitoring, load balancers), not squared.

**Read side** (`graphapi/metagraph.go`). A host's members are its records
evaluated against the index with the host's own exports left out, each
(type, title) claimed by the first record that matches it (as at write
time) and a member only if that record materialises and the host does
not store that (type, title) as a row; deactivated and expired exporters
are already out of the index. A stored row is what the catalog had (an
override, a copy with edges of its own, a local resource of the same type
and title), so no member, member edge or containment stands in for it, in
lists, resource pages, links, walks or searches across hosts
(`Store.HostTitles` for one host, `Store.Holders` across hosts). Lists
merge stored rows (`store.Resources`, which now returns each key's sort
key) with members in the list's order and page with the same cursors. Across
hosts, members are generated one bucket
(title, or body digest for tag searches) at a time from active hosts'
records grouped by identical record lists, so a page reads only the
buckets it reaches. A member reads as the collected copy with its record's
edges; a stored resource at the other end of those edges gets them too;
walks add every member's edges. `meta.resource_count` and
`vx_muro_resources` count stored rows only.

## Schema overview

`internal/store/schema.sql`, versioned by `store.SchemaVersion`; a store written
by another version is refused, not migrated. A store that does not open, or
whose export index does not load at startup, because SQLite reports it corrupt
or not a database (`damaged` in `driver_*.go`) is refused with the files to
delete (`store.AdviseIfDamaged`); no other error carries that advice. A spool
damaged at startup, in its schema (`OpenSpool`) or its rows (the queue's first
read), is refused with the guide to follow instead
(`store.AdviseIfSpoolDamaged`), because deactivations in it must be listed
before it is deleted.

Damage first met while serving is reported, not acted on: stopping would loop
under systemd, and the spool can hold deactivations that nothing resends.
Whoever logs an error of the store or the spool also passes it to that
database's `NoteError`, which ignores all but damage. The first damage logs the
advice at ERROR, once (the spool's points to "A damaged spool" in the recovery
guide), and calls the `OnDamage` hook, which sets
`vx_muro_database_damaged{database}`; a hook set after that is called at once.
A new place that logs such an error must call `NoteError` too. The queue has no
store of its own, so it is given the store's `NoteError` (`noteStore`), and
retries a write that met damage like any other failure of the store.

Times are unix milliseconds.
JSON columns hold canonical JSON, so equal values are equal strings.
Digests are stored as 32-byte BLOBs and converted to and from hex in
`store`, so every API response, link and cursor carries hex. `hosts.id`,
`refs.id` and `bodies.id` are internal integers; no id leaves the store.
Tables read across hosts in certname order (`facts`, `collections`) stay
keyed by certname: an index on a host id would order those reads by id, and
the API returns them in certname order (a scalar fact lookup pages straight
from that index). `host_resources` and `edges`, the two big tables, are keyed
by those integers to keep rows narrow and are stored in host order only. No
index on disk is ordered by body or by (type, title) across hosts: every such
index page a catalog touches is written again on each commit. The [holders
index](#the-holders-index) answers those reads from memory.

| Table | Key | Holds |
|---|---|---|
| `meta` | key | `schema_version`, `created_at` (survive restarts), `resource_count` (rows of `host_resources`, moved by each write in its own transaction; recounted at open only when absent) |
| `hosts` | id (certname unique) | environments, `facts_at`/`catalog_at`, producer timestamps, `catalog_digest`, `last_seen`, `deactivated_at`, `expired_at` |
| `facts` | certname, path | one row per fact leaf; `path` is a JSON array of keys/indices. No other index: a scalar fact-value lookup walks `hosts` in certname order, other fact-value reads in id order, seeking this key per host |
| `bodies` | id (digest unique) | canonical resource body, shared by every host; `exported` copied out; `ref_id` names its reference |
| `body_tags` | digest, tag | tags per body, and the body's type, for tag (and tag + type) search without decoding bodies |
| `host_resources` | host id, ref id | the body (by id) a host's resource uses; no other index |
| `refs` | id ((type, title) unique) | the resource references that `host_resources` and `edges` name |
| `edges` | host id, source ref id, target ref id, relationship | relationships within one host's catalog, as a code (contains 1, before 2, required-by 3, notifies 4, subscription-of 5); index by target within the host |
| `collections` | certname, type, filter | digest of what a host's last compile collected; `member_edges`, when the record stands for its collected copies (the metagraph) |

### The holders index

`store.holders` (`internal/store/holders.go`) maps each body id to the ids of
the hosts with a `host_resources` row for it, sorted by certname. Resource
reads across hosts (`Store.Resources` without a host, which includes tag
searches, and `Store.Holders`), the export load (`Store.Exports`) and body
garbage collection use it instead of a database index. It costs 4 bytes per
`host_resources` row (a `uint32` host id), plus a map entry per body some
host holds and per host.

- **Built at `Open`**, before the store accepts work, from a scan of `hosts`
  and `host_resources` (the latter in ranges of host ids, one worker per
  read connection up to 8, `scanHolderRows`); it logs `holders index built` at
  INFO with `rows` and `seconds`. A failed build fails `Open`.
- **Kept current by the writer.** Like `knownRows`, changes are staged in
  the transaction and applied right after `tx.Commit()`, in `runBatch` and in
  `run`, before the after hooks and before the caller is answered; a
  rollback discards them. Each host carries whether it is active (neither
  deactivated nor expired), which reads use to leave inactive hosts out.
- **Panics are contained.** If applying a commit panics, the index is marked
  unusable, the panic is logged at ERROR, and the writer rebuilds the index
  from the database; `vx_muro_holders_index_rebuilds_total` counts each such
  panic.
  - While it is unusable the reads that need it return
    `ErrHoldersUnavailable`, which the API answers 503, and the body sweep
    deletes nothing.
  - A failed rebuild is retried by the first commit after a backoff that
    starts at 1 s and doubles per consecutive failure up to 1 min, until one
    succeeds; writes between retries do not rescan.
- **Id limits.** `bodies.id` is `AUTOINCREMENT`, so an id is never reused and
  every new body takes the next one.
  - The index keys bodies by `int64`, so it has no body ceiling short of
    SQLite's own 2^63-1; the map slot is 32 bytes either way, so the wider key
    costs nothing per body.
  - Host ids are a `uint32` (`idOf`): one is used up per new certname only.
    `hosts.id` is `AUTOINCREMENT`, so commands for a known host `UPDATE` its
    row; an upsert would use up an id each time.
  - `mustID` panics and `load` fails with
    `holders: host id N does not fit the index` rather than truncate an id.
- **Tag-search cursors are checked.** A tag search across hosts pages by body
  digest, then certname. The cursor also carries the body's type and title;
  one that names a stored body under another type or title is
  `ErrBadSortKey`, which the API answers 400, rather than a page that skips or
  repeats rows.
- **Body garbage collection is batched.** `gcBodiesBatch` examines a batch
  of bodies in digest order and deletes the unheld ones in statements of at
  most 500 ids (`inListChunk`, under the bound-parameter limit of every
  driver), so a batch with many unheld bodies is not one oversized `DELETE`.
- **Finding hosts by a scalar or empty fact value seeks once per host.**
  `facts` has no index by value (it was rewritten on every commit), so
  `Store.HostsByFact` walks the active hosts in certname order and seeks the
  leaf `(certname, path)` in each, until it has a page. A common value fills a
  page after a few hosts; a rare value reads many hosts to fill one. A
  non-empty object or array instead rebuilds every active host's value.
  Measured in [performance.md](performance.md#hosts-by-fact-value).

Everything a host owns cascades from `hosts`, so a purge is one `DELETE`
plus body and ref garbage collection. The read pool is a separate read-only
connection pool of at most `max_read_connections` connections; `/v1`,
facts lookups, the large-catalog body check, the export load, the gauges
and the holders scan use it, and a read past the cap waits for a free
connection. One idle for a second is closed, because its cached pages would
crowd out the writer's
([why](performance.md#an-idle-readers-pages-crowd-out-the-writer)).
`/v1` runs one read fewer than that at a time (`graphapi`'s
`reads`; at least one), each using one connection at a time, so compiles'
facts lookups find one free. A read holds its turn until its response is
encoded, waits at most 5 s for it (503 with `Retry-After`) and is stopped 30 s
after it (503): net/http's write timeout does not end a handler. These are
constants, not settings; raise `max_read_connections` for more. Size on disk is in [performance.md](performance.md#store-size).

## Lifecycle

`server.lifecycle` ticks every tenth of `node_ttl` (at most hourly, at least
one second) and `sweep` then:

1. **expires** active hosts silent for `node_ttl` (one `UPDATE`, committed
   alone so expiry is not held up by a slow purge) and removes their exports
   from the index;
2. **purges** hosts deactivated or expired for `node_purge_ttl`, in small
   batches (each its own transaction within `write_timeout`, so commands run
   between batches), then collects unreferenced bodies.
   - A host batch is at most 100 hosts and, past its first host, at most
     50,000 resource rows, so one batch stays small even when every host
     collects every other host's exports (a host over the budget is purged
     alone).
   - Body collection walks `bodies` in digest order under a cursor, 1,000
     bodies per transaction, each batch resuming after the last digest the
     previous one examined; the reference check and the delete share one
     writer transaction, so a catalog written between batches never loses a
     body.
   - A catalog write never deletes a body it stops using, so such orphans stay
     until the next sweep reaches them (at most `node_ttl` / 10 later, every
     sweep running the body pass).
   - Refs are swept the same way in id order, deleting those no `bodies` row
     names (so no `host_resources` row or edge does: an edge only joins
     resources of its host's catalog);
3. refreshes the host and resource gauges.

`deactivate_node` records the command's timestamp as `deactivated_at`
unless the host has facts or a catalog produced later, or a
`deactivated_at` at least as late. For a host vx-muro
has never stored it inserts a row holding only the deactivation, as
OpenVoxDB does, so facts or a catalog produced earlier but delivered late
cannot make the host active; that row is purged after `node_purge_ttl`. A
later facts or
catalog command reactivates a host (following OpenVoxDB's
`maybe-activate-node!`); the write that does it returns every exported
resource so the index regains them.

## TLS and CRL design

- **mTLS on every connection**, client certificates verified against
  `trust_bundle` (the Puppet CA chain). `VerifyConnection` also runs on
  session resumption.
- **Versions and key exchange.** `tls_min_version` (default 1.3) and
  `tls_groups` (`Config.TLSGroups`) set `MinVersion` and `CurvePreferences` on
  the listener, the CRL HTTPS client and `setup`'s CA client (the two clients
  take `max(tls_min_version, 1.2)`); the parity harness and `load run` use
  `config.DefaultTLSGroups()` (the load harness's compare and ceiling modes
  offer only `X25519`).
  - The default list is Go's own default made explicit, so
    `GODEBUG=tlsmlkem=0` cannot drop the hybrids (an explicit
    `CurvePreferences` ignores it); it leaves `X25519` out when
    `fips140.Enabled()`.
  - Go ignores the list's order and applies its fixed preference: hybrids,
    then a group the client already sent a key share for
    (`handshake_server_tls13.go`), then P-384, P-521, X25519, P-256 since Go
    1.27.5 (`GODEBUG=tlsdemote256ecc=0` restores X25519, P-256, P-384, P-521).
  - TLS 1.2 clients and TLS 1.3 HelloRetryRequest cases therefore negotiate
    `secp384r1`, in FIPS mode too; the tlsauth specs expect that.
  - `config.TLSGroupName` maps a negotiated `CurveID` back to the setting's
    names.
- **Identity map.** The client's leaf Subject CN must be in `identity_map`
  or the handshake fails. The role then selects the path prefix: `compiler`
  `/pdb`, `reader` `/v1`; the wrong role is a 403 (`tlsauth.RequireRole`),
  logged with the certname and counted by required role only.
- **CRL checks the whole chain.** Every certificate except a self-signed
  trust anchor is checked against its issuer's CRL; a missing CRL for any
  issuer refuses the connection (fail closed).
- **`CRLStore`** loads `crl_source` (file or HTTPS; HTTPS verified against the
  trust bundle, https-only redirects, 30 s timeout, 64 MiB cap).
  - A *set* of one CRL per issuer is verified (signed by a trust-bundle CA)
    and swapped in atomically.
  - An issuer is a CA's identity, subject plus Subject Key Identifier: a CRL
    maps to the trusted CA whose subject is its issuer, whose SKI equals its
    AKI (when it has one) and whose key verifies it; a chain certificate is
    checked against the CRL of the next certificate in the verified chain,
    never by issuer name alone.
  - Go ends a verified chain at the first trusted CA, often the intermediate;
    a last certificate that is not self-signed (by signature, so a link
    certificate whose issuer equals its subject counts) is checked against the
    CRL of its signer in the trust bundle, matched the same way as a CRL.
  - A trust bundle with two different keys under one identity (same subject
    and same SKI, or neither has one) is refused at start.
  - `checkSuccessor` refuses a set that drops an issuer or holds an older CRL
    (by CRL number, else this-update), and a partial last PEM block is refused
    rather than partly loaded: a file caught mid-rewrite or replayed must not
    lift revocations.
  - **CRL marks** (`crlmarks.go`) carry the rollback check across restarts:
    `<data_dir>/crl-marks.json` holds, per issuer identity, the number and
    this-update of the newest CRL accepted.
    - The format is `{"format":1,"issuers":[{"subject","key_id","name",
      "number","this_update"}]}`: `subject` is the raw DER in base64, `key_id`
      hexadecimal, `number` a decimal string, absent if the CRL has none.
      `name` is for people and is not read back into a decision.
    - It is read once, in `NewCRLStore`. Only a missing file is a first start;
      anything else unreadable or malformed stops the start, since taking it
      for absent would let whoever damages the file lift the check.
    - Every refresh, not only the first, is checked against the marks: a CA
      absent from the source at start may come back later with an old CRL. A
      CA in the marks and not in the source is no error, and its mark stays.
    - The set is swapped in first, then `Run` closes revoked connections, then
      the marks are saved, so neither a full nor a slow disk holds up a
      revocation. A failed save is a WARN and is tried again at each refresh,
      changed CRL or not. A crash between the swap and the save loses only
      that step.
    - A save writes `crl-marks.json.tmp`, fsyncs it, renames it and fsyncs the
      directory. No lock of its own: the store's lock on `data_dir`, taken
      earlier in `server.Run`, keeps other processes out.
    - It is a file and not a table because the store is disposable, and
      deleting the store must not lift the check.
  - `unprocessedCritical` refuses a CRL with a critical extension, its own or
    an entry's, other than the AKI and CRL number that `load` uses. Go's
    parser keeps such extensions without an error, and a delta or partitioned
    CRL taken for a full one would lift the revocations it leaves out.
  - On any failure the previous set stays, with a WARN. A CRL past its
    next-update keeps being enforced with a WARN and `vx_muro_crl_stale`.
  - The first load must succeed or the service does not start. Because a
    successor may not drop an issuer, retiring an intermediate CA needs a
    restart.
- **`ConnTracker`** follows live connections; after each successful refresh
  it closes any whose chain is now revoked.
- **Security-relaxing settings** (`tls_min_version` below 1.2, `tls_groups`
  with no post-quantum group, non-loopback `metrics_listen`) are allowed, logged at WARN and counted in
  `vx_muro_insecure_settings`.
- **`setup`** gets the service certificate from the CA's HTTP API: a P-256
  key, a CSR with SANs `localhost` and the certname (the terminus verifies
  `localhost` in `server_urls`). An ECDSA or RSA key already at the key path
  is used instead; `puppetserver ca generate`, the CA's own command,
  makes RSA keys.
  - The CA URL must be https, and so must every redirect from it.
  - A CA with `allow-subject-alt-names: false` rejects it; `setup` recognises
    the rejection (exit 2) and says to allow it; it never edits CA settings.
    `puppetserver ca generate --subject-alt-names` is no alternative: the CA
    applies the same check to it. A CA that does not autosign takes the
    request (exit 4) and refuses at signing instead, so the exit-4 message
    names the setting too.
  - Any other 400 may mean the CA already has a request by that name, as on
    a re-run after signing. The message is not an interface, so `setup` asks
    the CA for its certificate, then its request (GETs that puppetserver's
    default `auth.conf` leaves open to clients without a certificate), and
    goes on only if what it holds is for the local key. When the CA holds
    neither, the error names `allow-subject-alt-names` as a possible cause:
    another CA version may word the refusal differently.
  - It never overwrites a key: a generated one is published with `os.Link`
    too. Anything at the certificate path that is not the certificate for that
    key is refused before the CA is contacted or anything is written, since a
    wrong `--cert` may name another service's certificate. The returned
    certificate must chain to the CA, name the certname as its CN, be valid for
    `localhost` and match the key; it is published with `os.Link`, so a file
    that appeared during the wait is not replaced.
  - With `--write-config` it then publishes `config.Render`'s YAML (raw
    values, so the file is sensitive) through the same durable write as the
    key and certificate: temp file beside the target, fsync, validated by
    `config.Load` without Puppet, then `os.Link` so an existing or racing
    file is never replaced; a symlink target is refused.

## Crypto posture

- **Two builds.** The standard build sets `GOFIPS140=off`, upstream Go's
  default (every build entry point sets it: `task build`, GoReleaser, the
  load and compare harnesses), so the tested binary is the shipped one even
  on a toolchain that defaults otherwise. The FIPS build sets
  `GOFIPS140=<FIPS_MODULE>`, the Go Cryptographic Module in Go's `lib/fips140`
  that `task build FIPS=1` and GoReleaser's `vx-muro-fips` build use.
- **Why v1.26.0.** The module is chosen for ML-DSA inside the FIPS boundary:
  v1.0.0 has no ML-DSA, v1.26.0 does. v1.26.0 is in process with NIST's CMVP,
  not validated. Certification status belongs to the Go module; vx-muro
  itself claims no certification, and an operator who needs a validated module
  must check the module's CMVP status and move `FIPS_MODULE`
  ([release.md](release.md#updating-pins)). The binary reports the module and
  mode in `--version` and `vx_muro_build_info`.
- **Mode pinning.** A `GOFIPS140` module build enters FIPS mode only if
  `GODEBUG=fips140=on` is in effect. Red Hat's toolchain defaults to
  `fips140=auto`, which follows the host (off on a non-FIPS host) and would
  leave the FIPS build off. `cmd/vx-muro/fips140.go` therefore carries
  `//go:debug fips140=on` for the module's build tags (harmless on upstream
  Go); the `FIPS module pin` spec ties its constraint to `FIPS_MODULE`.
- **The guard.** `fipsGuard` runs before every command except `help` (cobra
  answers `--version` and `--help` earlier). A build with a `GOFIPS140`
  module whose `fips140.Enabled()` is false, which only
  `GODEBUG=fips140=off` can cause, fails with exit 1 (like a config error;
  exit 2 belongs to `setup`'s CA refusal; `preflight` exits 2 for this as
  for any error, since its exit 1 means calls found). `fips140=only` passes. The
  standard build under `GODEBUG=fips140=on` is allowed and reports
  `fips140 none on`.
- **Refusals in FIPS mode** (`fips140.Enabled()`, either build), at start,
  so nothing is silently dropped: `X25519` in `tls_groups` (Go would omit
  it), `tls_min_version` below 1.2, and a service or trust-bundle key
  that crypto/tls's FIPS rule refuses. Independent of FIPS: an ML-DSA service
  certificate with `tls_min_version` below 1.3 (ML-DSA has no TLS 1.2
  signature scheme). On module v1.0.0 an ML-DSA service certificate or
  trust bundle is refused, because that module lacks it.
- **SHA-256 digests are content addressing, not security.** The canonical
  digests of a catalog and its resource bodies (`wire.Digest` is their
  reference form, used only by tests), the command body sum, the metagraph
  content digests and the collection digest find and compare equal content.
  They authenticate nothing, so they need no keyed or domain-separated
  construction; SHA-256 is approved in FIPS mode anyway.
- **ML-DSA: accepted, not issued.** Trust bundles, client chains, CRLs and
  the service certificate may be ML-DSA (except on module v1.0.0, above);
  only the FIPS key check and `setup`'s own key look for a key type. vx-muro
  never requests or issues one: the Puppet CA cannot, and `setup` generates a
  P-256 key and refuses an existing ML-DSA one.
- **Release signing stays classical.** cosign cannot sign with ML-DSA, so
  `checksums.txt` has a classical signature. PQC artifact signing waits for
  cosign support; vx-muro does not hand-roll a signer.
- **JVM peers are classical.** The terminus on JDK 21, and any JDK 21 server
  vx-muro's own clients call (the CA, the CRL endpoint), offer no hybrid
  group, so those connections negotiate `X25519` (`secp256r1` in FIPS mode).
  `vx_muro_tls_handshakes_total` makes the remainder visible.

## Status codes

Every refusal is a 4xx, or a 503 when vx-muro cannot serve it just now, with
a one-line JSON body `{"error":"..."}` naming what was refused, because the
terminus acts on status alone: it treats 404 and 5xx as a broken server
(failover) and 4xx as a refusal. Codes: 400 refused command/version/path/query
form or invalid document (in `/v1`, a refused path, parameter or value); 403
role; 404 unknown host, facts or resource in `/v1`; 405 (`Allow: GET, HEAD`)
any method but GET and HEAD under `/v1` (`/pdb` answers 400 for a method it
does not take, which the terminus reads as a refusal); 413 body over
`max_request_bytes` (before or after gunzip), but under `command_ack: committed` 400 for a `deactivate_node` that does not announce its
size, being read no further than its own limit; 503 write not committed or
command not received within `write_timeout` (or the server's read timeout, if
shorter), no memory free for a command, no room for a collection's staged
record, full command queue, connection closed before a command was stored or
before a resources, facts or nodes query or a `/v1` read was answered,
shutdown, a holders-index rebuild, or a `/v1` read that got no turn or took
too long. Two exceptions: the facts-not-found 404
(`No information is known about node X`, as OpenVoxDB), and the **plain-text
400 for `/pdb/query/v4`** (PQL).

**Upstream quirk, not a vx-muro fault:** the stock terminus's `facts#search`
reads `name` from the rows of the v4 nodes query, which carry `certname`. It
happens against OpenVoxDB too.

## Decisions and why

- **Accept the stock terminus; no Ruby of our own.** The terminus is already
  packaged, configured by `puppetdb.conf` and documented; it strips sensitive
  parameters and works out relationships. Cost: PuppetDB's wire formats
  become ours, and we cannot log from inside the server. Rejected: our own
  terminus (Ruby to write, package and keep working across server versions)
  and building on the `go-puppetdb` reimplementation (one author, no releases,
  persists to one JSON file).
- **SQLite, not an embedded KV store, DuckDB or a graph database.** The graph
  is the model and the API, not the storage engine. SQLite gives indexes,
  transactions and a file operators can open.
  - On a synthetic graph of 10,000 hosts and 15 million resources, collection
    lookups take about 1 ms (DuckDB 270 ms) and one host's rows are replaced
    in 54-86 ms.
  - A KV store (Pebble, bbolt) is the fallback if one server must hold far
    more than 10,000 hosts. DuckDB (with a graph extension) remains usable as
    an outside analysis tool over the file.
- **Two crypto builds.** The standard build sets `GOFIPS140=off` and the
  FIPS build a Go FIPS module, so the tested binary is the shipped one on any
  toolchain. Why, and what each does, is in [Crypto posture](#crypto-posture).
- **`modernc.org/sqlite` is the driver.**
  - Pure Go, static `CGO_ENABLED=0` build, passes the store tests.
  - The alternatives (`ncruces/go-sqlite3`, `mattn/go-sqlite3`) were vetted
    and benchmarked ([performance.md](performance.md#sqlite-drivers)).
  - mattn is faster but needs cgo and gcc and forfeits the static build; no
    driver is a clear win.
  - All three lose 44-47% of write throughput under eight flat-out readers
    (CPU contention and garbage collection, not the driver).
  - The other drivers stay behind build tags (`-tags ncruces`, `-tags mattn`)
    for the load test; the default build links neither.
- **Collection answers from memory.** Heavy reads slow writes, and every
  collecting compile reads from collection. One process writes everything, so
  the in-memory index sees them all (a panic while updating it is flagged,
  [Write path](#write-path)), and it is rebuilt from SQLite at start.
- **Diff writes, content-addressed bodies.** Replacing every row of a host
  is too slow to be the normal write; unchanged catalogs cost one host row.
- **Collection records, not per-host member rows.** Storing every collected
  member for every collector would multiply the store; recording
  (host, type, filter, digest, time and the elided members' edges) and
  evaluating the filter against the index answers "who collected X" and "what
  did H collect". Copies that match their export are not stored as the
  collector's rows; the others are
  ([metagraph](#collected-resources-the-metagraph)); see [Store
  size](performance.md#store-size).
- **A cold store is not an error.** Collection returns what has repopulated,
  logs a WARN and exposes `vx_muro_store_age_seconds`. Failing would
  deadlock hosts that both export and collect. The documented cost is that
  purging collectors drop entries until exporters check in again.
- **Plain-text 400 for `/pdb/query/v4`.** The stock `puppetdb_query`
  function parses the body as JSON without checking the status. A JSON error
  body would be returned to the manifest as data and the compile would go
  on; a plain-text body makes the parse, and therefore the compile, fail with
  vx-muro's message. Every other refusal is JSON.
- **Beside OpenVoxDB, one layout.** vx-muro alone in `server_urls`, OpenVoxDB
  in `submit_only_server_urls`, `command_broadcast = true`. Queries go only
  to `server_urls`; every command goes to both; the terminus returns the
  last response that is not a 5xx or 404, so OpenVoxDB's 200 hides vx-muro's
  refusals for facts and catalog and reports go to OpenVoxDB. Confirmed by
  integration suite 04.
- **The store is disposable.** If an operator ever has to repair the store
  instead of deleting it, the design has failed; hence no migrations (a
  schema change refuses the old file) and the cold-store behaviour above.

## Testing

All test entry points are `task` targets; artifacts go to `.test-output/`
(gitignored). `MODE=llm` prints failures only.

| Layer | What | Run |
|---|---|---|
| Unit | One Ginkgo/Gomega suite per Go test package (`<pkg>_suite_test.go`, `TestMain` through `internal/testenv`), `-race`, under `internal/`, `cmd/`, `test/` and `packaging/systemd`. A spec waits `testenv.Patience` for what must happen (Gomega's default for `Eventually` too), so that a busy machine does not fail it; only a spec about a deadline sets a short one. Fuzz, Example and Benchmark functions and the plain-Go tests that re-exec as a child stay plain Go; `go test` runs them with the suites. Includes these properties: ref round trip, index rebuild equals incremental, older commands ignored, gzip bombs and huge numbers, store creation time surviving reopen, WAL bound. | `task test` / `task test MODE=llm`; `task test:drivers` for the ncruces and mattn builds; `task test FIPS=1` on the FIPS module with `GODEBUG=fips140=only`; `task check` runs lint, vuln and test with `-shuffle=on` and `--ginkgo.randomize-all`. See "Test runner" below |
| Lint | golangci-lint (`.golangci.yml`: copyloopvar, errcheck, ginkgolinter, govet, ineffassign, misspell, revive, staticcheck, unused and the gofmt/goimports formatters, run for the default, `mattn` and `ncruces` tag sets), shellcheck, betterleaks (tree and history), the no-publish guard, and the settings-table drift check. `task fmt` rewrites formatting; `task vuln` runs govulncheck | `task lint`, `task fmt`, `task vuln` |
| MegaLinter | The shared linters of [megalint-config](https://github.com/trevor-vaughan/megalint-config) (actionlint, zizmor, hadolint, yamllint, markdownlint, ruff, link check, Trivy, Grype) with the changes in `.mega-linter.local.yml`; CI only by default. See [release.md](release.md#megalinter). | runs on pull requests and `main` |
| No-publish guard | `test/guard` (YAML-parsed, line numbers; `scripts/check-no-publish.sh` builds and runs it, paths relative to the caller). Fixtures in `test/guard/fixtures/`, further rules and bypass cases as tables in `check_test.go`. See "No-publish guard" below. | `task ci:guard` (also in `task lint`); tests: `go test ./test/guard` |
| Artifacts | Venom suites in `test/artifact/suites/` against `dist/`, which `task release:snapshot` must have built: 00 source build, 01 tarballs, checksums, signature and SBOMs, 02 RPM/DEB install, upgrade, remove, purge and the swap to the other build on four distributions, 03 image (run hardened with mTLS, plus a Docker-only volume testcase), 04 chart package, checksum and signature, 05 the packaged unit under real systemd (needs the `vxmi-server` and `vxmi-agent` images from `task integration:up`), 06 the FIPS tarball's binary beside the standard one. Suites marked `# variants: fips` (01, 02, 03, 05) run once per build; `VARIANTS=standard` or `fips` runs one. Suite 06 reads both tarballs, so it needs the FIPS one in `dist/` even under `VARIANTS=standard`. Suite 05 is skipped unless named. See [release.md](release.md). | `task artifacts:test` (`SUITES="01 02"` picks suites); `task artifacts:systemd` |
| Chart | `helm lint --strict` over each valid values case in `test/chart/testdata`; a Go test (`-tags chart`) renders the chart and checks the manifests, and every `bad-*` case must fail with its schema message. | `task chart:lint`, `task chart:test` |
| Systemd unit | `systemd-analyze verify` and the offline exposure score against `VXM_UNIT_THRESHOLD`; `packaging/systemd/unit_test.go` pins the directives. | `task unit:check` |
| CI | Three workflows in `.github/workflows` (lint and test; integration; snapshot with the artifact suites); nothing publishes. See [release.md](release.md#ci-workflows). | runs on pull requests, pushes to `main` and manual dispatch |
| Integration | Containers (podman-compose): a Puppet server running vx-muro through the stock terminus, a second one pointed at OpenVoxDB for parity, agents, a stock OpenVoxDB and its PostgreSQL. Venom suites in `test/integration/suites/`: smoke, parity, negative paths, beside-OpenVoxDB, store loss, and a second instance (write-timeout 503s with terminus failover, `crl_source` on the CA's live CRL endpoint), and TLS interop (suite 07: the key exchange OpenSSL 3.5, Puppet's OpenSSL 3.0 and the terminus's JDK 21 negotiate, counted in `vx_muro_tls_handshakes_total`, and a revoked agent certificate refused by vx-muro and OpenVox Server). Suite 08 checks the agent lifecycle on disk: an idempotent second run, a new exporting node collected after the collector's next run, and `puppet node deactivate` removing it again. Integration suites 03 and 06 revoke fixed identities and so need a fresh stack; 04, 07 and 08 can run again on a kept one. `FIPS=1` runs every suite on the FIPS build (`FIPS_MODULE`); suite 07 then expects the FIPS groups (X25519 refused: Puppet's OpenSSL 3.0 is retried onto P-384, the terminus negotiates P-256). Needs podman and podman-compose and builds three images, so it is slow. | `task integration`, `task integration FIPS=1`; `task integration:up` keeps the stack; `task integration:down` removes it |
| Cluster | minikube (podman driver): the chart with the snapshot image behind two OpenVox Server compilers (a StatefulSet), OpenVox Server's CA, three agents. Venom suites in `test/integration/k8s/`: topology and file modes, compiles through each replica, TLS 1.3, vx-muro restart with runs in flight, store loss, compiler failover, compiler revocation, scaling with `identityMap`, NetworkPolicy. See [cluster-test.md](cluster-test.md), also for the workarounds it applies inside a container. CI does not run it: it is a [manual step before a release](release.md#cutting-a-release-locally). | `task release:snapshot`, then `task integration:k8s`; `task integration:k8s:down` |
| Parity | Within integration (suite 02): the same manifests compile against OpenVoxDB and vx-muro through the same terminus; `test/integration/parity` replays the terminus's queries against both and diffs normalised answers, writing a table. The pass/fail decision (`test/integration/parity/verdict`) is apart from the replayer and has unit specs that need no stack. | part of `task integration`; the decision's specs in `task test` |
| Load | `test/load` generator and `scripts/load.sh`: populate, settle, paced, steady, full-change and mixed read/write phases against targets, with an idle probe before paced when the model exports; `PURGE_PCT` > 0 replaces the phases after settle with a purge. `DRIVER=` selects the SQLite driver. | `task load`; `task load HOSTS=3000`; `task load DRIVER=mattn` |

Integration and cluster runs take turns across checkouts. Every checkout and
worktree uses the same compose project (`vx-muro-integration`), container
names (`vxmi-*`, used verbatim by the suites) and minikube profile
(`vx-muro`), so a second run's `down` would remove the first's stack mid-run.
`scripts/integration.sh` and `scripts/integration-k8s.sh` therefore run every
command under an exclusive `flock` on `/tmp/vx-muro-integration-<uid>.lock`
or `/tmp/vx-muro-k8s-<uid>.lock` (`scripts/integration-lock.sh`; a fixed
path, so every shell finds it; `VXM_INTEGRATION_LOCK_DIR` replaces `/tmp` for
tests only).

`task clean:all` removes the images both kinds of run use, and `.tools/` and
`task clean`'s files, which a run in the same checkout uses. Its
`scripts/clean-all.sh` therefore takes both locks, integration then cluster,
before it cleans or removes anything. While it waits for a cluster run it
already holds the integration lock, so integration runs queue behind it. It
waits for each lock separately, so it can wait up to twice the timeout, and an
integration run queued behind it can time out meanwhile. Do not start a run in
the same checkout beside it: `.tools/` goes.

A lock path that is a symlink, not a regular file or not the user's is
refused. A second run prints one line naming the lock and the holder's pid,
waits up to 2 hours (`VXM_INTEGRATION_LOCK_TIMEOUT`, in seconds), then fails
with exit 75 and says it gave up (a command that itself exits 75 is not
reported as a timeout).

`task integration` runs `integration.sh cycle`, which acquires the lock once
and holds it from up through down (down runs from an exit trap, so also after
a failure or Ctrl-C: once the script holds the lock it ignores INT, TERM and
HUP and keeps the lock until the trap ends); `task integration:k8s` runs
`up-run` likewise. Ctrl-C while a run is still waiting abandons it before
anything starts. The lock is held on a file descriptor of the script's own
shell, which the commands and containers it starts do not inherit, so it is
released on every exit, a crash included. Tests:
`go test ./test/integrationlock` (stub podman, podman-compose, go, venom and
minikube-deploy.sh).

### No-publish guard

Threat model: the guard stops accidental or casual enabling of publishing (a well-meant "also push the snapshot image", a copied release workflow). It is not a defence against a malicious committer, who can change the guard. "Where the parser stops" below says what that means for its shell reader. The backstops that limit damage are a read-only token (plus pull request comments in the `megalinter` job) and no secrets in any workflow.

It is an allow-list for what a workflow may do and a deny-list for the build files those workflows reach. Rules live in `test/guard`; `scripts/check-no-publish.sh` builds and runs it (paths are relative to the caller). Every scanned YAML file is parsed with duplicate keys, `<<` merge keys and aliases used as keys rejected, and fails closed if its aliases expand to more than 100,000 nodes (a "billion laughs" file would otherwise make the alias-following checks hang). A Taskfile or GoReleaser config with more than one YAML document is refused as `unreadable`: its consumer reads one.

Workflows (`.github/workflows`, only lower-case `.yml`/`.yaml` files), allow-list of every key:
- Workflow keys: `name`, `run-name`, `on`, `permissions`, `concurrency`,
  `env`, `jobs`.
  - Job keys: `name`, `runs-on`, `permissions`, `needs`, `if`,
    `timeout-minutes`, `env`, `steps`, `strategy`, plus `secrets` (always
    reported as `secret-ref`) and `uses` (always reported as
    `action-not-allowed`: no job may call a reusable workflow).
  - Step keys: `name`, `id`, `if`, `uses`, `with`, `run`, `shell`, `env`,
    `timeout-minutes`, `continue-on-error`.
  - Anything else (`defaults`, `container`, `services`, `working-directory`)
    fails.
  - `strategy` requires `matrix.crypto`, exactly `[standard, fips]`: no other
    matrix key, no `include`/`exclude`, no
    `max-parallel`, no expression.
  - It carries no value into a run line or input; it selects, through an `if:`
    on `matrix.crypto`, between steps with literal task names.
  - The `if:` must be `matrix.crypto == 'standard'` or `'fips'`, optionally
    after `failure() &&` (no negation, no `||`), and such a step may run only
    `task` targets: all ending `:fips` for the fips leg, none for the standard
    leg (`legRunLine`).
  - In a job with `strategy`, a step without such an `if:` may not run a
    crypto-variant target (`cryptoTasks`: `test`, `test:fips`, `integration`,
    `integration:fips`), so every step that builds one variant is tied to its
    leg.
  - `fail-fast: false` is the one other strategy key allowed.
  - `runs-on` is exactly `ubuntu-24.04`.
- `uses:` is exactly `actions/checkout`, `actions/setup-go`,
  `actions/upload-artifact` or `trevor-vaughan/megalint-config` at the pinned
  commit in `allowedActions`.
  - `with:` is allow-listed per action (`withInputs`):
    - checkout `fetch-depth` and `persist-credentials: false`, the latter
      required (without it the token stays in `.git/config`)
    - setup-go `go-version-file: go.mod` and `cache`
    - upload-artifact `name`, `path`, `if-no-files-found`, `retention-days` of
      1 to 7 (required: the default is 90 days), and
      `include-hidden-files: true` (every path under `.test-output/` is hidden
      to upload-artifact), which restricts every `path` line to a literal path
      under `dist/` or to one of `hiddenUploadPaths`
      (`.test-output/release/cosign.pub`, `.test-output/integration`,
      `.test-output/artifacts/venom`, `.test-output/systemd/venom`), so no
      glob can reach `.git` and neither a bare `.test-output/` nor the release
      directory (which held the private key) can be uploaded.
    - megalint-config `github-comment: true`, and `validate-all-codebase: true`
      and `megalinter-image` at the one pinned digest, both required (the
      defaults are the changed files only, which skips the repository scanners,
      and a moving `:latest` tag).
      `verify` (skips the image's attestation checks) and the rest are
      refused.
- `run:` lines are `[sudo] task TARGET...` with TARGET in `allowedTasks` (no `VAR=value`), the one whole line `systemdRunLine` (`sudo --preserve-env=MODE,VARIANTS env "PATH=$PATH" VXM_SYSTEMD_TEST=1 task artifacts:systemd`: suite 05 needs root, its switch and the caller's PATH, which sudo's `secure_path` would otherwise replace, so `env PATH=` sets it after sudo; only the task variables cross, not the runner user's whole environment), or the pinned `go install` of Task. No chaining, pipes, quotes, `$`, backticks or interpolation. Installing any other tool means writing a task for it.
- `env:` names are `MODE` and `VXM_REQUIRE_DOCKER` (only `1`), with literal
  values of fixed shape. Expressions (`${{ }}`) are allowed
  only in `if:` (event name, ref, `matrix.crypto` and status functions) and in
  the top-level `concurrency.group`, or a string `concurrency`
  (`github.workflow`, `github.ref`); a YAML alias is followed, so an
  expression from either place aliased into `env` or `with` is refused.
  Any mention of the `secrets` or `vars` context is reported by name.
- Triggers: `pull_request`, `push` limited to `branches`/`branches-ignore`, `workflow_dispatch` without inputs. Top-level `permissions` is required and read-only, job blocks likewise. The one exception is `pull-requests: write` in a job that runs the pinned megalint-config action and has no `run:` step (`megalintOnly`).

Build files, deny-list of commands. Scanned:

- every file in the tree with a name Task loads by default (at the release
  `TASK_VERSION` in `Taskfile.yml` pins): `Taskfile.yml`, `Taskfile.yaml`,
  `Taskfile.dist.yml`, `Taskfile.dist.yaml` or their lower-case `taskfile`
  forms, matched in any case
  - `task -d DIR` can run any; `task -t`/`--taskfile` with any other name, a
    URL, or a path holding a `$` is refused
  - every task, not only those CI reaches
  - `includes` are followed and scanned recursively, once each, and one that
    is not a plain relative path to a file inside the repository (URL,
    absolute path, template, glob) is refused
  - `dotenv` and risky `env` names, `riskyEnv`, such as `BASH_ENV`, `PATH`,
    `GOFLAGS`, `GOTOOLCHAIN`, `GOPRIVATE`, `DOCKER_*` refused
- every `*.sh` under the repository except `test/guard/fixtures` and the
  skipped top-level directories (a task can run `bash packaging/x.sh`, a
  script can source one; `scripts/` may hold nothing else)
- every `*.yml`/`*.yaml` in a `.taskfiles` directory whether or not a Taskfile
  includes it (findings are deduplicated)
- every `cliff.toml`, in which the text `replace_command` anywhere (comments
  and quoted keys included; git-cliff runs the key through the shell) is
  refused as `cliff-command`, and any `\u` or `\U` escape anywhere (it can
  spell the key without the literal text) is refused as `cliff-escape`
- the `script:` steps of Venom suites (any YAML under a `suites/` directory,
  and any `*.venom.yml`/`*.venom.yaml` anywhere, e.g. `test/release`) and of
  Venom user executors (any YAML with a top-level `executor` key anywhere,
  e.g. `test/integration/k8s/lib`); a `command:` key anywhere in these files is
  refused as `venom-command` (it runs a process too: use `script:`)
- local composite actions, and GoReleaser hooks, SBOM and signing commands

Matched commands:

- `goreleaser` release/r/publish/continue/announce, or a flag in place of the
  subcommand (it then runs release), without `--snapshot` as a real flag;
  `goreleaser -f/--config`
- docker/podman/buildah/nerdctl/buildctl push, `--push`, `type=registry`,
  `push=true`, `imagetools create`, `buildah commit` to a `docker://`
  destination
- `oras`, `crane` or `regctl` with `push`, `copy`, `cp`, `append`, `mutate`,
  `mod`, `import`, `create`, `tag`, `rebase`, `flatten`, `attach` or `put`;
  `skopeo copy`/`sync`; `ko` without `--push=false`
- `helm push`/`cm-push`, `gh release`, `gh gist create`/`new`/`edit`,
  `git push`, `rekor-cli upload`, npm/yarn/pnpm/cargo/twine/gem/nuget
  publishing, curl or wget uploads to non-loopback hosts,
  `cr upload`/`cr index --push`
- `gh api` with a write method, a field (`-f`, `-F`, `--field`, `--raw-field`,
  attached or separate) or `--input`, except that `gh api graphql` is a write
  only with `--input`, the word `mutation` anywhere, or a query that is not a
  literal on the command line (missing, `@file`, or containing `$`)
- `notation sign`,
  `docker-compose`/`podman-compose push`, `docker`/`podman compose publish`
  and `docker-compose`/`podman-compose publish`
- any `syft` but the scan form the repository uses,
  `syft [scan] SOURCE [-o|--output FORMAT=FILE]` with exactly one source and
  no other flag (shell redirections aside): `attest` signs to Rekor and pushes
  to the registry, `login` stores registry credentials, and other flags
  (`--config`, `--enrich`) change what syft reads or contacts
- any `cosign` subcommand except `generate-key-pair`, `verify`, `verify-blob`,
  `version`, or `sign-blob` with `--key` and exactly one offline
  `--signing-config`.

Quoting and backslashes inside a command name are removed first;
`go run [flags] pkg@version` is recognised as running `pkg`, and
`podman run [flags] registry/cosign:v3 ARGS` (docker, podman, nerdctl, or a
variable as the command word) as running `cosign`, with or without a tag or digest.
Every argument after a `-c` (alone or in a cluster such as `-ec`) of `sh`,
`bash`, `dash`, `ash`, `ksh`, `mksh` or `zsh`, wherever the shell appears in
the command (`env X=1 /bin/sh -c`), is scanned as a script by the same rules,
which is how a GoReleaser `cmd: sh` with `args: [-c, SCRIPT]` is read.

Shell text is read several ways and the findings are merged. First as written
(`scriptAsWritten`): each line is split at every separator (`;`, `|`, `&`,
parentheses, `$(`, backticks), quoted or not, which finds a command inside
quoted text or a substitution. No later reading can overrule it. Then
(`scriptAsRead`) each command or process substitution is scanned as a script of
its own and stands as a variable in the command around it, so
`docker build -t "x:$(git describe)" --push .` is one command; the line is split
at every separator again, and as the shell splits it, with quoted text and
`{{...}}` templates kept whole, which finds a flag after a quoted separator.

`scriptAsRead` runs twice. In the first run, as in the reading as written,
every line that ends in a backslash goes on. In the second (`strictEnds`) one
whose backslash is escaped or stands in a comment ends its command, as in the
shell, so in `goreleaser release # --clean \` the `--snapshot` on the next line
exempts nothing. The second only adds findings: what looks like a comment may
be none (`docker build --label ${L:-a # b} \`, then `--push .`), and the first
finds that push.

Text with template control actions (`if`, `else`, `end`, `range`, `with`,
`block`, `define`, comments, assignments; trim markers included) is then
scanned once more with each replaced by a space, so the words of all branches
are read as one text: `{{if .X}}docker push x{{end}}` and
`docker build {{if .P}}--push{{end}} .` are both found.

`.goreleaser.yaml`:

- no other config file GoReleaser would load first
  (`.config/goreleaser.y{,a}ml`, `.goreleaser.yml`, `goreleaser.y{,a}ml`)
- top-level sections limited to the allow-list `goreleaserKeys` (part of the
  schema of the release `tools/goreleaser/go.mod` pins; publishers,
  `announce`, `mcp`, `notarize`, `docker_signs` and every other unlisted
  section are refused)
- `release.disable: true` (an empty file lacks it and is refused)
- every `signs` and `binary_signs` entry is cosign with `sign-blob` as its
  first argument (`sign` and `attest` write to the registry), `--key` and
  exactly one offline `--signing-config`, no `--tlog-upload`
- every `hooks` value anywhere (scalar or list), `cmd`+`args` pair and SBOM
  command is scanned, an `sboms` entry with GoReleaser's defaults applied
  (`cmd` syft when empty; syft without `args` runs
  `$artifact --output spdx-json=$document --enrich all`, which the syft rule
  refuses)
- `tool`, `gobinary` and `builder` must be `go`
- `dockers_v2[].flags` are limited to `--pull`, `--no-cache`,
  `--progress=plain`
- `env` names anywhere are limited to `CGO_ENABLED`, `GOFIPS140` and syft's
  offline switches

The offline signing config, `packaging/cosign/offline-signing-config.json`
(read under `--tree`): cosign v3.1.7 deprecates `sign-blob --tlog-upload` (the
guard refuses it), so this file alone keeps signing off Rekor.

It must be exactly a JSON object with `mediaType`
`application/vnd.dev.sigstore.signingconfig.v0.2+json`, `rekorTlogConfig: {}`
and `tsaConfig: {}`; any service list (`rekorTlogUrls`, `tsaUrls`, `caUrls`,
`oidcUrls`, in JSON or proto spelling), selector, other or duplicate key, or
trailing data fails (`CheckSigningConfig`).

Residual limits (the deny-list is text matching and the allow-lists cover only what they name):
- Commands built from variables or arguments (`goreleaser "${args[@]}"` in `release-snapshot.sh`, `$CMD push`), other interpreters inside a Taskfile or script (`python -c`), compiled programs (`go run ./test/...`, Go code that uploads), generated scripts, and files that a task or script runs or sources but that are not `*.sh` (`packaging/x.bash`, no extension).
- `goreleaser` with no arguments at all, which releases: the bare word is also how the tool is named in text (`command -v goreleaser`).
- A command name or subcommand that shell or template expansion completes: `"$(command -v docker)" push`, `docker pu$(echo sh)`, `docker {push,x}`, `docker $'push'`, `docker push{{.X}}`, and a word whose parts come from template branches (`type={{if .L}}local{{else}}registry{{end}}`). In the `cmd`+`args` pairs of `.goreleaser.yaml`, which are not read as shell text, no control action is removed (`args: ["{{if .X}}push{{end}}"]`).
- A script passed as one quoted argument to anything but a shell's `-c` (`eval "..."`, `ssh host "..."`) is split only at every separator, so a flag after a quoted separator inside it (`eval "docker build --label \"a;b\" --push ."`) is missed.
- A flag after a substitution or a quoted separator, when text before it only looks like shell syntax: unquoted words in a substitution that read as a `case` (`docker build -t $(echo case a in b) --push .`), or a heredoc whose word holds a space or another character outside letters, digits, `_`, `.` and `-` (`<<'E F'`) and whose text holds an unpaired quote or parenthesis.
- Text on a line that a continuation glues to the word before it, with no space before the backslash and none at the start of the line: after `ko build ./x\` the line `--push=false` is part of the word `./x--push=false` to the shell and a flag to the guard, and after `true a\` the line `# ; docker push x` is no comment to the shell, but the guard drops it.
- A tool run from an image that is not named after it (`quay.io/skopeo/stable`), or from a tagged image other than by `docker`, `podman` or `nerdctl` `run` (`docker create`, a compose service), or by an engine in a variable that is not the command word (`ssh host "$ENGINE" run ...`, `sudo -u root "$ENGINE" run ...`, `timeout --signal KILL 60 "$ENGINE" run ...`, `>log "$ENGINE" run ...`; keywords, assignments and wrappers such as `sudo`, `env`, `timeout` and `xargs` are skipped, a wrapper's separate flag value and a leading redirection are not).
- A variable or substitution before the image whose own text holds a space: `docker run ${P:+--platform linux} r/cosign:v3 sign img` reads as two words, the second taken for the image, so the tool is missed.
- Subcommands of the listed tools that are not listed (`regctl index add`, `oras manifest index update`, `oras restore`, `crane index filter`).
- Publishing tools that are not on the list above are not detected: cloud storage CLIs (`aws s3`, `gsutil`, `rclone`), `scp`/`rsync`, vendor package uploaders (`jf`, `package_cloud`, `cloudsmith`) and the like. Accepted under the threat model; the read-only token and absence of secrets are what stop them.
- Taskfiles and scripts under a skipped top-level directory (`.git`, `.tools`, `dist`, `.test-output`, `.superpowers`, `node_modules` at the repository root; the same names deeper are scanned) or outside the tree, reached with `task -d`, `task -t` or `bash`.
- False positives accepted for simplicity: a `goreleaser` flag before a subcommand that does not release (`goreleaser --verbose check`), a `gh api graphql` read query that contains the word "mutation", any argument starting with `-t` after a `task` word that is not a default Taskfile name, a command that only looks like publishing when the branches of a template are read together (`{{if .X}}docker load{{else}}echo push{{end}}`), and an allowed command whose exempting part stands after a substitution or touches a redirection (`cosign sign-blob --key "$(cat k)" --signing-config=...`, a loopback `curl -d "$(cat b)" http://localhost/`): put the substitution in a variable first. So is one whose exempting part stands on the line after a `#` that only looks like a comment (`ko build --tags ${L:-a # b} \`, then `--push=false`).
- Also accepted, for a `name:value` word named after a tool that follows `run`: an npm script when npm itself is in a variable (`"$NPM" run cosign:keys`) or an earlier argument ends in an engine's name (`npm --prefix tools/docker run cosign:keys`), the value of a container flag that `pairFlags` does not list, an argument right after an image, or after its flags, when a variable or template starts the image (`docker run --rm "$IMG" -fsS syft:8080`: it could hold flags), and an argument of an untagged image after a flag that `flagAlone` does not know to take no value (`docker run --no-healthcheck curlimages/curl -fsS syft:8080`).
- Config files of otherwise-matched tools (`docker buildx bake` HCL, compose files) that set a registry output.
- Venom steps other than `script:` and `command:` (`http`, `readfile` and user
  executors that are not shell), compose files and Containerfiles (their `ENTRYPOINT`
  included) are not scanned; entrypoint `*.sh` scripts are.
- Environment set inside scripts (`export DOCKER_HOST=...`), and anything the Taskfile or a script downloads and runs.
- Task variables overridden from the environment are limited by the workflow `env` allow-list only for workflows; a developer shell is unrestricted.
- Whether GitHub runs a file or key this guard has not heard of: the allow-lists fail closed on unknown keys, but a GitHub feature that changes the meaning of an allowed key is invisible here.
- Artifacts uploaded with `upload-artifact` are downloadable by any signed-in GitHub user on a public repository for up to 7 days.

Backstops for what is missed: workflows hold no secrets and no write
permission except pull request comments in the `megalinter` job, so a missed
command can publish only to endpoints that accept anonymous writes; `release.disable: true`; `release-snapshot.sh` withholds
forge tokens and verifies the checksum bundle with `--rekor-threshold=0`;
artifact suites 01, 03 and 04 assert the bundle holds no transparency-log
entry.

#### Where the parser stops

The parser exists to see a command an honest maintainer would write. Every
reading and special case must name one that is missed without it; a spelling
that only text contrived to look like something else needs is out of scope and
belongs under "Residual limits", not in the parser. After the scan as written
there are two readings (`reading` in `test/guard/shell.go`), each made with and
without `strictEnds`, and one special case:

- `byShellRules` ends a substitution where the shell does (the `)` of a `case`
  pattern and text in a heredoc do not count) and reads heredoc bodies as
  commands. Only it finds the push in

  ```sh
  bash <<EOF
  docker build -t "r/app:$(git describe)" --push .
  EOF
  ```

- `withoutHeredocs` is the same with heredoc bodies dropped, so that an
  apostrophe in one does not quote what follows. Only it finds the push in

  ```sh
  cat >notes <<EOF
  it's
  EOF
  docker build --label "a;b" --push .
  ```

- `escapedBackticks` reads ``\`...\``` as a substitution for the shell the text
  is passed to: ``ssh host "docker build -t \`git describe\` --push ."``.

Two limits bound the parser's own work and stay whatever text reaches them.
Substitutions and scripts nested more than 20 levels deep (`maxNesting`) are
refused as `unreadable`. So is a text with more than 100 `$(`, `<(` or `>(`
that have no end (`maxUnclosed`; a literal `'$('` counts), because looking for
each end reads all the rest of the text: from the 101st on, that reading leaves
substitutions where they stand, and the refusal is added to what was found.

### Test runner

`task test` runs `scripts/test.sh`, which calls `scripts/run-ginkgo.sh`
(adapted from kref's). The runner passes every argument to `go test -race
-timeout 30m -coverprofile=.test-output/coverage.out ./...` and appends
`-args --ginkgo.json-report=ginkgo-report.json`. Each package's report is
rendered by ginkgoleaf (`.tools/bin/ginkgoleaf`, pinned in `tools/`) and
archived under `.test-output/reports/`; the run fails if `go test` fails or a
report holds a failure. The 30 minute timeout is explicit because
`internal/collect` alone takes about four minutes, too close to Go's 10
minute per-package default on a loaded runner.

The race detector is off inside modernc's translated SQLite
(`-gcflags=modernc.org/sqlite/lib=-race=false`), which halves `internal/store`'s test
time: a race inside that code is not reported. vx-muro's own code keeps the
checks. Do not widen the pattern: with `modernc.org/...` the detector reports
races in `encoding/json` that are not there. A caller's `-gcflags` in `EXTRA`
for the same package wins.

`task test:drivers` (`scripts/test-drivers.sh`) runs the same script on the
packages whose test binaries link `internal/store`, with `-tags ncruces` and
with `-tags mattn` at the same time, on the standard build; `MODE`, `EXTRA`
and `GINKGO_ARGS` work as for `task test`, but `EXTRA` may not set `-tags`
(exit 2): it would replace the driver's. mattn needs gcc and is built with
`CGO_CFLAGS="-O2 -g -DSQLITE_DEFAULT_MEMSTATUS=0"`: SQLite's memory counter
is one lock for the whole process, which databases written in parallel queue
for. Logs, coverage and reports go to `.test-output/drivers/<driver>/`, and
each driver's output is printed once both have finished.

`task test` then runs `internal/server` a second time with `-tags
loadtrace`, the only way the load test's tracing code and its specs compile
there; its log, coverage and reports go to `.test-output/loadtrace/`.

- `MODE=human` renders the `tree` format; `MODE=llm` prints only go test's
  failure output and keeps the rendering in `reports/*.txt` (with `FORMAT`
  set, or on GitHub Actions, the rendering goes into that output instead).
- `FORMAT` overrides the ginkgoleaf format. On GitHub Actions
  (`GITHUB_ACTIONS=true`) the default is `github`, so failures become
  annotations; the guard allows no `FORMAT=` in a workflow, so CI relies on
  that variable.
- `EXTRA` adds `go test` flags and `GINKGO_ARGS` adds Ginkgo flags
  (`task test EXTRA=-shuffle=on GINKGO_ARGS=--ginkgo.randomize-all`).
  `task check` passes both. Ginkgo CLI-only flags such as `--repeat` do not
  work through `go test -args`.
- While a run is in progress each package directory holds a
  `ginkgo-report.json`, or `ginkgo-report-<driver>.json` under
  `test:drivers` (both gitignored); `lint:secrets` would flag its test
  fixtures, so run `task lint` after the tests, as `task check` does.
- FIPS: `task test FIPS=1` (or `test:fips`) sets `GOFIPS140=<FIPS_MODULE>` and
  `GODEBUG=fips140=only` on the command, unchanged by the runner.

Run only what your change touches while developing: `go test -race
./internal/store/...` for example.
`task check` (lint, vuln, test) is the local gate; CI also runs the FIPS
tests, packaging checks, integration suites and the snapshot
([release.md](release.md#ci-workflows)), and the load task is run by hand. Go
tests and the load generator mint certificates with `internal/testpki` (a few
tests use `x509` directly); the artifact suites use openssl
(`test/artifact/pki.sh`).

`task docs:config` regenerates the settings table in
`docs/user/configuration.md` from `vx-muro config defaults`; run it
whenever a setting changes. `task lint` fails if it would change the
table (`task docs:config:check`).

### Adding to the code safely

- A new setting is one entry in `internal/config/settings.go`; the flag, the
  `config defaults` output, the logged value and the docs table all derive
  from it.
- A new metric goes in `internal/metrics`; list it in
  [reference.md](../user/reference.md#metrics).
- A schema change bumps `store.SchemaVersion`, which refuses old stores, which
  means a cold store for every operator. State that in the change.
