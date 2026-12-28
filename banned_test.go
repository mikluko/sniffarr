package main

import (
	"bytes"
	"context"
	"database/sql"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/anacrolix/torrent/bencode"
	"github.com/anacrolix/torrent/metainfo"
	"github.com/stretchr/testify/require"

	"sarak.sh/mikluko/libarr/database"
	"sarak.sh/mikluko/sniffarr/internal/rules"
	"sarak.sh/mikluko/sniffarr/internal/rules/rulestest"
	"sarak.sh/mikluko/sniffarr/internal/store"
)

func bannedDB(t *testing.T) (string, *database.DB, *store.Store) {
	t.Helper()
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "test.db")
	db, err := database.Open(ctx, path, database.Options{Service: "sniffarr"})
	require.NoError(t, err)
	t.Cleanup(func() { _ = db.Close() })
	s, err := store.New(ctx, db, store.Options{})
	require.NoError(t, err)
	return path, db, s
}

// storeBanned stores a release with a banned name, as a version without the
// rule would have.
func storeBanned(t *testing.T, db *database.DB, s *store.Store) {
	t.Helper()
	ctx := context.Background()
	h := store.Hash{1}
	_, _, err := s.Insert(ctx, store.Torrent{Hash: h, Name: "Holiday", Size: 1, Discovery: store.Sample, SeenAt: time.Now()})
	require.NoError(t, err)
	_, err = db.W.ExecContext(ctx, "UPDATE torrent_releases SET name = ? WHERE infohash = ?", rulestest.BannedName(), h[:])
	require.NoError(t, err)
}

// shortWait is what a test with a reader that never lets go waits for it.
const shortWait = 100 * time.Millisecond

func runWith(t *testing.T, flag, path, seeds string) (string, error) {
	t.Helper()
	cfg, err := load([]string{flag, "-probe-dir", seeds}, env("SNIFFARR_DB", path), io.Discard)
	require.NoError(t, err)
	cfg.banned.logWait = shortWait
	var log bytes.Buffer
	err = run(context.Background(), cfg, slog.New(slog.NewTextHandler(&log, nil)))
	require.False(t, strings.Contains(log.String(), "Holiday"), "counts alone")
	return log.String(), err
}

func TestRunBannedRefused(t *testing.T) {
	ctx := context.Background()
	path, _, s := bannedDB(t)
	_, _, err := s.Insert(ctx, store.Torrent{Hash: store.Hash{1}, Name: "Heat.1995", Size: 1, Discovery: store.Sample, SeenAt: time.Now()})
	require.NoError(t, err)
	_, err = s.Refuse(ctx, store.Hash{1}, rules.BannedVersion, time.Now())
	require.NoError(t, err)

	for _, tt := range []struct{ flag, want string }{
		{"-count-banned", `msg="banned in the database" torrents=1 releases=1`},
		{"-remove-banned", `msg="removed from the database" torrents=1 releases=1`},
		{"-count-banned", `msg="banned in the database" torrents=0 releases=0`},
	} {
		log, err := runWith(t, tt.flag, path, "")
		require.NoError(t, err)
		require.Contains(t, log, tt.want)
	}
}

// A removal that fails partway has said what it was to delete, and says what
// it did.
func TestRunBannedPartway(t *testing.T) {
	ctx := context.Background()
	path, db, s := bannedDB(t)
	storeBanned(t, db, s)
	// An event without an infohash is the last thing removed.
	_, err := s.RecordArr(ctx, store.ArrEvent{App: store.AppRadarr, Event: store.EventGrab, Key: "a", Title: "Holiday", At: time.Now()}, time.Now())
	require.NoError(t, err)
	_, err = db.W.ExecContext(ctx, "UPDATE arr_events SET title = ?", rulestest.BannedName())
	require.NoError(t, err)
	require.NoError(t, db.Tx(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, "CREATE TRIGGER stuck BEFORE DELETE ON arr_events WHEN old.infohash IS NULL BEGIN SELECT RAISE(ABORT, 'stuck'); END")
		return err
	}))
	seeds := t.TempDir()
	info, err := bencode.Marshal(metainfo.Info{Name: rulestest.BannedName(), PieceLength: 1 << 14, Length: 1})
	require.NoError(t, err)
	kept := filepath.Join(seeds, "info", strings.Repeat("01", 20))
	require.NoError(t, os.MkdirAll(filepath.Dir(kept), 0o755))
	require.NoError(t, os.WriteFile(kept, info, 0o600))

	log, err := runWith(t, "-remove-banned", path, seeds)
	require.ErrorContains(t, err, "stuck")
	plan, done, ok := strings.Cut(log, `msg="removed from the database"`)
	require.True(t, ok, "what was done")
	require.Contains(t, plan, `msg="to be removed from the seed directory, info and data, for good" torrents=1`)
	require.Regexp(t, `msg="to be removed from the database, journal entries included, for good" torrents=1 releases=1 listings=0 events=1 journal=[1-9]`, plan)
	require.Regexp(t, `torrents=1 releases=1 listings=0 events=0 journal=[1-9]`, done)
	require.Contains(t, done, `msg="nothing removed from the seed directory"`)
	require.FileExists(t, kept, "the seeds wait for the database")
}

