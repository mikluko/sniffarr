### Added

- `-count-banned` counts what the database at `SNIFFARR_DB`, the seed directory at `-probe-dir` or both hold of torrents whose names advertise child sexual abuse material.
- `-remove-banned` deletes for good what `-count-banned` counts: releases, listings, Radarr and Sonarr events, journal entries, and the info and data of seeds.

### Security

- A torrent whose name or a file path advertises child sexual abuse material, by the banned keywords of bitmagnet's classifier, is rejected as `banned`: it is not stored, queued, probed or seeded, and its name is neither journaled nor logged.
- No setting turns the `banned` rule off.
- A torrent with a name or a file path over 64 KiB, with over 4 MiB of them together, or with names that take as long to judge is rejected as `toolong`: it is not stored, queued, probed or seeded.
- Such releases stored before the upgrade stay searchable, and such seeds stay on disk without being uploaded.
- A torrent refused as `banned` is judged again once a release changes the rule.
- The API and the fetchers need the same release.
