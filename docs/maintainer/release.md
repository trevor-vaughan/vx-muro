# Release pipeline

For maintainers ([README](../../README.md)). Nothing is published: `task release:snapshot` runs
`goreleaser release --snapshot --clean` and writes everything to `dist/`
(see `scripts/release-snapshot.sh`). `task ci:guard` keeps publishing
constructs out of the build files.

## Versioning and the changelog

Releases are SemVer tags `vX.Y.Z`; GoReleaser stamps the version into the
binary, the packages and the image tags. The store schema
(`store.SchemaVersion`), the command spool format and the chart's `version`
are separate numbers: a release can change any of them without the others
moving in step. A snapshot's version is `<next patch>-snapshot.<short
commit>`.

A change an operator must act on at upgrade (a store-schema or spool-format
change, a removed or renamed setting) is marked with the Conventional
Commit breaking-change `!` before the colon: `feat(store)!: schema 6 ...`.
The `changelog` section of `.goreleaser.yaml` puts every such commit in a
first group, "Needs operator action", whatever its type. The groups match
the commit subject only (GoReleaser never reads the body), so the `!` has to
be in the subject, and a change that needs action without it is listed under
its type like any other. The changelog is skipped in snapshot mode, so
the groups are first exercised by a real release.

`CHANGELOG.md` (`cliff.toml`, written by `task release:bump`) has the same
first "Needs operator action" group. It also lists there a commit marked only
by a `BREAKING CHANGE` footer.

## Cutting a release locally

`task release:bump` (`scripts/release-bump.sh`) prepares a release in the
local clone and never pushes.

1. Start from a tree with no uncommitted changes.
2. Run the cluster test by hand on that commit. CI does not run it, so this
   step is the only check of the chart and `k8s/` manifests on a running
   cluster. It needs minikube, podman and `jq`
   ([cluster-test.md](cluster-test.md)):

   ```
   task release:snapshot
   task integration:k8s
   task integration:k8s:down
   ```

3. Run `task release:bump`, or `task release:bump -- 0.2.0`. The version must
   be `X.Y.Z`, strictly greater than the current one, with no existing
   `vX.Y.Z` tag. Without a terminal, pass it after `--`: a closed stdin
   without an argument fails rather than guessing.
4. The script regenerates the whole `CHANGELOG.md` (`--tag vX.Y.Z`), commits
   only that file as `chore(release): vX.Y.Z` (`cliff.toml` skips that commit,
   so regenerating later reproduces the same file) and creates the annotated
   tag. If tagging fails (signing, say), fix the cause and run the same
   command again: it tags the release commit already made.
5. Publish the commit and tag by hand; nothing in this repository does it.

The version lives only in `v*` tags (there is no VERSION file): the current
version is the latest reachable `v[0-9]*` tag, or `0.0.0` when there is none
(`task release:current` prints the tag). The prompt suggests
`git-cliff --bumped-version`, driven by the Conventional Commits since that tag
and `cliff.toml`'s `[bump]` rules: while the major version is 0 a breaking
change bumps the minor and a feature bumps the patch, so 1.0.0 is only ever
typed by hand. With no tag the suggestion is 0.1.0 (`initial_tag` in
`cliff.toml`; it needs the `v` to match `tag_pattern`), and with nothing
releasable since the tag it is a patch bump.

git-cliff comes from `task tools` (`.tools/bin/git-cliff`, pinned in
`scripts/install-git-cliff.sh`); `release:bump` depends on `tools` and always
uses that binary (only `scripts/release-bump.sh` run directly, without
`GIT_CLIFF` set, falls back to `PATH`). `task release:test` runs
`test/release/release-bump.venom.yml`: one throwaway git repository per case
(git isolated from your configuration, the real `cliff.toml` copied in),
covering the suggestion levels, the refusals and that no remote is touched.
Results: `.test-output/release/bump/`.

## Running and inspecting a snapshot

Needs Go, Task, git, `jq`, curl, openssl, podman and, for the images, Docker
with Buildx or `podman-docker` ([Container images](#container-images)).

```
task tools release:snapshot artifacts:test
```

`task tools` installs the pinned tools into `.tools/bin`. `release:snapshot`
writes `dist/`: the tarballs, packages, image tarballs and chart, their SBOMs
and `checksums.txt`, `image-checksums.txt` and `chart-checksums.txt`, each
with a `.sigstore.json` bundle from a throwaway key (its public half is
`.test-output/release/cosign.pub`). `artifacts:test` runs suites 00 to 04 and
06 against it (05 runs through `task artifacts:systemd`: [systemd unit at
runtime](#systemd-unit-at-runtime)). To inspect by hand, with `.tools/bin`
on `PATH`:

```
cosign verify-blob --key .test-output/release/cosign.pub \
  --bundle dist/checksums.txt.sigstore.json --rekor-threshold=0 dist/checksums.txt
