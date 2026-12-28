package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"math/rand/v2"
	"time"

	"modernc.org/sqlite"
	sqlite3 "modernc.org/sqlite/lib"
)

const (
	// clearWait is how long ClearDeleted waits for the write lock, which
	// another writer of the database holds for moments at a time.
	clearWait = 10 * time.Minute
	// firstTry and logTry are the shortest and the longest one try to empty the
	// log waits for readers. Every write waits meanwhile, and the API gives the
	// result of a fetch or a probe 5 seconds to be stored: SQLite can take a
	// fifth longer than it is told, and copying logTail comes on top.
	firstTry = time.Second
	logTry   = 3500 * time.Millisecond
	// logTail is the most frames of the log a try copies while writes wait.
	logTail = 4096
	// holdLimit is how long the transactions of a long job may follow each
	// other without a pause of letIn.
	holdLimit = time.Second
	// letIn is longer than the 100 ms after which SQLite's waiting writer
	// looks for the lock again.
	letIn = 150 * time.Millisecond
	// shmBlock is what SQLite grows the -shm, the index of the -wal, by: a
	// block for the first 4,062 frames and one for every 4,096 after them.
	shmBlock = 32 << 10
)

// DefaultLogWait is the default of Options.LogWait.
const DefaultLogWait = 15 * time.Minute

// ErrLogHeld is returned by EmptyLog and ClearDeleted when a reader of the
// database, or a writer of it, kept the write-ahead log, which so still has old
// pages, of what was deleted among them.
var ErrLogHeld = errors.New("the -wal still holds old pages: a reader of the database, such as Litestream, or a busy writer kept it")

// ErrNoRoom is returned when SQLite ran out of room for the database, its
// write-ahead log or a temporary file.
var ErrNoRoom = errors.New("too little free room left, which a reader of the database, such as Litestream, can cause: the -wal grows for as long as it reads")

// noRoom adds ErrNoRoom to an err that is SQLite's for a full disk.
func noRoom(err error) error {
	var e *sqlite.Error
	if !errors.Is(err, ErrNoRoom) && errors.As(err, &e) && (e.Code() == sqlite3.SQLITE_FULL || e.Code() == sqlite3.SQLITE_IOERR_SHMSIZE) {
		return fmt.Errorf("%w: %w", ErrNoRoom, err)
	}
	return err
}

// ClearStage is a part of ClearDeleted.
type ClearStage string

const (
	// ClearIndex optimizes the full-text index, and tells nothing until it ends.
	ClearIndex ClearStage = "index"
	// ClearLog empties the write-ahead log.
	ClearLog ClearStage = "log"
	// ClearVacuum rewrites the database, and tells nothing until it ends.
	ClearVacuum ClearStage = "vacuum"
)

