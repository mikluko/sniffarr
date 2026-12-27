package main

import (
	"bytes"
	"context"
	"database/sql"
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

func runWith(t *testing.T, flag, path, seeds string) (string, error) {
	t.Helper()
	cfg, err := load([]string{flag, "-probe-dir", seeds}, env("SNIFFARR_DB", path), io.Discard)
	require.NoError(t, err)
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