// A removal that finds no database says nothing of having removed.
func TestRunBannedWithoutDatabase(t *testing.T) {
	log, err := runWith(t, "-remove-banned", filepath.Join(t.TempDir(), "absent.db"), t.TempDir())
	require.ErrorIs(t, err, os.ErrNotExist)
	require.NotContains(t, log, `msg="removed from`)
	require.Contains(t, log, `msg="nothing removed from the seed directory"`)
}

func TestRunBanned(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "test.db")
	db, err := database.Open(ctx, path, database.Options{Service: "sniffarr"})
	require.NoError(t, err)
	s, err := store.New(ctx, db, store.Options{})
	require.NoError(t, err)
	storeBanned(t, db, s)
	require.NoError(t, db.Close())

	for _, tt := range []struct{ flag, want string }{
		{"-count-banned", `msg="banned in the database" torrents=1 releases=1`},
		{"-remove-banned", `msg="removed from the database" torrents=1 releases=1`},
		{"-count-banned", `msg="banned in the database" torrents=0 releases=0`},
	} {
		cfg, err := load([]string{tt.flag}, env("SNIFFARR_DB", path), io.Discard)
		require.NoError(t, err)
		var log bytes.Buffer
		require.NoError(t, run(ctx, cfg, slog.New(slog.NewTextHandler(&log, nil))))
		require.Contains(t, log.String(), tt.want)
		require.False(t, strings.Contains(log.String(), "Holiday"), "counts alone")
	}
}

// filesHold reports whether the database at path or a file beside it has part.
func filesHold(t *testing.T, path, part string) bool {
	t.Helper()
	files, err := filepath.Glob(path + "*")
	require.NoError(t, err)
	for _, f := range files {
		b, err := os.ReadFile(f)
		require.NoError(t, err)
		if bytes.Contains(bytes.ToLower(b), []byte(part)) {
			return true
		}
	}
	return false
}

// A removal clears what it deleted from the database's files, and a run with
// nothing left to delete clears again.
func TestRunBannedClears(t *testing.T) {
	path, db, s := bannedDB(t)
	// The release is indexed under the name it was stored with.
	storeBanned(t, db, s)
	require.NoError(t, db.Close())
	require.True(t, filesHold(t, path, "oliday"))

	for i, want := range []string{"torrents=1 releases=1", "torrents=0 releases=0"} {
		log, err := runWith(t, "-remove-banned", path, "")
		require.NoError(t, err)
		requireInOrder(t, log, `msg="emptying the -wal of the database; its readers are waited for"`,
			`msg="reading every stored name`, `msg="read the stored names" read=`,
			`msg="to be removed from the database`, `msg="removed from the database"`,
			`msg="clearing the deleted names from the database`,
			`msg="emptying the -wal of the database; its readers are waited for"`,
			`msg="optimizing the full-text index of releases; nothing is reported until it ends"`,
			`msg="emptying the -wal of the database"`,
			`msg="rewriting the database with VACUUM; nothing is reported until it ends"`,
			`msg="emptying the -wal of the database"`, `msg="tombstones left`)
		require.Equal(t, i == 0, strings.Contains(log, `msg="deleting from the database"`), "deleting began")
		require.Contains(t, log, `msg="removed from the database" `+want)
		require.Contains(t, log, `msg="free room needed to clear the deleted names"`)
		require.Contains(t, log, `msg="tombstones left in the full-text index" tombstones=0`)
		require.False(t, filesHold(t, path, "oliday"))
	}
}

// requireInOrder fails the test unless log has each of parts after the one
// before it.
func requireInOrder(t *testing.T, log string, parts ...string) {
	t.Helper()
	rest := log
	for _, part := range parts {
		_, after, found := strings.Cut(rest, part)
		require.True(t, found, "%s, in order, in\n%s", part, log)
		rest = after
	}
}

