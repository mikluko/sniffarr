package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"strconv"

	"sarak.sh/mikluko/sniffarr/internal/audio"
	"sarak.sh/mikluko/sniffarr/internal/names"
	"sarak.sh/mikluko/sniffarr/internal/rules"
)

// backfillBatch is the default of Store.backfillBatch.
const backfillBatch = 200

// featuresFilled is the state key that records that the features
// backfill has run. A new key makes every database recompute the features
// of releases without a year or a quality once more, which a change to
// names.Parse needs.
const featuresFilled = "release_features_letter_o"

// sourcesFilled is the state key that records that the releases stored
// without a source got the one their names tell.
const sourcesFilled = "release_sources"

// marksFilled is the prefix of the state key that records, per language,
// that the marks backfill has run. A new prefix makes every database
// recompute its marks and studios once more, which a change to
// audio.Language.Mark or audio.Language.StudiosIn needs.
const marksFilled = "audio_marks_no_subtitles:"

// subtitleMarksFilled is the prefix of the state key that records, per
// language, that the markers stored from a word in a subtitle file's path
// alone were cleared.
const subtitleMarksFilled = "audio_subtitle_marks:"

// codesFilled is the prefix of the state key that records, per language,
// that the torrents stored before audio.Language.Codes were read got their
// markers from the codes in their names.
const codesFilled = "audio_codes:"

// probeStudiosFilled is the prefix of the state key that records, per
// language, that the studios named in probed tracks were added to the
// studios of releases probed before they were read.
const probeStudiosFilled = "probe_studios:"

// probeMarkersFilled is the prefix of the state key that records, per
// language, that the markers of releases probed while a marker outranked
// any probe got the probe's probability.
const probeMarkersFilled = "probe_markers:"

// probeAttemptsFilled is the state key that records that the failed
// attempts kept by releases probed before a read cleared them were cleared.
const probeAttemptsFilled = "probe_attempts"

// probeVideoFilled is the state key that records that the releases whose
// tracks were read got the quality, HDR and codec of their video track.
const probeVideoFilled = "probe_video"

// adultRulesFilled is the state key that records that the stored releases
// rules.IsAdult takes got kind adult. A new key applies a wider rule to them
// once more.
const adultRulesFilled = "adult_rules_sites"

// Backfilled is the progress of one backfill within one Backfill call.
type Backfilled struct {
	Name string
	// Rows is how many rows the call has gone through.
	Rows int
	// Done reports that the backfill finished and will not run again.
	Done bool
}

// Backfill runs, in transactions of a few hundred rows, the one-time
// backfills of stored torrents not yet done: the year, season, episode and
// quality of those without a year or a quality, and the source of those
// without one, from their names, kind adult under LayerRules for those
// rules.IsAdult takes by their name or stored file paths, no failed attempts
// for a release whose last probe read it, as probed records, the quality, HDR and codec of a release
// whose tracks were read, as probeVideo sets them, and, per language of
// Options.Languages, a marker for every torrent whose name has the
// language's audio.Language.Codes, no marker of the rules layer
// that only a subtitle file's path gave, the mark and studios of every
// stored marker, as audio.Language.Mark and audio.Language.StudiosIn give
// them from the torrent's name and stored files, the studios probed tracks
// name, and the probability probed tracks decide over a marker as ProbeDone
// does. Each transaction saves how
// far its backfill got, so a call after a cancelled one resumes there.
// progress, when not nil, is called after every transaction.
func (s *Store) Backfill(ctx context.Context, progress func(Backfilled)) error {
	if progress == nil {
		progress = func(Backfilled) {}
	}
	if err := s.backfill(ctx, "release features", featuresFilled, progress, s.featuresBatch); err != nil {
		return fmt.Errorf("release features: %w", err)
	}
	if err := s.backfill(ctx, "release sources", sourcesFilled, progress, s.sourcesBatch); err != nil {
		return fmt.Errorf("release sources: %w", err)
	}
	if err := s.backfill(ctx, "adult rules", adultRulesFilled, progress, s.adultRulesBatch); err != nil {
		return fmt.Errorf("adult rules: %w", err)
	}
	if err := s.backfill(ctx, "probe attempts", probeAttemptsFilled, progress, s.probeAttemptsBatch); err != nil {
		return fmt.Errorf("probe attempts: %w", err)
	}
	if err := s.backfill(ctx, "probe video", probeVideoFilled, progress, s.probeVideoBatch); err != nil {
		return fmt.Errorf("probe video: %w", err)
	}
	for _, tag := range s.opts.Languages {
		l, ok := audio.Lookup(tag)
		if !ok {
			continue
		}
		for _, b := range []struct {
			name, flag string
			batch      func(context.Context, audio.Language, int64) (int, int64, func(*sql.Tx) error, error)
		}{
			{"audio codes ", codesFilled, s.codesBatch},
			{"subtitle marks ", subtitleMarksFilled, s.subtitleMarksBatch},
			{"audio marks ", marksFilled, s.marksBatch},
			{"probe studios ", probeStudiosFilled, s.probeStudiosBatch},
			{"probe over markers ", probeMarkersFilled, s.probeMarkersBatch},
		} {
			name := b.name + l.Tag
			if err := s.backfill(ctx, name, b.flag+l.Tag, progress, func(ctx context.Context, after int64) (int, int64, func(*sql.Tx) error, error) {
				return b.batch(ctx, l, after)
			}); err != nil {
				return fmt.Errorf("%s: %w", name, err)
			}
		}
	}
	return nil
}

