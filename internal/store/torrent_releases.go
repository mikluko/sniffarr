package store

import (
	"cmp"
	"context"
	"database/sql"
	"encoding/hex"
	"errors"
	"maps"
	"slices"
	"strings"
	"time"
	"unicode"

	"sarak.sh/mikluko/sniffarr/internal/rules"
)

// Layers name what decided a torrent's kind or audio probability.
const (
	LayerRules      = "rules"
	LayerReuse      = "reuse"
	LayerClassifier = "classifier"
)

// Torrent is a torrent to store.
type Torrent struct {
	Hash  Hash
	Name  string
	Size  int64
	Files []rules.File
	// Judged is the verdict on Name and Files; Insert judges them itself when
	// it is on others.
	Judged    rules.Judged
	Discovery string
	SeenAt    time.Time
	// Kind, when set, was decided by KindLayer.
	Kind      string
	KindLayer string
	TitleKey  string
	// Year, Season, Episode and Quality are what names.Parse gives.
	Year    int
	Season  int
	Episode int
	Quality string
	// Source is what names.Source gives; the classifier's answer replaces it.
	Source string
	// Audio holds one entry per language, at most.
	Audio []Audio
	// QueuedAt is when its fetch was queued, and Leases how many times the
	// fetch was handed out; the journal keeps both.
	QueuedAt time.Time
	Leases   int
}

// Release is a stored torrent with its classification.
type Release struct {
	ID               int64
	Hash             Hash
	Name             string
	Size             int64
	FileCount        int64
	Kind             string
	KindLayer        string
	KindConfidence   float64
	Source           string
	SourceConfidence float64
	// Audio holds the entries of Options.Languages, in tag order.
	Audio    []Audio
	TitleKey string
	// Work is the store's ID of the work TitleKey is matched to, 0 while it
	// is matched to none.
	Work int64
	// Match is the match of TitleKey when Options.TMDB is set.
	Match Match
	// Year, Season and Episode are 0 when the name gives none; Quality is
	// one of names.Qualities, or "": that of the video track a probe read
	// by its width, else the name's.
	Year    int
	Season  int
	Episode int
	Quality string
	// HDR and Codec are those of the video track a probe read, "" while no
	// probe read one.
	HDR   string
	Codec string
	// PeersWeek is the torrent's distinct peers over the last 7 days, as
	// ComputeTop last counted them.
	PeersWeek int64
	// Classified reports whether the classifier has examined the torrent.
	Classified bool
	// Tracks are those a probe read in the main video file, in its order;
	// Search and Get fill them in.
	Tracks    []Track
	FirstSeen time.Time
	LastSeen  time.Time
}

// Pending is a torrent awaiting classification.
type Pending struct {
	ID    int64
	Name  string
	Size  int64
	Files []rules.File
	// KindKnown reports whether the torrent's kind is decided already.
	KindKnown bool
}

// Classification is the classifier's verdict on a torrent. An empty Kind
// leaves the torrent's kind as it is.
type Classification struct {
	Kind             string
	KindConfidence   float64
	Source           string
	SourceConfidence float64
	// Audio maps languages to the probability of an audio track in each; a
	// probability decided by rules or a probe stays.
	Audio map[string]float64
	// Trigger names who asked for the classification: TriggerWorker,
	// TriggerSearch or TriggerTorznab; the journal records it.
	Trigger string
	// Reading, when set, replaces the release's stored reading.
	Reading *Reading
}

// Reading is what the classifier read in a release's name: the prefix
// name[:PrefixEnd], none at 0, and the title at name[TitlePos:TitleEnd],
// none when empty.
type Reading struct {
	PrefixEnd, TitlePos, TitleEnd int
	// Title is the title as read, with TitleConfidence; "" without a prefix.
	Title           string
	TitleConfidence float64
}

// title is the reading's Title, "" for a nil reading.
func (r *Reading) title() string {
	if r == nil {
		return ""
	}
	return r.Title
}

// largest returns the at most n largest files, largest first.
func largest(files []rules.File, n int) []rules.File {
	files = slices.Clone(files)
	slices.SortStableFunc(files, func(a, b rules.File) int { return cmp.Compare(b.Size, a.Size) })
	return files[:min(n, len(files))]
}

