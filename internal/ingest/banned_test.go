package ingest

import (
	"bytes"
	"context"
	"log/slog"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"

	sniffarrv1 "sarak.sh/mikluko/sniffarr/internal/apis/sniffarr/v1"
	"sarak.sh/mikluko/sniffarr/internal/rules"
	"sarak.sh/mikluko/sniffarr/internal/rules/rulestest"
	"sarak.sh/mikluko/sniffarr/internal/store"
)

func TestFetchedBannedIsRefused(t *testing.T) {
	f := newIntakeFixture(t)
	f.order(t, store.PrioritySample, 1, 2)
	require.Len(t, f.take(t, 1, 2), 2)
	inPath := torrentResult(2, "Holiday")
	inPath.GetTorrent().Files = append(inPath.GetTorrent().Files, &sniffarrv1.File{Path: "extra/" + rulestest.BannedName() + ".jpg", Size: 1})
	require.NoError(t, f.s.result(t.Context(), 1, torrentResult(1, rulestest.BannedName())))
	require.NoError(t, f.s.result(t.Context(), 1, inPath))

	for _, h := range []store.Hash{{1}, {2}} {
		_, err := f.st.Get(t.Context(), h)
		require.ErrorIs(t, err, store.ErrNotFound)
		require.Equal(t, []string{"fetched/rejected"}, journal(t, f.st, h))
		e, err := f.st.Journal(t.Context(), h, 1)
		require.NoError(t, err)
		require.JSONEq(t, `{"reason":"banned"}`, e[0].Detail)
		n, err := f.s.Enqueue(t.Context(), []store.Sighting{{Hash: h, Discovery: store.Announce}})
		require.NoError(t, err)
		require.Zero(t, n, "not fetched again")
	}
}

func TestRefusedOrderIsNotHandedOut(t *testing.T) {
	f := newIntakeFixture(t)
	f.order(t, store.PrioritySample, 1, 2)
	_, err := f.st.Refuse(t.Context(), store.Hash{1}, rules.BannedVersion, f.clock())
	require.NoError(t, err)
	got := f.s.dropRejected(t.Context(), f.take(t, 1, 2))
	require.Len(t, got, 1)
	require.Equal(t, store.Hash{2}, got[0].Hash)
	f.s.Fetches.Release(1)
	require.Len(t, f.take(t, 2, 2), 1, "the refused order is acknowledged")
}

func TestProbeTaskSkipsBanned(t *testing.T) {
	for _, priority := range []int{store.PriorityRequest, store.PriorityArr} {
		f := newProbeFixture(t, ProbeConfig{})
		banned, clean := f.insert(t, 1, "Holiday", 5), f.insert(t, 2, "Heat.1995", 4)
		// As a release without the rule stored it.
		_, err := f.db.W.ExecContext(t.Context(), "UPDATE torrent_releases SET name = ? WHERE infohash = ?", rulestest.BannedName(), banned[:])
		require.NoError(t, err)
		f.order(t, priority, banned, clean)
		require.Equal(t, clean[:], f.task(t).GetInfohash())
		require.Nil(t, f.task(t))
		held, err := f.st.Screen(t.Context(), []store.Hash{banned}, f.s.now())
		require.NoError(t, err)
		require.True(t, held[banned].Rejected)
	}
}

func TestProbeResultRefused(t *testing.T) {
	f := newProbeFixture(t, ProbeConfig{})
	for i, version := range []int32{rules.BannedVersion, 0, rules.BannedVersion + 1} {
		h := f.insert(t, byte(1+i), "Holiday", 5)
		f.order(t, store.PriorityRequest, h)
		require.NotNil(t, f.task(t))
		f.result(t, &sniffarrv1.ProbeResultRequest{Infohash: h[:], RuleVersion: version,
			Outcome: &sniffarrv1.ProbeResultRequest_Failure{Failure: sniffarrv1.ProbeFailure_PROBE_FAILURE_REFUSED}})
		held, err := f.st.Screen(t.Context(), []store.Hash{h}, f.s.now())
		require.NoError(t, err)
		require.Equal(t, version == rules.BannedVersion, held[h].Rejected, "by version %d", version)
		require.Empty(t, f.stream(t), "the order is acknowledged")
	}
}

// A prober that did not judge the file it read reports a banned path: the
// release is rejected, and a probe asked for it is not handed out.
func TestProbeResultBannedPath(t *testing.T) {
	f := newProbeFixture(t, ProbeConfig{})
	reader := sdkmetric.NewManualReader()
	f.s.Meter = sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader))
	h := f.insert(t, 1, "Holiday", 5)
	f.order(t, store.PriorityRequest, h)
	require.NotNil(t, f.task(t))
	f.result(t, &sniffarrv1.ProbeResultRequest{Infohash: h[:], Outcome: &sniffarrv1.ProbeResultRequest_File{
		File: &sniffarrv1.ProbedFile{Path: rulestest.BannedName() + ".mkv", Format: "matroska"}}})
	f.order(t, store.PriorityRequest, h)
	require.Nil(t, f.task(t))
	held, err := f.st.Screen(t.Context(), []store.Hash{h}, f.s.now())
	require.NoError(t, err)
	require.True(t, held[h].Rejected)
	require.Equal(t, map[string]int64{"refused": 1}, probeResults(t, reader), "not tracks")
}

