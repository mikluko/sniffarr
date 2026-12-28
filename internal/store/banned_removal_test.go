package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"sarak.sh/mikluko/libarr/database"
	"sarak.sh/mikluko/sniffarr/internal/rules"
	"sarak.sh/mikluko/sniffarr/internal/rules/rulestest"
)

// The journal is read by infohash whether SQLite has statistics or not: by
// kind, each infohash would cost a read of every probe journaled.
func TestCountBannedReadsTheJournalByInfohash(t *testing.T) {
	ctx := context.Background()
	s := open(t)
	for _, analyzed := range []bool{false, true} {
		if analyzed {
			insertProbeable(t, s, 1, "Heat.1995", 9, "Heat.1995.mkv")
			_, err := s.w.ExecContext(ctx, "ANALYZE")
			require.NoError(t, err)
		}
		rows, err := s.r.QueryContext(ctx, "EXPLAIN QUERY PLAN "+bannedOfHash, make([]byte, 20))
		require.NoError(t, err)
		journal := 0
		for rows.Next() {
			var id, parent, unused int
			var step string
			require.NoError(t, rows.Scan(&id, &parent, &unused, &step))
			require.False(t, strings.HasPrefix(step, "SCAN torrent_"), step)
			if strings.Contains(step, "torrent_journal") {
				journal++
				require.Contains(t, step, "torrent_journal_infohash (infohash=?)")
			}
		}
		require.NoError(t, errors.Join(rows.Err(), rows.Close()))
		require.Equal(t, 1, journal)
	}
}

// What a removal judges again in each transaction is looked up by infohash.
func TestStillBannedScansNothing(t *testing.T) {
	s := open(t)
	for _, names := range []string{releaseNames, entryNames, listingTitles, eventTitles} {
		rows, err := s.r.QueryContext(context.Background(), "EXPLAIN QUERY PLAN "+names+"infohash = ?", make([]byte, 20))
		require.NoError(t, err)
		for rows.Next() {
			var id, parent, unused int
			var step string
			require.NoError(t, rows.Scan(&id, &parent, &unused, &step))
			require.False(t, strings.HasPrefix(step, "SCAN"), step)
		}
		require.NoError(t, errors.Join(rows.Err(), rows.Close()))
	}
}

// What is banned no longer when its transaction comes stays, though the same
// run had found it: SQLite can give a deleted row's ID to another, too.
func TestRemovalJudgesAgain(t *testing.T) {
	ctx := context.Background()
	s := open(t)
	titled := insertProbeable(t, s, 1, "Heat.1995", 9, "Heat.1995.mkv")
	planted(t, s, "UPDATE torrent_journal SET detail = json_object('title', ?) WHERE infohash = ?", titled[:])
	clean := insertProbeable(t, s, 2, "Heat.1995", 8, "Heat.1995.mkv")
	_, err := s.WantProbe(ctx, []Hash{clean}, ProbeWant{T: "search", Query: strings.ToLower(rulestest.BannedName())}, t0)
	require.NoError(t, err)
	_, err = s.RecordArr(ctx, ArrEvent{App: AppRadarr, Event: EventGrab, Key: "a", Title: "Holiday", At: t0}, t0)
	require.NoError(t, err)
	planted(t, s, "UPDATE arr_events SET title = ?")
	key := "y:" + strings.ToLower(rulestest.BannedName())
	_, err = s.w.ExecContext(ctx, "INSERT INTO tmdb_matches (title_key, matched_at) VALUES (?, 0)", key)
	require.NoError(t, err)

	var plan BannedCounts
	removed, err := s.RemoveBanned(ctx, t0, func(c BannedCounts) {
		plan = c
		for _, stmt := range []string{
			"UPDATE torrent_journal SET detail = json_object('title', 'Heat') WHERE json_extract(detail, '$.title') IS NOT NULL",
			"UPDATE torrent_journal SET detail = json_object('query', 'heat') WHERE json_extract(detail, '$.query') IS NOT NULL",
			"UPDATE arr_events SET title = 'Heat'",
		} {
			_, err := s.w.ExecContext(ctx, stmt)
			require.NoError(t, err)
		}
		_, err := s.w.ExecContext(ctx, "UPDATE torrent_releases SET title_key = ? WHERE infohash = ?", key, clean[:])
		require.NoError(t, err)
	}, nil, nil)
	require.NoError(t, err)
	require.Equal(t, 1, plan.Torrents)
	require.Equal(t, 1, plan.Releases)
	require.Equal(t, 1, plan.Events)
	require.Equal(t, 1, plan.Matches)
	require.Greater(t, plan.Journal, 1)
	require.Zero(t, removed)
	_, err = s.Get(ctx, titled)
	require.NoError(t, err)
	refused, err := s.Refuse(ctx, titled, rules.BannedVersion, t0)
	require.NoError(t, err)
	require.True(t, refused, "it was not refused either")
}

