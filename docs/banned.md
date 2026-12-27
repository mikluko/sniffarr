# Count and remove banned torrents

sniffarr rejects a torrent whose name or a file path advertises child sexual
abuse material, as [banned](components.md#banned-torrents). This guide counts
what a database and a seed directory still hold of such torrents, stored
before the rule or before a change of it, and deletes it.

## What an upgrade leaves

The rule deletes nothing that is already stored:

- A stored release stays searchable, and one that is not classified yet can
  still be sent to the classifier. It is not handed to a prober.
- A seed is not opened again, so nothing of it is uploaded. Its info and data
  stay in the seed directory; a restart deletes them once the seed is past
  its ratio, `-seed-max-age` or `-seed-max-size`.
- A stored release or a seed with too much text to be judged, `toolong`, is
  treated the same, but its name and file paths do not make it banned: they
  are neither counted nor removed below.

## Count

Counting only reads, and neither command needs anything stopped. Both log
counts, never a name.

In the pods of the [Helm chart](helm.md), here installed as `sniffarr`, count
in the database, then in the seed directory of each probe pod:

```shell
kubectl exec sniffarr-api-0 -c api -- /proc/1/exe -count-banned
kubectl exec sniffarr-probe-0 -c probe -- /proc/1/exe -count-banned -probe-dir /seeds
```

`/proc/1/exe` is the binary the container runs: the image has no `sniffarr` on
its `PATH`. With `single.enabled` one pod holds both; without probes, leave out
`-probe-dir /seeds`:

```shell
kubectl exec deployment/sniffarr -c sniffarr -- /proc/1/exe -count-banned -probe-dir /seeds
```

In the container of the [Compose guide](install/compose.md):

```shell
docker compose exec sniffarr /proc/1/exe -count-banned
```

With the [systemd service](install/systemd.md):

```shell
sudo SNIFFARR_DB=/var/lib/sniffarr/sniffarr.db sniffarr -count-banned
```

In these two, add the `-probe-dir` the process runs with, if it has one, to
count in its seed directory too.

The line `banned in the database` counts:

| Count        | Of                                                                               |
| ------------ | -------------------------------------------------------------------------------- |
| `torrents`   | infohashes with a banned name, or stored and refused by this version of the rule |
| `releases`   | their stored releases                                                            |
| `listings`   | their Torznab listings                                                           |
| `events`     | their Radarr and Sonarr events, and those with a banned title and no infohash    |
| `journal`    | their journal entries                                                            |
| `probed`     | those a prober was given                                                         |
| `downloaded` | those a prober downloaded pieces of, and so seeded                               |

`probed` and `downloaded` go by the journal, kept for
`SNIFFARR_RETENTION_JOURNAL`, and by the last probe of each stored release.

The line `banned in the seed directory` counts the `torrents` whose info is
kept there.

## Remove

Removal starts at once, asks nothing and cannot be undone. Note `probed` and
`downloaded` first: the journal that tells them goes too.

```shell
kubectl exec sniffarr-api-0 -c api -- /proc/1/exe -remove-banned
kubectl exec sniffarr-probe-0 -c probe -- /proc/1/exe -remove-banned -probe-dir /seeds
```

Elsewhere, give `-remove-banned` in place of `-count-banned` in the command
above. It deletes for good:

- from the database, each release counted, with its files, its tracks and the
  outcome of its probe; the listings, the Radarr and Sonarr events and the
  whole journal of its infohash; and the TMDB match of its title when no other
  release has that title
- from the seed directory, the info and the data of each torrent counted

The database keeps the infohashes, without a name, and this version of the
rule fetches none of them again. A run on a seed directory alone keeps none.

It logs what it is about to delete, then what it deleted, also when an error
stops it partway; run it again to delete the rest. Given both a database and a
seed directory, it deletes from the database first, and from the seed
directory only when that succeeded.

Copies of the deleted names remain in backups of the database, a Litestream
replica among them, and in the database file itself until SQLite reuses the
space or a `VACUUM` rewrites the file.

Count again to check: every count is `0`.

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
