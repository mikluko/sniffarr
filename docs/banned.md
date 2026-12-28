# Count and remove banned torrents

sniffarr rejects a torrent whose name or a file path advertises child sexual
abuse material, as [banned](components.md#banned-torrents). This guide counts
what a database and a seed directory still hold of such torrents, stored
before the rule or before a change of it, and of the searches and titles the
rule matches, deletes it, and clears what it deleted from the database file.

## What an upgrade leaves

The rule deletes nothing that is already stored:

- A stored release stays searchable, and one that is not classified yet can
  still be sent to the classifier. It is not handed to a prober.
- A banned seed is not opened again, so nothing of it is uploaded. Its info and
  data stay in the seed directory until the seed is past its ratio,
  `-seed-max-age` or `-seed-max-size`, when a restart or the running fetcher
  deletes them.
- A stored release or a seed with too much text to be judged, `toolong`, is
  treated the same, but its name and file paths do not make it banned: they
  are neither counted nor removed below.
- A search query the rule matches stays where it was recorded: with a TMDB
  search, and in the journal of each release the search returned.

## Run it where a cut connection ends nothing

On a large database a count or a removal can take [over an
hour](#how-long-it-takes), and the output of a `kubectl exec` or a `docker
compose exec` is lost with its connection. Run the command on the database as a
[Job in the cluster](#as-a-job-in-the-cluster), or in [a detached container in
Compose](#detached-in-compose). Neither needs a running sniffarr.

| Run       | What it does to the database     | The API during it                                                    |
| --------- | -------------------------------- | -------------------------------------------------------------------- |
| A count   | Reads it.                        | May stay up. Do not count while it [catches up](#how-long-it-takes). |
| A removal | Deletes, then rewrites the file. | Stop it if you can. The removal works beside a running one too.      |

### As a Job in the cluster

The Job runs the image of the [Helm chart](helm.md), here installed as
`sniffarr`, on the claim of the API's volume.

1. Name the node of the API's pod. The volume is `ReadWriteOnce`, so beside a
   running API the Job has to run there:

   ```shell
   NODE=$(kubectl get pod sniffarr-api-0 -o jsonpath='{.spec.nodeName}')
   ```

   Where the API is already stopped, there is no pod to ask: set `NODE=`, and
   the scheduler picks a node.

1. Optional: stop the API, for a removal. If a tool such as Flux or Argo CD
   reconciles the release, suspend it first, or it can start the API again.

   ```shell
   kubectl scale statefulset sniffarr-api --replicas=0
   kubectl wait --for=delete pod/sniffarr-api-0 --timeout=5m
   ```

1. Create the Job. `<version>` is the release that runs, and `args` is
   `["-count-banned"]` or `["-remove-banned"]`:

   ```shell
   kubectl create -f - <<EOF
   apiVersion: batch/v1
   kind: Job
   metadata:
     name: sniffarr-banned
   spec:
     backoffLimit: 0
     template:
       metadata:
         annotations:
           # Where Karpenter runs, it leaves the node alone meanwhile.
           karpenter.sh/do-not-disrupt: "true"
       spec:
         restartPolicy: Never
         nodeName: "$NODE"
         securityContext:
           runAsNonRoot: true
           runAsUser: 65532
           runAsGroup: 65532
           fsGroup: 65532
           fsGroupChangePolicy: OnRootMismatch
           seccompProfile:
             type: RuntimeDefault
         containers:
           - name: banned
             image: sarak.sh/mikluko/sniffarr:<version>
             args: ["-count-banned"]
             env:
               - name: SNIFFARR_DB
                 value: /data/sniffarr.db
             securityContext:
               allowPrivilegeEscalation: false
               readOnlyRootFilesystem: true
               capabilities:
                 drop: [ALL]
             volumeMounts:
               - name: data
                 mountPath: /data
               - name: tmp
                 mountPath: /tmp
         volumes:
           - name: data
             persistentVolumeClaim:
               claimName: data-sniffarr-api-0
           # VACUUM writes a copy of the database here.
           - name: tmp
             emptyDir: {}
   EOF
   ```

1. Follow its log. Run this again if the connection drops, or if the pod has
   not started yet; the Job goes on either way.

   ```shell
   kubectl logs --follow job/sniffarr-banned
   ```

1. When the log has ended, check that the Job's completions are `1/1`:

   ```shell
   kubectl get job sniffarr-banned
   ```

   Where they are not, the end of the log and `kubectl describe job
   sniffarr-banned` say why.

1. Delete the Job, which deletes its log too:

   ```shell
   kubectl delete job sniffarr-banned
   ```

1. If you stopped the API, start it:

   ```shell
   kubectl scale statefulset sniffarr-api --replicas=1
   ```

Other installs of the chart differ:

- The claim is `api.persistence.existingClaim` where that is set, and
  `sniffarr-api` where an earlier chart made it.
- With `single.enabled` the claim is `sniffarr-api`, the workload to scale is
  `deployment/sniffarr`, and its pods are those of
  `-l app.kubernetes.io/instance=sniffarr`. In step 1, name the node with:

  ```shell
  NODE=$(kubectl get pod -l app.kubernetes.io/instance=sniffarr --field-selector=status.phase=Running -o jsonpath='{.items[*].spec.nodeName}')
  ```
- With `api.persistence.type` `hostPath`, mount that path as a `hostPath`
  volume, and name the node that holds it in `NODE`, the API stopped or not.
- With `api.persistence.type` `emptyDir`, no Job reaches the database, and
  stopping the API deletes it. Use `kubectl exec`.

### Detached in Compose

In the directory of the [Compose guide](install/compose.md)'s `compose.yaml`,
run the command in a container of its own. `<version>` is the release that
runs:

```shell
export SNIFFARR_VERSION=<version>
docker compose run --detach --name sniffarr-banned sniffarr -count-banned
docker logs --follow sniffarr-banned
```

The container has the service's environment and volumes, and none of the
running container's other files. It publishes no port. With a container per
component, the service is `api`, not `sniffarr`. Run `docker logs` again if the
connection drops. When the log has ended, `docker wait` prints the exit status,
`0` for success:

```shell
docker wait sniffarr-banned
docker rm sniffarr-banned
```

To stop the API for a removal, run `docker compose stop sniffarr` after the
`export` and before `docker compose run`, and `docker compose start sniffarr`
when the removal has ended, again with `api` for a container per component.
Both need `SNIFFARR_VERSION` exported, in a new session too.

## Count

Counting only reads, and needs nothing stopped. It logs counts, never a name or
a query. A count keeps the `-wal` while it reads, so do not count while the API
catches up after it was away: see [how long it takes](#how-long-it-takes).

In the cluster, count the database with the [Job](#as-a-job-in-the-cluster),
then the seed directory of every probe pod:

```shell
for pod in $(kubectl get pods -l app.kubernetes.io/instance=sniffarr,app.kubernetes.io/component=probe -o name); do
  kubectl exec "$pod" -c probe -- /proc/1/exe -count-banned -probe-dir /seeds
done
```

`/proc/1/exe` is the binary the container runs: the image has no `sniffarr` on
its `PATH`. Without `probe.enabled` there is no probe pod, and the Job counts
everything.

With `single.enabled` and probes, one pod holds both. Where the seeds are on a
claim, `sniffarr-seeds` for `probe.persistence.type` `pvc`, or on a
`hostPath`, mount that volume in the Job at `/seeds` and add
`"-probe-dir=/seeds"` to `args`.

An `emptyDir` of seeds is reached only from inside the pod, and goes when the
pod stops. No Job and no detached run gets to it: the only way is `kubectl
exec`, whose output is lost with its connection. The command does the database's
part over again, which takes [as long as a run on the
database](#how-long-it-takes), and with `-remove-banned` rewrites the database
again:

```shell
kubectl exec deployment/sniffarr -c sniffarr -- /proc/1/exe -count-banned -probe-dir /seeds
```

In Compose, count in [a detached container](#detached-in-compose).

With the [systemd service](install/systemd.md), or a service per component:

```shell
sudo SNIFFARR_DB=/var/lib/sniffarr/sniffarr.db sniffarr -count-banned
```

That command lives as long as your session: over SSH, run it in `tmux` or
`screen`. With Compose or systemd, add the `-probe-dir` the process runs with,
if it has one, to count in its seed directory too.

The line `banned in the database` counts:

| Count        | Of                                                                               |
| ------------ | -------------------------------------------------------------------------------- |
| `torrents`   | infohashes with a banned name, or stored and refused by this version of the rule |
| `releases`   | their stored releases                                                            |
| `listings`   | their Torznab listings                                                           |
| `events`     | their Radarr and Sonarr events, and those with a banned title and no infohash    |
| `journal`    | their journal entries, and those of other releases with a banned search query    |
| `searches`   | recorded TMDB searches with a banned query                                       |
| `matches`    | TMDB matches of a banned title that no release has                               |
| `probed`     | those a prober was given                                                         |
| `downloaded` | those a prober downloaded pieces of, and so seeded                               |

`probed` and `downloaded` go by the journal, kept for
`SNIFFARR_RETENTION_JOURNAL`, and by the last probe of each stored release.

The line `banned in the seed directory` counts the `torrents` whose info is
kept there.

## Remove

Removal starts at once, asks nothing and cannot be undone. Note `probed` and
`downloaded` first: the journal that tells them goes too.

The rule also matches some ordinary names, and removal cannot tell them apart:
such a release goes with its journal, listings, probe results and seed. A
corrected rule lets the torrent be fetched again, and brings none of those
back.

Before you begin:

- Have [free room](#free-room-it-needs) for a second and a third copy of the
  database. Without it `-remove-banned` deletes nothing.
- Stop Litestream (`api.litestream.enabled`), if it replicates the database.
  While it or another reader holds the `-wal`, `-remove-banned` deletes nothing.
  Stopping the API's pod stops it too.
- Stop the API for the run, if you can. The removal works beside a running one
  too, whose searches keep answering, but its writes
  [wait](#what-a-removal-does-to-a-running-sniffarr) for seconds at a time, and
  twice for much longer: while the full-text index is optimized, and while the
  database is rewritten. On a large database that is
  [many minutes](#how-long-it-takes), and writes fail meanwhile.
- Run it [where a cut connection ends
  nothing](#run-it-where-a-cut-connection-ends-nothing). The command first waits
  for the readers of the database, for up to 15 minutes, and then reads every
  stored name.

In the cluster, remove from the database with the
[Job](#as-a-job-in-the-cluster), then, when it has succeeded, from the seed
directory of every probe pod:

```shell
for pod in $(kubectl get pods -l app.kubernetes.io/instance=sniffarr,app.kubernetes.io/component=probe -o name); do
  kubectl exec "$pod" -c probe -- /proc/1/exe -remove-banned -probe-dir /seeds
done
```

With `single.enabled`, remove from the seed directory the way [Count](#count)
counts it, with `-remove-banned` in place of `-count-banned`.

Elsewhere, give `-remove-banned` in place of `-count-banned` in the commands of
[Count](#count) and [Detached in Compose](#detached-in-compose).
`-remove-banned` deletes for good:

- from the database, for each infohash counted in `torrents`, whether or not a
  release of it is stored: its listings, its Radarr and Sonarr events and its
  whole journal
- from the database, each stored release counted, with its files, its tracks
  and the outcome of its probe, and the TMDB match of its title when no other
  release has that title
- from the database, each event with a banned title and no infohash
- from the database, each recorded TMDB search with a banned query, each
  journal entry with such a search query, whatever its release, and each TMDB
  match of a banned title that no release has
- from the seed directory, the info and the data of each torrent counted

The database keeps the infohashes, without a name, and this version of the
rule fetches none of them again. A run on a seed directory alone keeps none. It
keeps too the works TMDB answered a deleted search with, whose titles are
TMDB's.

After deleting from a database, `-remove-banned` clears the deleted names and
queries from its files. They are otherwise left in pages SQLite has freed, and
in the full-text index of releases, which keeps a deleted release's words. It
optimizes the index, rewrites the file with `VACUUM` and empties the `-wal`.

Backups of the database, a Litestream replica among them, still hold the
deleted names and queries.

## Tell slow from stuck

A count and a removal log every 30 seconds while they read the database, and a
removal while it deletes, in counts only:

| Line                                             | Says                                                               |
| ------------------------------------------------ | ------------------------------------------------------------------ |
| `counting the stored names, …`                   | it counts what there is to read                                    |
| `reading the stored names`                       | `read` of `of` names, and `torrents`, the banned ones found so far |
| `counting what is stored of the banned torrents` | every name is read; `counted` of `torrents` are done               |
| `read the stored names`                          | logged once, when the reading has ended                            |
| `deleting what is banned`                        | `done` of `of` deletions: one a torrent, one a row apart from them |

A name here is one stored row: a release with its files, a journal entry, a
listing, an event, a recorded search or a match. `of` is what was stored when
the reading began, so beside a running API `read` can pass it, and rows deleted
meanwhile, as by retention, can leave it short of `of` when the reading has
ended. A `read` or a `done` that stays the same from line to line is a command
that stands still.

A removal logs each later stage as it begins. The optimize of the full-text
index and `VACUUM` report nothing from inside: between such a line and the next,
the log cannot tell slow from stuck.

## Check the removal

The command logs counts, and never a name or a query:

| Line                                            | Says                                                                  |
| ----------------------------------------------- | --------------------------------------------------------------------- |
| `emptying the -wal of the database; …`          | it waits for readers, for no longer than `up_to`, in nanoseconds      |
| `free room needed to clear the deleted names`   | `need_bytes` and `free_bytes` by file system; clearing asks again     |
| `reading every stored name, …`                  | it looks for what is banned                                           |
| `to be removed from the database, …`            | what it is about to delete, unless the rule no longer matches it then |
| `deleting from the database`                    | it began to delete                                                    |
| `removed from the database`                     | what it deleted, also when an error stopped it partway                |
| `optimizing the full-text index of releases; …` | it began, and logs nothing until it ends                              |
| `rewriting the database with VACUUM; …`         | it began, and logs nothing until it ends                              |
| `emptying the -wal of the database`             | it began, before the rewrite or after it                              |
| `tombstones left in the full-text index`        | `tombstones`, the pages of the index that still mark deleted releases |

The removal is done when the command succeeds: every name it deleted is then
cleared, and `-count-banned` counts `0` everywhere. `tombstones` above `0` means
sniffarr deleted releases while it ran, as by retention. sniffarr records the
queries it is asked whatever the rule says, so `searches` and `journal` count
above `0` again once such a query is asked.

On any error, or if the command was cut short, run it again: it deletes what is
left, and clears the database also when nothing is left to delete. Given both a
database and a seed directory, it deletes from the seed directory only when the
database's part succeeded.

The next run reads every name again and rewrites the database again. It keeps
no list of what the last one found, some of which may be banned no longer. It
also asks for its [free room](#free-room-it-needs) anew, of the database as it
is then, and may ask for more than the first run did: it then refuses before it
deletes anything, and says the bytes needed.

`the -wal still holds old pages` means readers of the database, or rarely a
writer that did not pause, kept the `-wal` for all the time the command waited:

- Beside `nothing deleted`, about 15 minutes, and nothing was deleted.
- Beside `not enough free room`, about 15 minutes if the full-text index was not
  optimized yet, and about a minute and a half if it was. `VACUUM` did not run,
  and the database and the `-wal` have deleted names in them.
- Else about 15 minutes, after `VACUUM`. The `-wal` has deleted names in it.

Run `-remove-banned` again. If the error comes back, stop the reader first:
Litestream keeps the `-wal` for as long as it replicates, and reads that
[overlap without end](#what-a-removal-does-to-a-running-sniffarr) can keep it
too.

`too little free room left` can come of a reader too, one that began after the
command did: the `-wal` grows for as long as it reads. The command stops before
the `-wal` fills the disk, and running it again once the reader has stopped
finishes the removal, given the free room that run asks for. If something else
filled the disk, make room first.

## How long it takes

Measured on a database of 12.8 GB with over a million stored releases, on a
Hetzner volume:

| Run                                          | The API  | Took       |
| -------------------------------------------- | -------- | ---------- |
| A count, right after the start               | Stopped. | 50 minutes |
| A count, after everything had been read once | Running. | 18 minutes |
| A removal                                    | Stopped. | 68 minutes |

Why the two counts differ was not measured. Of the removal's 68 minutes, 3 went
to emptying the `-wal`, 39 to reading the names, 2 to deleting, and 25 to
clearing the index and the file. It asked for 14.6 GB of free room beside the
database and 13.5 GB in `/tmp`.

A count keeps the `-wal` while it reads. Beside the API at its usual load the
log grew to about 1.1 GB. In the minutes after the API had been away for two
hours, while queued sightings were stored, it grew to 5.7 GB in four minutes,
and the count was stopped.

## Free room it needs

`-remove-banned` empties the `-wal`, measures the database and logs what it
needs before it deletes anything. It is about:

- beside the database: the database's size and the size of its full-text index
- in SQLite's temporary directory: the database's size

Where both directories are on one file system, that file system needs the sum.

That has a tenth to spare, for what the deletion adds to the database. Before
it clears, the command measures again and asks for the same with a hundredth to
spare instead.

A reader or writer that holds the `-wal` once the full-text index is optimized
keeps there what the optimize wrote. The command then asks once more, for the
database's size in both places with a hundredth to spare, and 32 KiB more beside
the database for the index of the `-wal`. It stops before `VACUUM` if that is
not free.

SQLite's temporary directory is the first of `$SQLITE_TMPDIR`, `$TMPDIR`,
`/var/tmp`, `/usr/tmp` and `/tmp` that is a directory the process can write,
and else its working directory. In the Helm chart, and in the Job above, it is
`/tmp`, an `emptyDir` on the pod's node. In a container of the Compose guide it
is the working directory, in the container's own layer.

## What a removal does to a running sniffarr

Writes wait. The result of a fetch or a probe fails after 5 seconds, any other
write after 10:

- While the `-wal` is emptied, before the deletion and around the rewrite, for
  up to about 4 seconds at a time, with at least twice that between. That has to
  outlast the reads that are running and those that begin meanwhile. Beside
  reads that overlap without end it takes more tries the longer they are, and
  from about 2.5 seconds each it may never succeed.
- While names are deleted, for about a second at a time.
- While the full-text index is optimized, for all of it.
- While `VACUUM` rewrites the database, for all of it.

The last two take many minutes on a large database, and writes fail meanwhile.

What the sniffers and fetchers send is kept or done again:

- Sightings are still taken in, and wait in the API's stream, for up to 24
  hours, until they can be stored.
- Peer sketches and upload reports that fail are sent again.
- A fetch or a probe whose result cannot be stored is handed out again, and
  done again. A fetcher's stream ends with the first such fetch, and the other
  orders it held are handed out again too.

A request that writes, from the web UI or from Radarr or Sonarr, can fail.

## Roll back to 0.48.1

0.48.1 does not have the rule. It starts on the same database and ignores the
refusals:

- It fetches a refused infohash again when it next sees it, and stores what
  its other rules accept.
- With probes on, it may probe and seed banned releases that are still stored.
- It does not seed what this version refused to seed. It forgets that seed,
  whose info and data stay in the seed directory.

A torrent rejected as `toolong` stays rejected in 0.48.1 too.

After the next upgrade the refusals hold again, and `-count-banned` finds what
0.48.1 stored in between.