// A removal cut short leaves the rest to the next, which finds what was stored
// since too.
func TestRemovalAfterOneCutShort(t *testing.T) {
	ctx := context.Background()
	s := open(t)
	plant := func(b byte) {
		h := insertProbeable(t, s, b, "Holiday", 9, "a.mkv")
		planted(t, s, "UPDATE torrent_releases SET name = ? WHERE infohash = ?", h[:])
	}
	plant(1)
	plant(2)
	stop := errors.New("cut short")
	asked := 0
	removed, err := s.RemoveBanned(ctx, t0, func(BannedCounts) {}, func() error {
		if asked++; asked > 1 {
			return stop
		}
		return nil
	}, nil)
	require.ErrorIs(t, err, stop)
	require.Equal(t, 1, removed.Torrents)
	plant(3)
	removed, err = s.RemoveBanned(ctx, t0, func(BannedCounts) {}, nil, nil)
	require.NoError(t, err)
	require.Equal(t, 2, removed.Torrents)
}

// A reader that outlasts one try does not outlast the next, and between them
// another process writes, waiting less than it may.
func TestEmptyLogTriesAgain(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "test.db")
	s, db := openAt(t, path)
	t.Cleanup(func() { require.NoError(t, db.Close()) })
	insertProbeable(t, s, 1, "Heat.1995", 9, "Heat.1995.mkv")
	other, err := database.Open(ctx, path, database.Options{Service: "sniffarr"})
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, other.Close()) })
	reader, err := other.R.BeginTx(ctx, nil)
	require.NoError(t, err)
	var n int
	require.NoError(t, reader.QueryRowContext(ctx, "SELECT count(*) FROM torrent_releases").Scan(&n))

	emptied := make(chan error, 1)
	go func() { emptied <- s.EmptyLog(ctx) }()
	time.Sleep(firstTry / 2)
	start := time.Now()
	_, err = other.W.ExecContext(ctx, "UPDATE torrent_releases SET last_seen = last_seen + 1")
	require.NoError(t, err)
	require.Less(t, time.Since(start), logTry)
	require.Empty(t, emptied, "the reader still holds the log")
	require.NoError(t, reader.Rollback())
	require.NoError(t, <-emptied)
	size, err := db.WALSize()
	require.NoError(t, err)
	require.Zero(t, size)
}

// A write that waited for a try that succeeded gets through before the next
// one, which would otherwise add to its wait.
func TestEmptyLogLetsAWriteThroughAfterATry(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "test.db")
	s, db := openAt(t, path)
	t.Cleanup(func() { require.NoError(t, db.Close()) })
	insertProbeable(t, s, 1, "Heat.1995", 9, "Heat.1995.mkv")
	other, err := database.Open(ctx, path, database.Options{Service: "sniffarr"})
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, other.Close()) })
	reader, err := other.R.BeginTx(ctx, nil)
	require.NoError(t, err)
	var n int
	require.NoError(t, reader.QueryRowContext(ctx, "SELECT count(*) FROM torrent_releases").Scan(&n))

	wrote := make(chan error, 1)
	go func() {
		time.Sleep(firstTry / 5)
		_, err := other.W.ExecContext(ctx, "UPDATE torrent_releases SET last_seen = last_seen + 1")
		wrote <- err
	}()
	time.AfterFunc(firstTry/2, func() { _ = reader.Rollback() })
	require.NoError(t, s.onWriter(ctx, func(conn *sql.Conn) error {
		return s.emptier(conn, time.Minute).need(ctx)
	}))
	require.Len(t, wrote, 1, "the write is through")
	require.NoError(t, <-wrote)
}

