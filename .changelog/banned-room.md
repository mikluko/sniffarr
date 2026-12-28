### Fixed

- `-remove-banned` no longer stops for want of room, during its deletion or before its clearing, when it started with the free room it asked for and nothing else read or filled the disk.
- `-remove-banned` no longer begins `VACUUM` without the free room for it when a reader or writer holds the `-wal`.
