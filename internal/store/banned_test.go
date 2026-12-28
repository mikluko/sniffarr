package store

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"sarak.sh/mikluko/sniffarr/internal/rules"
	"sarak.sh/mikluko/sniffarr/internal/rules/rulestest"
)

func TestRejectBanned(t *testing.T) {
	ctx := context.Background()
	s := open(t)
	first, err := s.Reject(ctx, hash(1), rules.Banned, rulestest.BannedName(), 1<<30, t0)
	require.NoError(t, err)
	require.True(t, first)
	require.JSONEq(t, `{"reason":"banned"}`, entry(t, s, hash(1), JournalFetched, "rejected").Detail, "neither name nor size")
	requireVersioned(t, s, 1)

	_, _, err = s.Insert(ctx, torrent(2, "Heat.1995", "Heat.1995.mkv"))
	require.NoError(t, err)
	first, err = s.Reject(ctx, hash(2), rules.Software, "Heat.1995", 1, t0)
	require.NoError(t, err)
	require.False(t, first, "a stored hash is rejected for no other reason")
	first, err = s.Refuse(ctx, hash(2), rules.BannedVersion, t0)
	require.NoError(t, err)
	require.True(t, first, "a stored hash is refused")
	first, err = s.Refuse(ctx, hash(2), rules.BannedVersion, t0)
	require.NoError(t, err)
	require.False(t, first)
}

// planted sets a column to a banned name, which no write of the store takes,
// as a release without the rule would have: query is given the name and args.
func planted(t *testing.T, s *Store, query string, args ...any) {
	t.Helper()
	res, err := s.w.ExecContext(context.Background(), query, append([]any{rulestest.BannedName()}, args...)...)
	require.NoError(t, err)
	n, err := res.RowsAffected()
	require.NoError(t, err)
	require.Positive(t, n)
}

// bannedReleases stores probeable releases as rules that predate Banned
// would: one with a banned name, one with a banned file path, one with a
// banned listing title, and a clean one, whose hash it returns last.
func bannedReleases(t *testing.T, s *Store) []Hash {
	t.Helper()
	out := []Hash{
		insertProbeable(t, s, 1, "Holiday", 9, "a.mkv"),
		insertProbeable(t, s, 2, "Holiday", 8, "Holiday/a.mkv"),
		insertProbeable(t, s, 4, "Holiday", 7, "a.mkv"),
		insertProbeable(t, s, 5, "Heat.1995", 6, "Heat.1995.mkv"),
	}
	_, err := s.RecordListing(context.Background(), Listing{Source: "spidarr", Hash: out[2], Title: "Holiday"}, t0)
	require.NoError(t, err)
	planted(t, s, "UPDATE torrent_releases SET name = ? WHERE infohash = ?", out[0][:])
	planted(t, s, "UPDATE torrent_files SET path = 'Holiday/' || ? || '.mkv' WHERE torrent_id = (SELECT id FROM torrent_releases WHERE infohash = ?)", out[1][:])
	planted(t, s, "UPDATE torznab_listings SET title = ? WHERE infohash = ?", out[2][:])
	return out
}