// fillIndex adds n rows of random words to the full-text index, from an ID on.
func fillIndex(t *testing.T, s *Store, from, n int) {
	t.Helper()
	_, err := s.w.ExecContext(context.Background(), `WITH RECURSIVE c(i) AS (SELECT ?1 UNION ALL SELECT i+1 FROM c WHERE i < ?1+?2)
		INSERT INTO torrent_releases_fts (rowid, name, paths) SELECT i,
			hex(randomblob(12))||' '||hex(randomblob(12)), hex(randomblob(12))||' '||hex(randomblob(12)) FROM c`, from, n)
	require.NoError(t, err)
}

// A merge that was under way when a release was deleted, and had written its
// name already, is not all the clearing ends.
func TestIndexIsClearedOfWhatAMergeHadWritten(t *testing.T) {
	ctx := context.Background()
	path, _, s := clearStore(t)
	// Before all the words fillIndex adds, so that the merge writes it first.
	h := insertProbeable(t, s, 1, "00zyzzyvaquokka", 9, "a.mkv")
	fillIndex(t, s, 1000, 5000)
	_, err := s.w.ExecContext(ctx, "INSERT INTO torrent_releases_fts (torrent_releases_fts, rank) VALUES ('merge', -10)")
	require.NoError(t, err)
	removeOne(t, s, h)
	tombstones, err := s.ClearDeleted(ctx, nil, nil)
	require.NoError(t, err)
	assert.Zero(t, tombstones)
	assert.False(t, filesHold(t, path, "zyzzyva"), "the deleted name is cleared")
}

// Beside a reader and retention, clearing takes no more room than is asked
// before it: the optimize within ClearMinimum, and VACUUM, which the reader
// keeps in the -wal beside it, within what is asked before VACUUM.
func TestClearDeletedTakesNoMoreRoomThanItNeeds(t *testing.T) {
	ctx := context.Background()
	for _, merging := range []bool{false, true} {
		t.Run(fmt.Sprintf("merging=%t", merging), func(t *testing.T) {
			t.Parallel()
			path, _, s := clearStore(t)
			s.logWait = 100 * time.Millisecond
			h := insertProbeable(t, s, 1, "00zyzzyvaquokka", 9, "a.mkv")
			fillIndex(t, s, 1000, 300000)
			if merging {
				_, err := s.w.ExecContext(ctx, "INSERT INTO torrent_releases_fts (torrent_releases_fts, rank) VALUES ('merge', -10)")
				require.NoError(t, err)
			}
			removeOne(t, s, h)
			require.NoError(t, s.EmptyLog(ctx))
			need, _, err := s.ClearMinimum(ctx)
			require.NoError(t, err)

			api, db := openAt(t, path)
			defer func() { _ = db.Close() }()
			reader, err := db.R.BeginTx(ctx, nil)
			require.NoError(t, err)
			defer func() { _ = reader.Rollback() }()
			var n int
			require.NoError(t, reader.QueryRow("SELECT count(*) FROM torrent_releases").Scan(&n))
			stop := deleteBeside(ctx, api)
			var optimized, vacuum int64
			_, err = s.ClearDeleted(ctx, nil, func(beside, _ int64) (err error) {
				optimized, err = db.WALSize()
				vacuum = beside
				return err
			})
			stop()
			require.ErrorIs(t, err, ErrLogHeld)
			wal, err := db.WALSize()
			require.NoError(t, err)
			t.Logf("the optimize took %d of %d bytes, VACUUM %d of %d", optimized, need, wal-optimized, vacuum)
			require.Positive(t, vacuum, "asked before VACUUM")
			require.LessOrEqual(t, optimized, need)
			require.LessOrEqual(t, wal-optimized, vacuum)
		})
	}
}

