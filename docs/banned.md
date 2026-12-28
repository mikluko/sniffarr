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

## Count

Counting only reads, and neither command needs anything stopped. Both log
counts, never a name or a query.

In the pods of the [Helm chart](helm.md), here installed as `sniffarr`, count
in the database, then in the seed directory of every probe pod:

```shell
kubectl exec sniffarr-api-0 -c api -- /proc/1/exe -count-banned
for pod in $(kubectl get pods -l app.kubernetes.io/instance=sniffarr,app.kubernetes.io/component=probe -o name); do
  kubectl exec "$pod" -c probe -- /proc/1/exe -count-banned -probe-dir /seeds
done
```

`/proc/1/exe` is the binary the container runs: the image has no `sniffarr` on
its `PATH`. Without `probe.enabled` there is no probe pod, and the first
command counts everything. With `single.enabled` one pod holds both; without
probes, leave out `-probe-dir /seeds`:

```shell
kubectl exec deployment/sniffarr -c sniffarr -- /proc/1/exe -count-banned -probe-dir /seeds
```

In the container of the [Compose guide](install/compose.md):

```shell
docker compose exec sniffarr /proc/1/exe -count-banned
```

With a container per component, the database is the `api` service's:

```shell
docker compose exec api /proc/1/exe -count-banned
```

With the [systemd service](install/systemd.md), or a service per component:

```shell
sudo SNIFFARR_DB=/var/lib/sniffarr/sniffarr.db sniffarr -count-banned
```

With Compose or systemd, add the `-probe-dir` the process runs with, if it has
one, to count in its seed directory too.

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
- Stop the API for the run, if you can. The removal works beside a running one
  too, whose searches keep answering, but its writes
  [wait](#what-a-removal-does-to-a-running-sniffarr) for seconds at a time, and
  twice for much longer: while the full-text index is optimized, and while the
  database is rewritten. On a large database, of some gigabytes, that is
  minutes, and writes fail meanwhile.
- The command first waits for the readers of the database, for up to 15
  minutes, and then reads every stored name, which takes minutes for a million
  releases. Run it where the session stays open that long.

In the pods of the Helm chart, beside the running API, the database first, then
the seed directory of every probe pod:

```shell
kubectl exec sniffarr-api-0 -c api -- /proc/1/exe -remove-banned
for pod in $(kubectl get pods -l app.kubernetes.io/instance=sniffarr,app.kubernetes.io/component=probe -o name); do
  kubectl exec "$pod" -c probe -- /proc/1/exe -remove-banned -probe-dir /seeds
done
```

Elsewhere, give `-remove-banned` in place of `-count-banned` in the command
above. It deletes for good:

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

## Check the removal

The command logs counts, and never a name or a query:

| Line                                          | Says                                                                  |
| --------------------------------------------- | --------------------------------------------------------------------- |
| `emptying the -wal of the database; …`        | it waits for readers, for no longer than `up_to`, in nanoseconds      |
| `free room needed to clear the deleted names` | `need_bytes` and `free_bytes` by file system; clearing asks again     |
| `reading every stored name, …`                | it looks for what is banned, which takes minutes                      |
| `to be removed from the database, …`          | what it is about to delete, unless the rule no longer matches it then |
| `removed from the database`                   | what it deleted, also when an error stopped it partway                |
| `tombstones left in the full-text index`      | `tombstones`, the pages of the index that still mark deleted releases |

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
no list of what the last one found, some of which may be banned no longer.

`the -wal still holds old pages` means readers of the database kept the `-wal`
for 15 minutes: after `nothing deleted` nothing was, and else the `-wal` has
deleted names in it. Run `-remove-banned` again. If the error comes back, stop
the reader first: Litestream keeps the `-wal` for as long as it replicates, and
reads that [overlap without end](#what-a-removal-does-to-a-running-sniffarr) can
keep it too.

`too little free room left` can come of a reader too, one that began after the
command did: the `-wal` grows for as long as it reads. The command stops before
the `-wal` fills the disk, and running it again once the reader has stopped
finishes the removal. If something else filled the disk, make room first.

## Free room it needs

`-remove-banned` empties the `-wal`, measures the database and logs what it
needs before it deletes anything. It is about:

- beside the database: the database's size and the size of its full-text index
- in SQLite's temporary directory: the database's size

Where both directories are on one file system, that file system needs the sum.

SQLite's temporary directory is the first of `$SQLITE_TMPDIR`, `$TMPDIR`,
`/var/tmp`, `/usr/tmp` and `/tmp` that is a directory the process can write,
and else its working directory. In the Helm chart it is `/tmp`, an `emptyDir`
on the pod's node. In the container of the Compose guide it is the working
directory, in the container's own layer.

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

The last two take minutes on a large database, and writes fail meanwhile.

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