// No write of the store takes a banned name: each refuses the infohash, and
// the name is nowhere in the database's files.
func TestNoWriteTakesABannedName(t *testing.T) {
	ctx := context.Background()
	name := rulestest.BannedName()
	hidden := make([]rules.File, DefaultMaxFiles+1)
	for i := range hidden {
		hidden[i] = rules.File{Path: "a.mkv", Size: 2}
	}
	hidden[DefaultMaxFiles] = rules.File{Path: "extra/" + name + ".jpg", Size: 1}
	const reason = `{"reason":"banned"}`
	for write, tt := range map[string]struct {
		do func(t *testing.T, s *Store, h Hash)
		// journaled is the detail of the only entry, "" for none.
		journaled string
	}{
		"Insert, the name": {func(t *testing.T, s *Store, h Hash) {
			inserted, copied, err := s.Insert(ctx, Torrent{Hash: h, Name: name, Size: 1, Discovery: Sample, SeenAt: t0})
			require.NoError(t, err)
			require.False(t, inserted)
			require.Zero(t, copied)
		}, reason},
		"Insert, a file past those it stores": {func(t *testing.T, s *Store, h Hash) {
			inserted, _, err := s.Insert(ctx, Torrent{Hash: h, Name: "Holiday", Size: 1, Files: hidden, Discovery: Sample, SeenAt: t0})
			require.NoError(t, err)
			require.False(t, inserted)
		}, reason},
		"RecordListing": {func(t *testing.T, s *Store, h Hash) {
			for _, first := range []bool{true, false} {
				rec, err := s.RecordListing(ctx, Listing{Source: "spidarr", Hash: h, Title: name}, t0)
				require.NoError(t, err)
				require.Equal(t, ListingRecorded{New: first, Refused: true}, rec)
			}
		}, ""},
		"RecordArr": {func(t *testing.T, s *Store, h Hash) {
			for _, hash := range []*Hash{nil, &h} {
				rec, err := s.RecordArr(ctx, ArrEvent{App: AppRadarr, Event: EventGrab, Key: "a", Hash: hash, Type: TypeMovie, TMDBID: 348, Title: name, At: t0}, t0)
				require.NoError(t, err)
				require.Equal(t, ArrRecorded{Refused: true}, rec)
			}
		}, ""},
		"Reject, for another reason": {func(t *testing.T, s *Store, h Hash) {
			first, err := s.Reject(ctx, h, rules.Software, name, 1, t0)
			require.NoError(t, err)
			require.True(t, first)
		}, reason},
		"JournalListed": {func(t *testing.T, s *Store, h Hash) {
			require.NoError(t, s.JournalListed(ctx, h, t0, "queued", Detail("title", name, "source", "spidarr")))
			_, err := s.Refuse(ctx, h, rules.BannedVersion, t0)
			require.NoError(t, err)
		}, `{"source":"spidarr"}`},
	} {
		t.Run(write, func(t *testing.T) {
			dir := t.TempDir()
			s, db := openAt(t, filepath.Join(dir, "test.db"))
			t.Cleanup(func() { require.NoError(t, db.Close()) })
			_, _, err := s.Insert(ctx, torrent(9, "Heat.1995", "Heat.1995.mkv"))
			require.NoError(t, err)

			tt.do(t, s, hash(1))
			held, err := s.Screen(ctx, []Hash{hash(1)}, t0)
			require.NoError(t, err)
			require.Equal(t, map[Hash]Screened{hash(1): {Rejected: true}}, held)
			requireVersioned(t, s, 1)
			entries, err := s.Journal(ctx, hash(1), 10)
			require.NoError(t, err)
			if tt.journaled == "" {
				require.Empty(t, entries)
			} else {
				require.Len(t, entries, 1)
				require.JSONEq(t, tt.journaled, entries[0].Detail)
			}

			kept := databaseBytes(t, dir)
			require.True(t, bytes.Contains(kept, []byte("Heat.1995")))
			require.False(t, bytes.Contains(kept, []byte(name)), "the name is in the database")
		})
	}
}

// The deletion of a release stored before the rule journals no name.
func TestSweepJournalsNoBannedName(t *testing.T) {
	ctx := context.Background()
	s := open(t)
	h := bannedReleases(t, s)[0]
	_, err := s.Sweep(ctx, t0.Add(time.Hour), t0.Add(time.Hour), t0, 10)
	require.NoError(t, err)
	require.NotContains(t, entry(t, s, h, JournalDeleted, "idle").Detail, "name")
}

func requireRefused(t *testing.T, s *Store, hs []Hash) {
	t.Helper()
	held, err := s.Screen(context.Background(), hs, t0)
	require.NoError(t, err)
	for i, h := range hs {
		require.Equal(t, i < len(hs)-1, held[h].Rejected, "release %d", i)
	}
	requireVersioned(t, s, len(hs)-1)
}