// Known returns which of the hashes are stored and which are rejected, and
// moves the last sighting of the stored ones to seen.
func (s *Store) Known(ctx context.Context, hashes []Hash, seen time.Time) (stored, rejected map[Hash]bool, err error) {
	stored, rejected = make(map[Hash]bool, len(hashes)), map[Hash]bool{}
	err = s.tx(ctx, func(tx *sql.Tx) error {
		for c := range slices.Chunk(hashes, 500) {
			args := make([]any, len(c))
			for i, h := range c {
				args[i] = h[:]
			}
			in := placeholders(len(c))
			if err := touch(ctx, tx, args, seen); err != nil {
				return err
			}
			rows, err := tx.QueryContext(ctx, "SELECT infohash, 1 FROM torrent_releases WHERE infohash IN ("+in+") UNION ALL SELECT infohash, 0 FROM ingest_rejected WHERE infohash IN ("+in+
				") UNION ALL SELECT infohash, 0 FROM ingest_refused WHERE version = ? AND infohash IN ("+in+")", slices.Concat(args, args, []any{rules.BannedVersion}, args)...)
			if err != nil {
				return err
			}
			for rows.Next() {
				var b []byte
				var isStored bool
				if err := rows.Scan(&b, &isStored); err != nil {
					rows.Close()
					return err
				}
				if isStored {
					stored[Hash(b)] = true
				} else {
					rejected[Hash(b)] = true
				}
			}
			if err := rows.Close(); err != nil {
				return err
			}
		}
		return nil
	})
	return stored, rejected, err
}

// Insert stores a torrent for classification, with its MaxFiles largest
// files, and copies its kind, if it has one, to the stored torrents of the
// same title key whose kind is unknown; it returns whether it stored the
// torrent and how many it copied the kind to. It stores nothing when the hash
// is already stored or rejected, and rejects one rules.Judge does not accept, as
// Reject does for its verdict. A torrent RecordArr recorded an event with a
// work for gets the work of the latest such event, as RecordArr gives it;
// one without such an event that takes the work of its title key's match
// has that match journaled on it.
func (s *Store) Insert(ctx context.Context, t Torrent) (inserted bool, copied int, err error) {
	if reason := t.Judged.On(t.Name, t.Files).Reason(); reason != rules.Accept {
		_, err := s.Reject(ctx, t.Hash, reason, t.Name, t.Size, t.SeenAt)
		return false, 0, err
	}
	err = s.tx(ctx, func(tx *sql.Tx) error {
		var rejected bool
		if err := tx.QueryRowContext(ctx, "SELECT "+isRejected("?1"), t.Hash[:]).Scan(&rejected); err != nil || rejected {
			return err
		}
		var id int64
		var work sql.NullInt64
		err := tx.QueryRowContext(ctx, `INSERT INTO torrent_releases (infohash, name, size, file_count, discovery, first_seen, last_seen,
				kind, kind_layer, title_key, year, season, episode, quality, source, source_confidence, work)
			VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, (SELECT 1.0 WHERE ?15 IS NOT NULL), (SELECT work FROM tmdb_matches WHERE title_key = ?10))
			ON CONFLICT (infohash) DO NOTHING RETURNING id, work`,
			t.Hash[:], t.Name, t.Size, len(t.Files), t.Discovery, t.SeenAt.Unix(), t.SeenAt.Unix(),
			null(t.Kind), null(t.KindLayer), null(t.TitleKey), nullInt(t.Year), nullInt(t.Season), nullInt(t.Episode), null(t.Quality), null(t.Source)).Scan(&id, &work)
		if errors.Is(err, sql.ErrNoRows) {
			return journal(ctx, tx, t.Hash, t.SeenAt, JournalFetched, "duplicate", nil)
		}
		if err != nil {
			return err
		}
		inserted = true
		files := largest(t.Files, s.opts.MaxFiles)
		paths := make([]string, len(files))
		for i, f := range files {
			paths[i] = f.Path
			if _, err := tx.ExecContext(ctx, "INSERT INTO torrent_files (torrent_id, idx, path, size) VALUES (?, ?, ?, ?)", id, i, f.Path, f.Size); err != nil {
				return err
			}
		}
		if _, err := tx.ExecContext(ctx, "INSERT INTO torrent_releases_fts (rowid, name, paths) VALUES (?, ?, ?)", id, t.Name, strings.Join(paths, "\n")); err != nil {
			return err
		}
		for _, a := range t.Audio {
			studios, err := studiosColumn(a.Studios)
			if err != nil {
				return err
			}
			if _, err := tx.ExecContext(ctx, "INSERT INTO torrent_audio (torrent_id, language, marker, mark, studios, script_hint, probability, layer) VALUES (?, ?, ?, ?, ?, ?, ?, ?)",
				id, a.Language, a.Marker, null(a.Mark), studios, a.ScriptHint, a.Probability, null(a.Layer)); err != nil {
				return err
			}
		}
		var siblings []Hash
		if t.Kind != "" && t.TitleKey != "" {
			if siblings, err = reuseKind(ctx, tx, t.Kind, t.TitleKey); err != nil {
				return err
			}
			copied = len(siblings)
		}
		if err := journal(ctx, tx, t.Hash, t.SeenAt, JournalFetched, "stored", Detail("name", t.Name, "size", t.Size, "files", len(t.Files),
			"discovery", t.Discovery, "queued_at", t.QueuedAt, "leases", manyLeases(t.Leases), "kind", t.Kind, "kind_layer", t.KindLayer, "copied", copied)); err != nil {
			return err
		}
		pending, err := applyPendingArr(ctx, tx, t.Hash, t.SeenAt)
		if err != nil {
			return err
		}
		if work.Valid && !pending {
			if err := journalKeyMatch(ctx, tx, t.Hash, t.TitleKey, t.SeenAt); err != nil {
				return err
			}
		}
		return journalEach(ctx, tx, siblings, journalReuse, t.SeenAt, JournalClassified, LayerReuse, Detail("kind", t.Kind, "from", hex.EncodeToString(t.Hash[:])))
	})
	return inserted, copied, err
}

