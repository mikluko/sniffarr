package store

import (
	"context"
	"database/sql"
	"slices"
	"time"

	"sarak.sh/mikluko/sniffarr/internal/rules"
)

// Reject remembers a hash as rejected for reason, or for rules.Banned when
// rules.IsBanned matches the name as far as the journal keeps it; the torrent's
// name and size go to the journal, neither for rules.Banned and no name for
// rules.TooLong. It reports false when the hash is rejected already, or stored
// and reason is not rules.Banned.
func (s *Store) Reject(ctx context.Context, h Hash, reason rules.Reason, name string, size int64, at time.Time) (bool, error) {
	if reason != rules.TooLong && rules.IsBanned(clip(name)) {
		reason = rules.Banned
	}
	var rejected bool
	err := s.tx(ctx, func(tx *sql.Tx) error {
		var stored bool
		if err := tx.QueryRowContext(ctx, "SELECT EXISTS (SELECT 1 FROM torrent_releases WHERE infohash = ?)", h[:]).Scan(&stored); err != nil || stored && reason != rules.Banned {
			return err
		}
		var err error
		if rejected, err = reject(ctx, tx, h, reason, at); err != nil || !rejected {
			return err
		}
		detail := Detail("reason", string(reason), "name", name, "size", size)
		switch reason {
		case rules.Banned:
			detail = Detail("reason", string(reason))
		case rules.TooLong:
			detail = Detail("reason", string(reason), "size", size)
		}
		return journal(ctx, tx, h, at, JournalFetched, "rejected", detail)
	})
	return rejected, err
}

// reject remembers h as rejected for reason, for rules.Banned as refused by
// rules.BannedVersion, and reports whether it was not rejected already.
func reject(ctx context.Context, tx *sql.Tx, h Hash, reason rules.Reason, at time.Time) (bool, error) {
	if reason == rules.Banned {
		return refuse(ctx, tx, h, rules.BannedVersion, at)
	}
	return inserted(tx.ExecContext(ctx, `INSERT INTO ingest_rejected (infohash, reason, rejected_at)
		SELECT ?1, ?2, ?3 WHERE NOT `+isRejected("?1"), h[:], string(reason), at.Unix()))
}

// rejectTitled rejects h for the verdict on a title a source, Radarr or Sonarr
// gave it, and journals nothing. A title that is TooLong tells nothing of the
// torrent, so a stored one stays. It reports false when it rejected nothing.
func (s *Store) rejectTitled(ctx context.Context, h Hash, reason rules.Reason, at time.Time) (bool, error) {
	var rejected bool
	err := s.tx(ctx, func(tx *sql.Tx) error {
		var stored bool
		if err := tx.QueryRowContext(ctx, "SELECT EXISTS (SELECT 1 FROM torrent_releases WHERE infohash = ?)", h[:]).Scan(&stored); err != nil || stored && reason != rules.Banned {
			return err
		}
		var err error
		rejected, err = reject(ctx, tx, h, reason, at)
		return err
	})
	return rejected, err
}

// storedNames selects, given an infohash, the names the store holds for it:
// the release's, its stored files' paths, the path its probe read when not
// among those, and the titles sources, Radarr and Sonarr gave it.
const storedNames = `SELECT name FROM torrent_releases WHERE infohash = ?1
	UNION ALL SELECT f.path FROM torrent_releases t JOIN torrent_files f ON f.torrent_id = t.id WHERE t.infohash = ?1
	UNION ALL SELECT p.path FROM torrent_releases t JOIN probe_releases p ON p.torrent_id = t.id WHERE t.infohash = ?1
		AND p.path IS NOT NULL AND NOT EXISTS (SELECT 1 FROM torrent_files f WHERE f.torrent_id = t.id AND f.path = p.path)
	UNION ALL SELECT title FROM torznab_listings WHERE infohash = ?1
	UNION ALL SELECT title FROM arr_events WHERE infohash = ?1 AND title IS NOT NULL`

// Admit returns the hashes that are not rejected and of which rules.Judge
// accepts the names the store holds, in their order, whatever kind or source a
// release was given. It refuses the banned ones as Refuse does, and rejects
// those rules.TooLong, which stay stored.
func (s *Store) Admit(ctx context.Context, hashes []Hash, at time.Time) ([]Hash, error) {
	var out []Hash
	err := s.tx(ctx, func(tx *sql.Tx) error {
		var err error
		out, err = admit(ctx, tx, hashes, at)
		return err
	})
	return out, err
}

func admit(ctx context.Context, tx *sql.Tx, hashes []Hash, at time.Time) ([]Hash, error) {
	out := make([]Hash, 0, len(hashes))
	for _, h := range hashes {
		var rejected bool
		if err := tx.QueryRowContext(ctx, "SELECT "+isRejected("?1"), h[:]).Scan(&rejected); err != nil {
			return nil, err
		}
		if rejected {
			continue
		}
		var names []rules.File
		err := eachOn(ctx, tx, func(rows *sql.Rows) error {
			var f rules.File
			if err := rows.Scan(&f.Path); err != nil {
				return err
			}
			names = append(names, f)
			return nil
		}, storedNames, h[:])
		if err != nil {
			return nil, err
		}
		reason := rules.Judge("", names).Reason()
		if reason == rules.Accept {
			out = append(out, h)
			continue
		}
		if _, err := reject(ctx, tx, h, reason, at); err != nil {
			return nil, err
		}
	}
	return slices.Clip(out), nil
}