// batchFunc reads the rows of a backfill after the row ID after and returns
// how many it read, the ID of the last, and the writes they need; none read
// ends the backfill.
type batchFunc func(ctx context.Context, after int64) (n int, last int64, write func(*sql.Tx) error, err error)

// backfill runs next from the position saved for flag until it reads no
// rows, then sets flag; it does nothing once flag is set.
func (s *Store) backfill(ctx context.Context, name, flag string, progress func(Backfilled), next batchFunc) error {
	done, err := s.flag(ctx, flag)
	if err != nil || done {
		return err
	}
	after, err := s.position(ctx, flag)
	if err != nil {
		return err
	}
	rows := 0
	for {
		n, last, write, err := next(ctx, after)
		if err != nil {
			return err
		}
		if n == 0 {
			if err := s.tx(ctx, func(tx *sql.Tx) error {
				if _, err := tx.ExecContext(ctx, "INSERT INTO state (key, value) VALUES (?, x'01') ON CONFLICT (key) DO NOTHING", flag); err != nil {
					return err
				}
				_, err := tx.ExecContext(ctx, "DELETE FROM state WHERE key = ?", positionKey(flag))
				return err
			}); err != nil {
				return err
			}
			progress(Backfilled{Name: name, Rows: rows, Done: true})
			return nil
		}
		if err := s.tx(ctx, func(tx *sql.Tx) error {
			if err := write(tx); err != nil {
				return err
			}
			_, err := tx.ExecContext(ctx, "INSERT INTO state (key, value) VALUES (?, ?) ON CONFLICT (key) DO UPDATE SET value = excluded.value",
				positionKey(flag), strconv.AppendInt(nil, last, 10))
			return err
		}); err != nil {
			return err
		}
		rows += n
		after = last
		progress(Backfilled{Name: name, Rows: rows})
	}
}

// positionKey is the state key of the ID of the last row the backfill
// recorded by flag went through.
func positionKey(flag string) string {
	return flag + ":after"
}

// position returns the ID saved under the position key of flag, 0 when none
// is.
func (s *Store) position(ctx context.Context, flag string) (int64, error) {
	var raw []byte
	err := s.r.QueryRowContext(ctx, "SELECT value FROM state WHERE key = ?", positionKey(flag)).Scan(&raw)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, nil
	}
	if err != nil {
		return 0, err
	}
	id, err := strconv.ParseInt(string(raw), 10, 64)
	if err != nil {
		return 0, fmt.Errorf("stored position %q: %w", raw, err)
	}
	return id, nil
}

