# Development

## Container image

The image is built by the Nix flake, one per platform, `image-amd64` and
`image-arm64`. Each output is a script that writes the image to stdout as a
`docker save` archive. The image's entrypoint is the binary, so the
container's arguments are the component flags. The flake defines the image
outputs for Linux systems only, so on macOS they build on a Linux builder.

```shell
nix build .#image-amd64
./result | docker load
docker run -e SNIFFARR_DB=/data/sniffarr.db sarak.sh/mikluko/sniffarr:dev -api -ui
```

The flake fixes the Go modules by `vendorHash`; a change to `go.sum` needs it
updated, to the hash `nix build` reports as `got:`.

## Version

A binary knows its version, its commit (7 characters) and its build time
(UTC) from three variables of `sarak.sh/mikluko/libarr/version`, set at link
time with `-ldflags -X`. The release workflow passes the version it cuts, the commit it
builds and the time of the build as `-X` flags to the archives and packages.
The flake takes the commit and the commit's time from the flake's source, and
the version from `VERSION`, which it reads only under `--impure`; the release
workflow builds the image so. Without them a build reads version `dev`, and
takes the commit and the time from the VCS stamp `go build` leaves in a
checkout, when there is one.

```shell
VERSION=0.44.0 nix build --impure .#image-amd64
```

The process logs them once at start, and the API and the UI answer every
request with the `Server` header `sniffarr/<version>`; the UI shows them
in the footer of every page.

## Generating code

