### Added

- The metric `sniffarr.dht.sample_queries` counts the `sample_infohashes` queries the sniff sends, by `sniffarr.dht.outcome`: `answered`, `timeout` or `error`.
- The classifier reads the name of a torrent of unknown kind with Jev in two steps, the prefix to drop and then the title and kind, and a release's card shows the prefix and title it read among the rule hits as `jev.prefix` and `jev.title`.
- The metric `sniffarr.typesafe.requests` counts the requests to the classifier endpoint, retries included, by `sniffarr.typesafe.status`.
- The `-pprof` flag serves the Go runtime's profiles on the address it names, under `/debug/pprof/`.
- `SNIFFARR_UI_LANGUAGES` lists the web UI's languages, `en` and `ru`, in the order of the language switch; a page is in the language picked on it, else the signed-in person's, else the browser's, else the first listed, and an empty value stops `-ui` from starting.
- With `SNIFFARR_NATS_URL`, the NATS server `-api` embeds connects to that upstream server as a leaf node, with `SNIFFARR_NATS_PASSWORD` or the `.creds` file `SNIFFARR_NATS_CREDS`, its streams kept in its own JetStream domain, `sniffarr`.
- The API polls the Torznab sources `SNIFFARR_SOURCES` names, in order, each with `SNIFFARR_SOURCE_<NAME>_URL`, an API key or a bearer token file, and a mode, `passive` or `active`, for their latest listings every `SNIFFARR_SOURCES_INTERVAL`, 15 minutes by default, and records each listing.
- The infohash of a Torznab source's listing the store lacks is queued at P2 under the discovery `torznab`, which the torrent's card shows as Torznab, and the source's first listing of it is journaled as `listed`.
- The metrics `sniffarr.source.requests` and `sniffarr.source.listings` count the requests to each Torznab source by `sniffarr.source.result` and its listings by `sniffarr.source.outcome`.
- The chart's `api.serviceAccountTokens` projects service account tokens with the audiences it names into the api pod, each at `/var/run/secrets/tokens/<name>`.
- The `-seed-idle` flag, 15 minutes by default and rendered from the chart's `probe.idle`, caps how long a probed torrent no connected peer needs is seeded without uploading.
- A release's card shows the dynamic range and the codec family of the video track a probe read, which `Release.hdr` and `Release.codec` carry, and stored releases get them at the first start.

### Changed

- **Breaking:** the web UI is in English alone, with no language switch, unless `SNIFFARR_UI_LANGUAGES` lists more languages; `en,ru` restores both.
- **Breaking:** `SNIFFARR_NATS_PASSWORD` is the password of the leaf node's user at `SNIFFARR_NATS_URL`, refused without it.
- `IngestService.Sight` publishes the sightings to the API's sightings stream, from which the API queues them in batches, announced ones first, and `SightResponse.known` counts the repeats the stream drops within 5 minutes, not the queued infohashes.
- **Breaking:** `IngestService.Sight` refuses `SOURCE_ARR`.
- `sniffarr.classify.tokens` counts the tokens by `sniffarr.classify.direction`, `input` or `output`.
- Requests to the classifier endpoint are paced at 10 a second.
- The start of `-api` allows up to 5 minutes for the NATS server to recover its store, on top of the 15 seconds the start of every process has.
- Fetches and peer lookups are orders on the NATS stream `FETCH_ORDERS`, which the API hands out through `IngestService.Fetch`, in place of the SQLite queue, whose fetches and lookups move into the stream at the first start.
- A timed-out fetch is retried by a message scheduled on `sniffarr.orders.fetch.retry.<infohash>`.
- An announce of an infohash whose sample waits orders its fetch again at the announce's priority, journaled as `sighted/queued`.
- `RefreshPeers` journals every request for a peer lookup.
- The metric `sniffarr.queue.depth` counts orders by `sniffarr.task.kind` and `sniffarr.priority`, and `sniffarr.queue.lease_expiries` counts by `sniffarr.task.kind`.
- Probes are orders on the NATS stream `PROBE_ORDERS`, which the API hands out through `IngestService.ProbeTask`, in place of the SQLite queue, whose probes move into the stream at the first start.
- A failed probe that a request or a search ordered is retried by a message scheduled on `sniffarr.orders.probe.retry.<infohash>`.
- `RequestProbe` journals every request, and orders the probe of a release without peers at once.
- A Torznab search orders no probe of a release without peers.
- The projection of the current hour, day and week on the data page weighs the period's pace so far against the count over the same length of time ending now, the period's weight rising from none at its start to three quarters halfway and all at its end, from the period's first moment.
- A probed torrent no connected peer needs at the first check after the probe is removed, counted in `sniffarr.seed.removals` as `useless`, and one no peer has needed and that has uploaded nothing for `-seed-idle` is removed as `idle`.
- The quality of a probed release is its video track's by the frame's width, `2160p` from 3200 pixels, `1080p` from 1800, `720p` from 1200 and `sd` below, over the one its name gives, and stored releases get theirs at the first start.

### Fixed

- On a phone, a torrent's meta line in the list leaves out the fields it has no value for and shows a voice-over only with a marker or a probability of at least 0.5.
- On a phone, the copy button of a torrent's infohash stays beside the hash instead of dropping under it.
- A name with a year and a resolution but no source or encoding tag, `Movie.2026.720p`, is no longer taken for a movie by the rules; `WEB-DLRip` counts as a source tag.
- The rules read a release's video source from its name, `UHD.Bluray.REMUX` as remux and `WEB-DLRip` as web, so the card and the source filters no longer show none for it, and stored releases get theirs at the first start.
- A work's TMDB vote count agrees with its number in the web UI, as in "3 192 голоса" and "1 vote".
- A seeded torrent past its ratio, `-seed-max-age` or `-seed-max-size` at the start is deleted without being opened in the torrent client.

### Removed

- **Breaking:** the NATS server's listener for workers, with `SNIFFARR_NATS_ADDR`, the user `worker`, and the chart's `api.nats.enabled` and port `nats`.
- **Breaking:** the eviction of waiting fetches by age and by size, with `SNIFFARR_QUEUE_MAX_AGE`, `SNIFFARR_QUEUE_MAX_SIZE` and the `age` and `size` evictions of `sniffarr.queue.evictions`.
- `SNIFFARR_PROBE_BATCH`, with the batching of probe tasks asked for at once.
