package sources

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"

	"sarak.sh/mikluko/sniffarr/internal/rules/rulestest"
	"sarak.sh/mikluko/sniffarr/internal/store"
)

func TestRecordBanned(t *testing.T) {
	ctx := context.Background()
	f := setup(t)
	l := store.Listing{Source: "spidarr", Hash: store.Hash{1}, Title: rulestest.BannedName()}
	for _, want := range []string{Rejected, Duplicate} {
		got, err := f.rec.Record(ctx, l)
		require.NoError(t, err)
		require.Equal(t, want, got)
	}
	require.Empty(t, f.queue.queued())
	recorded, err := f.store.Listings(ctx, l.Hash)
	require.NoError(t, err)
	require.Empty(t, recorded)
	require.Empty(t, journal(t, f.store, l.Hash))
	held, err := f.store.Screen(ctx, []store.Hash{l.Hash}, t0)
	require.NoError(t, err)
	require.True(t, held[l.Hash].Rejected)
}