(cd dist && sha256sum -c --ignore-missing checksums.txt)
```

### Third-party licences

`scripts/third-party-licenses.sh`, a before hook in `.goreleaser.yaml`, writes
`bin/THIRD_PARTY_LICENSES`: the licence and notice texts of the Go standard
library and of every module linked into `vx-muro` on amd64 or arm64. Each
tarball, package and image ships it beside `LICENSE`. The list comes from
`go list -deps`, so a new dependency needs no step here; one with no licence
file stops the build. Suite 01 checks it against the modules in the built
binary, and suite 03 checks the image's copies.

The script finds files named `LICENSE`, `LICENCE`, `COPYING`, `NOTICE` or
`PATENTS` (any case and suffix) in each linked package's directory and those
above it, up to the module's root. Go's own come from `GOROOT`. EL's `golang`
package keeps them in `/usr/share/licenses/golang` instead, which is looked in
next; set `VXM_GO_LICENSE_DIR` for a toolchain that has them elsewhere. When
adding a dependency, check that it keeps its terms in such a file.

## Updating pins

- Dev tools are pinned as follows:
  - GoReleaser, cosign, syft, Helm, Venom, golangci-lint, ginkgoleaf,
    govulncheck and betterleaks: one Go module each in `tools/<name>/go.mod`.
    Change a pin with `go get -modfile=tools/<name>/go.mod -tool
    <package>@<version>`.
  - They are separate modules because their dependency graphs conflict
    (golangci-lint and GoReleaser need incompatible `gobwas/glob` versions)
    and cannot be tidied together.
  - `task tools` rebuilds a tool when its `go.mod`, `go.sum` or the Go
    toolchain changes (`.tools/bin/<name>.stamp` records them).
  - git-cliff: version and SHA-512 in `scripts/install-git-cliff.sh`.
  - shellcheck: version and SHA-256 in `scripts/install-shellcheck.sh`. A new
    release can add checks, so run `task lint:shell` when changing it.
  - Task and `FIPS_MODULE`: Taskfile vars, once each.
  - `.github/workflows` repeats the Task version in its install lines, and the
    guard repeats it in `taskInstall` (`test/guard/check.go`), which those
    lines must match; change all three. `go test ./test/guard` fails if they
    disagree with the Taskfile.
  - podman-compose and its dependencies: versions and the SHA-256 of every
    file of each release, in `.taskfiles/podman-compose-requirements.txt`,
    which `task tools:podman-compose` installs (CI does). To bump, take the
    dependencies from `requires_dist` in
    `https://pypi.org/pypi/podman-compose/<version>/json`, then for each
    package set its version and list `digests.sha256` of every file in `urls`
    of `https://pypi.org/pypi/<package>/<version>/json`. Every package needs a
    wheel (the install refuses sdists). Then run `task tools:podman-compose`,
    which fails on an unlisted dependency or a hash that does not match.
  - `test/guard/goreleaser.go` copies three lists from GoReleaser:
    `goreleaserKeys` (`goreleaser jsonschema`), `goreleaserConfigNames`
    (`cmd/config.go`) and `syftDefaultArgs` (`internal/pipe/sbom`). When its
    pin moves, check them against the new release, then set
    `goreleaserChecked` to it. `go test ./test/guard` fails until then.
  - `test/guard/buildfiles.go` copies the Taskfile names Task loads by default,
    `defaultTaskfileNames` (`DefaultTaskfiles` in Task's
    `taskfile/taskfile.go`). When `TASK_VERSION` moves, check them against the
    new release, then set `taskChecked` to it. `go test ./test/guard` fails
    until then.
  - `task tools` reinstalls a tool whose pin changed. `task deps:verify` checks
    every module; `task deps:upgrade` moves them all to latest.