// EmptyLog writes the write-ahead log back to the database and truncates it to
// nothing, or returns ErrLogHeld when readers or a writer kept it, or readers
// would keep what is written next, for all of Options.LogWait. It holds writes
// back for about logTry at a time at most, and lets them through for at least
// twice as long in between. A try has to outlast the reads that were running
// when it began and then those begun meanwhile, so beside long reads that
// overlap without end all can fail.
func (s *Store) EmptyLog(ctx context.Context) error {
	return s.onWriter(ctx, func(conn *sql.Conn) error {
		e := s.emptier(conn, s.logWait)
		if err := e.need(ctx); err != nil {
			return err
		}
		if err := writePage(ctx, conn); err != nil {
			return err
		}
		return e.need(ctx)
	})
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

// ClearNeed returns the free bytes to have before deleting what ClearDeleted
// is to clear, on the file system of the database and in SQLite's temporary
// directory: its size with a tenth to spare, since the deletion grows the
// database. A -wal that is not empty already takes some of the first: EmptyLog
// comes before.
func (s *Store) ClearNeed(ctx context.Context) (beside, temp int64, err error) {
	beside, temp, err = s.clearSize(ctx)
	return beside + beside/10, temp + temp/10, err
}

// ClearMinimum is ClearNeed for ClearDeleted alone, once the deletion is over:
// with the spare of withSpare.
func (s *Store) ClearMinimum(ctx context.Context) (beside, temp int64, err error) {
	beside, temp, err = s.clearSize(ctx)
	return withSpare(beside), withSpare(temp), err
}

// withSpare adds a hundredth to spare, for the headers of the frames of the
// -wal and for its index: 24 and 8 bytes for each page of 4 KiB.
func withSpare(n int64) int64 { return n + n/100 }

// clearSize returns the bytes ClearDeleted writes: the rewritten index and the
// -wal beside the database, and the copy VACUUM writes.
func (s *Store) clearSize(ctx context.Context) (beside, temp int64, err error) {
	var live, index int64
	if err := s.r.QueryRowContext(ctx, `SELECT (p.page_count - f.freelist_count) * s.page_size,
			(SELECT coalesce(sum(length(block)), 0) FROM torrent_releases_fts_data)
		FROM pragma_page_count p, pragma_freelist_count f, pragma_page_size s`).Scan(&live, &index); err != nil {
		return 0, 0, fmt.Errorf("size: %w", err)
	}
	return live + index, live, nil
}

// ClearDeleted rewrites the database so that its files keep nothing of what
// was deleted from it before: it optimizes the full-text index of releases,
// which otherwise keeps their words, vacuums and empties the -wal. Other
// writers wait for all of the optimize and all of the VACUUM, and for the rest
// as beside EmptyLog. It returns how many rows of the index mark deleted
// releases afterwards, 0 unless releases were deleted while it ran. A run that
// was cut short, or returned ErrLogHeld or ErrNoRoom, is run again. It tells
// began, unless nil, of each stage before it starts it.
//
// A -wal kept after the optimize takes VACUUM's writes beside the optimize's,
// so room, unless nil, is then asked for what VACUUM writes, in the terms of
// ClearNeed. Its error stops ClearDeleted and is returned with ErrLogHeld.
func (s *Store) ClearDeleted(ctx context.Context, began func(ClearStage), room func(beside, temp int64) error) (tombstones int64, err error) {
	if began == nil {
		began = func(ClearStage) {}
	}
	err = s.onWriter(ctx, func(conn *sql.Conn) error {
		var err error
		tombstones, err = s.clearDeleted(ctx, conn, began, room)
		return err
	})
	return tombstones, err
}

func (s *Store) clearDeleted(ctx context.Context, conn *sql.Conn, began func(ClearStage), room func(beside, temp int64) error) (tombstones int64, err error) {
	if err := waitFor(ctx, conn, clearWait); err != nil {
		return 0, err
	}
	began(ClearIndex)
	if err := clearIndex(ctx, conn); err != nil {
		return 0, fmt.Errorf("optimize: %w", err)
	}
	// Emptied first, the log does not hold the old index and the copy at once.
	// Readers are not waited out here: room is asked for the copy instead.
	began(ClearLog)
	empty, err := s.emptier(conn, s.logWait/10).empty(ctx)
	if err != nil {
		return 0, err
	}
	if !empty && room != nil {
		if err := s.roomToVacuum(ctx, room); err != nil {
			tombstones, count := countTombstones(ctx, conn)
			return tombstones, errors.Join(fmt.Errorf("%w: %w", err, ErrLogHeld), count)
		}
	}
	if err := waitFor(ctx, conn, clearWait); err != nil {
		return 0, err
	}
	began(ClearVacuum)
	if _, err := conn.ExecContext(ctx, "VACUUM"); err != nil {
		return 0, fmt.Errorf("vacuum: %w", err)
	}
	began(ClearLog)
	empty, err = s.emptier(conn, s.logWait).empty(ctx)
	if err != nil {
		return 0, err
	}
	tombstones, err = countTombstones(ctx, conn)
	if err == nil && !empty {
		err = ErrLogHeld
	}
	return tombstones, err
}

// roomToVacuum asks room for what VACUUM writes, with the spare of withSpare: a
// copy of the database in the temporary directory, and as much into the -wal. A
// held -wal can end anywhere in a block of its index, so what that grows by can
// pass its 8 bytes a page, by less than the one shmBlock asked on top.
func (s *Store) roomToVacuum(ctx context.Context, room func(beside, temp int64) error) error {
	_, live, err := s.clearSize(ctx)
	if err != nil {
		return err
	}
	return room(withSpare(live)+shmBlock, withSpare(live))
}

// countTombstones counts the rows of the full-text index that mark deleted
// releases. A mark goes when all that the index has of its release is merged
// away, so at 0 the index has no word of a release deleted before.
func countTombstones(ctx context.Context, q querier) (n int64, err error) {
	// The rows of a tombstone page have the IDs from 1<<52 up.
	if err := eachOn(ctx, q, func(rows *sql.Rows) error { return rows.Scan(&n) },
		"SELECT count(*) FROM torrent_releases_fts_data WHERE id >= (1 << 52)"); err != nil {
		return 0, fmt.Errorf("tombstones: %w", err)
	}
	return n, nil
}

// clearIndex rids the full-text index of the words of every release deleted
// before it, in one transaction. An 'optimize' that finds a merge under way
// only ends that, and what the merge had written of a release deleted since
// stays, with its mark: the next one merges it away.
func clearIndex(ctx context.Context, conn *sql.Conn) error {
	tx, err := conn.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	for range 2 {
		if _, err := tx.ExecContext(ctx, "INSERT INTO torrent_releases_fts (torrent_releases_fts) VALUES ('optimize')"); err != nil {
			return err
		}
		if n, err := countTombstones(ctx, tx); err != nil {
			return err
		} else if n == 0 {
			break
		}
	}
	return tx.Commit()
}

// breather lets the writers of other processes in between the transactions of
// a long job, which could otherwise miss every gap until they time out.
type breather struct {
	// held is how long the transactions since the last pause took.
	held time.Duration
}

// breathe is called before each transaction, and pauses once held is holdLimit.
func (b *breather) breathe(ctx context.Context) error {
	if b.held < holdLimit {
		return nil
	}
	b.held = 0
	return pause(ctx, letIn)
}

func pause(ctx context.Context, d time.Duration) error {
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-time.After(d):
		return nil
	}
}