// probeResults returns sniffarr.probe.results by outcome.
func probeResults(t *testing.T, reader sdkmetric.Reader) map[string]int64 {
	t.Helper()
	var rm metricdata.ResourceMetrics
	require.NoError(t, reader.Collect(context.Background(), &rm))
	byOutcome := map[string]int64{}
	for _, sm := range rm.ScopeMetrics {
		for _, m := range sm.Metrics {
			if m.Name != "sniffarr.probe.results" {
				continue
			}
			for _, p := range m.Data.(metricdata.Sum[int64]).DataPoints {
				o, _ := p.Attributes.Value("sniffarr.probe.outcome")
				byOutcome[o.AsString()] = p.Value
			}
		}
	}
	return byOutcome
}

// What another version of the rule refused is fetched when it is next seen,
// and then taken in or refused by this one.
func TestRefusedByAnotherVersionIsFetched(t *testing.T) {
	f := newIntakeFixture(t)
	for _, h := range []store.Hash{{1}, {2}} {
		_, err := f.st.Refuse(t.Context(), h, rules.BannedVersion+1, f.clock())
		require.NoError(t, err)
	}
	f.sight(t, store.Announce, 1, 2)
	f.run(t)
	require.Len(t, f.take(t, 1, 2), 2)
	require.NoError(t, f.s.result(t.Context(), 1, torrentResult(1, "Heat.1995")))
	require.NoError(t, f.s.result(t.Context(), 1, torrentResult(2, rulestest.BannedName())))

	held, err := f.st.Screen(t.Context(), []store.Hash{{1}, {2}}, f.clock())
	require.NoError(t, err)
	require.Equal(t, map[store.Hash]store.Screened{{1}: {Stored: true}, {2}: {Rejected: true}}, held)
}

// taken orders the hash of the byte and returns the torrent as its fetch's
// result.
func (f *intakeFixture) taken(t *testing.T, b byte, name string, files []rules.File) *sniffarrv1.Result {
	t.Helper()
	f.order(t, store.PrioritySample, b)
	require.Len(t, f.take(t, 1, 1), 1)
	r := torrentResult(b, name)
	r.GetTorrent().Files = nil
	for _, file := range files {
		r.GetTorrent().Files = append(r.GetTorrent().Files, &sniffarrv1.File{Path: file.Path, Size: file.Size})
	}
	return r
}

// worked is the processor time the test process has used.
func worked(t *testing.T) time.Duration {
	t.Helper()
	var u syscall.Rusage
	require.NoError(t, syscall.Getrusage(syscall.RUSAGE_SELF, &u))
	return time.Duration(u.Utime.Nano() + u.Stime.Nano())
}

// The largest torrent the rules judge is stored with half the processor time a
// result has. A busy host may spoil a measurement, not five.
func TestLongestTorrentIsStoredInTime(t *testing.T) {
	name, files := rulestest.Longest()
	inTime := false
	for try := 0; try < 5 && !inTime; try++ {
		// A failed result hands its order back to the queue, to be taken again
		// in place of the next one, so each try has a queue of its own.
		f := newIntakeFixture(t)
		r := f.taken(t, 1, name, files)
		before := worked(t)
		if err := f.s.result(t.Context(), 1, r); err != nil {
			continue
		}
		inTime = worked(t)-before < resultTimeout/2
		stored, err := f.st.Get(t.Context(), store.Hash{1})
		require.NoError(t, err)
		require.EqualValues(t, len(files), stored.FileCount)
	}
	require.True(t, inTime)
}

// A torrent too long to be judged is rejected for that and for good, whatever
// its names say, and no more of it is kept than its size.
func TestTooLongIsRejected(t *testing.T) {
	longest, files := rulestest.Longest()
	files[len(files)-1].Path = "a" + files[len(files)-1].Path
	banned := rulestest.BannedName()
	for name, tt := range map[string]struct {
		name  string
		files []rules.File
	}{
		"a byte more than is judged": {longest, files},
		"a name of 16 MiB":           {banned + strings.Repeat(" \uFDFA", 4<<20), nil},
		"paths of 16 MiB":            {banned, []rules.File{{Path: banned + strings.Repeat(" \uFDFA", 4<<20), Size: 8 << 30}}},
	} {
		t.Run(name, func(t *testing.T) {
			f := newIntakeFixture(t)
			var log bytes.Buffer
			f.s.Log = slog.New(slog.NewTextHandler(&log, &slog.HandlerOptions{Level: slog.LevelDebug}))
			require.NoError(t, f.s.result(t.Context(), 1, f.taken(t, 1, tt.name, tt.files)))

			h := store.Hash{1}
			_, err := f.st.Get(t.Context(), h)
			require.ErrorIs(t, err, store.ErrNotFound)
			e, err := f.st.Journal(t.Context(), h, 10)
			require.NoError(t, err)
			require.Equal(t, []string{"fetched/rejected"}, journal(t, f.st, h))
			require.JSONEq(t, `{"reason":"toolong","size":8589934592}`, e[0].Detail)
			require.Empty(t, log.String())
			stats, err := f.st.Stats(t.Context(), f.clock(), 1)
			require.NoError(t, err)
			require.Equal(t, map[string]int64{"toolong": 1}, stats.Rejected)

			n, err := f.s.Enqueue(t.Context(), []store.Sighting{{Hash: h, Discovery: store.Announce}})
			require.NoError(t, err)
			require.Zero(t, n, "not fetched again")
			f.s.Fetches.Release(1)
			require.Empty(t, f.take(t, 2, 1), "nor handed out again")
		})
	}
}
