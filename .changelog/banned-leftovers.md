### Fixed

- A probe of a torrent whose seed is refused as `banned` or `toolong` neither opens the torrent nor deletes the seed's data.
- A refused seed is deleted once past `-seed-max-age` or `-seed-max-size`, without waiting for a restart.
- Beyond `-seed-max-size` refused seeds are deleted before any accepted one, and one whose files are gone counts nothing.
- `sniffarr.seed.stored` counts the refused seeds kept on disk.

### Security

- A probe result naming a file path that is banned, or too long to be judged, rejects the release; only the piece data the probe downloaded is journaled.
- `-remove-banned` clears the deleted names from the database file, and deletes nothing without the free room that takes or while a reader holds the `-wal`.
- `-count-banned` and `-remove-banned` include a release whose stored probe file path is banned.
- `-count-banned` and `-remove-banned` include the recorded TMDB searches and the journal entries with a banned search query, and the TMDB matches of a banned title that no release has.
