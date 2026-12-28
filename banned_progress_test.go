package main

import (
	"bytes"
	"context"
	"database/sql"
	"log/slog"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/require"

	"sarak.sh/mikluko/sniffarr/internal/rules/rulestest"
	"sarak.sh/mikluko/sniffarr/internal/store"
)

// lockedLog is a log the reporter writes and its test takes.
type lockedLog struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (l *lockedLog) Write(b []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.buf.Write(b)
}

// take returns what was written since the last take.
func (l *lockedLog) take() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	s := l.buf.String()
	l.buf.Reset()
	return s
}

// The reading says where it is at every interval, moved or not, and nothing
// once it is stopped.
func TestReportReading(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var log lockedLog
		var p store.BannedProgress
		logger := slog.New(slog.NewTextHandler(&log, nil))
		stop := repeat(time.Minute, func() { logProgress(logger, &p) })
		defer stop()
		lines := func() []string {
			time.Sleep(time.Minute)
			synctest.Wait()
			return strings.Split(strings.TrimSpace(log.take()), "\n")
		}
		time.Sleep(time.Second)

		requireLine(t, lines(), `msg="counting the stored names, to say how many there are to read"`)
		p.Stored.Store(1000)
		p.Read.Store(400)
		p.Torrents.Store(2)
		for range 2 {
			requireLine(t, lines(), `msg="reading the stored names" read=400 of=1000 torrents=2`)
		}
		p.Read.Store(1000)
		p.Counted.Store(1)
		requireLine(t, lines(), `msg="counting what is stored of the banned torrents" counted=1 torrents=2`)

		stop()
		stop()
		time.Sleep(time.Hour)
		require.Empty(t, log.take())
	})
}

// hookedLog is a log that shows its test each line as it is written.
type hookedLog struct {
	lockedLog
	seen func(line string)
}

func (l *hookedLog) Write(b []byte) (int, error) {
	l.seen(string(b))
	return l.lockedLog.Write(b)
}

// A removal says how far its deleting has come, the torrents and the rows apart
// from them counted alike, and nothing of it once that has ended.
func TestRemovalSaysHowFarItHasDeleted(t *testing.T) {
	ctx := context.Background()
	path, db, s := bannedDB(t)
	storeBanned(t, db, s)
	// An event without an infohash is a row apart from the torrents.
	_, err := s.RecordArr(ctx, store.ArrEvent{App: store.AppRadarr, Event: store.EventGrab, Key: "a", Title: "Holiday", At: time.Now()}, time.Now())
	require.NoError(t, err)
	_, err = db.W.ExecContext(ctx, "UPDATE arr_events SET title = ?", rulestest.BannedName())
	require.NoError(t, err)
	other, err := sql.Open("sqlite", "file:"+path+"?_txlock=immediate")
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, other.Close()) })

	// The write lock is held from before the first delete until the removal has
	// said where it is, or for so long that it evidently will not.
	var release func()
	log := &hookedLog{seen: func(line string) {
		switch {
		case strings.Contains(line, `msg="deleting from the database"`):
			tx, err := other.Begin()
			require.NoError(t, err)
			release = sync.OnceFunc(func() { _ = tx.Rollback() })
			time.AfterFunc(5*time.Second, release)
		case strings.Contains(line, `msg="deleting what is banned" done=0 of=2`):
			release()
		}
	}}
	cfg := bannedConfig{remove: true, db: path, every: 10 * time.Millisecond}
	require.NoError(t, runBanned(ctx, cfg, slog.New(slog.NewTextHandler(log, nil))))

	said := log.take()
	requireInOrder(t, said, `msg="deleting from the database"`, `msg="deleting what is banned" done=0 of=2`,
		`msg="removed from the database"`)
	_, after, _ := strings.Cut(said, `msg="removed from the database"`)
	require.NotContains(t, after, `msg="deleting what is banned"`)
}

func requireLine(t *testing.T, lines []string, want string) {
	t.Helper()
	require.Len(t, lines, 1)
	require.Contains(t, lines[0], want)
}