// requireVersioned fails the test unless n hashes are refused, each by
// rules.BannedVersion and none for good.
func requireVersioned(t *testing.T, s *Store, n int) {
	t.Helper()
	var refused, forGood int
	require.NoError(t, s.r.QueryRowContext(context.Background(), `SELECT (SELECT count(*) FROM ingest_refused WHERE version = ?),
		(SELECT count(*) FROM ingest_rejected)`, rules.BannedVersion).Scan(&refused, &forGood))
	require.Equal(t, n, refused)
	require.Zero(t, forGood)
}

func TestBannedNeverProbed(t *testing.T) {
	ctx := context.Background()
	t.Run("background", func(t *testing.T) {
		s := open(t)
		hs := bannedReleases(t, s)
		require.Equal(t, hs[3:], background(t, s, t0))
		requireRefused(t, s, hs)
		require.Equal(t, hs[3:], background(t, s, t0))
		require.False(t, due(t, s, hs[0], t0))
	})
	t.Run("search", func(t *testing.T) {
		s := open(t)
		hs := bannedReleases(t, s)
		want, err := s.WantProbe(ctx, hs, ProbeWant{T: "search"}, t0)
		require.NoError(t, err)
		require.Equal(t, []ProbeOrder{{Hash: hs[3]}}, want)
		requireRefused(t, s, hs)
		require.NotContains(t, entries(t, s, hs[0]), "probe_wanted/search")
	})
	t.Run("request", func(t *testing.T) {
		s := open(t)
		hs := bannedReleases(t, s)
		readable, stored, err := s.RequestProbe(ctx, hs, t0)
		require.NoError(t, err)
		require.Equal(t, hs[3:], readable)
		require.Equal(t, 4, stored)
		requireRefused(t, s, hs)
	})
}

func TestCountAndRemoveBanned(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "test.db")
	s, db := openAt(t, path)
	t.Cleanup(func() { require.NoError(t, db.Close()) })

	hs := bannedReleases(t, s)
	require.NoError(t, s.RecordProbeLease(ctx, ProbeLease{Hash: hs[0], Priority: PrioritySample, MaxBytes: 1, Until: t0}, t0))
	require.NoError(t, s.ProbeDone(ctx, hs[0], Probe{Outcome: ProbeUnknown, Downloaded: 1}, t0))
	require.NoError(t, s.RecordProbeLease(ctx, ProbeLease{Hash: hs[1], Priority: PrioritySample, MaxBytes: 1, Until: t0}, t0))
	for key, h := range map[string]*Hash{"a": &hs[0], "b": nil} {
		_, err := s.RecordArr(ctx, ArrEvent{App: AppRadarr, Event: EventGrab, Key: key, Hash: h, Title: "Holiday", At: t0}, t0)
		require.NoError(t, err)
	}
	planted(t, s, "UPDATE arr_events SET title = ?")

	counts := func() BannedCounts {
		c, err := CountBanned(ctx, path, nil)
		require.NoError(t, err)
		return c
	}
	var progress BannedProgress
	_, err := CountBanned(ctx, path, &progress)
	require.NoError(t, err)
	requireRead(t, &progress, 3)
	before := counts()
	require.Positive(t, before.Journal)
	journaled := before.Journal
	before.Journal = 0
	require.Equal(t, BannedCounts{Torrents: 3, Releases: 3, Listings: 1, Events: 2, Probed: 2, Downloaded: 1}, before)
	require.Equal(t, journaled, counts().Journal, "counting writes nothing")

	var planned BannedCounts
	removed, err := s.RemoveBanned(ctx, t0, func(c BannedCounts) {
		planned = c
		require.Equal(t, c, counts(), "nothing is deleted yet")
	}, nil, nil)
	require.NoError(t, err)
	require.Equal(t, planned, removed)
	require.Equal(t, journaled, removed.Journal)
	require.Equal(t, 3, removed.Releases)
	require.Equal(t, BannedCounts{}, counts())
	requireRefused(t, s, hs)
	_, err = s.Get(ctx, hs[3])
	require.NoError(t, err, "the clean release stays")
	left, err := s.Search(ctx, Query{Limit: 10})
	require.NoError(t, err)
	require.Equal(t, hs[3:], hashes(left))

	_, err = CountBanned(ctx, filepath.Join(t.TempDir(), "absent.db"), nil)
	require.Error(t, err)
}