// A count says it reads, and how many names it read of how many.
func TestRunBannedCountSaysWhatItRead(t *testing.T) {
	path, db, s := bannedDB(t)
	storeBanned(t, db, s)

	log, err := runWith(t, "-count-banned", path, "")
	require.NoError(t, err)
	// The release and its journal entry.
	requireInOrder(t, log, `msg="reading every stored name`,
		`msg="read the stored names" read=2 of=2 torrents=1`, `msg="banned in the database"`)
}

// Without the free room that clearing takes nothing is deleted.
func TestRunBannedWithoutRoom(t *testing.T) {
	path, db, s := bannedDB(t)
	storeBanned(t, db, s)
	require.NoError(t, db.Close())
	seeds := t.TempDir()
	info, err := bencode.Marshal(metainfo.Info{Name: rulestest.BannedName(), PieceLength: 1 << 14, Length: 1})
	require.NoError(t, err)
	kept := filepath.Join(seeds, "info", strings.Repeat("01", 20))
	require.NoError(t, os.MkdirAll(filepath.Dir(kept), 0o755))
	require.NoError(t, os.WriteFile(kept, info, 0o600))

	cfg, err := load([]string{"-remove-banned", "-probe-dir", seeds}, env("SNIFFARR_DB", path), io.Discard)
	require.NoError(t, err)
	cfg.banned.free = func(string) (int64, error) { return 1, nil }
	var log bytes.Buffer
	err = run(context.Background(), cfg, slog.New(slog.NewTextHandler(&log, nil)))
	require.ErrorContains(t, err, "not enough free room")
	require.Regexp(t, `need_bytes=[1-9][0-9]* free_bytes=1`, log.String())
	require.NotContains(t, log.String(), `msg="removed from`)
	require.Contains(t, log.String(), `msg="nothing removed from the seed directory"`)
	require.FileExists(t, kept)

	counted, err := runWith(t, "-count-banned", path, "")
	require.NoError(t, err)
	require.Contains(t, counted, `msg="banned in the database" torrents=1 releases=1`)
}

// hold begins a read of db that lasts until the returned function ends it.
func hold(t *testing.T, db *database.DB) func() {
	t.Helper()
	reader, err := db.R.BeginTx(context.Background(), nil)
	require.NoError(t, err)
	var n int
	require.NoError(t, reader.QueryRow("SELECT count(*) FROM torrent_releases").Scan(&n))
	return func() { require.NoError(t, reader.Rollback()) }
}

// While a reader holds the -wal nothing is deleted, and counting leaves the
// -wal as it is.
func TestRunBannedLogHeld(t *testing.T) {
	path, db, s := bannedDB(t)
	storeBanned(t, db, s)
	release := hold(t, db)
	before, err := db.WALSize()
	require.NoError(t, err)
	require.Positive(t, before)

	log, err := runWith(t, "-remove-banned", path, "")
	require.ErrorIs(t, err, store.ErrLogHeld)
	require.ErrorContains(t, err, "nothing deleted: the -wal")
	require.NotContains(t, log, `msg="removed from`)

	release()
	log, err = runWith(t, "-count-banned", path, "")
	require.NoError(t, err)
	require.Contains(t, log, `msg="banned in the database" torrents=1 releases=1`)
	after, err := db.WALSize()
	require.NoError(t, err)
	require.Equal(t, before, after)
}

// A -wal an earlier reader made grow takes none of the free room, though a
// running sniffarr keeps the database open.
func TestRunBannedAgainOnceTheLogIsLetGo(t *testing.T) {
	ctx := context.Background()
	path, db, s := bannedDB(t)
	dir := filepath.Dir(path)
	t.Setenv("SQLITE_TMPDIR", dir)
	storeBanned(t, db, s)
	insert := func(i int) {
		_, _, err := s.Insert(ctx, store.Torrent{Hash: store.Hash{2, byte(i), byte(i >> 8)}, Name: fmt.Sprintf("Heat.%d.1995", i), Size: 1,
			Discovery: store.Sample, SeenAt: time.Now()})
		require.NoError(t, err)
	}
	for i := range 2000 {
		insert(i)
	}
	require.NoError(t, s.EmptyLog(ctx))
	used := func() (n int64) {
		files, err := filepath.Glob(dir + "/*")
		require.NoError(t, err)
		for _, f := range files {
			fi, err := os.Stat(f)
			require.NoError(t, err)
			n += fi.Size()
		}
		return n
	}
	beside, temp, err := s.ClearNeed(ctx)
	require.NoError(t, err)
	disk := used() + (beside+temp)*11/10
	remove := func() error {
		cfg, err := load([]string{"-remove-banned"}, env("SNIFFARR_DB", path), io.Discard)
		require.NoError(t, err)
		cfg.banned.free = func(string) (int64, error) { return disk - used(), nil }
		cfg.banned.logWait = shortWait
		return run(ctx, cfg, slog.New(slog.DiscardHandler))
	}

	release := hold(t, db)
	for disk-used() >= beside+temp {
		_, err = db.W.ExecContext(ctx, "UPDATE torrent_releases SET last_seen = last_seen + 1")
		require.NoError(t, err)
	}
	require.ErrorIs(t, remove(), store.ErrLogHeld)

	release()
	for i := range 20 {
		insert(2000 + i)
	}
	require.NoError(t, remove())
}