// journalKeyMatch journals on the hash, at the time, the recorded match of
// the title key as the earlier one the release took, with the layer that
// decided it and key_matched_at, the time it was recorded.
func journalKeyMatch(ctx context.Context, tx *sql.Tx, h Hash, key string, at time.Time) error {
	var matchedAt int64
	var layer sql.NullString
	var confidence sql.NullFloat64
	var typ string
	var tmdbID int
	if err := tx.QueryRowContext(ctx, `SELECT m.layer, m.confidence, m.matched_at, w.type, w.tmdb_id FROM tmdb_matches m JOIN tmdb_works w ON w.id = m.work
		WHERE m.title_key = ?`, key).Scan(&layer, &confidence, &matchedAt, &typ, &tmdbID); err != nil {
		return err
	}
	return journal(ctx, tx, h, at, JournalMatched, MatchEarlier, Detail("tmdb_id", tmdbID, "type", typ, "confidence", confidence.Float64,
		"layer", layer.String, "key_matched_at", time.Unix(matchedAt, 0)))
}

// reuseKind copies the kind to the stored torrents of the title key whose
// kind is unknown, and returns their hashes.
func reuseKind(ctx context.Context, tx *sql.Tx, kind, key string) ([]Hash, error) {
	return hashesOf(tx.QueryContext(ctx, "UPDATE torrent_releases SET kind = ?, kind_layer = ? WHERE title_key = ? AND kind IS NULL RETURNING infohash", kind, LayerReuse, key))
}

// Query selects releases for Search.
type Query struct {
	// Text matches releases whose name or file paths contain all its words,
	// best match first. Empty matches every release, the most recently
	// found first: a Torznab RSS feed reads it, newest by pubDate first.
	Text string
	// Kinds selects releases of these kinds; "" selects unclassified ones.
	// Empty selects any kind.
	Kinds []string
	// Exclude drops releases of these kinds.
	Exclude []string
	// MinAudioProbability, when set, drops releases whose probability of an
	// audio track in AudioLanguage is lower or unknown.
	MinAudioProbability *float64
	AudioLanguage       string
	// Unexamined admits, past the Kinds and MinAudioProbability filters, the
	// releases the classifier has not examined whose kind or audio
	// probability is unknown.
	Unexamined bool
	// ID, when set, selects releases of the work with the ID.
	ID *ExternalID
	// Season, when set, selects releases whose name gives the season.
	// Episode, unless 0, narrows them to the episode and whole seasons.
	Season  *int
	Episode int
	Limit   int
}

const releaseColumns = `t.id, t.infohash, t.name, t.size, t.file_count, coalesce(t.kind, ''), coalesce(t.kind_layer, ''),
	coalesce(t.kind_confidence, 0), coalesce(t.source, ''), coalesce(t.source_confidence, 0),
	t.classified_at IS NOT NULL, t.first_seen, t.last_seen, coalesce(t.title_key, ''), coalesce(t.work, 0),
	coalesce(t.year, 0), coalesce(t.season, 0), coalesce(t.episode, 0), coalesce(t.quality, ''), t.peers_week,
	coalesce(t.hdr, ''), coalesce(t.codec, '')`