func (s *Store) featuresBatch(ctx context.Context, after int64) (int, int64, func(*sql.Tx) error, error) {
	type row struct {
		id int64
		p  names.Parsed
	}
	var batch []row
	if err := s.each(ctx, func(rows *sql.Rows) error {
		var r row
		var name string
		if err := rows.Scan(&r.id, &name); err != nil {
			return err
		}
		r.p = names.Parse(name)
		batch = append(batch, r)
		return nil
	}, "SELECT id, name FROM torrent_releases WHERE id > ? AND (quality IS NULL OR year IS NULL) ORDER BY id LIMIT ?", after, s.backfillBatch); err != nil {
		return 0, 0, nil, err
	}
	if len(batch) == 0 {
		return 0, 0, nil, nil
	}
	return len(batch), batch[len(batch)-1].id, func(tx *sql.Tx) error {
		for _, r := range batch {
			if _, err := tx.ExecContext(ctx, "UPDATE torrent_releases SET year = ?, season = ?, episode = ?, quality = CASE WHEN quality_layer IS NULL THEN ? ELSE quality END WHERE id = ?",
				nullInt(r.p.Year), nullInt(r.p.Season), nullInt(r.p.Episode), null(r.p.Quality), r.id); err != nil {
				return err
			}
		}
		return nil
	}, nil
}

// sourcesBatch reads the releases after the row ID after that have no source,
// and gives each the source its name tells, as ingest does.
func (s *Store) sourcesBatch(ctx context.Context, after int64) (int, int64, func(*sql.Tx) error, error) {
	type row struct {
		id     int64
		source string
	}
	var batch []row
	if err := s.each(ctx, func(rows *sql.Rows) error {
		var r row
		var name string
		if err := rows.Scan(&r.id, &name); err != nil {
			return err
		}
		r.source = names.Source(name)
		batch = append(batch, r)
		return nil
	}, "SELECT id, name FROM torrent_releases WHERE id > ? AND source IS NULL ORDER BY id LIMIT ?", after, s.backfillBatch); err != nil {
		return 0, 0, nil, err
	}
	if len(batch) == 0 {
		return 0, 0, nil, nil
	}
	return len(batch), batch[len(batch)-1].id, func(tx *sql.Tx) error {
		for _, r := range batch {
			if r.source == "" {
				continue
			}
			if _, err := tx.ExecContext(ctx, "UPDATE torrent_releases SET source = ?, source_confidence = 1 WHERE id = ?", r.source, r.id); err != nil {
				return err
			}
		}
		return nil
	}, nil
}

// adultRulesBatch reads the releases after the row ID after that are not of
// kind adult, and gives that kind to those rules.IsAdult takes by their name
// or stored file paths.
func (s *Store) adultRulesBatch(ctx context.Context, after int64) (int, int64, func(*sql.Tx) error, error) {
	type row struct {
		id    int64
		name  string
		files []rules.File
	}
	var batch []row
	if err := s.each(ctx, func(rows *sql.Rows) error {
		var r row
		var path sql.NullString
		if err := rows.Scan(&r.id, &r.name, &path); err != nil {
			return err
		}
		if len(batch) == 0 || batch[len(batch)-1].id != r.id {
			batch = append(batch, r)
		}
		if path.Valid {
			last := &batch[len(batch)-1]
			last.files = append(last.files, rules.File{Path: path.String})
		}
		return nil
	}, `SELECT t.id, t.name, f.path FROM (SELECT id, name FROM torrent_releases WHERE id > ? AND kind IS NOT 'adult' ORDER BY id LIMIT ?) t
		LEFT JOIN torrent_files f ON f.torrent_id = t.id ORDER BY t.id`, after, s.backfillBatch); err != nil {
		return 0, 0, nil, err
	}
	if len(batch) == 0 {
		return 0, 0, nil, nil
	}
	var adult []int64
	for _, r := range batch {
		if rules.IsAdult(r.name, r.files) {
			adult = append(adult, r.id)
		}
	}
	return len(batch), batch[len(batch)-1].id, func(tx *sql.Tx) error {
		if len(adult) == 0 {
			return nil
		}
		_, err := tx.ExecContext(ctx, "UPDATE torrent_releases SET kind = 'adult', kind_layer = ?, kind_confidence = NULL WHERE id IN ("+placeholders(len(adult))+")",
			append([]any{LayerRules}, int64Args(adult)...)...)
		return err
	}, nil
}