// waitFor sets how long a statement of conn waits for a lock.
func waitFor(ctx context.Context, conn *sql.Conn, d time.Duration) error {
	_, err := conn.ExecContext(ctx, fmt.Sprintf("PRAGMA busy_timeout = %d", d.Milliseconds()))
	return err
}

// emptier empties the write-ahead log beside readers.
type emptier struct {
	conn     *sql.Conn
	deadline time.Time
	// try is how long the next try waits.
	try time.Duration
}

func (s *Store) emptier(conn *sql.Conn, wait time.Duration) *emptier {
	return &emptier{conn, time.Now().Add(wait), firstTry}
}

// need is empty, with ErrLogHeld for false.
func (e *emptier) need(ctx context.Context) error {
	empty, err := e.empty(ctx)
	if err == nil && !empty {
		err = ErrLogHeld
	}
	return err
}

// empty truncates the log to nothing, and reports false when readers or a
// writer kept it until the deadline. It tries at least once, and before the
// next try, or after one that succeeds, lets writes through for at least twice
// as long as a try holds them.
func (e *emptier) empty(ctx context.Context) (bool, error) {
	for ; ; e.try = min(2*e.try, logTry) {
		// Copies what it can without holding writes back.
		busy, tail, err := checkpoint(ctx, e.conn, "PASSIVE")
		if err != nil {
			return false, err
		}
		if !busy && tail <= logTail {
			if err := waitFor(ctx, e.conn, max(0, min(e.try, time.Until(e.deadline)))); err != nil {
				return false, err
			}
			start := time.Now()
			if busy, _, err = checkpoint(ctx, e.conn, "TRUNCATE"); err != nil {
				return false, err
			}
			if !busy {
				return true, pause(ctx, 2*time.Since(start))
			}
		}
		if time.Until(e.deadline) <= 3*e.try {
			return false, nil
		}
		// At random, or the tries could keep step with reads that recur.
		if err := pause(ctx, 2*e.try+rand.N(e.try)); err != nil {
			return false, err
		}
	}
}

// checkpoint runs a wal_checkpoint of mode, and returns whether a lock stopped
// it and how many frames of the log it left to copy.
func checkpoint(ctx context.Context, conn *sql.Conn, mode string) (busy bool, tail int, err error) {
	var frames, copied int
	if err := conn.QueryRowContext(ctx, "PRAGMA wal_checkpoint("+mode+")").Scan(&busy, &frames, &copied); err != nil {
		return false, 0, fmt.Errorf("checkpoint: %w", err)
	}
	return busy, frames - copied, nil
}
