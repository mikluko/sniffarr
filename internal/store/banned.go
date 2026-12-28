package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"slices"
	"strings"
	"sync/atomic"
	"time"

	"sarak.sh/mikluko/sniffarr/internal/rules"
)

// bannedBatch is how many releases or journal entries one statement of a
// search for banned names reads.
const bannedBatch = 1000

// bannedOfHash counts what is stored of the infohash ?1. It reads the journal
// by infohash alone: given a kind too, SQLite, which has no statistics here,
// may read every entry of that kind instead.
const bannedOfHash = `SELECT
		(SELECT count(*) FROM torrent_releases WHERE infohash = ?1),
		(SELECT count(*) FROM torznab_listings WHERE infohash = ?1),
		(SELECT count(*) FROM arr_events WHERE infohash = ?1),
		j.entries,
		j.probed OR EXISTS (SELECT 1 FROM torrent_releases t JOIN probe_releases p ON p.torrent_id = t.id WHERE t.infohash = ?1 AND p.probed_at IS NOT NULL),
		j.downloaded OR EXISTS (SELECT 1 FROM torrent_releases t JOIN probe_releases p ON p.torrent_id = t.id WHERE t.infohash = ?1 AND p.downloaded > 0)
	FROM (SELECT count(*) AS entries,
			coalesce(max(kind IN ('` + JournalProbeLeased + `', '` + JournalProbed + `')), 0) AS probed,
			coalesce(max(kind = '` + JournalProbed + `' AND json_extract(detail, '$.downloaded') > 0), 0) AS downloaded
		FROM torrent_journal WHERE infohash = ?1) j`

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

// BannedProgress is how far CountBanned or RemoveBanned has come. They write
// it while others read it.
type BannedProgress struct {
	// Stored is how many names were stored when the reading began, 0 until
	// they are counted, and Read how many have been read since. A name is one
	// row: a release with its files, a journal entry, a listing, an event, a
	// recorded search or a match. Read passes Stored by what is stored
	// meanwhile, and falls short of it by what is deleted meanwhile.
	Stored, Read atomic.Int64
	// Torrents is how many banned torrents have been found, and Counted for
	// how many of them what is stored has been counted.
	Torrents, Counted atomic.Int64
	// Deletions is how many torrents, and rows apart from them, RemoveBanned
	// has to delete, each in a transaction of its own, 0 until it has planned,
	// and Deleted how many of those transactions have committed.
	Deletions, Deleted atomic.Int64
}

