package store

import (
	"context"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"

	"sarak.sh/mikluko/libarr/database"
)

func TestMigrateClassifyRefusals(t *testing.T) {
	ctx := context.Background()
	db, err := database.Open(ctx, filepath.Join(t.TempDir(), "test.db"), database.Options{Service: "sniffarr"})
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, db.Close()) })
	migrateBefore(t, db, "migrations/036")

	reasons := []string{
		"typesafe: 402 Payment Required: insufficient credit",
		"typesafe: 403 Forbidden: key budget spent",
		"typesafe: 400 Bad Request: malformed torrent",
		"typesafe: 404 Not Found: wrong model",
		"typesafe: 408 Request Timeout: endpoint timeout",
		"typesafe: 413 Request Entity Too Large: oversized torrent",
		"typesafe: 422 Unprocessable Entity: unprocessable torrent",
	}
	for i, reason := range reasons {
		id := int64(i + 1)
		hash := Hash{byte(id)}
		_, err := db.W.ExecContext(ctx, `INSERT INTO torrent_releases
			(id, infohash, name, size, file_count, discovery, first_seen, last_seen, classified_at, classify_error)
			VALUES (?, ?, 't', 1, 0, 'sample', 0, 0, 100, ?)`, id, hash[:], reason)
		require.NoError(t, err)
		_, err = db.W.ExecContext(ctx, "INSERT INTO torrent_audio (torrent_id, language, marker, script_hint) VALUES (?, 'ru', 0, 1)", id)
		require.NoError(t, err)
	}

	s, err := New(ctx, db, Options{Languages: []string{"ru"}})
	require.NoError(t, err)
	pending, err := s.Unclassified(ctx, 0, 10, 1)
	require.NoError(t, err)
	require.Len(t, pending, 4)
	for i, id := range []int64{1, 2, 4, 5} {
		require.Equal(t, id, pending[i].ID, "every refusal except 400, 413 and 422 is retried")
	}

	var cleared int
	require.NoError(t, db.R.QueryRowContext(ctx, `SELECT count(*) FROM torrent_releases
		WHERE id IN (1, 2, 4, 5) AND classified_at IS NULL AND classify_error IS NULL`).Scan(&cleared))
	require.Equal(t, 4, cleared)
	for _, id := range []int64{3, 6, 7} {
		r, err := s.Get(ctx, Hash{byte(id)})
		require.NoError(t, err)
		require.True(t, r.Classified, "a refusal about the torrent stays written off")
		var reason string
		require.NoError(t, db.R.QueryRowContext(ctx, "SELECT classify_error FROM torrent_releases WHERE id = ?", id).Scan(&reason))
		require.Equal(t, reasons[id-1], reason)
	}
}
