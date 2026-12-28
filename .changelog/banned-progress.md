### Added

- `-count-banned` and `-remove-banned` log, every 30 seconds while they read, how many stored names they have read, of how many, and how many banned torrents they have found.
- `-remove-banned` logs when it begins to delete, to optimize the full-text index, to empty the `-wal` and to rewrite the database, and every 30 seconds while it deletes how many of its deletions are done, of how many.