// The index of the -wal grows by whole blocks. Wherever in a block a reader
// keeps the -wal, and in the smallest database, VACUUM takes no more beside the
// database than is asked before it.
func TestVacuumFitsWhereverTheHeldLogEnds(t *testing.T) {
	ctx := context.Background()
	// The first block has room for 4,062 frames, the next for 4,096.
	for _, frames := range []int64{4061, 4062, 4063, 8157, 8158, 8159} {
		t.Run(fmt.Sprint(frames), func(t *testing.T) {
			t.Parallel()
			path, _, s := clearStore(t)
			s.logWait = 100 * time.Millisecond
			removeOne(t, s, insertProbeable(t, s, 1, "zyzzyvaquokka", 9, "a.mkv"))
			require.NoError(t, s.EmptyLog(ctx))

			api, db := openAt(t, path)
			defer func() { _ = db.Close() }()
			reader, err := db.R.BeginTx(ctx, nil)
			require.NoError(t, err)
			defer func() { _ = reader.Rollback() }()
			var n int
			require.NoError(t, reader.QueryRow("SELECT count(*) FROM torrent_releases").Scan(&n))
			var before, asked int64
			_, err = s.ClearDeleted(ctx, nil, func(beside, _ int64) error {
				growLog(t, api, path, frames)
				before, asked = logSize(t, path), beside
				return nil
			})
			require.ErrorIs(t, err, ErrLogHeld)
			require.Positive(t, asked, "asked before VACUUM")
			require.LessOrEqual(t, logSize(t, path)-before, asked)
		})
	}
}

// growLog commits pages that change nothing until the held -wal of the database
// at path has frames of them.
func growLog(t *testing.T, s *Store, path string, frames int64) {
	t.Helper()
	ctx := context.Background()
	require.NoError(t, s.onWriter(ctx, func(conn *sql.Conn) error {
		for {
			wal, err := os.Stat(path + "-wal")
			if err != nil || wal.Size() >= 32+frames*(4096+24) {
				return err
			}
			if err := writePage(ctx, conn); err != nil {
				return err
			}
		}
	}))
}

// logSize is how many bytes the -wal of the database at path and its index take.
func logSize(t *testing.T, path string) (n int64) {
	t.Helper()
	for _, f := range []string{path + "-wal", path + "-shm"} {
		fi, err := os.Stat(f)
		require.NoError(t, err)
		n += fi.Size()
	}
	return n
}

// deleteBeside deletes rows of fillIndex's from the index, one every 20 ms, as
// retention does, until the function it returns is called.
func deleteBeside(ctx context.Context, s *Store) (stop func()) {
	var stopped atomic.Bool
	var deleting sync.WaitGroup
	deleting.Go(func() {
		for id := 1000; !stopped.Load(); id++ {
			_, _ = s.w.ExecContext(ctx, "DELETE FROM torrent_releases_fts WHERE rowid = ?", id)
			time.Sleep(20 * time.Millisecond)
		}
	})
	return func() {
		stopped.Store(true)
		deleting.Wait()
	}
}

// The index is cleared of a deleted name while releases are stored beside it.
func TestIndexIsMergedWholeBesideWrites(t *testing.T) {
	ctx := context.Background()
	path, _, s := clearStore(t)
	h := insertProbeable(t, s, 1, "zyzzyvaquokka", 9, "a.mkv")
	fillIndex(t, s, 1000, 300000)
	_, err := s.w.ExecContext(ctx, "INSERT INTO torrent_releases_fts (torrent_releases_fts) VALUES ('optimize')")
	require.NoError(t, err)
	fillIndex(t, s, 1000000, 1000)
	removeOne(t, s, h)
	api, db := openAt(t, path)
	defer func() { _ = db.Close() }()
	var stop atomic.Bool
	var stored sync.WaitGroup
	stored.Go(func() {
		for n := 0; !stop.Load(); n++ {
			_, _, _ = api.Insert(ctx, Torrent{Hash: Hash{9, byte(n), byte(n >> 8)}, Name: fmt.Sprintf("Heat.%d.1995", n), Size: 1, Discovery: Sample, SeenAt: time.Now()})
			time.Sleep(20 * time.Millisecond)
		}
	})
	tombstones, err := s.ClearDeleted(ctx, nil, nil)
	stop.Store(true)
	stored.Wait()
	require.NoError(t, err)
	assert.Zero(t, tombstones, "releases were stored meanwhile, none deleted")
	assert.False(t, filesHold(t, path, "zyzzyva"), "the deleted name is cleared")
}

