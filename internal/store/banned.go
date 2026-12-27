package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"net/url"
	"slices"
	"strings"
	"time"

	"sarak.sh/mikluko/sniffarr/internal/rules"
)

// bannedBatch is how many releases or journal entries one statement of a
// search for banned names reads.
const bannedBatch = 5000

// BannedCounts is what a database holds of banned torrents: those
// rules.IsBanned matches a name of, whether a release's name, a stored file's
// path, the path its probe read, a title a source, Radarr or Sonarr gave, or
// any of these in a journal entry, and the stored releases rules.BannedVersion
// refused. A stored release that is rules.TooLong is not banned by its name or
// a path. It counts too the queries and title keys rules.IsBanned matches that
// are kept apart from those torrents.
type BannedCounts struct {
	// Torrents is how many infohashes are one of those.
	Torrents int
	// Releases, Listings, Events and Journal are the stored releases of
	// those infohashes, the Torznab listings, the Radarr and Sonarr events
	// and the journal entries to remove with them. Journal has also the
	// entries of other infohashes with a banned search query.
	Releases, Listings, Events, Journal int
	// Searches is how many recorded TMDB searches have a banned query, and
	// Matches how many TMDB matches are of a banned title key no release has.
	Searches, Matches int
	// Probed is how many of the infohashes were handed to a prober, and
	// Downloaded how many a probe downloaded piece data of, and so seeded,
	// as far as the journal and the probe records reach.
	Probed, Downloaded int
}

// bannedRows is what a search for banned names found.
type bannedRows struct {
	hashes map[Hash]bool
	// events are the rows of arr_events with such a title and no infohash.
	events []int64
	// queried are the journal entries of other infohashes with such a query.
	queried []queriedEntry
	// searches are the rows of tmdb_searches with such a query.
	searches []recordedSearch
	// matches are the title keys of tmdb_matches with such a title that no
	// release has.
	matches []string
}

type queriedEntry struct {
	id   int64
	hash Hash
}

type recordedSearch struct{ kind, query string }

// CountBanned counts what the database at path holds of banned torrents. It
// only reads: it neither migrates the database nor writes to it.
func CountBanned(ctx context.Context, path string) (BannedCounts, error) {
	q := url.Values{"mode": {"ro"}, "_pragma": {"busy_timeout(10000)", "query_only(1)"}}
	db, err := sql.Open("sqlite", "file:"+path+"?"+q.Encode())
	if err != nil {
		return BannedCounts{}, err
	}
	defer db.Close()
	found, err := findBanned(ctx, db)
	if err != nil {
		return BannedCounts{}, err
	}
	return countBanned(ctx, db, found)
}

// RemoveBanned deletes what BannedCounts counts, journaling nothing, and
// refuses the infohashes of the banned torrents as Refuse does. It gives plan
// what it is about to delete before it deletes any of it, and returns what it
// deleted, also when an error, ErrNoRoom among them, stops it partway. So does
// an error of room, which is asked before each transaction unless it is nil.
func (s *Store) RemoveBanned(ctx context.Context, at time.Time, plan func(BannedCounts), room func() error) (done BannedCounts, err error) {
	defer func() { err = noRoom(err) }()
	found, err := findBanned(ctx, s.r)
	if err != nil {
		return done, err
	}
	counts, err := countBanned(ctx, s.r, found)
	if err != nil {
		return done, err
	}
	plan(counts)
	tx := func(f func(*sql.Tx) error) error {
		if room != nil {
			if err := room(); err != nil {
				return err
			}
		}
		return s.tx(ctx, f)
	}
	for h := range found.hashes {
		var removed BannedCounts
		if err := tx(func(tx *sql.Tx) error {
			var err error
			if removed, err = countBanned(ctx, tx, bannedRows{hashes: map[Hash]bool{h: true}}); err != nil {
				return err
			}
			return removeBanned(ctx, tx, h, at)
		}); err != nil {
			return done, err
		}
		done.add(removed)
	}
	return done, removeStrays(ctx, tx, found, &done)
}

// removeStrays deletes the rows found has apart from its torrents, each in a
// transaction of tx, adding each to done.
func removeStrays(ctx context.Context, tx func(func(*sql.Tx) error) error, found bannedRows, done *BannedCounts) error {
	remove := func(count *int, stmt string, args ...any) error {
		err := tx(func(tx *sql.Tx) error {
			_, err := tx.ExecContext(ctx, stmt, args...)
			return err
		})
		if err == nil {
			*count++
		}
		return err
	}
	for _, id := range found.events {
		if err := remove(&done.Events, "DELETE FROM arr_events WHERE id = ?", id); err != nil {
			return err
		}
	}
	for _, e := range found.queried {
		if err := remove(&done.Journal, "DELETE FROM torrent_journal WHERE id = ?", e.id); err != nil {
			return err
		}
	}
	for _, q := range found.searches {
		if err := remove(&done.Searches, "DELETE FROM tmdb_searches WHERE kind = ? AND query = ?", q.kind, q.query); err != nil {
			return err
		}
	}
	for _, key := range found.matches {
		if err := remove(&done.Matches, "DELETE FROM tmdb_matches WHERE title_key = ?", key); err != nil {
			return err
		}
	}
	return nil
}