// Search returns releases matching q, best text match first, or most
// recently seen first when q has no text.
func (s *Store) Search(ctx context.Context, q Query) ([]Release, error) {
	var where []string
	var args []any
	from := "torrent_releases t"
	order := "t.first_seen DESC, t.id DESC"
	if m := matchExpr(q.Text); m != "" {
		from = "torrent_releases_fts f JOIN torrent_releases t ON t.id = f.rowid"
		where = append(where, "torrent_releases_fts MATCH ?")
		args = append(args, m)
		order = "f.rank"
	}
	if len(q.Kinds) > 0 {
		var or []string
		var kinds []any
		for _, k := range q.Kinds {
			if k == "" {
				or = append(or, "t.kind IS NULL")
			} else {
				kinds = append(kinds, k)
			}
		}
		if len(kinds) > 0 {
			or = append(or, "t.kind IN ("+placeholders(len(kinds))+")")
			args = append(args, kinds...)
		}
		if q.Unexamined {
			or = append(or, "(t.kind IS NULL AND t.classified_at IS NULL)")
		}
		where = append(where, "("+strings.Join(or, " OR ")+")")
	}
	if len(q.Exclude) > 0 {
		where = append(where, "coalesce(t.kind, '') NOT IN ("+placeholders(len(q.Exclude))+")")
		for _, k := range q.Exclude {
			args = append(args, k)
		}
	}
	if q.MinAudioProbability != nil {
		const probability = "(SELECT a.probability FROM torrent_audio a WHERE a.torrent_id = t.id AND a.language = ?)"
		cond := probability + " >= ?"
		args = append(args, q.AudioLanguage, *q.MinAudioProbability)
		if q.Unexamined {
			cond = "(" + cond + " OR t.classified_at IS NULL AND " + probability + " IS NULL)"
			args = append(args, q.AudioLanguage)
		}
		where = append(where, cond)
	}
	switch {
	case q.ID != nil && q.ID.Provider == ProviderTMDB:
		where = append(where, "t.work IN (SELECT w.id FROM tmdb_works w WHERE w.tmdb_id = CAST(? AS INTEGER))")
		args = append(args, q.ID.ID)
	case q.ID != nil:
		where = append(where, "t.work IN (SELECT i.work FROM tmdb_ids i WHERE i.provider = ? AND i.id = ?)")
		args = append(args, q.ID.Provider, q.ID.ID)
	}
	if q.Season != nil {
		where = append(where, "t.season = ?")
		args = append(args, *q.Season)
		if q.Episode != 0 {
			where = append(where, "(t.episode IS NULL OR t.episode = ?)")
			args = append(args, q.Episode)
		}
	}
	stmt := "SELECT " + releaseColumns + " FROM " + from
	if len(where) > 0 {
		stmt += " WHERE " + strings.Join(where, " AND ")
	}
	stmt += " ORDER BY " + order + " LIMIT ?"
	args = append(args, q.Limit)
	rows, err := s.r.QueryContext(ctx, stmt, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Release
	for rows.Next() {
		r, err := scanRelease(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		return nil, err
	}
	if err := errors.Join(s.audio(ctx, out), s.tracks(ctx, out)); err != nil {
		return nil, err
	}
	return out, s.tmdb(ctx, out)
}

// Get returns the stored release with the hash, or ErrNotFound.
func (s *Store) Get(ctx context.Context, h Hash) (Release, error) {
	r, err := scanRelease(s.r.QueryRowContext(ctx, "SELECT "+releaseColumns+" FROM torrent_releases t WHERE t.infohash = ?", h[:]))
	if errors.Is(err, sql.ErrNoRows) {
		return Release{}, ErrNotFound
	}
	if err != nil {
		return Release{}, err
	}
	rs := []Release{r}
	if err := errors.Join(s.audio(ctx, rs), s.tracks(ctx, rs), s.tmdb(ctx, rs)); err != nil {
		return Release{}, err
	}
	return rs[0], nil
}

func scanRelease(row interface{ Scan(...any) error }) (Release, error) {
	var r Release
	var hash []byte
	var first, last int64
	err := row.Scan(&r.ID, &hash, &r.Name, &r.Size, &r.FileCount, &r.Kind, &r.KindLayer, &r.KindConfidence, &r.Source, &r.SourceConfidence,
		&r.Classified, &first, &last, &r.TitleKey, &r.Work, &r.Year, &r.Season, &r.Episode, &r.Quality, &r.PeersWeek, &r.HDR, &r.Codec)
	if err != nil {
		return Release{}, err
	}
	r.Hash = Hash(hash)
	r.FirstSeen = time.Unix(first, 0).UTC()
	r.LastSeen = time.Unix(last, 0).UTC()
	return r, nil
}

// Unclassified returns up to limit torrents with an ID above after, in ID
// order, that the classifier has not examined, whose kind is unknown, and
// whose names have a marker or script hint of one of Options.Languages; each
// with at most maxFiles files.
func (s *Store) Unclassified(ctx context.Context, after int64, limit, maxFiles int) ([]Pending, error) {
	if len(s.opts.Languages) == 0 {
		return nil, nil
	}
	args := make([]any, 0, len(s.opts.Languages)+2)
	for _, l := range s.opts.Languages {
		args = append(args, l)
	}
	return s.pending(ctx, maxFiles, `SELECT t.id, t.name, t.size, t.kind IS NOT NULL FROM torrent_releases t
		WHERE t.classified_at IS NULL AND t.kind IS NULL AND EXISTS (SELECT 1 FROM torrent_audio a WHERE a.torrent_id = t.id
			AND a.language IN (`+placeholders(len(s.opts.Languages))+`) AND (a.marker OR a.script_hint))
		AND t.id > ? ORDER BY t.id LIMIT ?`, append(args, after, limit)...)
}

// Pending returns the torrents with the IDs that the classifier has not
// examined, each with at most maxFiles files.
func (s *Store) Pending(ctx context.Context, ids []int64, maxFiles int) ([]Pending, error) {
	if len(ids) == 0 {
		return nil, nil
	}
	args := make([]any, len(ids))
	for i, id := range ids {
		args[i] = id
	}
	return s.pending(ctx, maxFiles, "SELECT id, name, size, kind IS NOT NULL FROM torrent_releases WHERE classified_at IS NULL AND id IN ("+placeholders(len(ids))+")", args...)
}

func (s *Store) pending(ctx context.Context, maxFiles int, query string, args ...any) ([]Pending, error) {
	rows, err := s.r.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	var out []Pending
	for rows.Next() {
		var p Pending
		if err := rows.Scan(&p.ID, &p.Name, &p.Size, &p.KindKnown); err != nil {
			rows.Close()
			return nil, err
		}
		out = append(out, p)
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		return nil, err
	}
	for i := range out {
		if out[i].Files, err = s.files(ctx, out[i].ID, maxFiles); err != nil {
			return nil, err
		}
	}
	return out, nil
}

// KindByKey returns the kind of a stored torrent with the title key whose
// kind is decided, or "" when there is none. An adult kind the rules gave is
// that release's own and is not lent.
func (s *Store) KindByKey(ctx context.Context, key string) (string, error) {
	var kind string
	err := s.r.QueryRowContext(ctx, "SELECT kind FROM torrent_releases WHERE title_key = ? AND kind IS NOT NULL AND NOT (kind = 'adult' AND kind_layer IS ?) LIMIT 1",
		key, LayerRules).Scan(&kind)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	return kind, err
}

// Classify records the classification of the torrent with the ID.
// A Kind is recorded only for a torrent whose kind is unknown, and is copied
// to the torrents of the same title key whose kind is unknown; Classify
// returns how many it copied it to.
func (s *Store) Classify(ctx context.Context, id int64, c Classification, at time.Time) (int, error) {
	var copied int
	err := s.tx(ctx, func(tx *sql.Tx) error {
		var b []byte
		err := tx.QueryRowContext(ctx, "SELECT infohash FROM torrent_releases WHERE id = ?", id).Scan(&b)
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		h := Hash(b)
		if _, err := tx.ExecContext(ctx, `UPDATE torrent_releases SET classified_at = ?, classify_error = NULL,
			source = ?, source_confidence = ? WHERE id = ?`,
			at.Unix(), c.Source, c.SourceConfidence, id); err != nil {
			return err
		}
		if err := setReading(ctx, tx, id, c.Reading); err != nil {
			return err
		}
		for _, lang := range slices.Sorted(maps.Keys(c.Audio)) {
			if _, err := tx.ExecContext(ctx, `INSERT INTO torrent_audio (torrent_id, language, marker, script_hint, probability, layer)
				VALUES (?, ?, 0, 0, ?, ?) ON CONFLICT (torrent_id, language) DO UPDATE SET
				probability = excluded.probability, layer = excluded.layer WHERE torrent_audio.layer IS NOT ? AND torrent_audio.layer IS NOT ?`,
				id, lang, c.Audio[lang], LayerClassifier, LayerRules, LayerProbe); err != nil {
				return err
			}
		}
		var siblings []Hash
		var kind string
		var kindConfidence float64
		if c.Kind != "" {
			var key sql.NullString
			err := tx.QueryRowContext(ctx, `UPDATE torrent_releases SET kind = ?, kind_layer = ?, kind_confidence = ? WHERE id = ? AND kind IS NULL
				RETURNING title_key`, c.Kind, LayerClassifier, c.KindConfidence, id).Scan(&key)
			switch {
			case err == nil:
				kind, kindConfidence = c.Kind, c.KindConfidence
			case !errors.Is(err, sql.ErrNoRows):
				return err
			}
			if key.Valid {
				if siblings, err = reuseKind(ctx, tx, c.Kind, key.String); err != nil {
					return err
				}
				copied = len(siblings)
			}
		}
		if err := journal(ctx, tx, h, at, JournalClassified, LayerClassifier, Detail("kind", kind, "kind_confidence", kindConfidence, "source", c.Source,
			"source_confidence", c.SourceConfidence, "audio", c.Audio, "copied", copied, "trigger", c.Trigger, "title", c.Reading.title())); err != nil {
			return err
		}
		return journalEach(ctx, tx, siblings, journalReuse, at, JournalClassified, LayerReuse, Detail("kind", c.Kind, "from", hex.EncodeToString(h[:])))
	})
	return copied, err
}

// setReading replaces the reading of the torrent with the ID by r, and keeps
// it for a nil r.
func setReading(ctx context.Context, tx *sql.Tx, id int64, r *Reading) error {
	if r == nil {
		return nil
	}
	_, err := tx.ExecContext(ctx, `UPDATE torrent_releases SET reading_prefix_end = ?, reading_title_pos = ?, reading_title_end = ?,
		reading_title = nullif(?, ''), reading_title_confidence = CASE WHEN ? = '' THEN NULL ELSE ? END WHERE id = ?`,
		r.PrefixEnd, r.TitlePos, r.TitleEnd, r.Title, r.Title, r.TitleConfidence, id)
	return err
}

// ClassifyFailed marks the torrent with the ID as one the classifier cannot
// handle, so Unclassified skips it.
func (s *Store) ClassifyFailed(ctx context.Context, id int64, reason string, at time.Time) error {
	return s.tx(ctx, func(tx *sql.Tx) error {
		var b []byte
		err := tx.QueryRowContext(ctx, "UPDATE torrent_releases SET classified_at = ?, classify_error = ? WHERE id = ? RETURNING infohash", at.Unix(), reason, id).Scan(&b)
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		return journal(ctx, tx, Hash(b), at, JournalClassified, "failed", Detail("error", reason))
	})
}

// matchExpr turns free text into an FTS5 query matching all its words, or ""
// when the text has none.
func matchExpr(text string) string {
	words := strings.FieldsFunc(text, func(r rune) bool { return !unicode.IsLetter(r) && !unicode.IsNumber(r) })
	for i, w := range words {
		words[i] = `"` + w + `"`
	}
	return strings.Join(words, " ")
}

// textHits are the releases whose name or file paths match the first
// argument, and those matched to a work whose titles match the second, each
// once with its best rank.
const textHits = `(SELECT id, min(rank) AS rank FROM (
	SELECT rowid AS id, rank FROM torrent_releases_fts WHERE torrent_releases_fts MATCH ?
	UNION ALL
	SELECT r.id, w.rank FROM tmdb_titles_fts w JOIN torrent_releases r ON r.work = w.rowid WHERE tmdb_titles_fts MATCH ?
) GROUP BY id)`

// Browse selects releases for Page.
type Browse struct {
	// Text matches releases whose name or file paths contain all its words,
	// and those matched to a work one of whose titles does, original or
	// translated; or, as 40 hex digits, the release with that infohash.
	Text string
	// Kinds selects releases of these kinds, "" for those whose kind is
	// unknown; empty selects any kind.
	Kinds []string
	// Exclude drops releases of these kinds.
	Exclude []string
	// Matched, when set, selects releases whose title key is matched to a
	// work when true and those whose is not when false.
	Matched *bool
	// Quality selects releases of the quality.
	Quality string
	// Voice narrows the releases by their audio in AudioLanguage.
	AudioLanguage string
	Voice         Voice
	Source        string
	KindLayer     string
	// MinSize drops releases smaller than it, in bytes.
	MinSize       int64
	Offset, Limit int
	// NoTotal skips counting the releases selected in all; Page returns 0.
	NoTotal bool
	// Sort is SortPeers, SortLastSeen, SortFirstSeen or SortSize; "" is best
	// text match first with Text and most recently seen first without.
	Sort string
}

// Sorts of a page.
const (
	SortPeers     = "peers"
	SortLastSeen  = "last_seen"
	SortFirstSeen = "first_seen"
	SortSize      = "size"
)

// orders are the ORDER BY clauses of the sorts.
var orders = map[string]string{
	SortPeers:     "t.peers_week DESC, t.id DESC",
	SortLastSeen:  "t.last_seen DESC, t.id DESC",
	SortFirstSeen: "t.first_seen DESC, t.id DESC",
	SortSize:      "t.size DESC, t.id DESC",
}

// infohashText reports whether text is an infohash, 40 hex digits, and its
// bytes.
func infohashText(text string) ([]byte, bool) {
	b, err := hex.DecodeString(strings.TrimSpace(text))
	return b, err == nil && len(b) == len(Hash{})
}

// Page returns the releases b selects, in b's sort, and how many it selects
// in all.
func (s *Store) Page(ctx context.Context, b Browse) ([]Release, int64, error) {
	var where []string
	var args []any
	from := "torrent_releases t"
	order := orders[SortLastSeen]
	if h, ok := infohashText(b.Text); ok {
		where = append(where, "t.infohash = ?")
		args = append(args, h)
	} else if m := matchExpr(b.Text); m != "" {
		from = textHits + " f JOIN torrent_releases t ON t.id = f.id"
		args = append(args, m, m)
		order = "f.rank, t.id"
	}
	if o, ok := orders[b.Sort]; ok {
		order = o
	}
	if len(b.Kinds) > 0 {
		var or []string
		var kinds []any
		for _, k := range b.Kinds {
			if k == "" {
				or = append(or, "t.kind IS NULL")
			} else {
				kinds = append(kinds, k)
			}
		}
		if len(kinds) > 0 {
			or = append(or, "t.kind IN ("+placeholders(len(kinds))+")")
			args = append(args, kinds...)
		}
		where = append(where, "("+strings.Join(or, " OR ")+")")
	}
	if len(b.Exclude) > 0 {
		where = append(where, "coalesce(t.kind, '') NOT IN ("+placeholders(len(b.Exclude))+")")
		for _, k := range b.Exclude {
			args = append(args, k)
		}
	}
	if b.Matched != nil {
		if *b.Matched {
			where = append(where, "t.work IS NOT NULL")
		} else {
			where = append(where, "t.work IS NULL")
		}
	}
	if b.Quality != "" {
		where = append(where, "t.quality = ?")
		args = append(args, b.Quality)
	}
	if cond, cargs := voiceTest(b.Voice, b.AudioLanguage, "t"); cond != "" {
		where = append(where, cond)
		args = append(args, cargs...)
	}
	if b.Source != "" {
		where = append(where, "t.source = ?")
		args = append(args, b.Source)
	}
	if b.KindLayer != "" {
		where = append(where, "t.kind_layer = ?")
		args = append(args, b.KindLayer)
	}
	if b.MinSize > 0 {
		where = append(where, "t.size >= ?")
		args = append(args, b.MinSize)
	}
	cond := ""
	if len(where) > 0 {
		cond = " WHERE " + strings.Join(where, " AND ")
	}
	var total int64
	if !b.NoTotal {
		if err := s.r.QueryRowContext(ctx, "SELECT count(*) FROM "+from+cond, args...).Scan(&total); err != nil {
			return nil, 0, err
		}
	}
	rows, err := s.r.QueryContext(ctx, "SELECT "+releaseColumns+" FROM "+from+cond+" ORDER BY "+order+" LIMIT ? OFFSET ?",
		append(args, b.Limit, b.Offset)...)
	if err != nil {
		return nil, 0, err
	}
	defer rows.Close()
	var out []Release
	for rows.Next() {
		r, err := scanRelease(rows)
		if err != nil {
			return nil, 0, err
		}
		out = append(out, r)
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		return nil, 0, err
	}
	return out, total, errors.Join(s.audio(ctx, out), s.tmdb(ctx, out))
}

// Card is a stored release with what its page shows besides.
type Card struct {
	Release
	Discovery string
	// Files are the release's first stored files, in stored order; Stored
	// counts them all.
	Files  []rules.File
	Stored int
	// Peers are the release's distinct peers over each window.
	Peers PeerCounts
	// Work is the release's work, nil while its title key is matched to
	// none; RankInWork is the release's place among the work's releases by
	// PeersWeek, 1 first, and 0 without a work.
	Work       *Summary
	RankInWork int
	// Reading is the classifier's reading of the name, nil without one.
	Reading *Reading
}

// Card returns the stored release with the hash, its first files, at most
// files of them, and its peers and work at now, or ErrNotFound.
func (s *Store) Card(ctx context.Context, h Hash, files int, now time.Time) (Card, error) {
	r, err := s.Get(ctx, h)
	if err != nil {
		return Card{}, err
	}
	c := Card{Release: r}
	var prefixEnd, titlePos, titleEnd sql.NullInt64
	var title sql.NullString
	var titleConfidence sql.NullFloat64
	if err := s.r.QueryRowContext(ctx, `SELECT discovery, (SELECT count(*) FROM torrent_files WHERE torrent_id = t.id),
		reading_prefix_end, reading_title_pos, reading_title_end, reading_title, reading_title_confidence FROM torrent_releases t WHERE t.id = ?`, r.ID).
		Scan(&c.Discovery, &c.Stored, &prefixEnd, &titlePos, &titleEnd, &title, &titleConfidence); err != nil {
		return Card{}, err
	}
	if prefixEnd.Valid {
		c.Reading = &Reading{PrefixEnd: int(prefixEnd.Int64), TitlePos: int(titlePos.Int64), TitleEnd: int(titleEnd.Int64),
			Title: title.String, TitleConfidence: titleConfidence.Float64}
	}
	if c.Files, err = s.files(ctx, r.ID, files); err != nil {
		return Card{}, err
	}
	if c.Peers, err = s.Peers(ctx, r.ID, now); err != nil {
		return Card{}, err
	}
	if r.Work == 0 {
		return c, nil
	}
	sums, err := s.Summaries(ctx, []int64{r.Work})
	if err != nil {
		return Card{}, err
	}
	if w, ok := sums[r.Work]; ok {
		c.Work = &w
	}
	if err := s.r.QueryRowContext(ctx, `SELECT 1 + count(*) FROM torrent_releases t WHERE work = ? AND `+shown+` AND (peers_week > ? OR peers_week = ? AND id > ?)`,
		r.Work, r.PeersWeek, r.PeersWeek, r.ID).Scan(&c.RankInWork); err != nil {
		return Card{}, err
	}
	return c, nil
}

// Stats is what the store holds, in counts of torrents.
type Stats struct {
	Total int64
	// Kinds counts stored torrents by kind, "" for unknown; Layers by the
	// layer that decided the kind, "" for none; Sources by source, "" for
	// none.
	Kinds, Layers, Sources map[string]int64
	// Audio counts, per language of Options.Languages, the stored torrents
	// with a marker, and those without one whose probability is at least 0.5
	// or below it.
	Audio map[string]AudioCounts
	// Rejected counts rejected infohashes by reason.
	Rejected map[string]int64
	// Pending counts the torrents Unclassified selects.
	Pending int64
	// Hours counts the torrents first seen in each clock hour up to now, the
	// hour of now first; NewDay those first seen in the 24 hours before now.
	Hours  []int64
	NewDay int64
}

// AudioCounts are the audio counts of one language.
type AudioCounts struct {
	Marker, Likely, Unlikely int64
}

// Statements of Stats that read only an index, in its order, so none sorts:
// classCounts groups in the column order of torrent_releases_counts,
// rejectedCounts reads ingest_rejected_reason and the refusals of the version
// it is given, hourScan and dayCount torrent_releases_first_seen. hourScan is
// bucketed by the caller: a GROUP BY on the hour would sort every row through
// a temp B-tree.
const (
	classCounts    = "SELECT coalesce(kind, ''), coalesce(kind_layer, ''), coalesce(source, ''), count(*) FROM torrent_releases GROUP BY source, kind_layer, kind"
	rejectedCounts = "SELECT reason, count(*) FROM ingest_rejected GROUP BY reason UNION ALL SELECT '" + string(rules.Banned) + "', count(*) FROM ingest_refused WHERE version = ? HAVING count(*) > 0"
	hourScan       = "SELECT first_seen FROM torrent_releases WHERE first_seen >= ? ORDER BY first_seen"
	dayCount       = "SELECT count(*) FROM torrent_releases WHERE first_seen > ?"
)

// Stats returns the store's counts at now, with hours clock hours in Hours.
func (s *Store) Stats(ctx context.Context, now time.Time, hours int) (Stats, error) {
	st := Stats{Kinds: map[string]int64{}, Layers: map[string]int64{}, Sources: map[string]int64{},
		Audio: map[string]AudioCounts{}, Rejected: map[string]int64{}, Hours: make([]int64, hours)}
	if err := s.each(ctx, func(rows *sql.Rows) error {
		var kind, layer, source string
		var n int64
		if err := rows.Scan(&kind, &layer, &source, &n); err != nil {
			return err
		}
		st.Total += n
		st.Kinds[kind] += n
		st.Layers[layer] += n
		st.Sources[source] += n
		return nil
	}, classCounts); err != nil {
		return Stats{}, err
	}
	if len(s.opts.Languages) > 0 {
		args := make([]any, len(s.opts.Languages))
		for i, l := range s.opts.Languages {
			args[i] = l
		}
		if err := s.each(ctx, func(rows *sql.Rows) error {
			var lang string
			var c AudioCounts
			if err := rows.Scan(&lang, &c.Marker, &c.Likely, &c.Unlikely); err != nil {
				return err
			}
			st.Audio[lang] = c
			return nil
		}, `SELECT language, coalesce(sum(marker), 0), coalesce(sum(NOT marker AND probability >= 0.5), 0), coalesce(sum(NOT marker AND probability < 0.5), 0)
			FROM torrent_audio WHERE language IN (`+placeholders(len(args))+`) GROUP BY language`, args...); err != nil {
			return Stats{}, err
		}
		var err error
		if st.Pending, err = s.pendingCount(ctx); err != nil {
			return Stats{}, err
		}
	}
	if err := s.each(ctx, func(rows *sql.Rows) error {
		var reason string
		var n int64
		if err := rows.Scan(&reason, &n); err != nil {
			return err
		}
		st.Rejected[reason] = n
		return nil
	}, rejectedCounts, rules.BannedVersion); err != nil {
		return Stats{}, err
	}
	hour := now.Unix() / 3600
	if err := s.each(ctx, func(rows *sql.Rows) error {
		var seen int64
		if err := rows.Scan(&seen); err != nil {
			return err
		}
		st.Hours[max(0, hour-seen/3600)]++
		return nil
	}, hourScan, (hour-int64(hours)+1)*3600); err != nil {
		return Stats{}, err
	}
	if err := s.r.QueryRowContext(ctx, dayCount, now.Add(-24*time.Hour).Unix()).Scan(&st.NewDay); err != nil {
		return Stats{}, err
	}
	return st, nil
}

// pendingCount counts the torrents Unclassified selects.
func (s *Store) pendingCount(ctx context.Context) (int64, error) {
	if len(s.opts.Languages) == 0 {
		return 0, nil
	}
	args := make([]any, len(s.opts.Languages))
	for i, l := range s.opts.Languages {
		args[i] = l
	}
	var n int64
	err := s.r.QueryRowContext(ctx, pendingCounts(len(args)), args...).Scan(&n)
	return n, err
}

// pendingCounts is the statement of pendingCount for n languages.
func pendingCounts(n int) string {
	return `SELECT count(*) FROM torrent_releases t
		WHERE t.classified_at IS NULL AND t.kind IS NULL AND EXISTS (SELECT 1 FROM torrent_audio a WHERE a.torrent_id = t.id
			AND a.language IN (` + placeholders(n) + `) AND (a.marker OR a.script_hint))`
}