// probeAttemptsBatch reads the releases after the row ID after whose last
// probe read them and that keep failed attempts, and clears those as probed
// does.
func (s *Store) probeAttemptsBatch(ctx context.Context, after int64) (int, int64, func(*sql.Tx) error, error) {
	var ids []int64
	if err := s.each(ctx, func(rows *sql.Rows) error {
		var id int64
		if err := rows.Scan(&id); err != nil {
			return err
		}
		ids = append(ids, id)
		return nil
	}, "SELECT torrent_id FROM probe_releases WHERE torrent_id > ? AND outcome != ? AND attempts > 0 ORDER BY torrent_id LIMIT ?",
		after, ProbeFailed, s.backfillBatch); err != nil {
		return 0, 0, nil, err
	}
	if len(ids) == 0 {
		return 0, 0, nil, nil
	}
	return len(ids), ids[len(ids)-1], func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, "UPDATE probe_releases SET attempts = 0, retry_at = NULL WHERE torrent_id IN ("+placeholders(len(ids))+")", int64Args(ids)...)
		return err
	}, nil
}

// probeVideoBatch reads the releases after the row ID after whose last probe
// read their tracks, and sets their quality, HDR and codec as probeVideo
// does.
func (s *Store) probeVideoBatch(ctx context.Context, after int64) (int, int64, func(*sql.Tx) error, error) {
	var ids []int64
	if err := s.each(ctx, func(rows *sql.Rows) error {
		var id int64
		if err := rows.Scan(&id); err != nil {
			return err
		}
		ids = append(ids, id)
		return nil
	}, "SELECT torrent_id FROM probe_releases WHERE torrent_id > ? AND outcome = ? ORDER BY torrent_id LIMIT ?", after, ProbeTracks, s.backfillBatch); err != nil {
		return 0, 0, nil, err
	}
	if len(ids) == 0 {
		return 0, 0, nil, nil
	}
	tracks := map[int64][]Track{}
	if err := s.each(ctx, func(rows *sql.Rows) error {
		var id int64
		var t Track
		if err := rows.Scan(&id, &t.Codec, &t.Width, &t.HDR, &t.Default); err != nil {
			return err
		}
		t.Kind = "video"
		tracks[id] = append(tracks[id], t)
		return nil
	}, "SELECT torrent_id, codec, width, hdr, is_default FROM probe_tracks WHERE kind = 'video' AND torrent_id IN ("+placeholders(len(ids))+") ORDER BY torrent_id, idx",
		int64Args(ids)...); err != nil {
		return 0, 0, nil, err
	}
	return len(ids), ids[len(ids)-1], func(tx *sql.Tx) error {
		for _, id := range ids {
			if _, err := probeVideo(ctx, tx, id, tracks[id]); err != nil {
				return err
			}
		}
		return nil
	}, nil
}

// codesBatch reads the torrents after the row ID after and writes a marker in
// l, as a marker found at ingest is, for each whose name has l's codes. A
// probe that read a track in l keeps its layer.
func (s *Store) codesBatch(ctx context.Context, l audio.Language, after int64) (int, int64, func(*sql.Tx) error, error) {
	type row struct {
		id         int64
		name       string
		mark       string
		studios    sql.NullString
		scriptHint bool
	}
	var batch, coded []row
	if err := s.each(ctx, func(rows *sql.Rows) error {
		var r row
		if err := rows.Scan(&r.id, &r.name); err != nil {
			return err
		}
		batch = append(batch, r)
		return nil
	}, "SELECT id, name FROM torrent_releases WHERE id > ? ORDER BY id LIMIT ?", after, s.backfillBatch); err != nil {
		return 0, 0, nil, err
	}
	if len(batch) == 0 {
		return 0, 0, nil, nil
	}
	for _, r := range batch {
		if l.CodesIn(r.name) == nil {
			continue
		}
		files, err := s.files(ctx, r.id, s.opts.MaxFiles)
		if err != nil {
			return 0, 0, nil, err
		}
		r.mark, r.scriptHint = l.Mark(r.name, files), l.ScriptHint(r.name, files)
		if r.studios, err = studiosColumn(l.StudiosIn(r.name, files)); err != nil {
			return 0, 0, nil, err
		}
		coded = append(coded, r)
	}
	return len(batch), batch[len(batch)-1].id, func(tx *sql.Tx) error {
		for _, r := range coded {
			if _, err := tx.ExecContext(ctx, `INSERT INTO torrent_audio (torrent_id, language, marker, mark, studios, script_hint, probability, layer)
				VALUES (?1, ?2, 1, ?3, ?4, ?5, 1, ?6) ON CONFLICT (torrent_id, language) DO UPDATE SET marker = 1, mark = ?3,
				studios = coalesce(torrent_audio.studios, ?4), probability = 1,
				layer = CASE WHEN torrent_audio.layer = ?7 AND torrent_audio.probability = 1 THEN ?7 ELSE ?6 END`,
				r.id, l.Tag, r.mark, r.studios, r.scriptHint, LayerRules, LayerProbe); err != nil {
				return err
			}
		}
		return nil
	}, nil
}