// requireRead fails the test unless p tells of a search that has read every
// name it counted and counted what is stored of n torrents.
func requireRead(t *testing.T, p *BannedProgress, n int64) {
	t.Helper()
	require.Positive(t, p.Stored.Load())
	require.Equal(t, p.Stored.Load(), p.Read.Load(), "names read")
	require.Equal(t, n, p.Torrents.Load())
	require.Equal(t, n, p.Counted.Load())
}

// A release refused for a name the store does not hold is banned all the
// same: a file past those it keeps, or a title not recorded.
func TestBannedRefused(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "test.db")
	s, db := openAt(t, path)
	t.Cleanup(func() { require.NoError(t, db.Close()) })

	insertProbeable(t, s, 1, "Holiday", 9, "a.mkv")
	refused, err := s.Refuse(ctx, hash(1), rules.BannedVersion, t0)
	require.NoError(t, err)
	require.True(t, refused)
	_, err = s.Refuse(ctx, hash(2), rules.BannedVersion, t0)
	require.NoError(t, err)
	insertProbeable(t, s, 3, "Heat.1995", 8, "Heat.1995.mkv")

	c, err := CountBanned(ctx, path, nil)
	require.NoError(t, err)
	require.Equal(t, 1, c.Torrents, "stored ones, rejected as banned")
	require.Equal(t, 1, c.Releases)
	removed, err := s.RemoveBanned(ctx, t0, func(BannedCounts) {}, nil, nil)
	require.NoError(t, err)
	require.Equal(t, c, removed)
	left, err := s.Search(ctx, Query{Limit: 10})
	require.NoError(t, err)
	require.Equal(t, []Hash{hash(3)}, hashes(left))
}

// A refusal by another version of the rule rejects nothing: its hash is taken
// in or refused again, and its release is probed, and neither counted nor
// deleted.
func TestRefusedByAnotherVersion(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "test.db")
	s, db := openAt(t, path)
	t.Cleanup(func() { require.NoError(t, db.Close()) })

	for _, version := range []int{rules.BannedVersion - 1, rules.BannedVersion + 1} {
		for b := range byte(2) {
			first, err := s.Refuse(ctx, hash(1+b), version, t0)
			require.NoError(t, err)
			require.True(t, first)
			first, err = s.Refuse(ctx, hash(1+b), version, t0)
			require.NoError(t, err)
			require.False(t, first, "refused by that version already")
		}
	}
	held, err := s.Screen(ctx, []Hash{hash(1), hash(2)}, t0)
	require.NoError(t, err)
	require.Empty(t, held)
	_, rejected, err := s.Known(ctx, []Hash{hash(1), hash(2)}, t0)
	require.NoError(t, err)
	require.Empty(t, rejected)

	insertProbeable(t, s, 1, "Heat.1995", 9, "Heat.1995.mkv")
	require.Equal(t, []Hash{hash(1)}, background(t, s, t0))
	counts, err := CountBanned(ctx, path, nil)
	require.NoError(t, err)
	require.Zero(t, counts)
	removed, err := s.RemoveBanned(ctx, t0, func(BannedCounts) {}, nil, nil)
	require.NoError(t, err)
	require.Zero(t, removed)
	_, err = s.Get(ctx, hash(1))
	require.NoError(t, err)

	first, err := s.Reject(ctx, hash(2), rules.Banned, rulestest.BannedName(), 1<<30, t0)
	require.NoError(t, err)
	require.True(t, first, "refused again")
	stats, err := s.Stats(ctx, t0, 1)
	require.NoError(t, err)
	require.Equal(t, map[string]int64{"banned": 1}, stats.Rejected, "once, whichever versions refused it")
	_, rejected, err = s.Known(ctx, []Hash{hash(1), hash(2)}, t0)
	require.NoError(t, err)
	require.Equal(t, map[Hash]bool{hash(2): true}, rejected)
	first, err = s.Reject(ctx, hash(2), rules.Software, "Heat.1995", 1, t0)
	require.NoError(t, err)
	require.False(t, first, "no name is journaled on a refused hash")
	first, err = s.Refuse(ctx, hash(2), rules.BannedVersion+2, t0)
	require.NoError(t, err)
	require.False(t, first, "rejected already")
}

