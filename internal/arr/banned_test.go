package arr

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"sarak.sh/mikluko/sniffarr/internal/rules/rulestest"
	"sarak.sh/mikluko/sniffarr/internal/store"
)

func TestRecordBanned(t *testing.T) {
	ctx := context.Background()
	f := setup(t)
	got, err := f.rec.Record(ctx, SourceHistory, Event{App: store.AppRadarr, Kind: store.EventGrab, DownloadID: hexOf(1),
		TMDBID: 348, Title: rulestest.BannedName(), At: time.Now()})
	require.NoError(t, err)
	require.Equal(t, Unknown, got)
	require.Empty(t, f.queue.discovery(hash(1)))
	var events int
	require.NoError(t, f.db.R.QueryRowContext(ctx, "SELECT (SELECT count(*) FROM arr_events) + (SELECT count(*) FROM torrent_journal)").Scan(&events))
	require.Zero(t, events)
	held, err := f.rec.Store.Screen(ctx, []store.Hash{hash(1)}, time.Now())
	require.NoError(t, err)
	require.True(t, held[hash(1)].Rejected)
}
