package store

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"sarak.sh/mikluko/libarr/database"
	"sarak.sh/mikluko/sniffarr/internal/rules/rulestest"
)

// marked stores releases whose names carry a made-up word, among others that
// do not, and deletes the marked ones as RemoveBanned deletes a release.
func marked(t *testing.T, s *Store, word string) {
	t.Helper()
	ctx := context.Background()
	for i := range 300 {
		name := "Heat.1995." + strconv.Itoa(i)
		if i%3 == 0 {
			name = word + strconv.Itoa(i) + "." + name
		}
		_, _, err := s.Insert(ctx, Torrent{Hash: Hash{byte(i), byte(i >> 8), 1}, Name: name, Size: 1, Discovery: Sample, SeenAt: time.Now()})
		require.NoError(t, err)
	}
	// One segment with no tombstone yet, the least an optimize finds to do.
	_, err := s.w.ExecContext(ctx, "INSERT INTO torrent_releases_fts (torrent_releases_fts) VALUES ('optimize')")
	require.NoError(t, err)
	for i := 0; i < 300; i += 3 {
		removeOne(t, s, Hash{byte(i), byte(i >> 8), 1})
	}
}

// removeOne deletes h as RemoveBanned does.
func removeOne(t *testing.T, s *Store, h Hash) {
	t.Helper()
	ctx := context.Background()
	require.NoError(t, s.tx(ctx, func(tx *sql.Tx) error { return new(BannedCounts).remove(ctx, tx, h, time.Now()) }))
}

// filesHold reports whether the database at path or a file beside it has word.
func filesHold(t *testing.T, path, word string) bool {
	t.Helper()
	files, err := filepath.Glob(path + "*")
	require.NoError(t, err)
	for _, f := range files {
		b, err := os.ReadFile(f)
		require.NoError(t, err)
		if bytes.Contains(bytes.ToLower(b), []byte(word)) {
			return true
		}
	}
	return false
}

func clearStore(t *testing.T) (string, *database.DB, *Store) {
	t.Helper()
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "test.db")
	db, err := database.Open(ctx, path, database.Options{Service: "sniffarr"})
	require.NoError(t, err)
	t.Cleanup(func() { _ = db.Close() })
	s, err := New(ctx, db, Options{})
	require.NoError(t, err)
	return path, db, s
}

func TestClearDeleted(t *testing.T) {
	ctx := context.Background()
	path, _, s := clearStore(t)
	const word = "zyzzyvaquokka"
	marked(t, s, word)
	require.True(t, filesHold(t, path, "zyzzyva"), "a removal alone leaves the words")

	beside, temp, err := s.ClearNeed(ctx)
	require.NoError(t, err)
	require.Positive(t, temp)
	require.Greater(t, beside, temp, "the copy and the rewritten index")

	// Twice: a run with nothing left to clear succeeds too.
	for range 2 {
		var began []ClearStage
		tombstones, err := s.ClearDeleted(ctx, func(stage ClearStage) { began = append(began, stage) },
			func(int64, int64) error { return errors.New("asked, though the -wal was emptied") })
		require.NoError(t, err)
		require.Equal(t, []ClearStage{ClearIndex, ClearLog, ClearVacuum, ClearLog}, began)
		require.Zero(t, tombstones)
		// The index keeps a word compressed against its neighbour, so a part
		// of it is looked for.
		require.False(t, filesHold(t, path, "zyzzyva"))
		require.False(t, filesHold(t, path, "quokka"))
	}
	var n int
	require.NoError(t, s.r.QueryRowContext(ctx, `SELECT count(*) FROM torrent_releases_fts WHERE torrent_releases_fts MATCH 'heat'`).Scan(&n))
	require.Equal(t, 200, n, "the other releases are still found")
}

// A reader that holds the log keeps the deleted words in it, which a run
// says, and a run after it has let go clears.
func TestClearDeletedLogHeld(t *testing.T) {
	ctx := context.Background()
	path, db, s := clearStore(t)
	s.logWait = 50 * time.Millisecond
	marked(t, s, "zyzzyvaquokka")
	reader, err := db.R.BeginTx(ctx, nil)
	require.NoError(t, err)
	var n int
	require.NoError(t, reader.QueryRowContext(ctx, "SELECT count(*) FROM torrent_releases").Scan(&n))

	_, err = s.ClearDeleted(ctx, nil, nil)
	require.ErrorIs(t, err, ErrLogHeld)

	require.NoError(t, reader.Rollback())
	_, err = s.ClearDeleted(ctx, nil, nil)
	require.NoError(t, err)
	require.False(t, filesHold(t, path, "zyzzyva"))
}

// A reader of a database whose log is empty would keep what is written next.
func TestEmptyLogHeld(t *testing.T) {
	ctx := context.Background()
	_, db, s := clearStore(t)
	s.logWait = 500 * time.Millisecond
	marked(t, s, "zyzzyvaquokka")
	require.NoError(t, s.EmptyLog(ctx), "an idle connection keeps nothing")
	size, err := db.WALSize()
	require.NoError(t, err)
	require.Zero(t, size)

	reader, err := db.R.BeginTx(ctx, nil)
	require.NoError(t, err)
	var n int
	require.NoError(t, reader.QueryRowContext(ctx, "SELECT count(*) FROM torrent_releases").Scan(&n))
	require.ErrorIs(t, s.EmptyLog(ctx), ErrLogHeld)
	require.NoError(t, reader.Rollback())
	require.NoError(t, s.EmptyLog(ctx))
}

// fullAt lets the database at s grow to no more than pages, or its present
// size when that is larger: a write beyond it fails as on a full disk.
func fullAt(t *testing.T, s *Store, pages int) {
	t.Helper()
	_, err := s.w.ExecContext(context.Background(), "PRAGMA max_page_count = "+strconv.Itoa(pages))
	require.NoError(t, err)
}

// A disk that fills ends in an error that names the -wal, and once there is
// room a run finishes.
func TestDiskFull(t *testing.T) {
	ctx := context.Background()
	path, _, s := clearStore(t)
	marked(t, s, "zyzzyvaquokka")
	_, err := s.w.ExecContext(ctx, "UPDATE torrent_releases SET name = ? WHERE id % 2 = 0", rulestest.BannedName())
	require.NoError(t, err)
	_, err = s.w.ExecContext(ctx, "VACUUM")
	require.NoError(t, err)

	fullAt(t, s, 1)
	removed, err := s.RemoveBanned(ctx, time.Now(), func(BannedCounts) {}, nil, nil)
	require.ErrorIs(t, err, ErrNoRoom)
	require.ErrorContains(t, err, "-wal")
	_, err = s.ClearDeleted(ctx, nil, nil)
	require.ErrorIs(t, err, ErrNoRoom)

	fullAt(t, s, 1<<30)
	rest, err := s.RemoveBanned(ctx, time.Now(), func(BannedCounts) {}, nil, nil)
	require.NoError(t, err)
	require.Equal(t, 100, removed.Releases+rest.Releases)
	tombstones, err := s.ClearDeleted(ctx, nil, nil)
	require.NoError(t, err)
	require.Zero(t, tombstones)
	require.False(t, filesHold(t, path, "zyzzyva"))
}