// storeHeat stores n releases and gives one in every of them a banned name, in
// a database left compact and with an empty -wal.
func storeHeat(t *testing.T, db *database.DB, s *store.Store, n, every int) {
	t.Helper()
	ctx := context.Background()
	for i := range n {
		_, _, err := s.Insert(ctx, store.Torrent{Hash: store.Hash{2, byte(i), byte(i >> 8)}, Name: fmt.Sprintf("Heat.%d.1995", i), Size: 1,
			Discovery: store.Sample, SeenAt: time.Now()})
		require.NoError(t, err)
	}
	_, err := db.W.ExecContext(ctx, "UPDATE torrent_releases SET name = ? WHERE id % ? = 0", rulestest.BannedName(), every)
	require.NoError(t, err)
	_, err = db.W.ExecContext(ctx, "VACUUM")
	require.NoError(t, err)
	_, err = db.Checkpoint(ctx, database.Truncate)
	require.NoError(t, err)
}

// filesSize is how many bytes the files of dir take.
func filesSize(t *testing.T, dir string) (n int64) {
	t.Helper()
	files, err := filepath.Glob(dir + "/*")
	require.NoError(t, err)
	for _, f := range files {
		fi, err := os.Stat(f)
		require.NoError(t, err)
		n += fi.Size()
	}
	return n
}

// With nobody else reading or filling the disk, a removal that starts with the
// room it asks for finishes, though its deletion grows the database.
func TestRemoveBannedFinishesInTheRoomItAskedFor(t *testing.T) {
	ctx := context.Background()
	path, db, s := bannedDB(t) // stays open, as in a running -api; nobody reads
	dir := filepath.Dir(path)
	t.Setenv("SQLITE_TMPDIR", dir)
	storeHeat(t, db, s, 3000, 5)
	beside, temp, err := s.ClearNeed(ctx)
	require.NoError(t, err)
	disk := filesSize(t, dir) + beside + temp + 1<<14 // the room asked for, and 16 KiB

	cfg, err := load([]string{"-remove-banned"}, env("SNIFFARR_DB", path), io.Discard)
	require.NoError(t, err)
	cfg.banned.free = func(string) (int64, error) { return disk - filesSize(t, dir), nil }
	require.NoError(t, run(ctx, cfg, slog.New(slog.DiscardHandler)))
}

// onMessage is a log handler that gives do each message before it is logged.
type onMessage struct {
	slog.Handler
	do func(string)
}

func (h onMessage) Handle(ctx context.Context, r slog.Record) error {
	h.do(r.Message)
	return h.Handler.Handle(ctx, r)
}

