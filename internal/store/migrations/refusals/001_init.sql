CREATE TABLE ingest_refused (
    version    INTEGER NOT NULL,
    infohash   BLOB    NOT NULL,
    refused_at INTEGER NOT NULL,
    PRIMARY KEY (version, infohash)
) WITHOUT ROWID;