// Another run that vacuums before this one deletes does not spare it its own.
func TestNoNameLeftWhenTwoRunsOverlap(t *testing.T) {
	ctx := context.Background()
	path, _, a := clearStore(t)
	b, dbB := openAt(t, path)
	defer func() { _ = dbB.Close() }()
	b.logWait = 50 * time.Millisecond
	h := insertProbeable(t, a, 1, "Holiday", 9, "a.mkv")
	planted(t, a, "UPDATE torrent_releases SET name = ? WHERE infohash = ?", h[:])
	_, err := b.RemoveBanned(ctx, t0, func(BannedCounts) {}, nil, nil)
	require.NoError(t, err)
	_, err = a.RecordSearch(ctx, TypeMovie, strings.ToLower(rulestest.BannedName())+" zyzzyvaquokka", nil, t0)
	require.NoError(t, err)
	_, err = a.RemoveBanned(ctx, t0, func(BannedCounts) {}, func() error {
		// a is about to delete: b vacuums, and a reader holds its end.
		reader, err := dbB.R.BeginTx(ctx, nil)
		require.NoError(t, err)
		var n int
		require.NoError(t, reader.QueryRow("SELECT count(*) FROM torrent_releases").Scan(&n))
		_, err = b.ClearDeleted(ctx, nil, nil)
		require.ErrorIs(t, err, ErrLogHeld)
		return reader.Rollback()
	}, nil)
	require.NoError(t, err)
	_, err = a.ClearDeleted(ctx, nil, nil)
	require.NoError(t, err)
	require.False(t, filesHold(t, path, "zyzzyva"), "a succeeded: no name it deleted is in the files")
}

// A release that -count-banned no longer counts stays, though a run cut short
// had found it.
func TestNothingDeletedThatIsNoLongerCounted(t *testing.T) {
	ctx := context.Background()
	path, _, s := clearStore(t)
	h := insertProbeable(t, s, 1, "Heat.1995", 9, "Heat.1995.mkv")
	planted(t, s, "UPDATE torrent_journal SET detail = json_object('title', ?) WHERE infohash = ?", h[:])
	stop := errors.New("cut short")
	_, err := s.RemoveBanned(ctx, t0, func(BannedCounts) {}, func() error { return stop }, nil)
	require.ErrorIs(t, err, stop)
	// The journal's retention deletes the entry with the title.
	_, err = s.w.ExecContext(ctx, "DELETE FROM torrent_journal WHERE infohash = ?", h[:])
	require.NoError(t, err)
	c, err := CountBanned(ctx, path, nil)
	require.NoError(t, err)
	require.Zero(t, c.Torrents)
	_, err = s.RemoveBanned(ctx, t0, func(BannedCounts) {}, nil, nil)
	require.NoError(t, err)
	_, err = s.Get(ctx, h)
	require.NoError(t, err, "-count-banned counts 0 torrents, so the release stays")
}

// Releases deleted beside the clearing leave marks of their own in the index,
// and the deleted name is cleared all the same.
func TestIndexIsMergedWholeBesideDeletions(t *testing.T) {
	ctx := context.Background()
	path, _, s := clearStore(t)
	h := insertProbeable(t, s, 1, "zyzzyvaquokka", 9, "a.mkv")
	fillIndex(t, s, 1000, 300000)
	removeOne(t, s, h)
	api, db := openAt(t, path)
	defer func() { _ = db.Close() }()
	stop := deleteBeside(ctx, api)
	_, err := s.ClearDeleted(ctx, nil, nil)
	stop()
	require.NoError(t, err)
	require.False(t, filesHold(t, path, "zyzzyva"), "the deleted name is cleared")
}