// A reader that comes before the clearing, or during the optimize of the index,
// keeps in the -wal what the optimize writes. Without the room for what VACUUM
// adds to it, VACUUM does not begin, and the -wal can still be written back.
func TestRemoveBannedBesideAReaderDoesNotFillTheDiskInVacuum(t *testing.T) {
	for _, comes := range []string{"clearing the deleted names", "optimizing the full-text index"} {
		t.Run(comes, func(t *testing.T) {
			ctx := context.Background()
			path, db, s := bannedDB(t)
			dir := filepath.Dir(path)
			t.Setenv("SQLITE_TMPDIR", dir)
			storeHeat(t, db, s, 3000, 100)

			// The disk has all the room until the clearing asks for its own,
			// and then a hundredth over that and two pages.
			var disk int64 = 1 << 40
			release, clearing := func() {}, false
			var log bytes.Buffer
			handler := onMessage{slog.NewTextHandler(&log, nil), func(msg string) {
				if strings.HasPrefix(msg, comes) {
					release = hold(t, db)
				}
				clearing = clearing || strings.HasPrefix(msg, "clearing the deleted names")
			}}
			cfg, err := load([]string{"-remove-banned"}, env("SNIFFARR_DB", path), io.Discard)
			require.NoError(t, err)
			cfg.banned.logWait = shortWait
			cfg.banned.free = func(string) (int64, error) {
				if clearing {
					clearing = false
					beside, temp, err := s.ClearMinimum(ctx)
					require.NoError(t, err)
					disk = filesSize(t, dir) + beside + temp + 1<<13
				}
				return disk - filesSize(t, dir), nil
			}
			err = run(ctx, cfg, slog.New(handler))
			release()
			require.ErrorIs(t, err, store.ErrLogHeld)
			require.ErrorContains(t, err, "not enough free room")
			require.NotContains(t, log.String(), "rewriting the database with VACUUM")
			require.LessOrEqual(t, filesSize(t, dir), disk, "no more than the disk has")

			main := func() int64 {
				fi, err := os.Stat(path)
				require.NoError(t, err)
				return fi.Size()
			}
			before, free := main(), disk-filesSize(t, dir)
			require.NoError(t, s.EmptyLog(ctx))
			require.LessOrEqual(t, main()-before, free, "writing the -wal back fits")
		})
	}
}

// Beside a reader, a writer has brought the -wal to near the end of a block of
// its index. VACUUM would add a block, more than a hundredth of a small
// database, and does not begin without the room for it.
func TestRemoveBannedBesideALongLogDoesNotFillTheDiskInVacuum(t *testing.T) {
	ctx := context.Background()
	path, db, s := bannedDB(t)
	dir := filepath.Dir(path)
	t.Setenv("SQLITE_TMPDIR", dir)
	storeHeat(t, db, s, 3000, 3000)

	release, last := func() {}, false
	handler := onMessage{slog.NewTextHandler(io.Discard, nil), func(msg string) {
		switch {
		case strings.HasPrefix(msg, "reading every stored name"):
			release = hold(t, db)
		case strings.HasPrefix(msg, "clearing the deleted names"):
			for wal := int64(0); wal < 3900*(4096+24); {
				_, err := db.W.ExecContext(ctx, "UPDATE torrent_releases SET size = size + 1 WHERE id = 1")
				require.NoError(t, err)
				wal, err = db.WALSize()
				require.NoError(t, err)
			}
		case strings.HasPrefix(msg, "optimizing the full-text index"):
			last = true
		}
	}}
	cfg, err := load([]string{"-remove-banned"}, env("SNIFFARR_DB", path), io.Discard)
	require.NoError(t, err)
	cfg.banned.logWait = shortWait
	// The disk has all the room until the look before VACUUM, and then twice
	// the database with a hundredth to spare, and 16 KiB.
	var disk, size int64 = 1 << 40, 0
	cfg.banned.free = func(string) (int64, error) {
		if last {
			last = false
			var err error
			_, size, err = s.ClearMinimum(ctx)
			require.NoError(t, err)
			disk = filesSize(t, dir) + 2*size + 1<<14
		}
		return disk - filesSize(t, dir), nil
	}
	err = run(ctx, cfg, slog.New(handler))
	release()
	require.ErrorIs(t, err, store.ErrLogHeld)
	require.LessOrEqual(t, filesSize(t, dir), disk-size, "no more than the disk has beside VACUUM's copy")
	require.ErrorContains(t, err, "not enough free room")
}

// A reader that comes once the removal has begun stops it while there is room
// left to empty the -wal, so that a run after it finishes.
func TestRunBannedLogGrows(t *testing.T) {
	path, db, s := bannedDB(t)
	t.Setenv("SQLITE_TMPDIR", filepath.Dir(path))
	storeBanned(t, db, s)
	require.NoError(t, s.EmptyLog(context.Background()))
	for _, tt := range []struct {
		name string
		// short is the first time the free room is short, of the three it is
		// asked: at the start, before the one delete and before clearing.
		short int
		want  string
		gone  bool
	}{
		{"deleting", 2, "run -remove-banned again to finish: too little free room left", false},
		{"clearing", 3, "run -remove-banned again: not enough free room", true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			cfg, err := load([]string{"-remove-banned"}, env("SNIFFARR_DB", path), io.Discard)
			require.NoError(t, err)
			cfg.banned.logWait = shortWait
			release := func() {}
			asked := 0
			cfg.banned.free = func(string) (int64, error) {
				asked++
				if asked == 2 {
					release = hold(t, db)
				}
				if asked < tt.short {
					return 1 << 40, nil
				}
				return 1, nil
			}
			var log bytes.Buffer
			err = run(context.Background(), cfg, slog.New(slog.NewTextHandler(&log, nil)))
			release()
			require.ErrorContains(t, err, tt.want)
			require.ErrorContains(t, err, "-wal")
			require.Equal(t, tt.gone, strings.Contains(log.String(), `msg="removed from the database" torrents=1`), log.String())
		})
	}
	log, err := runWith(t, "-remove-banned", path, "")
	require.NoError(t, err)
	require.Contains(t, log, "tombstones=0")
}