func (c *BannedCounts) add(o BannedCounts) {
	c.Torrents += o.Torrents
	c.Releases += o.Releases
	c.Listings += o.Listings
	c.Events += o.Events
	c.Journal += o.Journal
	c.Searches += o.Searches
	c.Matches += o.Matches
	c.Probed += o.Probed
	c.Downloaded += o.Downloaded
}

// findBanned reads q for the names, titles and queries rules.IsBanned matches,
// and adds the refused releases. A release's probed path is judged apart from
// its files: counted among them it could take them past rules.MaxText, and a
// TooLong release is not banned.
func findBanned(ctx context.Context, q querier) (bannedRows, error) {
	found := bannedRows{hashes: map[Hash]bool{}}
	tooLong := map[Hash]bool{}
	err := eachBatched(ctx, q, `SELECT id, infohash, name, (SELECT json_group_array(path) FROM torrent_files WHERE torrent_id = t.id),
			(SELECT path FROM probe_releases WHERE torrent_id = t.id)
		FROM torrent_releases t WHERE id > ? ORDER BY id LIMIT ?`, func(rows *sql.Rows) (int64, error) {
		var id int64
		var b, list []byte
		var name string
		var probed sql.NullString
		if err := rows.Scan(&id, &b, &name, &list, &probed); err != nil {
			return id, err
		}
		var paths []string
		if err := json.Unmarshal(list, &paths); err != nil {
			return id, err
		}
		files := make([]rules.File, len(paths))
		for i, p := range paths {
			files[i].Path = p
		}
		switch rules.Judge(name, files).Reason() {
		case rules.Banned:
			found.hashes[Hash(b)] = true
		case rules.TooLong:
			tooLong[Hash(b)] = true
		default:
			if rules.IsBanned(probed.String) {
				found.hashes[Hash(b)] = true
			}
		}
		return id, nil
	})
	if err != nil {
		return found, err
	}
	if err := findJournaled(ctx, q, &found, tooLong); err != nil {
		return found, err
	}
	err = eachOn(ctx, q, func(rows *sql.Rows) error {
		var id int64
		var b []byte
		var title string
		if err := rows.Scan(&id, &b, &title); err != nil || !rules.IsBanned(title) {
			return err
		}
		if len(b) == len(Hash{}) {
			found.hashes[Hash(b)] = true
		} else {
			found.events = append(found.events, id)
		}
		return nil
	}, `SELECT 0, infohash, title FROM torznab_listings
		UNION ALL SELECT id, infohash, title FROM arr_events WHERE title IS NOT NULL`)
	if err != nil {
		return found, err
	}
	if err := addRefused(ctx, q, found); err != nil {
		return found, err
	}
	// The whole journal of a banned torrent goes with it.
	found.queried = slices.DeleteFunc(found.queried, func(e queriedEntry) bool { return found.hashes[e.hash] })
	return found, findTMDB(ctx, q, &found)
}

// findJournaled adds to found the infohashes the journal of q has a banned
// name of, and the entries with a banned search query.
func findJournaled(ctx context.Context, q querier, found *bannedRows, tooLong map[Hash]bool) error {
	return eachBatched(ctx, q, `SELECT id, infohash, json_extract(detail, '$.name'), json_extract(detail, '$.title'),
			json_extract(detail, '$.path'), json_extract(detail, '$.query')
		FROM torrent_journal WHERE id > ? ORDER BY id LIMIT ?`, func(rows *sql.Rows) (int64, error) {
		var id int64
		var b []byte
		var name, title, path, query sql.NullString
		if err := rows.Scan(&id, &b, &name, &title, &path, &query); err != nil {
			return id, err
		}
		// Of a name that is too long the journal keeps the beginning.
		own := !tooLong[Hash(b)] && (rules.IsBanned(name.String) || rules.IsBanned(path.String))
		if own || rules.IsBanned(title.String) {
			found.hashes[Hash(b)] = true
		}
		if rules.IsBanned(query.String) {
			found.queried = append(found.queried, queriedEntry{id, Hash(b)})
		}
		return id, nil
	})
}

// findTMDB adds to found the recorded TMDB searches with a banned query, and
// the matches of a banned title no release has.
func findTMDB(ctx context.Context, q querier, found *bannedRows) error {
	err := eachOn(ctx, q, func(rows *sql.Rows) error {
		var r recordedSearch
		if err := rows.Scan(&r.kind, &r.query); err != nil || !rules.IsBanned(r.query) {
			return err
		}
		found.searches = append(found.searches, r)
		return nil
	}, "SELECT kind, query FROM tmdb_searches")
	if err != nil {
		return err
	}
	return eachOn(ctx, q, func(rows *sql.Rows) error {
		var key string
		if err := rows.Scan(&key); err != nil {
			return err
		}
		// The title follows the key's "s:" or "y:".
		if _, title, _ := strings.Cut(key, ":"); rules.IsBanned(title) {
			found.matches = append(found.matches, key)
		}
		return nil
	}, "SELECT title_key FROM tmdb_matches m WHERE NOT EXISTS (SELECT 1 FROM torrent_releases r WHERE r.title_key = m.title_key)")
}