// A database that no release with the rule has opened is counted all the same.
func TestCountBannedWithoutRefusals(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "test.db")
	s, db := openAt(t, path)
	t.Cleanup(func() { require.NoError(t, db.Close()) })
	bannedReleases(t, s)
	_, err := db.W.ExecContext(ctx, "DROP TABLE ingest_refused")
	require.NoError(t, err)
	counts, err := CountBanned(ctx, path, nil)
	require.NoError(t, err)
	require.Equal(t, 3, counts.Torrents)
}

// tooLong is a banned name and more text than rules.Judge reads.
func tooLong() string { return rulestest.BannedName() + strings.Repeat(" a", rules.MaxText/2) }

// No write of the store judges or takes a text that is too long: each rejects
// the infohash for that and for good, and the text is not counted as banned.
func TestNoWriteTakesTooLongText(t *testing.T) {
	ctx := context.Background()
	const reason = `{"reason":"toolong","size":1}`
	for write, tt := range map[string]struct {
		do        func(t *testing.T, s *Store, h Hash) (first bool)
		journaled string
	}{
		"Insert, the name": {func(t *testing.T, s *Store, h Hash) bool {
			inserted, _, err := s.Insert(ctx, Torrent{Hash: h, Name: tooLong(), Size: 1, Discovery: Sample, SeenAt: t0})
			require.NoError(t, err)
			return !inserted
		}, reason},
		"Insert, the paths": {func(t *testing.T, s *Store, h Hash) bool {
			inserted, _, err := s.Insert(ctx, Torrent{Hash: h, Name: "Holiday", Size: 1, Files: []rules.File{{Path: "a.mkv", Size: 9}, {Path: tooLong(), Size: 1}}, Discovery: Sample, SeenAt: t0})
			require.NoError(t, err)
			return !inserted
		}, reason},
		"RecordListing": {func(t *testing.T, s *Store, h Hash) bool {
			rec, err := s.RecordListing(ctx, Listing{Source: "spidarr", Hash: h, Title: tooLong()}, t0)
			require.NoError(t, err)
			require.True(t, rec.Refused)
			again, err := s.RecordListing(ctx, Listing{Source: "spidarr", Hash: h, Title: tooLong()}, t0)
			require.NoError(t, err)
			require.Equal(t, ListingRecorded{Refused: true}, again)
			return rec.New
		}, ""},
		"RecordArr": {func(t *testing.T, s *Store, h Hash) bool {
			for _, hash := range []*Hash{nil, &h} {
				rec, err := s.RecordArr(ctx, ArrEvent{App: AppRadarr, Event: EventGrab, Key: "a", Hash: hash, Type: TypeMovie, TMDBID: 348, Title: tooLong(), At: t0}, t0)
				require.NoError(t, err)
				require.Equal(t, ArrRecorded{Refused: true}, rec)
			}
			return true
		}, ""},
		"Reject": {func(t *testing.T, s *Store, h Hash) bool {
			first, err := s.Reject(ctx, h, rules.TooLong, tooLong(), 1, t0)
			require.NoError(t, err)
			return first
		}, reason},
	} {
		t.Run(write, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "test.db")
			s, db := openAt(t, path)
			t.Cleanup(func() { require.NoError(t, db.Close()) })
			require.True(t, tt.do(t, s, hash(1)))

			held, err := s.Screen(ctx, []Hash{hash(1)}, t0)
			require.NoError(t, err)
			require.Equal(t, map[Hash]Screened{hash(1): {Rejected: true}}, held)
			stats, err := s.Stats(ctx, t0, 1)
			require.NoError(t, err)
			require.Equal(t, map[string]int64{"toolong": 1}, stats.Rejected)
			entries, err := s.Journal(ctx, hash(1), 10)
			require.NoError(t, err)
			if tt.journaled == "" {
				require.Empty(t, entries)
			} else {
				require.Len(t, entries, 1)
				require.JSONEq(t, tt.journaled, entries[0].Detail)
			}
			counts, err := CountBanned(ctx, path, nil)
			require.NoError(t, err)
			require.Zero(t, counts)
		})
	}
}