// bannedRows is what a search for banned names found.
type bannedRows struct {
	progress *BannedProgress
	hashes   map[Hash]bool
	// tooLong are the infohashes whose stored release is rules.TooLong.
	tooLong map[Hash]bool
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

// The names rules.IsBanned is asked about, read by the methods of bannedRows
// named after them, of the rows a condition is added for.
const (
	releaseNames = `SELECT id, infohash, name, (SELECT json_group_array(path) FROM torrent_files WHERE torrent_id = t.id),
			(SELECT path FROM probe_releases WHERE torrent_id = t.id)
		FROM torrent_releases t WHERE `
	entryNames = `SELECT id, infohash, json_extract(detail, '$.name'), json_extract(detail, '$.title'),
			json_extract(detail, '$.path'), json_extract(detail, '$.query')
		FROM torrent_journal WHERE `
	listingTitles = "SELECT 0, infohash, title FROM torznab_listings WHERE "
	eventTitles   = "SELECT id, infohash, title FROM arr_events WHERE title IS NOT NULL AND "
	// unreleasedMatches are the rows of tmdb_matches no release has.
	unreleasedMatches = "FROM tmdb_matches m WHERE NOT EXISTS (SELECT 1 FROM torrent_releases r WHERE r.title_key = m.title_key)"
)

// nameCounts count the rows findBanned reads, a statement a table, so that
// none holds the database's log back for long.
var nameCounts = []string{
	"SELECT count(*) FROM torrent_releases",
	"SELECT count(*) FROM torrent_journal",
	"SELECT count(*) FROM torznab_listings",
	"SELECT count(*) FROM arr_events WHERE title IS NOT NULL",
	"SELECT count(*) FROM tmdb_searches",
	"SELECT count(*) " + unreleasedMatches,
}

func newBannedRows() bannedRows {
	return bannedRows{progress: new(BannedProgress), hashes: map[Hash]bool{}, tooLong: map[Hash]bool{}}
}

// read tells progress of one more name read.
func (f *bannedRows) read() {
	f.progress.Read.Add(1)
	f.progress.Torrents.Store(int64(len(f.hashes)))
}

// CountBanned counts what the database at path holds of banned torrents. It
// only reads: it neither migrates the database nor writes to it. It tells
// progress how far it has come, unless that is nil.
func CountBanned(ctx context.Context, path string, progress *BannedProgress) (BannedCounts, error) {
	q := url.Values{"mode": {"ro"}, "_pragma": {"busy_timeout(10000)", "query_only(1)"}}
	db, err := sql.Open("sqlite", "file:"+path+"?"+q.Encode())
	if err != nil {
		return BannedCounts{}, err
	}
	defer db.Close()
	found, err := findBanned(ctx, db, progress)
	if err != nil {
		return BannedCounts{}, err
	}
	counts, _, err := countBanned(ctx, db, found)
	return counts, err
}

// RemoveBanned deletes what BannedCounts counts, journaling nothing, and
// refuses the infohashes of the banned torrents as Refuse does. It gives plan
// what it is about to delete before it deletes any of it, and returns what it
// deleted, also when an error, ErrNoRoom among them, stops it partway. So does
// an error of room, which is asked before each transaction unless it is nil,
// and a second time, with the log emptied, before its error counts.
//
// The names are read before the first transaction, and each transaction judges
// again what it deletes: what is no longer banned by then stays. It tells
// progress, unless nil, how far the reading and then the deleting have come.
func (s *Store) RemoveBanned(ctx context.Context, at time.Time, plan func(BannedCounts), room func() error, progress *BannedProgress) (done BannedCounts, err error) {
	defer func() { err = noRoom(err) }()
	found, err := findBanned(ctx, s.r, progress)
	if err != nil {
		return done, err
	}
	counts, each, err := countBanned(ctx, s.r, found)
	if err != nil {
		return done, err
	}
	strays := found.strays(&done)
	found.progress.Deletions.Store(int64(len(found.hashes) + len(strays)))
	plan(counts)
	if counts == (BannedCounts{}) {
		return done, nil
	}
	err = s.onWriter(ctx, func(conn *sql.Conn) error {
		if err := waitFor(ctx, conn, clearWait); err != nil {
			return err
		}
		tx := s.removalTx(ctx, conn, room)
		for h := range found.hashes {
			var removed BannedCounts
			if err := tx(func(tx *sql.Tx) error {
				banned, err := stillBanned(ctx, tx, h)
				if err != nil || !banned {
					return err
				}
				removed = BannedCounts{Torrents: 1, Probed: each[h].Probed, Downloaded: each[h].Downloaded}
				return removed.remove(ctx, tx, h, at)
			}); err != nil {
				return err
			}
			done.add(removed)
			found.progress.Deleted.Add(1)
		}
		for _, r := range strays {
			var n int64
			if err := tx(func(tx *sql.Tx) (err error) {
				n, err = r.remove(ctx, tx)
				return err
			}); err != nil {
				return err
			}
			*r.count += int(n)
			found.progress.Deleted.Add(1)
		}
		return nil
	})
	return done, err
}

// stillBanned reports whether findBanned would find h now.
func stillBanned(ctx context.Context, tx *sql.Tx, h Hash) (bool, error) {
	found := newBannedRows()
	for _, names := range []struct {
		query string
		read  func(*sql.Rows) (int64, error)
	}{
		{releaseNames + "infohash = ?", found.release},
		{entryNames + "infohash = ?", found.entry},
		{listingTitles + "infohash = ?", found.title},
		{eventTitles + "infohash = ?", found.title},
	} {
		err := eachOn(ctx, tx, func(rows *sql.Rows) error {
			_, err := names.read(rows)
			return err
		}, names.query, h[:])
		if err != nil || found.hashes[h] {
			return found.hashes[h], err
		}
	}
	var refused bool
	err := tx.QueryRowContext(ctx, "SELECT EXISTS (SELECT 1 FROM torrent_releases WHERE infohash = ?1) AND "+isRefused("?1"), h[:]).Scan(&refused)
	return refused, err
}

// removalTx returns what runs each transaction of a removal on conn, asking
// room before it and letting other writers in between.
func (s *Store) removalTx(ctx context.Context, conn *sql.Conn, room func() error) func(func(*sql.Tx) error) error {
	var b breather
	return func(f func(*sql.Tx) error) error {
		if err := b.breathe(ctx); err != nil {
			return err
		}
		if room != nil {
			if err := s.roomBesideEmptyLog(ctx, conn, room); err != nil {
				return err
			}
		}
		tx, err := conn.BeginTx(ctx, nil)
		if err != nil {
			return err
		}
		start := time.Now()
		if err := f(tx); err != nil {
			return errors.Join(err, tx.Rollback())
		}
		err = tx.Commit()
		b.held += time.Since(start)
		return err
	}
}

// roomBesideEmptyLog is room, asked again once the log is emptied when it
// fails: beside a small database, the log SQLite keeps with no reader takes
// more than room may leave it.
func (s *Store) roomBesideEmptyLog(ctx context.Context, conn *sql.Conn, room func() error) error {
	if room() == nil {
		return nil
	}
	if _, err := s.emptier(conn, firstTry).empty(ctx); err != nil {
		return err
	}
	if err := waitFor(ctx, conn, clearWait); err != nil {
		return err
	}
	return room()
}

// stray is a row a removal deletes by itself: with stmt, given args, and with
// name, unless empty, the query of the name to judge again before. SQLite can
// give the ID of a row deleted since to another.
type stray struct {
	count      *int
	name, stmt string
	args       []any
}

// strays are the rows f has apart from its torrents, to be counted in done.
func (f *bannedRows) strays(done *BannedCounts) []stray {
	var all []stray
	for _, id := range f.events {
		all = append(all, stray{&done.Events, "SELECT title FROM arr_events WHERE id = ?", "DELETE FROM arr_events WHERE id = ?", []any{id}})
	}
	for _, e := range f.queried {
		all = append(all, stray{&done.Journal, "SELECT json_extract(detail, '$.query') FROM torrent_journal WHERE id = ?", "DELETE FROM torrent_journal WHERE id = ?", []any{e.id}})
	}
	for _, q := range f.searches {
		all = append(all, stray{&done.Searches, "", "DELETE FROM tmdb_searches WHERE kind = ? AND query = ?", []any{q.kind, q.query}})
	}
	for _, key := range f.matches {
		all = append(all, stray{&done.Matches, "", "DELETE FROM tmdb_matches WHERE title_key = ?1 AND NOT EXISTS (SELECT 1 FROM torrent_releases WHERE title_key = ?1)", []any{key}})
	}
	return all
}

// remove deletes the row if it is there and banned still, and returns how many
// it deleted.
func (r stray) remove(ctx context.Context, tx *sql.Tx) (int64, error) {
	if r.name != "" {
		var name sql.NullString
		if err := tx.QueryRowContext(ctx, r.name, r.args...).Scan(&name); err != nil || !rules.IsBanned(name.String) {
			return 0, ignoreNoRows(err)
		}
	}
	res, err := tx.ExecContext(ctx, r.stmt, r.args...)
	if err != nil {
		return 0, err
	}
	return res.RowsAffected()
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
// and adds the refused releases.
func findBanned(ctx context.Context, q querier, progress *BannedProgress) (bannedRows, error) {
	found := newBannedRows()
	if progress != nil {
		found.progress = progress
	}
	if err := countNames(ctx, q, &found.progress.Stored); err != nil {
		return found, err
	}
	const batch = "id > ? ORDER BY id LIMIT ?"
	if err := eachBatched(ctx, q, releaseNames+batch, found.release); err != nil {
		return found, err
	}
	if err := eachBatched(ctx, q, entryNames+batch, found.entry); err != nil {
		return found, err
	}
	for _, titles := range []string{listingTitles, eventTitles} {
		if err := eachOn(ctx, q, func(rows *sql.Rows) error {
			_, err := found.title(rows)
			return err
		}, titles+"true"); err != nil {
			return found, err
		}
	}
	if err := addRefused(ctx, q, found); err != nil {
		return found, err
	}
	found.progress.Torrents.Store(int64(len(found.hashes)))
	// The whole journal of a banned torrent goes with it.
	found.queried = slices.DeleteFunc(found.queried, func(e queriedEntry) bool { return found.hashes[e.hash] })
	err := findTMDB(ctx, q, &found)
	return found, err
}

// countNames stores in n how many rows nameCounts count.
func countNames(ctx context.Context, q querier, n *atomic.Int64) error {
	var total int64
	for _, query := range nameCounts {
		if err := eachOn(ctx, q, func(rows *sql.Rows) error {
			var rowsOf int64
			err := rows.Scan(&rowsOf)
			total += rowsOf
			return err
		}, query); err != nil {
			return fmt.Errorf("count the names: %w", err)
		}
	}
	n.Store(total)
	return nil
}

// release adds a row of releaseNames, and returns its ID. The probed path is
// judged apart from the files: counted among them it could take them past
// rules.MaxText, and a TooLong release is not banned.
func (f *bannedRows) release(rows *sql.Rows) (int64, error) {
	var id int64
	var b, list []byte
	var name string
	var probed sql.NullString
	defer f.read()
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
		f.hashes[Hash(b)] = true
	case rules.TooLong:
		f.tooLong[Hash(b)] = true
	default:
		if rules.IsBanned(probed.String) {
			f.hashes[Hash(b)] = true
		}
	}
	return id, nil
}

// entry adds a row of entryNames, whose release was added before it, and
// returns its ID.
func (f *bannedRows) entry(rows *sql.Rows) (int64, error) {
	var id int64
	var b []byte
	var name, title, path, query sql.NullString
	defer f.read()
	if err := rows.Scan(&id, &b, &name, &title, &path, &query); err != nil {
		return id, err
	}
	// Of a name that is too long the journal keeps the beginning.
	own := !f.tooLong[Hash(b)] && (rules.IsBanned(name.String) || rules.IsBanned(path.String))
	if own || rules.IsBanned(title.String) {
		f.hashes[Hash(b)] = true
	}
	if rules.IsBanned(query.String) {
		f.queried = append(f.queried, queriedEntry{id, Hash(b)})
	}
	return id, nil
}

// title adds a row of listingTitles or eventTitles, and returns its ID.
func (f *bannedRows) title(rows *sql.Rows) (int64, error) {
	var id int64
	var b []byte
	var title string
	defer f.read()
	if err := rows.Scan(&id, &b, &title); err != nil || !rules.IsBanned(title) {
		return id, err
	}
	if len(b) == len(Hash{}) {
		f.hashes[Hash(b)] = true
	} else {
		f.events = append(f.events, id)
	}
	return id, nil
}

// findTMDB adds to found the recorded TMDB searches with a banned query, and
// the matches of a banned title no release has.
func findTMDB(ctx context.Context, q querier, found *bannedRows) error {
	err := eachOn(ctx, q, func(rows *sql.Rows) error {
		var r recordedSearch
		found.read()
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
		found.read()
		if err := rows.Scan(&key); err != nil {
			return err
		}
		// The title follows the key's "s:" or "y:".
		if _, title, _ := strings.Cut(key, ":"); rules.IsBanned(title) {
			found.matches = append(found.matches, key)
		}
		return nil
	}, "SELECT title_key "+unreleasedMatches)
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

// countBanned counts found, and what is stored of each of its torrents.
func countBanned(ctx context.Context, q querier, found bannedRows) (BannedCounts, map[Hash]BannedCounts, error) {
	c := BannedCounts{Events: len(found.events), Journal: len(found.queried), Searches: len(found.searches), Matches: len(found.matches)}
	each := make(map[Hash]BannedCounts, len(found.hashes))
	for h := range found.hashes {
		one := BannedCounts{Torrents: 1}
		err := eachOn(ctx, q, func(rows *sql.Rows) error {
			return rows.Scan(&one.Releases, &one.Listings, &one.Events, &one.Journal, &one.Probed, &one.Downloaded)
		}, bannedOfHash, h[:])
		if err != nil {
			return c, nil, fmt.Errorf("count: %w", err)
		}
		c.add(one)
		each[h] = one
		found.progress.Counted.Add(1)
	}
	return c, each, nil
}

// remove deletes what the store holds of h, with the match of its title key
// when no other release has it, and refuses h. It adds what it deleted to c.
func (c *BannedCounts) remove(ctx context.Context, tx *sql.Tx, h Hash, at time.Time) error {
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
		c.Releases++
		if _, err := tx.ExecContext(ctx, `DELETE FROM tmdb_matches WHERE title_key = ?1
			AND NOT EXISTS (SELECT 1 FROM torrent_releases WHERE title_key = ?1)`, key); err != nil {
			return err
		}
	}
	for _, d := range []struct {
		stmt  string
		count *int
	}{
		{"DELETE FROM torznab_listings WHERE infohash = ?", &c.Listings},
		{"DELETE FROM arr_events WHERE infohash = ?", &c.Events},
		{"DELETE FROM torrent_journal WHERE infohash = ?", &c.Journal},
	} {
		res, err := tx.ExecContext(ctx, d.stmt, h[:])
		if err != nil {
			return err
		}
		n, err := res.RowsAffected()
		if err != nil {
			return err
		}
		*d.count += int(n)
	}
	_, err = refuse(ctx, tx, h, rules.BannedVersion, at)
	return err
}
