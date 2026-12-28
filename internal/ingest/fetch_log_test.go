package ingest

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"sarak.sh/mikluko/libarr/database"
	"sarak.sh/mikluko/sniffarr/internal/store"
)

// Fetch results come in while another process empties the -wal beside a reader.
func TestResultIsStoredWhileTheLogIsEmptied(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	f := newIntakeFixture(t)
	bs := make([]byte, 250)
	for i := range bs {
		bs[i] = byte(i + 1)
	}
	f.order(t, store.PrioritySample, bs...)
	require.Len(t, f.take(t, 1, len(bs)), len(bs))
	require.NoError(t, f.s.result(ctx, 1, torrentResult(1, "Heat.1995.1080p.BluRay")))
	var seq int
	var name, path string
	require.NoError(t, f.db.R.QueryRow("PRAGMA database_list").Scan(&seq, &name, &path))
	other, err := database.Open(ctx, path, database.Options{Service: "sniffarr"})
	require.NoError(t, err)
	t.Cleanup(func() { _ = other.Close() })
	run, err := store.New(ctx, other, store.Options{LogWait: 2 * time.Minute})
	require.NoError(t, err)
	reader, err := f.db.R.BeginTx(ctx, nil)
	require.NoError(t, err)
	var n int
	require.NoError(t, reader.QueryRow("SELECT count(*) FROM torrent_releases").Scan(&n))

	emptied := make(chan error, 1)
	go func() { emptied <- run.EmptyLog(ctx) }()
	// Long enough for several tries of the longest kind.
	time.AfterFunc(35*time.Second, func() { _ = reader.Rollback() })
	var longest time.Duration
	for b := byte(2); len(emptied) == 0; b++ {
		start := time.Now()
		err := f.s.result(ctx, 1, torrentResult(b, "Heat.1995.1080p.BluRay"))
		longest = max(longest, time.Since(start))
		require.NoError(t, err, "result %d waited %s", b, time.Since(start))
		time.Sleep(200 * time.Millisecond)
	}
	require.NoError(t, <-emptied)
	t.Logf("the longest wait was %s", longest)
}