// A title that is too long leaves the stored release it is given to as it is.
func TestTooLongTitleOfStored(t *testing.T) {
	ctx := context.Background()
	s := open(t)
	h := insertProbeable(t, s, 1, "Heat.1995", 9, "Heat.1995.mkv")
	rec, err := s.RecordListing(ctx, Listing{Source: "spidarr", Hash: h, Title: tooLong()}, t0)
	require.NoError(t, err)
	require.Equal(t, ListingRecorded{Refused: true}, rec)
	_, err = s.RecordArr(ctx, ArrEvent{App: AppRadarr, Event: EventGrab, Key: "a", Hash: &h, Title: tooLong(), At: t0}, t0)
	require.NoError(t, err)
	held, err := s.Screen(ctx, []Hash{h}, t0)
	require.NoError(t, err)
	require.Equal(t, map[Hash]Screened{h: {Stored: true}}, held)
	require.Equal(t, []Hash{h}, background(t, s, t0))
}

// A release that an earlier version stored and that is too long to be judged is
// neither counted nor removed as banned, though its text and the beginning the
// journal keeps of it hold a banned name; nor is it probed. A banned title,
// which can be judged, still counts.
func TestStoredTooLongIsNotBanned(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "test.db")
	s, db := openAt(t, path)
	t.Cleanup(func() { require.NoError(t, db.Close()) })
	byName, byPath, titled := insertProbeable(t, s, 1, "Holiday", 9, "a.mkv"), insertProbeable(t, s, 2, "Holiday", 8, "a.mkv", "b.mkv"), insertProbeable(t, s, 3, "Holiday", 7, "a.mkv")
	clean := insertProbeable(t, s, 4, "Heat.1995", 6, "Heat.1995.mkv")
	_, err := s.RecordListing(ctx, Listing{Source: "spidarr", Hash: titled, Title: "Holiday"}, t0)
	require.NoError(t, err)
	padding := strings.Repeat(" a", rules.MaxText/2)
	planted(t, s, "UPDATE torrent_releases SET name = ? || ? WHERE infohash IN (?, ?)", padding, byName[:], titled[:])
	planted(t, s, "UPDATE torrent_files SET path = ? || ? || '.mkv' WHERE torrent_id = (SELECT id FROM torrent_releases WHERE infohash = ?) AND idx = 1", padding, byPath[:])
	planted(t, s, "UPDATE torrent_journal SET detail = json_set(detail, '$.name', ?) WHERE infohash = ?", byName[:])
	planted(t, s, "UPDATE torrent_journal SET detail = json_set(detail, '$.path', ?) WHERE infohash = ?", byPath[:])

	counts, err := CountBanned(ctx, path, nil)
	require.NoError(t, err)
	require.Zero(t, counts)
	require.Equal(t, []Hash{clean}, background(t, s, t0))
	require.Equal(t, []Hash{clean}, background(t, s, t0))
	held, err := s.Screen(ctx, []Hash{byName, byPath}, t0)
	require.NoError(t, err)
	require.Equal(t, map[Hash]Screened{byName: {Stored: true, Rejected: true}, byPath: {Stored: true, Rejected: true}}, held)

	planted(t, s, "UPDATE torznab_listings SET title = ? WHERE infohash = ?", titled[:])
	removed, err := s.RemoveBanned(ctx, t0, func(BannedCounts) {}, nil, nil)
	require.NoError(t, err)
	require.Equal(t, 1, removed.Releases)
	left, err := s.Search(ctx, Query{Limit: 10})
	require.NoError(t, err)
	require.ElementsMatch(t, []Hash{byName, byPath, clean}, hashes(left))
}

