### Fixed

- Torrents stay pending and are retried after classifier credit or spending-limit refusals, with backoff and without blocking later torrents.
- Only 400, 413 and 422 classifier responses write a torrent off; torrents written off for any other status are retried.