// subtitleMarksBatch reads the markers in l of the rules layer after the
// row ID after, and clears the marker, mark, probability and layer of each
// that only a word in a subtitle file's path gave.
func (s *Store) subtitleMarksBatch(ctx context.Context, l audio.Language, after int64) (int, int64, func(*sql.Tx) error, error) {
	type row struct {
		id   int64
		name string
	}
	var batch []row
	if err := s.each(ctx, func(rows *sql.Rows) error {
		var r row
		if err := rows.Scan(&r.id, &r.name); err != nil {
			return err
		}
		batch = append(batch, r)
		return nil
	}, `SELECT t.id, t.name FROM torrent_audio a JOIN torrent_releases t ON t.id = a.torrent_id
		WHERE a.language = ? AND a.marker AND a.layer = ? AND a.torrent_id > ? ORDER BY a.torrent_id LIMIT ?`, l.Tag, LayerRules, after, s.backfillBatch); err != nil {
		return 0, 0, nil, err
	}
	if len(batch) == 0 {
		return 0, 0, nil, nil
	}
	var unmarked []int64
	for _, r := range batch {
		files, err := s.files(ctx, r.id, s.opts.MaxFiles)
		if err != nil {
			return 0, 0, nil, err
		}
		if !l.Marker(r.name, files) && slices.ContainsFunc(files, func(f rules.File) bool { return audio.Subtitle(f.Path) && l.Marker(f.Path, nil) }) {
			unmarked = append(unmarked, r.id)
		}
	}
	return len(batch), batch[len(batch)-1].id, func(tx *sql.Tx) error {
		for _, id := range unmarked {
			if _, err := tx.ExecContext(ctx, `UPDATE torrent_audio SET marker = 0, mark = NULL, probability = NULL, layer = NULL
				WHERE torrent_id = ? AND language = ? AND layer = ?`, id, l.Tag, LayerRules); err != nil {
				return err
			}
		}
		return nil
	}, nil
}

func (s *Store) marksBatch(ctx context.Context, l audio.Language, after int64) (int, int64, func(*sql.Tx) error, error) {
	type row struct {
		id      int64
		name    string
		mark    string
		studios sql.NullString
	}
	var batch []row
	if err := s.each(ctx, func(rows *sql.Rows) error {
		var r row
		if err := rows.Scan(&r.id, &r.name); err != nil {
			return err
		}
		batch = append(batch, r)
		return nil
	}, `SELECT t.id, t.name FROM torrent_audio a JOIN torrent_releases t ON t.id = a.torrent_id
		WHERE a.language = ? AND a.marker AND a.torrent_id > ? ORDER BY a.torrent_id LIMIT ?`, l.Tag, after, s.backfillBatch); err != nil {
		return 0, 0, nil, err
	}
	if len(batch) == 0 {
		return 0, 0, nil, nil
	}
	for i := range batch {
		r := &batch[i]
		files, err := s.files(ctx, r.id, s.opts.MaxFiles)
		if err != nil {
			return 0, 0, nil, err
		}
		r.mark = l.Mark(r.name, files)
		if r.studios, err = studiosColumn(l.StudiosIn(r.name, files)); err != nil {
			return 0, 0, nil, err
		}
	}
	return len(batch), batch[len(batch)-1].id, func(tx *sql.Tx) error {
		for _, r := range batch {
			if r.mark == "" {
				continue
			}
			if _, err := tx.ExecContext(ctx, `UPDATE torrent_audio SET mark = ?1, studios = ?2 WHERE torrent_id = ?3 AND language = ?4
				AND (mark IS NOT ?1 OR studios IS NOT ?2)`, r.mark, r.studios, r.id, l.Tag); err != nil {
				return err
			}
		}
		return nil
	}, nil
}