// databaseBytes returns what the files of the database in dir hold.
func databaseBytes(t *testing.T, dir string) []byte {
	t.Helper()
	files, err := os.ReadDir(dir)
	require.NoError(t, err)
	var out []byte
	for _, f := range files {
		b, err := os.ReadFile(filepath.Join(dir, f.Name()))
		require.NoError(t, err)
		out = append(out, b...)
	}
	return out
}

// A prober may report a path that is not among those the store holds, one a
// prober without this version of the rule did not judge: the release is
// rejected for it, and of the probe only what it downloaded is kept.
func TestProbeDoneJudgesThePath(t *testing.T) {
	ctx := context.Background()
	for name, tt := range map[string]struct {
		path, reason string
		// counted is what CountBanned says of the release's download.
		counted int
	}{
		"banned":   {"Holiday/" + rulestest.BannedName() + ".mkv", "banned", 1},
		"too long": {tooLong(), "toolong", 0},
	} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			s, db := openAt(t, filepath.Join(dir, "test.db"))
			t.Cleanup(func() { require.NoError(t, db.Close()) })
			h := insertProbeable(t, s, 1, "Holiday", 9, "a.mkv")

			require.NoError(t, s.ProbeDone(ctx, h, Probe{Outcome: ProbeTracks, Path: tt.path, Format: "matroska",
				Tracks: []Track{{Kind: "video", Width: 1920}}, Downloaded: 1}, t0))

			admitted, err := s.Admit(ctx, []Hash{h}, t0)
			require.NoError(t, err)
			require.Empty(t, admitted)
			stats, err := s.Stats(ctx, t0, 1)
			require.NoError(t, err)
			require.Equal(t, map[string]int64{tt.reason: 1}, stats.Rejected)
			require.NotContains(t, entries(t, s, h), "probed/tracks")
			require.JSONEq(t, `{"downloaded":1}`, entry(t, s, h, JournalProbed, ProbeUnknown).Detail, "nothing of what was read")
			c, err := CountBanned(ctx, filepath.Join(dir, "test.db"), nil)
			require.NoError(t, err)
			require.Equal(t, tt.counted, c.Downloaded)
			var probes int
			require.NoError(t, s.r.QueryRowContext(ctx, "SELECT (SELECT count(*) FROM probe_releases) + (SELECT count(*) FROM probe_tracks)").Scan(&probes))
			require.Zero(t, probes)
			require.False(t, bytes.Contains(databaseBytes(t, dir), []byte(tt.path)), "the path is in the database")
		})
	}
}

// A release whose probe record alone holds a banned path, stored unjudged by
// an earlier version, is counted and removed as banned, and is not admitted.
func TestStoredProbePathIsJudged(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "test.db")
	s, db := openAt(t, path)
	t.Cleanup(func() { require.NoError(t, db.Close()) })
	probed := insertProbeable(t, s, 1, "Holiday", 9, "a.mkv")
	clean := insertProbeable(t, s, 2, "Heat.1995", 8, "Heat.1995.mkv")
	require.NoError(t, s.ProbeDone(ctx, probed, Probe{Outcome: ProbeTracks, Path: "a.mkv"}, t0))
	planted(t, s, "UPDATE probe_releases SET path = ? || '.mkv' WHERE torrent_id = (SELECT id FROM torrent_releases WHERE infohash = ?)", probed[:])

	counts, err := CountBanned(ctx, path, nil)
	require.NoError(t, err)
	require.Equal(t, 1, counts.Torrents)
	require.Equal(t, 1, counts.Releases)

	admitted, err := s.Admit(ctx, []Hash{probed, clean}, t0)
	require.NoError(t, err)
	require.Equal(t, []Hash{clean}, admitted)

	removed, err := s.RemoveBanned(ctx, t0, func(BannedCounts) {}, nil, nil)
	require.NoError(t, err)
	require.Equal(t, 1, removed.Releases)
}

