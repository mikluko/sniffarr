### Changed

- A probe keeps the data of a single-file v2 or hybrid torrent at `<name>`, not `<name>/<name>`, and drops the seeds an earlier version stored the old way, deleting their data, at the first start.

### Security

- A peer can no longer end a fetcher or a probe with a `ut_holepunch` message sent without announcing the extension: sniffarr is built with anacrolix/torrent v1.66.2, which fixes this, GHSA-c5j3-3rp9-c4rv, and further crashes a peer or a crafted torrent could cause.
