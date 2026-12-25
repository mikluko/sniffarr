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
docker run -e SNIFFARR_DB=/data/sniffarr.db sarak.sh/mikluko/sniffarr:$(cat VERSION) -api -ui
```

The flake fixes the Go modules by `vendorHash`; a change to `go.sum` needs it
updated, to the hash `nix build` reports as `got:`.

## Version

A binary knows its version, its commit (7 characters) and its build time
(UTC) from three variables of `sarak.sh/mikluko/libarr/version`, set at link
time with `-ldflags -X`. The flake sets them for every build: the version from
the file `VERSION`, the commit and the commit's time from the flake's source.
`VERSION` names the latest release; a release commit rewrites it. A plain
`go build` reads version `dev`, and takes the commit and the time from the VCS
stamp it leaves in a checkout, when there is one.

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
It publishes `-orders` orders over the priority subjects, in the shares
`-weights` gives P0 to P3, then drains a copy of that store for each case
and prints a table per phase. The real broker keeps the newest 500,000
orders on each priority and discards older ones beyond that bound. Each step
runs in a child process of its own.

```shell
go run ./hack/natsload
go run ./hack/natsload -orders 200000 -batches 16 -naks 0,20 -profiles tmp/natsload
go run ./hack/natsload -orders 5000000 -drain=false
```

With the default weights, these commands retain about 700,000, all 200,000
and about 1,250,000 orders respectively. The fill report gives both the
published and retained totals, and calculates its rate from the published
total.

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
  `SIGKILL`, holding the retained backlog or only the P3 orders left once
  P0 to P2 are taken. `start` is the broker's start with its recovery, and
  `live heap` the heap after it.

## Releases

The fragments in `.changelog/` decide the version, and a release is cut from
`main` by one dispatch of `release.yaml`.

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

Dispatch `release.yaml` from `main`. It folds the fragments into
`## [X.Y.Z] - YYYY-MM-DD`, dated today, at the version the notes call for,
writes `X.Y.Z` to `VERSION`, and pushes that commit, `release: X.Y.Z`, to
`main`. A push refused because `main` moved meanwhile publishes nothing;
dispatch again.

With `prerelease` ticked it cuts the next `X.Y.Z-pre.N` of the version the
notes call for from `main` as it stands, and commits nothing: `VERSION` is
overwritten in the checkout only.

The fold is also a tool dependency of the module in `tools`, for checking the
changelog as CI does:

```shell
go tool -modfile=tools/go.mod changelog -base main -warn missing-fragment
```

### What a release runs

The repository lives at `https://sarak.sh/mikluko/sniffarr`, and its
workflows in `.forgejo/workflows` run on Forgejo Actions. After the fold
`release.yaml` runs CI on the commit it releases, then builds the archives,
the `.deb` packages, the image and the chart. It pushes the image
`sarak.sh/mikluko/sniffarr:X.Y.Z` and the chart
`oci://sarak.sh/mikluko/charts/sniffarr` at `X.Y.Z`, uploads the packages to
the Debian registry, and attaches the archives and their checksums to a draft
release. Last it publishes the draft, which creates the tag `vX.Y.Z` on that
commit: the tag is born with the release, nothing pushes it.

A run that fails after pushing the release commit leaves a dated entry no tag
names; dispatching again releases that commit without folding.

### Setting up

The repository holds no secret. The image, the chart and the packages are
pushed with an OIDC token traded for an Authorized Integration of the owner's
of the kind Forgejo Actions (Local), whose source repository is this one and
whose scope is `write:package`, since the automatic token cannot write
packages a user owns; the repository variable `REGISTRY_AUDIENCE` holds that
integration's audience. The release commit, the release and its archives are
made with the automatic token.
