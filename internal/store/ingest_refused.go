package store

import (
	"context"
	"database/sql"
	"fmt"
	"time"

	"sarak.sh/mikluko/sniffarr/internal/rules"
)

// Refuse remembers a hash, stored or not, as refused by a version of
// rules.IsBanned, and journals nothing. Only the refusals of
// rules.BannedVersion reject a hash: one another version refused is screened
// again when it is next seen. It reports false when the hash is rejected
// already.
func (s *Store) Refuse(ctx context.Context, h Hash, version int, at time.Time) (bool, error) {
	var refused bool
	err := s.tx(ctx, func(tx *sql.Tx) error {
		var err error
		refused, err = refuse(ctx, tx, h, version, at)
		return err
	})
	return refused, err
}

func refuse(ctx context.Context, tx *sql.Tx, h Hash, version int, at time.Time) (bool, error) {
	return inserted(tx.ExecContext(ctx, `INSERT INTO ingest_refused (version, infohash, refused_at)
		SELECT ?1, ?2, ?3 WHERE NOT `+isRejected("?2")+` ON CONFLICT DO NOTHING`, version, h[:], at.Unix()))
}

// inserted reports whether a statement inserted a row.
func inserted(res sql.Result, err error) (bool, error) {
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	return n > 0, err
}

// isRefused is the SQL condition that rules.BannedVersion refused the
// infohash an expression gives.
func isRefused(infohash string) string {
	return fmt.Sprintf("EXISTS (SELECT 1 FROM ingest_refused WHERE version = %d AND infohash = %s)", rules.BannedVersion, infohash)
}

// isRejected is the SQL condition that the infohash an expression gives is
// rejected, for whatever reason.
func isRejected(infohash string) string {
	return "(EXISTS (SELECT 1 FROM ingest_rejected WHERE infohash = " + infohash + ") OR " + isRefused(infohash) + ")"
}