// A title or a query the rule refuses is also kept apart from any banned
// torrent: by a search of TMDB, by the match of a title no release has any
// more, and by the journal of a release a search returned. Each is counted and
// removed, and those the rule accepts stay.
func TestCountAndRemoveBannedQueries(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	path := filepath.Join(dir, "test.db")
	s, db := openAt(t, path)
	t.Cleanup(func() { require.NoError(t, db.Close()) })
	// As NormalQuery and a title key spell them.
	query := strings.ToLower(rulestest.BannedName())
	refusedKey, keptKey := "y:"+query, "y:heat 1995"

	kept := insertProbeable(t, s, 1, "Heat.1995", 9, "Heat.1995.mkv")
	banned := insertProbeable(t, s, 2, "Holiday", 8, "a.mkv")
	want := func(at time.Time, q string, hs ...Hash) {
		_, err := s.WantProbe(ctx, hs, ProbeWant{T: "search", Query: q}, at)
		require.NoError(t, err)
	}
	want(t0, query, kept, banned)
	want(t0.Add(48*time.Hour), "heat", kept)
	planted(t, s, "UPDATE torrent_releases SET name = ? WHERE infohash = ?", banned[:])
	for _, q := range []string{query, "heat"} {
		for _, typ := range []string{TypeMovie, TypeTV} {
			_, err := s.RecordSearch(ctx, typ, q, nil, t0)
			require.NoError(t, err)
		}
	}
	for _, key := range []string{refusedKey, keptKey} {
		_, _, err := s.RecordMatch(ctx, key, Found{Trigger: TriggerWorker}, t0)
		require.NoError(t, err)
	}
	ofBanned := len(entries(t, s, banned))

	var progress BannedProgress
	counts, err := CountBanned(ctx, path, &progress)
	require.NoError(t, err)
	require.Equal(t, BannedCounts{Torrents: 1, Releases: 1, Journal: ofBanned + 1, Searches: 2, Matches: 1}, counts)
	requireRead(t, &progress, 1)

	var removal BannedProgress
	removed, err := s.RemoveBanned(ctx, t0, func(c BannedCounts) {
		require.Equal(t, counts, c)
		requireRead(t, &removal, 1)
		require.Zero(t, removal.Deleted.Load())
	}, nil, &removal)
	require.NoError(t, err)
	require.Equal(t, counts, removed)
	require.Greater(t, removal.Deletions.Load(), int64(1), "the torrent and the rows apart from it")
	require.Equal(t, removal.Deletions.Load(), removal.Deleted.Load())
	left, err := CountBanned(ctx, path, nil)
	require.NoError(t, err)
	require.Zero(t, left)

	require.Equal(t, 1, strings.Count(strings.Join(entries(t, s, kept), " "), "probe_wanted/search"), "the search for an accepted query")
	for _, typ := range []string{TypeMovie, TypeTV} {
		_, found, err := s.CachedSearch(ctx, typ, "heat", t0.Add(-time.Hour))
		require.NoError(t, err)
		require.True(t, found)
	}
	var matched string
	require.NoError(t, s.r.QueryRowContext(ctx, "SELECT group_concat(title_key) FROM tmdb_matches").Scan(&matched))
	require.Equal(t, keptKey, matched)

	_, err = s.ClearDeleted(ctx, nil, nil)
	require.NoError(t, err)
	require.False(t, bytes.Contains(bytes.ToLower(databaseBytes(t, dir)), []byte(query)), "the query is in the database")
}