// probeStudiosBatch reads the releases with probed audio tracks after the
// row ID after, and writes the studios of l named in the tracks in l to
// each release's audio in l, after those stored.
func (s *Store) probeStudiosBatch(ctx context.Context, l audio.Language, after int64) (int, int64, func(*sql.Tx) error, error) {
	var ids []int64
	if err := s.each(ctx, func(rows *sql.Rows) error {
		var id int64
		if err := rows.Scan(&id); err != nil {
			return err
		}
		ids = append(ids, id)
		return nil
	}, "SELECT DISTINCT torrent_id FROM probe_tracks WHERE kind = 'audio' AND torrent_id > ? ORDER BY torrent_id LIMIT ?", after, s.backfillBatch); err != nil {
		return 0, 0, nil, err
	}
	if len(ids) == 0 {
		return 0, 0, nil, nil
	}
	names := map[int64][]string{}
	if err := s.each(ctx, func(rows *sql.Rows) error {
		var id int64
		var t Track
		if err := rows.Scan(&id, &t.Language, &t.LanguageBCP47, &t.Name); err != nil {
			return err
		}
		if t.In(l.Tag) {
			names[id] = append(names[id], t.Name)
		}
		return nil
	}, "SELECT torrent_id, language, language_bcp47, name FROM probe_tracks WHERE kind = 'audio' AND torrent_id IN ("+placeholders(len(ids))+")", int64Args(ids)...); err != nil {
		return 0, 0, nil, err
	}
	return len(ids), ids[len(ids)-1], func(tx *sql.Tx) error {
		for _, id := range ids {
			if len(names[id]) == 0 {
				continue
			}
			studios, err := mergedStudios(ctx, tx, id, l.Tag, names[id])
			if err != nil {
				return err
			}
			if _, err := tx.ExecContext(ctx, "UPDATE torrent_audio SET studios = ?1 WHERE torrent_id = ?2 AND language = ?3 AND studios IS NOT ?1", studios, id, l.Tag); err != nil {
				return err
			}
		}
		return nil
	}, nil
}

// probeMarkersBatch reads the releases with probed tracks and a marker in l
// after the row ID after, and sets the probability in l their tracks decide
// as ProbeDone does.
func (s *Store) probeMarkersBatch(ctx context.Context, l audio.Language, after int64) (int, int64, func(*sql.Tx) error, error) {
	var ids []int64
	if err := s.each(ctx, func(rows *sql.Rows) error {
		var id int64
		if err := rows.Scan(&id); err != nil {
			return err
		}
		ids = append(ids, id)
		return nil
	}, `SELECT a.torrent_id FROM torrent_audio a JOIN probe_releases p ON p.torrent_id = a.torrent_id
		WHERE a.language = ? AND a.layer = ? AND p.outcome = ? AND a.torrent_id > ? ORDER BY a.torrent_id LIMIT ?`,
		l.Tag, LayerRules, ProbeTracks, after, s.backfillBatch); err != nil {
		return 0, 0, nil, err
	}
	if len(ids) == 0 {
		return 0, 0, nil, nil
	}
	tracks := map[int64][]Track{}
	if err := s.each(ctx, func(rows *sql.Rows) error {
		var id int64
		var t Track
		if err := rows.Scan(&id, &t.Kind, &t.Language, &t.LanguageBCP47, &t.Name); err != nil {
			return err
		}
		tracks[id] = append(tracks[id], t)
		return nil
	}, "SELECT torrent_id, kind, language, language_bcp47, name FROM probe_tracks WHERE torrent_id IN ("+placeholders(len(ids))+") ORDER BY torrent_id, idx",
		int64Args(ids)...); err != nil {
		return 0, 0, nil, err
	}
	return len(ids), ids[len(ids)-1], func(tx *sql.Tx) error {
		for _, id := range ids {
			if err := probeAudio(ctx, tx, id, l.Tag, tracks[id]); err != nil {
				return err
			}
		}
		return nil
	}, nil
}