// eachBatched passes the rows of a query for those above an ID, in its order,
// up to a limit, to row, which returns the row's ID: bannedBatch rows a
// statement, so that none holds the database's log back for long.
func eachBatched(ctx context.Context, q querier, query string, row func(*sql.Rows) (int64, error)) error {
	for after := int64(0); ; {
		last := after
		err := eachOn(ctx, q, func(rows *sql.Rows) error {
			var err error
			last, err = row(rows)
			return err
		}, query, after, bannedBatch)
		if err != nil || last == after {
			return err
		}
		after = last
	}
}

// addRefused adds to found the stored releases rules.BannedVersion refused: a
// refusal keeps no name, and the one it was made for may not be stored. A
// database CountBanned reads may lack the table of refusals.
func addRefused(ctx context.Context, q querier, found bannedRows) error {
	var kept bool
	if err := eachOn(ctx, q, func(rows *sql.Rows) error { return rows.Scan(&kept) },
		"SELECT EXISTS (SELECT 1 FROM sqlite_master WHERE name = 'ingest_refused')"); err != nil || !kept {
		return err
	}
	return eachOn(ctx, q, func(rows *sql.Rows) error {
		var b []byte
		if err := rows.Scan(&b); err != nil {
			return err
		}
		found.hashes[Hash(b)] = true
		return nil
	}, "SELECT t.infohash FROM ingest_refused r JOIN torrent_releases t ON t.infohash = r.infohash WHERE r.version = ?", rules.BannedVersion)
}

func countBanned(ctx context.Context, q querier, found bannedRows) (BannedCounts, error) {
	c := BannedCounts{Torrents: len(found.hashes), Events: len(found.events), Journal: len(found.queried),
		Searches: len(found.searches), Matches: len(found.matches)}
	for h := range found.hashes {
		err := eachOn(ctx, q, func(rows *sql.Rows) error {
			var releases, listings, events, journal int
			var probed, downloaded bool
			if err := rows.Scan(&releases, &listings, &events, &journal, &probed, &downloaded); err != nil {
				return err
			}
			c.Releases += releases
			c.Listings += listings
			c.Events += events
			c.Journal += journal
			if probed {
				c.Probed++
			}
			if downloaded {
				c.Downloaded++
			}
			return nil
		}, `SELECT
			(SELECT count(*) FROM torrent_releases WHERE infohash = ?1),
			(SELECT count(*) FROM torznab_listings WHERE infohash = ?1),
			(SELECT count(*) FROM arr_events WHERE infohash = ?1),
			(SELECT count(*) FROM torrent_journal WHERE infohash = ?1),
			EXISTS (SELECT 1 FROM torrent_journal WHERE infohash = ?1 AND kind IN ('`+JournalProbeLeased+`', '`+JournalProbed+`'))
				OR EXISTS (SELECT 1 FROM torrent_releases t JOIN probe_releases p ON p.torrent_id = t.id WHERE t.infohash = ?1 AND p.probed_at IS NOT NULL),
			EXISTS (SELECT 1 FROM torrent_journal WHERE infohash = ?1 AND kind = '`+JournalProbed+`' AND json_extract(detail, '$.downloaded') > 0)
				OR EXISTS (SELECT 1 FROM torrent_releases t JOIN probe_releases p ON p.torrent_id = t.id WHERE t.infohash = ?1 AND p.downloaded > 0)`, h[:])
		if err != nil {
			return c, fmt.Errorf("count: %w", err)
		}
	}
	return c, nil
}

// removeBanned deletes what the store holds of h, with the match of its
// title key when no other release has it, and refuses h.
func removeBanned(ctx context.Context, tx *sql.Tx, h Hash, at time.Time) error {
	var id int64
	var key sql.NullString
	err := tx.QueryRowContext(ctx, "SELECT id, title_key FROM torrent_releases WHERE infohash = ?", h[:]).Scan(&id, &key)
	switch {
	case ignoreNoRows(err) != nil:
		return err
	case err == nil:
		for _, stmt := range []string{"DELETE FROM torrent_releases_fts WHERE rowid = ?", "DELETE FROM torrent_releases WHERE id = ?"} {
			if _, err := tx.ExecContext(ctx, stmt, id); err != nil {
				return err
			}
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM tmdb_matches WHERE title_key = ?1
			AND NOT EXISTS (SELECT 1 FROM torrent_releases WHERE title_key = ?1)`, key); err != nil {
			return err
		}
	}
	for _, stmt := range []string{
		"DELETE FROM torznab_listings WHERE infohash = ?",
		"DELETE FROM arr_events WHERE infohash = ?",
		"DELETE FROM torrent_journal WHERE infohash = ?",
	} {
		if _, err := tx.ExecContext(ctx, stmt, h[:]); err != nil {
			return err
		}
	}
	_, err = refuse(ctx, tx, h, rules.BannedVersion, at)
	return err
}