// The directory is the one SQLite picks for the copy a VACUUM writes.
func TestSQLiteTempDir(t *testing.T) {
	named, other := t.TempDir(), t.TempDir()
	t.Setenv("SQLITE_TMPDIR", named)
	t.Setenv("TMPDIR", other)
	require.Equal(t, named, sqliteTempDir())
	t.Setenv("SQLITE_TMPDIR", filepath.Join(named, "absent"))
	require.Equal(t, other, sqliteTempDir())
}

// A query the rule refuses is counted and removed as a number of its own.
func TestRunBannedSearches(t *testing.T) {
	ctx := context.Background()
	path, _, s := bannedDB(t)
	query := strings.ToLower(rulestest.BannedName())
	_, err := s.RecordSearch(ctx, store.TypeMovie, query, nil, time.Now())
	require.NoError(t, err)

	for _, tt := range []struct{ flag, want string }{
		{"-count-banned", `msg="banned in the database" torrents=0 releases=0 listings=0 events=0 journal=0 searches=1 matches=0`},
		{"-remove-banned", `msg="removed from the database" torrents=0 releases=0 listings=0 events=0 journal=0 searches=1 matches=0`},
		{"-count-banned", `searches=0 matches=0`},
	} {
		log, err := runWith(t, tt.flag, path, "")
		require.NoError(t, err)
		require.Contains(t, log, tt.want)
		require.NotContains(t, strings.ToLower(log), query)
	}
}

// A removal cut short is finished by the next run.
func TestRunBannedAfterOneCutShort(t *testing.T) {
	path, db, s := bannedDB(t)
	storeBanned(t, db, s)
	cfg, err := load([]string{"-remove-banned"}, env("SNIFFARR_DB", path), io.Discard)
	require.NoError(t, err)
	asked := 0
	cfg.banned.free = func(string) (int64, error) {
		if asked++; asked > 1 {
			return 1, nil
		}
		return 1 << 40, nil
	}
	require.ErrorIs(t, run(context.Background(), cfg, slog.New(slog.DiscardHandler)), store.ErrNoRoom)
	for _, removed := range []string{"torrents=1 releases=1", "torrents=0 releases=0"} {
		log, err := runWith(t, "-remove-banned", path, "")
		require.NoError(t, err)
		require.Contains(t, log, `msg="removed from the database" `+removed)
	}
}

// A run after one held at its end asks for the free room before it deletes.
func TestNothingDeletedWithoutRoomAfterAHeldRun(t *testing.T) {
	ctx := context.Background()
	path, db, s := bannedDB(t)
	t.Setenv("SQLITE_TMPDIR", t.TempDir())
	storeBanned(t, db, s)
	remove := func(free func(string) (int64, error)) (string, error) {
		cfg, err := load([]string{"-remove-banned"}, env("SNIFFARR_DB", path), io.Discard)
		require.NoError(t, err)
		cfg.banned.logWait = shortWait
		cfg.banned.free = free
		var log bytes.Buffer
		err = run(ctx, cfg, slog.New(slog.NewTextHandler(&log, nil)))
		return log.String(), err
	}
	// A reader comes once the run is deleting, so its end is held.
	release, asked := func() {}, 0
	_, err := remove(func(string) (int64, error) {
		if asked++; asked == 2 {
			release = hold(t, db)
		}
		return 1 << 40, nil
	})
	require.ErrorIs(t, err, store.ErrLogHeld)
	release()

	_, err = s.RecordSearch(ctx, store.TypeMovie, strings.ToLower(rulestest.BannedName()), nil, time.Now())
	require.NoError(t, err)
	log, err := remove(func(string) (int64, error) { return 1, nil })
	require.ErrorContains(t, err, "not enough free room")
	require.NotContains(t, log, `msg="removed from`, "nothing is deleted without the room")
}
