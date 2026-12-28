# API

Both API groups are [ConnectRPC](https://connectrpc.com) services, defined in
[`proto/sniffarr/v1`](../proto/sniffarr/v1). The server speaks HTTP/1.1 and HTTP/2
without TLS, so Connect, gRPC and gRPC-Web clients all work; `Fetch` streams
both ways and needs HTTP/2 end to end. The services authenticate no caller:
whoever reaches the port can call every RPC, so the network has to keep
others out, as the chart's `api.networkPolicy` does. Every response, an
error and a 404 included, carries the header `Server: sniffarr/<version>`
(`sniffarr/dev` for a build with no version).

| Service                     | RPC             |
| --------------------------- | --------------- |
| `sniffarr.v1.IngestService` | `Sight`         |
| `sniffarr.v1.IngestService` | `Fetch`         |
| `sniffarr.v1.IngestService` | `HashKey`       |
| `sniffarr.v1.IngestService` | `Peers`         |
| `sniffarr.v1.IngestService` | `ProbeTask`     |
| `sniffarr.v1.IngestService` | `ProbeResult`   |
| `sniffarr.v1.IngestService` | `ProbeUpload`   |
| `sniffarr.v1.SearchService` | `Search`        |
| `sniffarr.v1.SearchService` | `Get`           |
| `sniffarr.v1.BrowseService` | `SearchTitles`  |
| `sniffarr.v1.BrowseService` | `Title`         |
| `sniffarr.v1.BrowseService` | `TitleReleases` |
| `sniffarr.v1.BrowseService` | `Torrents`      |
| `sniffarr.v1.BrowseService` | `Card`          |
| `sniffarr.v1.BrowseService` | `Journal`       |
| `sniffarr.v1.BrowseService` | `Stats`         |
| `sniffarr.v1.BrowseService` | `Home`          |
| `sniffarr.v1.BrowseService` | `Top`           |
| `sniffarr.v1.BrowseService` | `Settings`      |
| `sniffarr.v1.BrowseService` | `RefreshPeers`  |
| `sniffarr.v1.BrowseService` | `RequestProbe`  |
| `sniffarr.v1.BrowseService` | `RequestMatch`  |

- `Sight` is client-streaming: it takes sampled and announced infohashes,
  hands them to the queue's intake, and returns how many were new and how
  many known, and, per infohash sent, whether it is a stored torrent.
- `Fetch` is bidirectional: the client grants credit, one unit per task it can
  take, the server answers with a task per unit, and the client returns each
  task's result, metadata or a failure, on the same stream. A task with
  `peers` set asks only for the infohash's peers, which the client counts in
  its sketches for `Peers`, and its result is a `Lookup` with how many it
  found. The tasks come from one queue by priority, so the lookups
  `RefreshPeers` asked for go ahead of every fetch.
- `HashKey` returns the 16-byte SipHash-2-4 key peers are hashed with.
- `Peers` is client-streaming: each message is an infohash, the start of a
  UTC hour and a sketch in the Aggregate Knowledge storage specification
  v1.0.0 (`log2m` 10, `regwidth` 5) of the peers seen sharing it in that
  hour, hashed with the key; the server returns how many sketches it merged
  and how many it dropped for an infohash it has not stored.
- `ProbeTask` leases the next release to probe and the most piece data its
  probe may download, or nothing while there is none, the day's budget is
  spent, or probes are off. Its `prober` is the ID a fetcher picks at start
  and sends with every request, which `Stats` counts probers by.
- `ProbeResult` records a probe's outcome: the file's path, format and
  tracks, or why there are none, and the piece data it downloaded.
- `ProbeUpload` records the piece data a fetcher uploaded to the swarms of
  the releases it probed since its last report.
- `Search` matches every word of the query against names and stored file
  paths, and filters by kind and by the probability of an audio track in one
  language. It has the classifier examine a bounded number of its candidates first, so
  the filters apply to what is known once that is done. Each release carries
  the layer that decided its kind, whether the classifier has examined it, its audio
  entries with their marks, its quality, season and episode, its work as
  `work`, `m348` or `tv1399`, the work's IDs, the probed `tracks` of its
  main video file with the `hdr` and `codec` of its video track, and
  `tmdb`, a `TMDBWork`: what TMDB knows of the
  work its title is matched to, with the title, overview and genres in the
  request's `lang`, `ru` or `en` (`en` when empty), falling back to the other
  language and the title to the original; absent while the title was never
  looked up, with `id` 0 when nothing matched. Given one ID, `Search` returns
  the releases of that work.
- `Get` returns one release by infohash, with `tmdb` in `lang` likewise.
- `BrowseService` reads the store as the web UI shows it and classifies
  nothing first. A work in its answers is a `WorkSummary`: its ID, kind,
  `tmdb`, stored releases, distinct peers over the last 7 days, place in
  the 7-day top of its kind, and `grabs_week`, the grabs Radarr and Sonarr
  reported over the last 7 days. A voice narrows releases by their audio in one
  language: `VOICE_MARKER` to those with a marker of it, `VOICE_LIKELY` to
  those with a marker or a probability of at least 0.5. A release of kind
  adult does not count for its work: it adds to none of its releases, peers,
  audio or tops, and its name and file paths do not find it.

| RPC             | Request                                                                                                                                                                          | Response                                                                                                                                   |
| --------------- | -------------------------------------------------------------------------------------------------------------------------------------------------------------------------------- | ------------------------------------------------------------------------------------------------------------------------------------------ |
| `SearchTitles`  | `query`, `kind` (movie, series or both), `lang`                                                                                                                                  | `works`: those whose titles, or whose releases' names and paths, have every word, and those TMDB finds, with releases first by peers, then the rest by TMDB popularity; `ours`, `tmdb_only` |
| `Title`         | `id`, `lang`                                                                                                                                                                     | `work`; `ranks` over 24 hours, 7 days and 30 days, and `peaks`, the best places since each top's history began; `peers` of its releases over the three; `audio` per configured language: releases marked, their marks, releases likely |
| `TitleReleases` | `id`; `quality`, `source`, `min_size`, `max_size`, `audio_language` and `voice`, `season`, `episode`; `sort` by peers, first sighting or size; `offset`, `limit`                  | `releases` with their peers over 7 days, quality, source, season, episode and audio, adult releases left out; `total`, `matched`, `seasons`                          |
| `Torrents`      | `query`, words or an infohash; `kind` (`KIND_OTHER` takes music, books and software in) or `unknown_kind`; `matched`; `quality`; `audio_language` and `voice`; `source`, `layer`, `min_size`; `sort`; `offset`, `limit`; `lang` | `rows`, each a release with its `work` when matched, adult releases left out; `total`                                                      |
| `Card`          | `infohash`, `lang`                                                                                                                                                               | the release, with `tmdb` the state of its title's match; discovery, every stored file, peers over the day, week and month; its `work` and `rank_in_work`, its place among the work's releases by peers; its `rules`, those that recognised features in the name (kind, year, season, episode, quality) or audio markers in the name or file paths, each with the matched fragment, recomputed when the card is opened; its `journal`, the newest 200 events of the infohash, oldest first, ordered by `at`, then by writing, and `journal_total`, how many it holds in all |
| `Journal`       | `infohash`, the events of one infohash, every infohash's when empty; `kind`, the events of one kind, and `outcome`, of one outcome of that kind; `limit`, the newest events to return, 200 when 0 and at most 1000; `before`, an event's `id`, to return those before it, the next page after it, none when it is not in the journal or not of the infohash                                                                                                     | `entries`, oldest first, ordered by `at`, then by writing, each with its `id`, unique across the journal, `infohash`, `at`, when it happened, for a Radarr or Sonarr event the event's own time, `kind`, `outcome` and `detail`, the event's particulars as the text of a JSON object, its strings not escaped for HTML, or empty; see the kinds and outcomes in `browse.proto`; empty for an infohash never seen; `total`, how many events of the kind and outcome asked for the infohash's journal holds in all, and `older`, how many of them come before the oldest returned, both 0 without an infohash |
| `Top`           | `kind` (movie or series), `window`, `voice` and `voice_language` (the first audio language by default), `offset`, `limit`, `lang`                                                | `entries`: rank, `work`, peers, `prev_rank`, its place in the window of the same length before under the same kind and voice, among every work with a peer then and not only the top's, absent when it had none; `audio`, sources and first sighting of the releases the voice admits, as of `computed_at`; its history in this top: `debut`, its first entry, `on_chart`, its time in the top over every stay, `peak`, its best place, and `reentry`, whether its current stay follows an earlier one; `total`, `computed_at`, `history_since`, when the history began: an entry whose `debut` is that time was in the top already, and its history counts from then |
| `Stats`         | `hours`                                                                                                                                                                          | counts by kind (movie, series, other, unknown; music, books and software are other), layer, source and audio language, rejections by reason, pending, tokens spent today and the day's limit, piece data probes downloaded today, the day's limit on it, and what the fetchers uploaded back today, new torrents per clock hour over the `hours` asked for, the current hour first, `computed_at`; `queue_fetches`, `queue_lookups` and `queue_probes`, read at the request: per kind, `per_minute`, its pace over the last 15 minutes since the API started, and `levels`, the tasks queued at each priority, P0 first, with `eta`, how long until the priority and those ahead are done at that pace, absent while it is 0 and tasks are queued; `probers`, read at the request: the fetchers that asked `ProbeTask` for a task within the last 15 minutes, 0 while probes are off |
| `Home`          |                                                                                                                                                                                  | stored, new in 24 hours and pending, `computed_at`                                                                                         |
| `Settings`      |                                                                                                                                                                                  | the API's audio languages, BCP-47 tags in its order, empty while the audio extension is off, and `probes`, whether the API probes; `features`, one per optional feature, the classifier, probes and audio: whether it is `on`, whether it `works` now, the `setting`, flag or variable, that turns it on, and the `values` it is on with, the audio languages; `journal_retention`, how long the journal keeps an entry, `SNIFFARR_RETENTION_JOURNAL`; the web UI asks it at start, for the data page and for its answer to a probe request |
| `RefreshPeers`  | `releases`: an `infohash`, or a `work` for every release of it but the adult ones                                                                                                                  | `releases` to be looked up: a fetcher looks for their peers on the DHT, and the peers found count from its next send of sketches; the journal of each that neither waits for a lookup nor is being looked up records the request            |
| `RequestProbe`  | `releases`, as for `RefreshPeers`                                                                                                                                                | `releases` to be probed, ahead of searched ones and whatever their last probe, 0 when none has a file a probe reads; see [Probes](probes.md) |
| `RequestMatch`  | `releases`, as for `RefreshPeers`; `lang`                                                                                                                                        | `titles` looked up on TMDB at once, the title keys of movies and series among the releases' that no work is matched to, whatever their last lookup, ahead of the background matcher and within TMDB's rate and the classifier's budget as a search's; `works` the releases belong to once that is done |

`Stats` and `Home` serve the counts the API computed last, at start and then
every `SNIFFARR_STATS_INTERVAL`, as of `computed_at`. The last computation is
kept in the database: at start the API serves it, and `/readyz` answers, until
the first computation of its own replaces it. Only `tokens_used_day`,
`probe_bytes_rx_day`, `probe_bytes_tx_day`, the queue and `probers` are read at the request.
`Stats` gives that interval as `counts_interval`.

A prober is counted for 15 minutes after it last asked `ProbeTask`, which
outlasts a fetcher's 30-second poll while it is idle and its default
10-minute `-probe-timeout` while every probe of it is running. The count
lives in the API's memory: a restarted API starts from 0 and reaches the
true count within those 15 minutes.

The classifier `works` while the tokens spent today are under the day's
limit, or always without one, as with an endpoint other than the default;
its `setting` is `SNIFFARR_CLASSIFY_URL` with such an endpoint, else
`SNIFFARR_CLASSIFY_API_KEY`. Probes work while `probers` is above 0; audio
works whenever it is on. `pending` in `Stats` counts the
releases the background classifier has yet to examine, those that wait while
its budget is spent.

`lang` is `ru` or `en`, `en` when empty: the language of `tmdb` texts, and
of TMDB's search for `SearchTitles`. A work's `id` that is not one fails
with `INVALID_ARGUMENT`, one of no stored work with `NOT_FOUND`;
`RefreshPeers`, `RequestProbe` and `RequestMatch` fail with `NOT_FOUND`
when they name no stored release; `RequestProbe` fails with
`FAILED_PRECONDITION` while probes are off; `RequestMatch` fails with
`RESOURCE_EXHAUSTED` once the
classifier's daily budget is spent, and `UNAVAILABLE` when TMDB fails. An `infohash` that is not 20 bytes fails `Card` with `INVALID_ARGUMENT`,
and `Journal` too unless it is empty, as do a negative `limit`, an unknown
`kind`, and an `outcome` without `kind` or not one of its outcomes;
one of no stored release fails `Card` with `NOT_FOUND`, while `Journal`
answers for any infohash, stored, rejected, dropped or deleted, and never
`NOT_FOUND`: for one never seen, its answer is no events.

## Calling the API from a shell

`hack/rpc` sends one unary request to the API over ConnectRPC and prints the
response as indented protojson. It is a developer tool, not part of the image.

```shell
go run ./hack/rpc [flags] <Service>/<Method> [json|-]
go run ./hack/rpc -l
```

The method is `Service/Method` of `sniffarr.v1` or its full name, such as
`sniffarr.v1.SearchService/Search`; `-l` lists them, and streaming methods are
refused. The request is protojson, from the argument, or from stdin when the
argument is `-` or absent and stdin is not a terminal; empty is the zero
message. `--url` names the API, such as `http://127.0.0.1:8080`. Without it,
`rpc` runs `kubectl port-forward svc/<release>-api` on a free local port, in
the kube context `--context`, the current one when empty, and the namespace
`-n` or `--namespace`, `sniffarr` by default, with `--release` `sniffarr` by
default, and stops it on exit. `-v` prints the method, the URL and the time
taken to stderr; `--timeout`, 30 seconds by default, bounds the call.

```shell
go run ./hack/rpc --context saraksh SearchService/Search '{"query":"House of the Dragon","limit":5}'
go run ./hack/rpc BrowseService/Home
go run ./hack/rpc BrowseService/Journal '{"kind":"probed","outcome":"tracks","limit":20}'
```
