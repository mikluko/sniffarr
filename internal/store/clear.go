package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"

	"modernc.org/sqlite"
	sqlite3 "modernc.org/sqlite/lib"
)

const (
	// clearWait is how long ClearDeleted waits for the write lock, which
	// another writer of the database holds for moments at a time.
	clearWait = 10 * time.Minute
	// logWait is the default of Store.logWait: every write waits while the
	// log is being emptied, so it is short.
	logWait = 30 * time.Second
)

// ErrLogHeld is returned by EmptyLog and ClearDeleted when a reader of the
// database kept the write-ahead log, which so still has old pages, of what was
// deleted among them.
var ErrLogHeld = errors.New("the -wal still holds old pages: a reader of the database, such as Litestream, kept it")

// ErrNoRoom is returned when SQLite ran out of room for the database, its
// write-ahead log or a temporary file.
var ErrNoRoom = errors.New("too little free room left, which a reader of the database, such as Litestream, can cause: the -wal grows for as long as it reads")

// noRoom adds ErrNoRoom to an err that is SQLite's for a full disk.
func noRoom(err error) error {
	var e *sqlite.Error
	if errors.As(err, &e) && (e.Code() == sqlite3.SQLITE_FULL || e.Code() == sqlite3.SQLITE_IOERR_SHMSIZE) {
		return fmt.Errorf("%w: %w", ErrNoRoom, err)
	}
	return err
}

// EmptyLog writes the write-ahead log back to the database and truncates it to
// nothing, or returns ErrLogHeld when a reader keeps it or would keep what is
// written next. Its two waits for readers end before the 10 seconds after which
// another process's write fails.
func (s *Store) EmptyLog(ctx context.Context) error {
	return s.onWriter(ctx, func(conn *sql.Conn) error {
		if err := s.tryEmptyLog(ctx, conn); err != nil {
			return err
		}
		if err := writePage(ctx, conn); err != nil {
			return err
		}
		return s.tryEmptyLog(ctx, conn)
	})
}

func (s *Store) tryEmptyLog(ctx context.Context, conn *sql.Conn) error {
	empty, err := emptyLog(ctx, conn, s.logWait/10)
	if err == nil && !empty {
		err = ErrLogHeld
	}
	return err
}

// writePage commits a page that changes nothing. A checkpoint with no page to
// write back succeeds whoever reads the database.
func writePage(ctx context.Context, conn *sql.Conn) error {
	if err := waitFor(ctx, conn, clearWait); err != nil {
		return err
	}
	var version int64
	if err := conn.QueryRowContext(ctx, "PRAGMA user_version").Scan(&version); err != nil {
		return err
	}
	_, err := conn.ExecContext(ctx, fmt.Sprintf("PRAGMA user_version = %d", version))
	return err
}

// onWriter runs f, which may change the busy timeout, on the writing
// connection.
func (s *Store) onWriter(ctx context.Context, f func(*sql.Conn) error) (err error) {
	conn, err := s.w.Conn(ctx)
	if err != nil {
		return err
	}
	var wait int64
	if err := conn.QueryRowContext(ctx, "PRAGMA busy_timeout").Scan(&wait); err != nil {
		return errors.Join(err, conn.Close())
	}
	defer func() {
		_, restore := conn.ExecContext(context.WithoutCancel(ctx), fmt.Sprintf("PRAGMA busy_timeout = %d", wait))
		err = errors.Join(err, restore, conn.Close())
	}()
	return noRoom(f(conn))
}

// ClearNeed returns the free bytes ClearDeleted needs on the file system of
// the database, for the rewritten index and the -wal, and in SQLite's
// temporary directory, for the copy VACUUM writes. A -wal that is not empty
// already takes some of the first: EmptyLog comes before.
func (s *Store) ClearNeed(ctx context.Context) (beside, temp int64, err error) {
	var live, index int64
	if err := s.r.QueryRowContext(ctx, `SELECT (p.page_count - f.freelist_count) * s.page_size,
			(SELECT coalesce(sum(length(block)), 0) FROM torrent_releases_fts_data)
		FROM pragma_page_count p, pragma_freelist_count f, pragma_page_size s`).Scan(&live, &index); err != nil {
		return 0, 0, fmt.Errorf("size: %w", err)
	}
	// A tenth over, for the headers of the -wal and what is written meanwhile.
	beside, temp = live+index, live
	return beside + beside/10, temp + temp/10, nil
}

// ClearDeleted rewrites the database so that its files keep nothing of what
// was deleted from it: it optimizes the full-text index of releases, which
// otherwise keeps their words, vacuums and empties the -wal. Other writers
// wait meanwhile. It returns how many rows of the index mark deleted releases
// afterwards, 0 unless releases were deleted while it ran. A run that was cut
// short, or returned ErrLogHeld or ErrNoRoom, is run again.
func (s *Store) ClearDeleted(ctx context.Context) (tombstones int64, err error) {
	err = s.onWriter(ctx, func(conn *sql.Conn) error {
		var err error
		tombstones, err = s.clearDeleted(ctx, conn)
		return err
	})
	return tombstones, err
}

func (s *Store) clearDeleted(ctx context.Context, conn *sql.Conn) (tombstones int64, err error) {
	if err := waitFor(ctx, conn, clearWait); err != nil {
		return 0, err
	}
	if _, err := conn.ExecContext(ctx, "INSERT INTO torrent_releases_fts (torrent_releases_fts) VALUES ('optimize')"); err != nil {
		return 0, fmt.Errorf("optimize: %w", err)
	}
	// Emptied first, the log does not hold the old index and the copy at once.
	// ClearNeed counts both, so a reader is not waited out here.
	if _, err := emptyLog(ctx, conn, s.logWait/10); err != nil {
		return 0, err
	}
	if err := waitFor(ctx, conn, clearWait); err != nil {
		return 0, err
	}
	if _, err := conn.ExecContext(ctx, "VACUUM"); err != nil {
		return 0, fmt.Errorf("vacuum: %w", err)
	}
	empty, err := emptyLog(ctx, conn, s.logWait)
	if err != nil {
		return 0, err
	}
	// The rows of a tombstone page have the IDs from 1<<52 up.
	if err := conn.QueryRowContext(ctx, "SELECT count(*) FROM torrent_releases_fts_data WHERE id >= (1 << 52)").Scan(&tombstones); err != nil {
		return 0, fmt.Errorf("tombstones: %w", err)
	}
	if !empty {
		return tombstones, ErrLogHeld
	}
	return tombstones, nil
}

// waitFor sets how long a statement of conn waits for a lock.
func waitFor(ctx context.Context, conn *sql.Conn, d time.Duration) error {
	_, err := conn.ExecContext(ctx, fmt.Sprintf("PRAGMA busy_timeout = %d", d.Milliseconds()))
	return err
}

// emptyLog truncates the write-ahead log to nothing, and reports false when a
// reader or a writer kept it for all of wait. Writers wait meanwhile.
func emptyLog(ctx context.Context, conn *sql.Conn, wait time.Duration) (bool, error) {
	if err := waitFor(ctx, conn, wait); err != nil {
		return false, err
	}
	var busy, frames, backfilled int
	if err := conn.QueryRowContext(ctx, "PRAGMA wal_checkpoint(TRUNCATE)").Scan(&busy, &frames, &backfilled); err != nil {
		return false, fmt.Errorf("checkpoint: %w", err)
	}
	return busy == 0, nil
}
