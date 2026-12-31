# vx-muro

vx-muro stands in for PuppetDB beside OpenVox Server, for the two jobs
most sites use PuppetDB for: **facts** and **exported resources**. The stock
`openvoxdb-termini` package talks to it unchanged; nothing of vx-muro runs
inside the Puppet server. It stores each host's whole catalog as a graph in a
single SQLite file and exposes that graph through a walkable, read-only HTTP
API (`/v1`, [OpenAPI](docs/api/openapi.yaml)).

**Status:** pre-release; no release is published yet. The
`https://github.com/voxpupuli/vx-muro` links work once the repository is
published; until then, read the same paths in a source checkout.

Packages and tarballs carry this file, `LICENSE`, `THIRD_PARTY_LICENSES` (the
licences of what is linked in), `docs/user/`, `docs/api/`, the example config
(`vx-muro.yaml.example`) and the systemd unit. Links to anything else point at
the repository.

It is a single static Go binary with no database server to run, tune or
repair. If the store is ever in doubt, you delete its three database files and
it refills (with a cost, see [recovery](docs/user/recovery.md#deleting-the-store)).

## What it replaces

| Puppet feature | With vx-muro |
|---|---|
| `storeconfigs`: exported resources and collectors (`<<\| \|>>`) | Works. Results match PuppetDB's. |
| Fact storage (`facts_terminus: puppetdb`, `puppet node deactivate`) | Works. |
| Inspecting stored catalogs, facts and resources | New `/v1` API for readers. |

## What it does not do

- **PQL, PuppetDB's query language, is not supported at this time.**
  `puppetdb_query`, `query_nodes`, `query_facts` and `query_resources` in a
  manifest fail the compile. `vx-muro preflight` finds them in your code before
  you switch. To read the data from outside Puppet, use the
  [`/v1` API](docs/api/openapi.yaml): fixed lookups and links, not a query
  language.
- **No reports.** A `store report` command is refused with 400.
- **No `puppet node status`.** It asks a query vx-muro does not serve.
  `puppet node deactivate` works;
  [confirm it another way](docs/user/operations.md#host-lifecycle).
- **No Puppetboard, Bolt or Choria discovery**: they need PuppetDB's query API.
- **No high availability, no clustering.** One vx-muro instance (a single
  writer) serves a site; any number of compilers can share it
  ([layout](docs/user/kubernetes.md#several-compilers-kubernetes-example)).

A site that needs reports, or PQL for tools outside its manifests, can keep
OpenVoxDB and add vx-muro beside it
([layout](docs/user/operations.md#running-beside-openvoxdb)). Query functions
in manifests fail there too.

## Quick start

You need [Task](https://taskfile.dev) and Go to build, and on the Puppet
server a Puppet install, the `openvoxdb-termini` package and a Puppet CA that
will sign the request. Run these on the Puppet server, as root:

1. Build `bin/vx-muro` (static; needs the Go version in [go.mod](https://github.com/voxpupuli/vx-muro/blob/main/go.mod) or later):

   ```
   task build
   ```

2. Find manifests that would stop compiling, and fix them first:

   ```
   bin/vx-muro preflight /etc/puppetlabs/code
   ```

3. Get a certificate from the CA and print the Puppet-side configuration.
   First set `allow-subject-alt-names: true` in the CA's `ca.conf`
   (`/etc/puppetlabs/puppetserver/conf.d/ca.conf`) and restart
   puppetserver: the certificate must name `localhost`, which a Puppet CA
   refuses by default
   ([details](docs/user/install.md#if-the-ca-refuses-localhost-exit-2-or-4)).
   Once the certificate is signed, you should set `allow-subject-alt-names` back
   to `false` and restart puppetserver again: left on, it lets later requests
   carry extra names, which with autosigning could name another host.

   ```
   bin/vx-muro setup
   ```

   If the CA does not sign automatically, `setup` says so and waits a minute.
   Sign the request on the CA host, and if `setup` has already exited (status
   4), run it again:

   ```
   puppetserver ca sign --certname vx-muro.<this host's certname>
   bin/vx-muro setup
   ```

4. Apply the `puppetdb.conf`, `routes.yaml` and `puppet.conf` settings that
   `setup` printed, and remove `puppetdb` from the `reports` setting.
5. Start vx-muro; it runs in the foreground. It listens on port 8081, so
   stop a PuppetDB on the same host first:

   ```
   bin/vx-muro serve
   ```

6. In another terminal, restart the Puppet server.

[docs/user/install.md](docs/user/install.md) covers each step, running it as
a service, the CA's rule for the `localhost` subject alternative name, and
what to check afterwards. `task release:snapshot` builds the tarballs, RPM
and DEB packages, container images and Helm chart locally, and install.md
has a section for each.

Every artifact also comes as a FIPS 140-3 variant (`vx-muro-fips`, image tag
`<version>-fips`) that runs in FIPS mode by itself; see
[install.md](docs/user/install.md#the-fips-build).

## Compared with OpenVoxDB

Measured head to head against stock OpenVoxDB 8.19 with PostgreSQL 18, on one
machine with the same CPUs, estate and client
([method, settings, full results and caveats](https://github.com/voxpupuli/vx-muro/blob/main/docs/maintainer/performance.md#vx-muro-versus-openvoxdb)).
Each host has about 1,500 resources, and a few hosts collect the others'
exports.

**1,000 hosts** (median of three runs):

| | vx-muro | vx-muro, `command_ack: queued` | OpenVoxDB |
|---|---|---|---|
| Fresh store filled, 99% of hosts queryable | 28 s | 25 s | 82 s |
| Every catalog changed, all queryable | 14 s | 12 s | 53 s |
| 50-row collection while catalogs change, p99 | 0.7 ms | 0.8 ms | 13.9 ms |
| Facts lookup while catalogs change, p99 | 1.7 ms | 1.8 ms | 7.3 ms |
| Memory, steady state | 0.44 GB | 0.50 GB | 3.0 GB |
| Disk used | 0.15 GB | 0.15 GB | 3.5 GB |
| Disk writes per compile, normal running | 38 kB | 136 kB | 3,246 kB |
| Catalog command answered during the fill, median | 337 ms (stored) | 12 ms (queued) | 84 ms (queued) |
| Cold start to first answer | 1.1 s | 1.0 s | 5.4 s |

**10,000 hosts**, a very large estate for one machine (one run):

| | vx-muro | vx-muro, `command_ack: queued` | OpenVoxDB |
|---|---|---|---|
| Fresh store filled, 99% of hosts queryable | 291 s | 265 s | 883 s |
| Every catalog changed, all queryable | 247 s (before a fix, below) | 129 s | 624 s |
| 50-row collection while catalogs change, p99 | 1.1 ms | 1.1 ms | 96 ms |
| Facts lookup while catalogs change, p99 | 1.7 ms | 1.7 ms | 15.5 ms |
| Memory, steady state | 1.2 GB | 1.1 GB | 11.6 GB |
| Disk used | 1.4 GB | 1.4 GB | 17.4 GB |
| Disk writes per compile, normal running | 51 kB | 139 kB | 1,386 kB |
| Catalog command answered during the fill, median | 352 ms (stored) | 14 ms (queued) | 98 ms (queued) |
| Cold start to first answer | 7.9 s | 8.5 s | 5.4 s |
| Compiles sustained, every catalog changed, none collecting | 40/s (before a fix, below) | 80/s | 10/s |

- **Two of vx-muro's default-mode figures at 10,000 hosts predate a fix**: the
  247 s and the 40/s. The fix made the same catalog change about a third faster
  on another machine; both figures
  [need a rerun](https://github.com/voxpupuli/vx-muro/blob/main/docs/maintainer/performance.md#an-idle-readers-pages-crowd-out-the-writer).
- **OpenVoxDB's last host can take an hour on a fresh store.** It put a catalog
  back on its queue for an hour in 8 of 9 fills at 1,000 hosts and in one of
  two at 10,000, so the fill rows count 99% of hosts.
- **Where OpenVoxDB's number is lower, and what it measures:**
  - *Answering a catalog command.* OpenVoxDB answers once the command is
    queued, before it is stored. vx-muro's default answers once the catalog is
    stored, which takes longer. Doing the same as OpenVoxDB
    (`command_ack: queued`), vx-muro's median is 12 ms against 84 ms at 1,000
    hosts and 14 ms against 98 ms at 10,000, for more [disk
    writes](docs/user/reference.md#sizing) than its default.
  - *Recovering a lost store.* OpenVoxDB restores a backup taken moments
    before, in 14 s at 1,000 hosts and 287 s at 10,000. Taking it (11 s and
    106 s) is not counted, and the data is as old as the backup. vx-muro needs
    no backup: its hosts refill it, in 35 s and 355 s flat out, or up to a run
    interval in practice. OpenVoxDB without a backup refills the same way, at
    the fill times above.
  - *Cold start at 10,000 hosts.* 5.4 s against 7.9 s is a real difference:
    before it listens, vx-muro builds the in-memory index that makes its
    collections fast. At 1,000 hosts vx-muro starts sooner.

A full mesh at 10,000 hosts, every host collecting every other's exports, is a
[known
limit](https://github.com/voxpupuli/vx-muro/blob/main/docs/maintainer/performance.md#known-limit-full-mesh-at-10000-hosts):
it runs, with slower collections.

## Documentation

For operators, in `docs/user/`:

- [install.md](docs/user/install.md): build, packages, tarball and systemd, container, Helm chart; certificate, Puppet-side configuration, first run.
- [configuration.md](docs/user/configuration.md): every setting, with defaults.
- [operations.md](docs/user/operations.md): TLS, CRLs, stopping, upgrading, uninstalling, the beside-OpenVoxDB layout, troubleshooting.
- [recovery.md](docs/user/recovery.md): deleting the store, resetting the CRL marks, a stuck or damaged spool.
- [kubernetes.md](docs/user/kubernetes.md): running under the Helm chart, several compilers, the spool's files in a container.
- [reference.md](docs/user/reference.md): metrics and alerts, log messages, `command_ack`, memory, sizing.
- [api/openapi.yaml](docs/api/openapi.yaml): the `/v1` read API.

For maintainers, in `docs/maintainer/`:

- [architecture.md](https://github.com/voxpupuli/vx-muro/blob/main/docs/maintainer/architecture.md): components, write path, schema, decisions, testing.
- [performance.md](https://github.com/voxpupuli/vx-muro/blob/main/docs/maintainer/performance.md): load test results and the SQLite driver comparison.
- [cluster-test.md](https://github.com/voxpupuli/vx-muro/blob/main/docs/maintainer/cluster-test.md): the minikube cluster test: running it, topology, suites.
- [release.md](https://github.com/voxpupuli/vx-muro/blob/main/docs/maintainer/release.md): versioning and the changelog, the snapshot release pipeline, CI workflows, container images, the Helm chart, the pre-release checklist.

## Development

```
task lint                        # linters and repository checks
task test                        # unit tests with -race (MODE=llm: failures only)
task integration                 # container suites; needs podman and podman-compose
task --list                      # every task, with what it does
```

`task lint` installs its linters, at pinned versions, into `.tools/bin`.

Approximate costs, measured on a 24-thread machine with warm caches (a first
run takes longer):

| What | Time | Disk |
|---|---|---|
| `task test` | 9 min | |
| `task integration` | 8 min | about 1.6 GB of images |
| `task integration:k8s` (cluster test) | 14 min | |
| `task artifacts:test` | 6 min | |
| `.tools/`, after `task release:snapshot` | | about 700 MB |

`task clean` removes `bin/`, `dist/`, `.test-output/` and
`test/integration/bin/`. `task clean:all` also removes `.tools/` and the images
the integration tasks build, which every checkout on the machine shares. It
[waits for integration and cluster runs](https://github.com/voxpupuli/vx-muro/blob/main/docs/maintainer/architecture.md#testing);
start none in the same checkout beside it.

Besides Go and Task, `task test` needs a C compiler (for `-race`) and the
host commands that `scripts/compare.sh` checks for when it starts, such as
`jq`, `sqlite3` and the util-linux and procps-ng tools, because its specs run
that script. The tests stub `podman`, so it is not needed for them.

The architecture document's [testing
section](https://github.com/voxpupuli/vx-muro/blob/main/docs/maintainer/architecture.md#testing) has the details.

## Security

[SECURITY.md](https://github.com/voxpupuli/vx-muro/blob/main/SECURITY.md) says
how to report a vulnerability, and what vx-muro does and does not protect.
It stores every host's catalog and facts.

## License

Apache License 2.0: [LICENSE](LICENSE).