- `FIPS_MODULE` in `Taskfile.yml` selects the FIPS module; change it when a
  site needs a different one. v1.26.0 was chosen because it includes ML-DSA.
  - It also fixes a build constraint. `cmd/vx-muro/fips140.go`
    (`//go:build fips140v1.0 || fips140v1.26`) pins `fips140=on` only for the
    tags it lists, and the go command tags a `GOFIPS140` build
    `fips140v<major>.<minor>` only.
  - To bump the module, edit `FIPS_MODULE`, add the new tag to that
    constraint and put it in place of the old one in `.golangci.yml`
    (`run.build-tags`; `task go:lint` builds against `FIPS_MODULE`); the
    `FIPS module pin` spec in `cmd/vx-muro/main_test.go` fails if they
    disagree. Then run `task test:fips`, and `task
    release:snapshot artifacts:test`.
  - The pin is needed because Red Hat's toolchain defaults a `GOFIPS140` build
    to `fips140=auto` (FIPS mode follows the host), where upstream Go defaults
    it to `on`. Without it the FIPS build would run with FIPS mode off on a
    non-FIPS host and its guard would refuse every command.
  - A module older than v1.26.0 has no ML-DSA: vx-muro refuses an ML-DSA
    service or trust-bundle certificate on it.
  - The documents that name the version change with it:
    [install.md](../user/install.md#the-fips-build),
    [configuration.md](../user/configuration.md),
    [operations.md](../user/operations.md) and the Crypto posture section of
    [architecture.md](architecture.md#crypto-posture).
- The Kubernetes version of the cluster test is `K8S_VERSION` in
  `k8s/minikube-deploy.sh`. The script's workarounds for running inside a
  container depend on the node's internals, so after changing it delete the old
  cluster (`task integration:k8s:down`) and run `task integration:k8s` both
  inside a container and outside one.
- Actions are pinned by full commit SHA with the version in a trailing
  comment, in each workflow and in `allowedActions` in `test/guard/check.go`;
  the guard refuses any other. Resolve a tag with `git ls-remote
  https://github.com/<repo> refs/tags/<tag> 'refs/tags/<tag>^{}'` and use the
  dereferenced commit.
- The base image digest is in `packaging/container/Containerfile` (see
  [Container images](#container-images)).
- Test and tool images are pinned by digest too, and each reference names its
  tag (`image:tag@sha256:...`). A digest repeated across files changes in all of
  them; `go test ./test/artifactsh` fails if copies of one image and tag differ,
  or if a pinned reference has no tag:
  - `test/artifact/suites/02-packages.venom.yml`, `03-image.venom.yml` and
    `05-systemd.venom.yml` (CentOS stream10 is also in `scripts/unit-check.sh`,
    `scripts/compare-fingerprint.sh` and
    `test/integration/Containerfile.server`, `Containerfile.agent` and
    `Containerfile.openvoxdb`, and Debian 13 is in 02 and 05);
  - postgres in `test/integration/compose.yml` and
    `scripts/compare-fingerprint.sh`;
  - busybox in the store-reset pod of
    [operations.md](../user/operations.md#upgrading).
- The OpenVox packages are pinned by exact version in the integration images:
  openvox-agent in `test/integration/Containerfile.server`,
  `Containerfile.agent` and `Containerfile.openvoxdb`, openvox-server and
  openvoxdb-termini in `Containerfile.server`, openvoxdb in
  `Containerfile.openvoxdb`. Copies change together, and openvoxdb-termini
  moves with openvoxdb (`go test ./test/artifactsh` fails otherwise). The
  parity results belong to these versions: rerun `task integration` and `task
  integration FIPS=1`. The [OpenVoxDB
  comparison](performance.md#vx-muro-versus-openvoxdb) describes the version
  it ran on until it is rerun.
- The OpenVox repository release RPM that `test/integration/Containerfile.server`,
  `Containerfile.agent` and `Containerfile.openvoxdb` install is pinned by
  SHA-256, the same in all three. Its URL has no version, so when Vox Pupuli
  republishes it the image build fails at `sha256sum -c`. Then download the new
  RPM, read what changed (`rpm -qip`, `rpm -qlp --scripts`, and the `.repo` file
  and GPG key in `rpm2cpio <rpm> | cpio -idv`, run in an empty directory), and
  record its `sha256sum` in the three files. Do not drop the check.

## CI workflows

Three workflows in `.github/workflows` (top-level
`permissions: contents: read`, which only the [megalinter](#megalinter) job
extends, triggers `pull_request`, `push` to `main` and
`workflow_dispatch`, no tag or release triggers, artifacts kept 7 days):

- `ci.yml`: `task lint` (includes `ci:guard`), `task vuln`, `task test` and `task
  test:fips` (the `test` job's `crypto: [standard, fips]` matrix, 45 minute
  limit over `go test`'s own 30 minute timeout; `GITHUB_ACTIONS` makes the
  runner render ginkgoleaf's `github` format, see [Test
  runner](architecture.md#test-runner)), `task test:drivers` (the `drivers` job:
  the ncruces and mattn builds, 45 minute limit), and `task tools chart:lint
  chart:test unit:check release:check release:test`. `lint` installs
  golangci-lint, betterleaks and shellcheck on demand (`vuln` installs
  govulncheck). The `megalinter` job is described [below](#megalinter). CI passes neither `-shuffle=on` nor
  `--ginkgo.randomize-all`: the shuffled test order is checked only by the
  local `task check`.
- `integration.yml`: `task tools:venom`, then `task integration` or `task
  integration:fips` by the same matrix (60 minute limit); uploads
  `.test-output/integration` only when it fails, as `integration-output` or
  `integration-output-fips`.
- `snapshot.yml`: `task tools release:snapshot artifacts:test`, then
  `integration:up` and `integration:down` to build the `vxmi-server` and
  `vxmi-agent` images, then suite 05 as root on the runner (a real VM, so in
  root mode; its containers run systemd 249 and 257, while the
  runner's own systemd, 255, is what `unit:check` scores). Uploads `dist/` and
  `.test-output/release/cosign.pub` (the throwaway private key is deleted by
  `release-snapshot.sh` and never listed), and the venom logs of every suite
  (`.test-output/artifacts/venom`, `.test-output/systemd/venom`).

The matrix selects between two steps whose task names are literal, with an
`if:` on `matrix.crypto`, because the guard refuses `FIPS=1` on a run line
and any other use of an expression. `test:fips` and `integration:fips` are
`test` and `integration` with `FIPS=1`. The guard ties each leg to its tasks:
a step selecting `fips` may run only `:fips` targets, one selecting
`standard` none, and in a matrix job a step selecting no leg may not run
`test`, `test:fips`, `integration` or `integration:fips`. `fail-fast: false`
keeps one leg's failure from hiding the other's result.

### MegaLinter

The `megalinter` job in `ci.yml` runs the shared configuration of
[megalint-config](https://github.com/trevor-vaughan/megalint-config) over the
whole repository. The findings are in the job summary, in the
`megalinter-reports` artifact and, for a pull request, in one comment that
each run updates.

- `.mega-linter.local.yml` holds this repository's changes: the linters that
  are off, each with its reason, the filters, and TruffleHog's switch from the
  git history to the files (it cannot read a SHA-256 repository). `.trivyignore`
  lists accepted Trivy findings.
- `.checkov.yml`, `.devskim.json`, `.jscpd.json`, `.lycheeignore`,
  `.secretlintignore`, `.trufflehog-exclude-paths.txt` and `trivy.yaml` leave
  out the tests, the test cluster and known false alarms. Each replaces the
  shared file of that name, so it repeats the shared entries (`.devskim.json`
  leaves one out: [DevSkim rules](#devskim-rules)). When you update
  megalint-config, copy over changes from its `.mega-linter.d/`.
- The job has `pull-requests: write` for the comment, the only write permission
  in the workflows. The guard allows it only in a job that runs this action and
  has no `run:` step.
- GitHub gives a pull request from a fork a read-only token, so it gets no
  comment. MegaLinter logs a warning and the job's result does not change.
- The job does not upload SARIF to code scanning (`security-events: write`);
  the guard refuses that permission.
- To update, change the action's commit in `ci.yml` and `allowedActions`, and
  the image's tag and digest in `ci.yml`, `withInputs` and
  `test/guard/check_test.go`.

To run it locally you need a clone of megalint-config at the pinned version,
Podman or Docker, cosign, a logged-in `gh`, and room for a 5 GB image. cosign
and `gh` check the image's attestations. From the clone:

```sh
task megalint:run TARGET=/path/to/vx-muro \
  MEGALINTER_IMAGE=<megalinter-image from ci.yml>
```

The reports go to `megalinter-reports/` in the target (gitignored).

#### DevSkim rules

`.devskim.json` turns these rules off for every file (DevSkim has no
per-path rule list). Each was checked with DevSkim 1.0.70, the version in
MegaLinter 10.2.0, against the files its `Globs` leave in. Check again when
either moves, and remove a rule that no longer reports anything.

| Rule | Also in the shared file | What it reports here, and why that is wanted |
|---|---|---|
| `DS162092` (debug code: localhost) | yes | The loopback defaults of `listen` and `metrics_listen`, the loopback check in `internal/config`, the `localhost` certificate name that `internal/setup` requires and `cmd/vx-muro`'s help describes, and scripts that call services on 127.0.0.1. |
| `DS112852` (Go: hard-coded SSL/TLS protocol) | no | TLS version and key exchange constants: the `tls_min_version` and `tls_groups` tables and defaults (`internal/config`), the 1.2 floor of vx-muro's TLS clients (`internal/tlsauth`, `internal/setup`) and the ML-DSA check. TLS 1.0 and 1.1 appear as opt-downs that vx-muro reports as insecure. |
| `DS440001` (hard-coded SSL/TLS protocol) | no | "TLS 1.2" and "TLS 1.3" in help text, error messages and comments of `internal/config` and `internal/tlsauth`. |
| `DS440100` (hard-coded elliptic curve) | no | The curve names of the `tls_groups` table, default and FIPS filter in `internal/config/settings.go`. |

The last three would also hide a new weak version or curve, so review changes
to TLS settings by hand.

The shared file also turns off `DS137138` (insecure URL). This repository does
not: it reports only in files the `Globs` already leave out, so an `http://`
URL in shipped code is still reported.

Runner specifics: Task is installed with the pinned `go install` and
podman-compose by hash with `task tools:podman-compose`; Venom is installed by
`task tools` (the integration job uses `task tools:venom`, Venom alone).
`release:snapshot` fails
if `cosign.key` survives in `.test-output/release`. Suites drive podman
(preinstalled on ubuntu-24.04); the image build in `release:snapshot` uses the
runner's Docker Buildx. The workflows have not run yet
([First CI run](#first-ci-run)).

The suites use the paths of the checkout, the output and the release directory
(`VXM_RELEASE_DIR`) in shell commands, so `artifacts.sh` refuses (exit 2) a path
with anything but letters, digits and `. _ / @ + -`, such as a space.

Suite 03 has two host-dependent parts:

- ubuntu-24.04's curl uses OpenSSL 3.0, which cannot negotiate
  X25519MLKEM768, so the suite runs that curl from a pinned CentOS Stream 10
  image (OpenSSL 3.5) on the host network against the shipped image.
- One testcase needs a real Docker Engine (`artifacts.sh` sets `host_docker`;
  podman-docker does not count): the image on a fresh named volume must keep
  `/var/lib/vx-muro` owned by 65532 and create its store. Docker is detected
  by the server's component list (a component named `Engine`, hardcoded in
  moby; podman-docker's server says `Podman Engine`). On a host without Docker
  the testcase is skipped with a message, also in the errors-only
  [`MODE=llm`](architecture.md#testing). `snapshot.yml` sets
  `VXM_REQUIRE_DOCKER=1`, which turns that skip into a failure.

Every artifact comes in two builds: the standard one and the FIPS one
(build, nFPM and `dockers_v2` entries with id `vx-muro-fips`, archive id
`tarball-fips`: `vx-muro-fips_*` tarballs and packages, image tag
`<version>-fips`). The FIPS build's module is the Taskfile's `FIPS_MODULE`;
`task release:check` and `task release:snapshot` pass it to GoReleaser as
`VXM_FIPS_MODULE`, and the build fails without it.

The Venom suites marked `# variants: fips` (01, 02, 03, 05) run once per build,
the FIPS run with the vars in `test/artifact/variants/fips.yml`;
`VARIANTS=standard` or `VARIANTS=fips` on `task artifacts:test` or
`artifacts:systemd` runs one. `VARIANTS=fips` skips suites 00, 04 and 06, which
have no FIPS run, and fails (exit 2) when `SUITES` names only those. Suite 06
runs the FIPS tarball's binary against the standard one.
`SUITES` entries are file-name prefixes: `0` selects every suite from 00 to 06,
`03-image` selects 03.

## Container images

`dockers_v2` in `.goreleaser.yaml` builds `packaging/container/Containerfile`
once per platform from the binary GoReleaser already built
(`COPY $TARGETPLATFORM/vx-muro`; no `RUN` step, so arm64 needs no
emulation). In snapshot mode GoReleaser runs `docker buildx build --load` per
platform, tags `<image>:<version>-<arch>`, and never pushes.

`release-snapshot.sh` then reads the images GoReleaser built from
`dist/artifacts.json` (type `Docker Image`), saves each with `docker save`
to `dist/vx-muro_<tag without -<arch>>_image_<os>_<arch>.tar`, and writes
an SPDX SBOM of each tarball with syft. Any tag added to `dockers_v2` is
saved the same way. Each image must have exactly one `os/arch` platform with
no variant, and a tag ending in `-<arch>`; anything else stops the script.

GoReleaser has signed `checksums.txt` by then, so the script writes the
sha256 sums of the image tarballs and their SBOMs to
`dist/image-checksums.txt` and signs it with the same throwaway key and
offline signing config (`dist/image-checksums.txt.sigstore.json`, no
transparency log), then verifies every signature, `checksums.txt`'s included.
A second file keeps `checksums.txt` as GoReleaser listed it in
`artifacts.json`.

### Building the images

Building needs one of:

- Docker with Buildx (the GitHub runner has it).
- Podman with `podman-docker`, which provides `docker` as a wrapper. Podman
  accepts every flag GoReleaser passes (`buildx build --platform -t --load
  --iidfile --metadata-file --label --annotation`); GoReleaser warns that
  the buildx driver is `podman` and carries on.

`SKIP_IMAGE=1 task release:snapshot` skips the images (`--skip=docker`)
and says so.

### Rootless podman inside a container

Rootless podman inside a container whose root file system is itself
overlayfs (a development container) cannot mount the kernel overlay buildah
puts over the build context, and the build fails with `mounting an overlay
over build context directory ... invalid argument`. Point podman at
fuse-overlayfs for that run only, with a storage configuration that
otherwise matches `podman info` (same `graphroot`, `runroot` and driver):

```
cat >/tmp/vxm-storage.conf <<EOF
[storage]
driver = "overlay"
graphroot = "$(podman info --format '{{.Store.GraphRoot}}')"
runroot = "$(podman info --format '{{.Store.RunRoot}}')"
[storage.options.overlay]
mount_program = "$(command -v fuse-overlayfs)"
EOF
CONTAINERS_STORAGE_CONF=/tmp/vxm-storage.conf task release:snapshot
```

`task integration` handles the same case by passing
`--storage-opt overlay.mount_program=...` to its own `podman build`;
GoReleaser cannot pass a podman global option.

### Updating the base image

The base image is pinned by digest in the Containerfile. To move it,
resolve the current digest of the multi-platform index and replace it:

```
curl -sSI -H 'Accept: application/vnd.oci.image.index.v1+json' \
  https://gcr.io/v2/distroless/static-debian13/manifests/nonroot | grep -i docker-content-digest
```

### Testing the images

Run `task artifacts:test SUITES=03` (Venom suite
`test/artifact/suites/03-image.venom.yml`, podman): it loads the amd64
tarball, checks the user, entrypoint and labels, reads the arm64 tarball's
architecture, and runs the image read-only with no capabilities against a
throwaway PKI from `test/artifact/pki.sh`. It also checks the image SBOMs,
`image-checksums.txt` and its signature, the binary's version and FIPS mode,
the missing-config and missing-key errors, mTLS, metrics, a clean stop, store
permissions and, on a real Docker Engine, a named volume.

## Helm chart

`charts/vx-muro` is packaged by `release-snapshot.sh`, after GoReleaser,
with `task chart:package VERSION=<chart version> APP_VERSION=<snapshot version>`
(`helm package --version --app-version`) into
`dist/vx-muro-<chart version>.tgz`. The chart version is read from
`charts/vx-muro/Chart.yaml`; change it there. It
is a local file: nothing pushes it, and `task ci:guard` refuses `helm push`.

GoReleaser writes `checksums.txt` before the chart exists, so the chart gets
its own: `dist/chart-checksums.txt` (its sha256), signed by the same
`sign_offline` function as `image-checksums.txt` (throwaway key, offline
signing config, no Rekor) and verified with the others at the end of the
script. Not `helm package --sign`: that is PGP provenance, a second signing
scheme and key.

`task artifacts:test SUITES=04` (`test/artifact/suites/04-chart.venom.yml`)
checks the chart version and appVersion, the checksum and signature, that the
bundle has no transparency-log entry, and that a tampered checksum file
fails. The chart version is the chart's own; `appVersion` is the default image
tag. The in-tree `Chart.yaml` carries `appVersion: dev`, which names no image.

Gates (Helm from `.tools/bin`, `task tools`):

- `task chart:lint`: `helm lint --strict` once per valid values case in
  `test/chart/testdata/` (every file not named `bad-*`). The chart's own
  `values.yaml` alone does not lint: `site`, `identityMap`, `tls` and `crl`
  are required and have no defaults.
- `task chart:test`: `go test -tags chart ./test/chart`. It builds vx-muro,
  renders the chart with `helm template` over the values matrix, decodes the
  manifests and checks the single-writer Deployment, the grace-period
  formula, the security contexts and Secret modes, the probes, the
  NetworkPolicy, the config checksum, `NOTES.txt` (through `helm install
  --dry-run=client`), and that `vx-muro config check` accepts the rendered
  `vx-muro.yaml`. Each `bad-*.yaml` must fail with its schema message.
  Add a case by adding a file and its assertions; the spec `has a
  testdata/bad-*.yaml for every schema case and a case for every file` fails
  when the `bad-*.yaml` files and the `schemaCases` keys differ.

The schema refuses chart-owned keys inside `config` with `false` subschemas
(Helm's validator has no custom error messages), so such a `bad-*` case
expects an error like `at '/config/listen': false schema`. A live deployment is
the [cluster test](cluster-test.md)'s job.

## systemd unit at runtime

`task unit:check` only analyses the unit file. `task artifacts:systemd`
(`test/artifact/suites/05-systemd.venom.yml`, executor
`suites/lib/systemd-runtime.yml`) runs the packaged unit, unchanged, under a
real systemd. It needs the integration images, runs rootless, and needs ports
8081, 8140 and 9150 on the host free:

```
task release:snapshot SKIP_IMAGE=1
task integration:up        # builds localhost/vxmi-server and vxmi-agent
task integration:down      # frees the ports; the images stay
task artifacts:systemd
```

CI runs it as root on the runner, the closest to a packaged install on a
host. Root mode refuses without `VXM_SYSTEMD_TEST=1`:

```
sudo --preserve-env=MODE,VARIANTS env PATH="$PATH" VXM_SYSTEMD_TEST=1 task artifacts:systemd
```

Root's podman store is separate: the suite copies the two images from the
invoking (`SUDO_USER`) user's store when root has none, and does not refresh
older copies. `task artifacts:test` without `SUITES` skips the suite (it is
marked `# requires: systemd containers`).

The suite boots systemd 249 (Ubuntu 22.04, the supported floor) and 257
(Debian 13). Each is a podman container with systemd as PID 1
(`--systemd=always`) on the host's network, with the amd64 deb from `dist/`
installed. It checks that:

- `${CREDENTIALS_DIRECTORY}` expands in `ExecStart`;
- the main process runs as a dynamic UID with no capabilities, `no_new_privs`,
  a seccomp filter and its own user namespace;
- this UID cannot read the key at its path but can read the key credential;
- mTLS holds (a mapped reader 200 over TLS 1.3, a stranger refused) and
  revocation is read in place within 10 s;
- the live `systemd-analyze security` score meets `VXM_UNIT_THRESHOLD`;
- `MainPID` is unchanged across a reinstall and across a `dpkg -i` swap to the
  other build and back (still enabled and active);
- a stop is clean under 120 s, and the `AssertPathExists=` refusal and the
  start limit work;
- purge deletes `/var/lib/private/vx-muro`;
- the running service reports its build's FIPS mode and module in
  `vx_muro_build_info`.

In between, the integration stack's OpenVox Server image (`vxmi-server`:
built-in CA, openvoxdb-termini) starts on the host's network as
`compiler`. Its `vx-muro setup` issues vx-muro's certificate and points
the termini at the systemd-run vx-muro, which moves to that PKI and fetches
the CA's CRL from `https://compiler:8140/...` (`compiler` is an
`/etc/hosts` entry, from `podman run --add-host`, that the sandboxed service
reads itself; no DNS is involved). One `puppet agent -t` from `vxmi-agent` must
apply its catalog, and a reader with a CA-issued certificate must find the
node's facts and its exported `Sshkey` in vx-muro.

PID 1 gets `CAP_SYS_ADMIN` and `CAP_SYS_PTRACE`, no AppArmor profile and a
shared root mount, as on a host; with them systemd builds the sandbox the
way it does on a host (mount namespace first, user namespace last). Each is
needed:

- without `CAP_SYS_PTRACE`, systemd cannot write the service's user namespace
  map through the `ProtectProc=invisible` procfs (`217/USER`);
- without a shared root, systemd 257 cannot move the credentials into place
  and the service finds no `$CREDENTIALS_DIRECTORY`;
- podman's AppArmor profile refuses the mounts.

The boot step fails when podman could not grant the capabilities (it drops
them silently). On a host, systemd 257 idmaps the state directory: the store
is owned by 65534 on disk and by the dynamic UID inside the service.

### Inside a nested container

In a nested container (this project's development host), root podman cannot
grant those capabilities, because the outer container lacks them. Rootless
podman can: its user namespace starts with a full set. What is still missing
there is a cgroup systemd may write, since the outer container's is not
delegated to its user. `scripts/artifacts.sh` makes one,
`/sys/fs/cgroup/vxm-systemd`, with `sudo` (`scripts/delegated-cgroup.sh`,
shared with the [cluster test](cluster-test.md#inside-a-container)). A host
with a systemd user session needs neither.

A rootless pass differs from a host in one way: systemd 257 does not idmap the
state directory, so the store belongs to the dynamic UID on disk too.

### Root runs in a VM

Without a CI runner, run the root mode in a VM under qemu:

1. Use qemu. TCG works without `/dev/kvm`; EL's qemu-kvm has no TCG, so run
   `qemu-system-x86_64 -accel tcg` from a Debian container.
2. Take the distribution's cloud image and check it against its published
   `SHA256SUMS` (Ubuntu) or `SHA512SUMS` (Debian).
3. Boot it with a cloud-init seed ISO that adds a sudo user with an SSH key and
   installs `podman jq curl openssl`.
4. Copy in the checkout, `dist/`, `venom`, `task` and the saved `vxmi-*` images
   (`podman save`, one image per archive).
5. Load the images as root and run the `sudo` command above.

Under TCG the OpenVox Server JVM sometimes dies with SIGILL at start; rerun, or
boot with `-cpu Haswell-v4` rather than `-cpu max`. On a Debian 13 VM (kernel
6.12, systemd 257 as PID 1) each target can pass every step of suite 05 in host
mode, though a run can hit that SIGILL. The unit runs unchanged on the VM's own
systemd on Debian 13 (257) and Ubuntu 22.04 (249).

## Before the first real release

- Set the maintainer's address: `maintainer` under `nfpms` in
  `.goreleaser.yaml` reads `maintainer@unset-before-release.invalid`, a
  placeholder that a release must not carry (it appears in `rpm -qi` and
  `dpkg -s`).
- Publish the repository as `https://github.com/voxpupuli/vx-muro`, with
  `main` as its default branch. The packages, the chart, the image label, the
  systemd unit, the Go module path and the links in `README.md` and
  `docs/user/` all name it, and do not work until then.
- Say in `README.md` ("Status") and `SECURITY.md` ("Supported versions") that
  there is a release.
- Enable private vulnerability reporting on the GitHub repository.
  [`SECURITY.md`](../../SECURITY.md) sends reporters there.
- The deb has no `/usr/share/doc/vx-muro/copyright` file and no
  `changelog.Debian.gz`, which Debian policy expects (lintian reports both).
  Add them before the package goes to any repository.

## Future release job

Not a file under `.github/workflows`: `task ci:guard` refuses every
construct below, so enabling them means changing the guard.

- A `release.yml` on `push: tags: ['v*']`, with job-level permissions
  `contents: write` (GitHub Release), `packages: write` (registry),
  `id-token: write` (keyless cosign through GitHub OIDC) and
  `attestations: write` (`actions/attest-build-provenance`, SLSA
  provenance).
- `release.disable: false` in `.goreleaser.yaml`; `signs` switched to
  keyless (Fulcio certificate, Rekor entry) and `docker_signs` added.
- A registry decision and its package or robot-account secret
  (`ghcr.io/voxpupuli/vx-muro` is only a local snapshot tag today).
- An RPM and DEB signing key as a secret (`NFPM_*_PASSPHRASE`,
  `key_file`) and a decision on where packages are hosted.
- Chart publication (an OCI `helm push` to the same registry), signed.
- Branch and tag protection so only maintainers push `v*` tags, and
  `task ci:guard` changed to allow only that file.
- The actions it would add are vetted when it is written and pinned then:
  `goreleaser/goreleaser-action`, `sigstore/cosign-installer`,
  `actions/attest-build-provenance` and a registry login action.

## First CI run

The workflows have not run on GitHub yet. These were checked statically or
on podman only:

- Suite 03's Docker testcase: the port parse, the buildx image tar's tag
  after `docker load`, and the `Engine` component detection.
- Suite 05 as root on systemd 257; as root it has run only by hand, on VMs.
- Rootless podman on the runner (suites 00 to 04 and 06, `integration`).
- `task tools:podman-compose` (the virtual environment and the pinned wheels)
  on the runner's Python 3.12.
- `unit:check` against the runner's systemd 255: the threshold
  (`VXM_UNIT_THRESHOLD`, default 1.2) was set from 1.1 measured on 249 and
  257, not on 255.
- Disk space: the snapshot job builds four binaries, four image tarballs
  and the integration images on the runner's disk.
- The snapshot job against its 90 minute limit.