The generated code under `internal/apis` is committed. After changing a `.proto` file,
regenerate it with [buf](https://buf.build). buf and the protoc plugins are
tool dependencies of the module in `tools`, apart from the build's, so no
separate install is needed.

```shell
go tool -modfile=tools/go.mod buf lint
go generate ./...
```

## Checking the external ports

`hack/ports` checks, from a machine outside the cluster, a release's sniff
and probes at the node ports of the chart's Services, or at their pods'
hostPorts where no such Service selects them. It reads the ports and
the nodes' addresses with kubectl, and the sniff's node ID and the torrents
probes seed from the API: `--url`, or else `kubectl port-forward` as for
`hack/rpc`. It prints one line per check and exits 1 when any fails.

```shell
go run ./hack/ports --context saraksh
go run ./hack/ports --context saraksh -n sniffarr -addr 95.168.161.76 -seeds 16
```

- The sniff answers a DHT ping at its UDP port with the stored node ID under
  the BEP 42 prefix of the node's address, and accepts TCP.
- Other DHT nodes list the sniff at its port, the port its queries leave
  from as they see it.
- Each probe accepts TCP on the same port number as UDP, refuses a torrent it
  does not hold, and serves some of the `-seeds` newest seeded torrents.
- The DHT holds each of those torrents' peers at the probes' addresses only
  at a probe's port, the port it announces. The torrents are
  those probed at least `-min-age` ago, 35 minutes by default, since a probe
  announces its seeds every 30 minutes.

`-addr` stands in for the nodes' addresses, which are otherwise each node's
`ExternalIP`, or else its public `InternalIP`. A check that finds no evidence
either way, such as a torrent nobody announced, prints `skip`.

## Load testing the order streams

`hack/natsload` measures the fetch order stream on the NATS server `-api`
embeds, started by the same broker code with the same streams and consumers.
It publishes a backlog of `-orders` orders over the priority subjects, in the
shares `-weights` gives P0 to P3, then drains a copy of that store for each
case and prints a table per phase. Each step runs in a child process of its
own.

```shell
go run ./hack/natsload
go run ./hack/natsload -orders 200000 -batches 16 -naks 0,20 -profiles tmp/natsload
go run ./hack/natsload -orders 5000000 -drain=false
```

- **Drains.** `-workers` pullers each connect in process on a connection of
  their own, and each fetches up to a batch from the highest priority that
  has orders. A puller acks each order, except that on its first delivery a
  share of the orders, set by `-naks`, gets a nak with `-nak-delay`. The
  matrix crosses `-batches` with `-naks`. MaxAckPending is the pullers'
  in-flight orders, `-workers` times the batch, and, for a case with naks,
  also that plus every order naked over the drain.
- **Columns.** `orders/s` counts first deliveries. A drain ends as stalled
  when nothing is delivered for `-stall`, or not everything by `-limit`.
  Each `%` column is the share of the process's CPU samples during the drain
  whose stacks hold a server function: `checkPending` is the consumer's
  lease timer, `removeMsg` the removal of an acked order, `removeMsgBlock`
  the removal of an emptied block, and `loadMsgs` the load of a block to
  remove from it. `-profiles` keeps each drain's CPU profile for
  `go tool pprof`.
- **Restarts.** The server starts on stores left by a clean stop and by
  `SIGKILL`, holding the whole backlog or only the P3 orders left once P0
  to P2 are taken. `start` is the broker's start with its recovery, and
  `live heap` the heap after it.

## Releases

`CHANGELOG.md` decides the version: a release is the newest entry naming a
version no tag carries, merged to `main`.

### Writing a note

A pull request with a change users see carries its note as a fragment: a new
file in `.changelog/`, named for the change, holding the note under its
section exactly as it would read under `## [Unreleased]`.

```markdown
### Fixed

- A probe no longer records every piece of the torrent as missing.
```

A pull request with no note, such as a test or a CI change, passes CI with a
`missing-fragment` warning. `mikluko/changelog` validates the changelog and
the fragments on every pull request.

### Cutting a release

1. Dispatch `cut.yaml` from `main`. Leave `version` empty to take the version
   the notes call for, or name one.

   The run folds the fragments into `## [X.Y.Z] - YYYY-MM-DD`, dated today,
   and opens the pull request `CHANGELOG.md: X.Y.Z` from `release/X.Y.Z`. Its
   summary links the pull request.

1. Merge the pull request the same day. On a later day, change the entry's
   date to that day first: an entry dated another day holds the release back.

The fold `cut.yaml` runs is also a tool dependency of the module in `tools`,
for preparing a release branch by hand, and for checking the changelog as CI
does:

```shell
go tool -modfile=tools/go.mod changelog release
go tool -modfile=tools/go.mod changelog -base main -warn missing-fragment
```

### What a release runs

The repository lives at `https://sarak.sh/mikluko/sniffarr`, and its
workflows in `.forgejo/workflows` run on Forgejo Actions. On a push to `main`
that changes `CHANGELOG.md`, `release.yaml` runs CI, and when it passes and the newest entry names a
version no tag carries, drafts the Forgejo release from the entry. It then
calls `build.yaml`, which builds in turn the archives and the `.deb` packages,
attaching the archives and their checksums to the draft and uploading the
packages to the Debian registry, then the image
`sarak.sh/mikluko/sniffarr:X.Y.Z`, then the chart
`oci://sarak.sh/mikluko/charts/sniffarr` at `X.Y.Z`. Last it publishes the
draft, which creates the tag `vX.Y.Z` on that commit: the tag is born with the
release, nothing pushes it. A run that failed leaves a draft and no tag; its
rerun replaces the draft, so re-run it. Nothing else sets a version.

On a pull request `build.yaml` builds the same as `0.0.0-pr.N`, beside CI, and
publishes nothing.

### Setting up

The repository holds no secret. The image, the chart and the packages are
pushed with an OIDC token traded for an Authorized Integration of the owner's
of the kind Forgejo Actions (Local), whose source repository is this one and
whose scope is `write:package`, since the automatic token cannot write
packages a user owns; the repository variable `REGISTRY_AUDIENCE` holds that
integration's audience. The release, its draft and its archives are made with
the automatic token, and so are the branch and the pull request `cut.yaml`
opens.
