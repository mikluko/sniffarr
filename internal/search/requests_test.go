package search

import (
	"context"
	"errors"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/nats-io/nats.go/jetstream"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	sniffarrv1 "sarak.sh/mikluko/sniffarr/internal/apis/sniffarr/v1"
	"sarak.sh/mikluko/sniffarr/internal/bus"
	"sarak.sh/mikluko/sniffarr/internal/bus/bustest"
	"sarak.sh/mikluko/sniffarr/internal/classify"
	"sarak.sh/mikluko/sniffarr/internal/orders"
	"sarak.sh/mikluko/sniffarr/internal/rules"
	"sarak.sh/mikluko/sniffarr/internal/store"
)

func byHash(b byte) *sniffarrv1.Releases {
	return &sniffarrv1.Releases{Of: &sniffarrv1.Releases_Infohash{Infohash: infohash(b)}}
}

func byWork(id string) *sniffarrv1.Releases {
	return &sniffarrv1.Releases{Of: &sniffarrv1.Releases_Work{Work: id}}
}

func TestBrowserRefreshPeers(t *testing.T) {
	ctx := context.Background()
	b := ranked(t)
	_, err := b.RefreshPeers(ctx, connect.NewRequest(&sniffarrv1.RefreshPeersRequest{Releases: byHash(7)}))
	require.Equal(t, connect.CodeFailedPrecondition, connect.CodeOf(err), "nothing to order lookups on")
	var js jetstream.JetStream
	b.Fetches, js = fetches(t)
	res, err := b.RefreshPeers(ctx, connect.NewRequest(&sniffarrv1.RefreshPeersRequest{Releases: byHash(7)}))
	require.NoError(t, err)
	require.Equal(t, int32(1), res.Msg.GetReleases())
	res, err = b.RefreshPeers(ctx, connect.NewRequest(&sniffarrv1.RefreshPeersRequest{Releases: byWork("m693134")}))
	require.NoError(t, err)
	require.Equal(t, int32(3), res.Msg.GetReleases(), "every release of the work")
	bustest.Settle(t, js, bus.StreamFetchOrders)
	got, err := b.Fetches.Take(1, 10, store.PrioritySample)
	require.NoError(t, err)
	var ordered []store.Hash
	for _, o := range got {
		require.Equal(t, store.TaskPeers, o.Kind)
		require.Equal(t, store.PriorityRequest, o.Priority)
		ordered = append(ordered, o.Hash)
	}
	require.Equal(t, []store.Hash{hash(7), hash(1), hash(2), hash(4)}, ordered, "a lookup ordered at P0 for each")

	for _, tt := range []struct {
		name string
		r    *sniffarrv1.Releases
		code connect.Code
	}{
		{"not stored", byHash(99), connect.CodeNotFound},
		{"no work", byWork("m1"), connect.CodeNotFound},
		{"bad work", byWork("x1"), connect.CodeInvalidArgument},
		{"short infohash", &sniffarrv1.Releases{Of: &sniffarrv1.Releases_Infohash{Infohash: []byte{1}}}, connect.CodeInvalidArgument},
		{"none", nil, connect.CodeInvalidArgument},
	} {
		_, err := b.RefreshPeers(ctx, connect.NewRequest(&sniffarrv1.RefreshPeersRequest{Releases: tt.r}))
		require.Equal(t, tt.code, connect.CodeOf(err), tt.name)
	}
}

func TestBrowserRequestProbe(t *testing.T) {
	ctx := context.Background()
	b := ranked(t)
	b.Probes = true
	var js jetstream.JetStream
	b.ProbeOrders, js = probeOrders(t)
	require.NoError(t, b.Store.ProbeDone(ctx, hash(1), store.Probe{Outcome: store.ProbeUnknown}, now))
	res, err := b.RequestProbe(ctx, connect.NewRequest(&sniffarrv1.RequestProbeRequest{Releases: byWork("m693134")}))
	require.NoError(t, err)
	require.Equal(t, int32(3), res.Msg.GetReleases())
	bustest.Settle(t, js, bus.StreamProbeOrders)
	got, err := b.ProbeOrders.Take(1, 10, store.PrioritySample)
	require.NoError(t, err)
	var ordered []store.Hash
	for _, o := range got {
		require.Equal(t, store.PriorityRequest, o.Priority)
		ordered = append(ordered, o.Hash)
	}
	require.ElementsMatch(t, []store.Hash{hash(1), hash(2), hash(4)}, ordered, "a probe ordered at P0 for each, a probed release too")

	_, err = b.RequestProbe(ctx, connect.NewRequest(&sniffarrv1.RequestProbeRequest{Releases: byHash(99)}))
	require.Equal(t, connect.CodeNotFound, connect.CodeOf(err))

	_, _, err = b.Store.Insert(ctx, store.Torrent{Hash: hash(42), Name: "Heat.1995.DVDRip", Size: 1 << 30, Discovery: "sample", SeenAt: now,
		Files: []rules.File{{Path: "Heat.1995.DVDRip.avi", Size: 1 << 30}}, Kind: "movie", KindLayer: store.LayerRules})
	require.NoError(t, err)
	res, err = b.RequestProbe(ctx, connect.NewRequest(&sniffarrv1.RequestProbeRequest{Releases: byHash(42)}))
	require.NoError(t, err, "a stored release a probe cannot read is found")
	require.Zero(t, res.Msg.GetReleases(), "and not to be probed")
}

func TestBrowserRequestProbeOff(t *testing.T) {
	ctx := context.Background()
	b := ranked(t)
	_, err := b.RequestProbe(ctx, connect.NewRequest(&sniffarrv1.RequestProbeRequest{Releases: byWork("m693134")}))
	require.Equal(t, connect.CodeFailedPrecondition, connect.CodeOf(err))
	require.ErrorContains(t, err, "probes are off")
}

func TestBrowserStatsQueue(t *testing.T) {
	ctx := context.Background()
	b := ranked(t)
	res, err := b.Stats(ctx, connect.NewRequest(&sniffarrv1.StatsRequest{}))
	require.NoError(t, err)
	require.Nil(t, res.Msg.GetQueueProbes(), "no queue without ProbeOrders")

	b.Probes = true
	b.ProbeOrders, _ = probeOrders(t)
	_, err = b.RequestProbe(ctx, connect.NewRequest(&sniffarrv1.RequestProbeRequest{Releases: byHash(1)}))
	require.NoError(t, err)
	res = statsOnceQueued(t, b, 1)
	q := res.Msg.GetQueueProbes().GetLevels()
	require.Len(t, q, 4)
	require.Equal(t, int32(0), q[0].GetPriority())
	require.Equal(t, int64(1), q[0].GetTasks())
	require.Nil(t, q[0].GetEta(), "no pace yet")
	require.Nil(t, res.Msg.GetQueueFetches(), "no fetch queue without Fetches")

	var js jetstream.JetStream
	b.Fetches, js = fetches(t)
	for _, o := range []struct {
		kind     string
		priority int
		hashes   []byte
	}{{store.TaskFetch, store.PriorityArr, []byte{11, 12}}, {store.TaskFetch, store.PrioritySample, []byte{31}}, {store.TaskPeers, store.PriorityRequest, []byte{1}}} {
		l, ok := b.Fetches.Lane(o.kind, o.priority)
		require.True(t, ok)
		for _, h := range o.hashes {
			_, err := b.Fetches.Publish(ctx, l, []orders.Item{{Hash: hash(h)}})
			require.NoError(t, err)
		}
	}
	bustest.Settle(t, js, bus.StreamFetchOrders)
	_, err = b.Fetches.Take(1, 1, store.PrioritySample)
	require.NoError(t, err)
	res = statsOnceQueued(t, b, 5)
	levels := func(q *sniffarrv1.TaskQueue) []int64 {
		var n []int64
		for _, l := range q.GetLevels() {
			n = append(n, l.GetTasks())
		}
		return n
	}
	require.Equal(t, []int64{0, 2, 0, 1}, levels(res.Msg.GetQueueFetches()), "four levels from the streams, handed out or not")
	require.Equal(t, []int64{1, 0, 0, 0}, levels(res.Msg.GetQueueLookups()))
	require.Nil(t, res.Msg.GetQueueFetches().GetLevels()[1].GetEta(), "no pace yet")
	require.NotNil(t, res.Msg.GetQueueFetches().GetLevels()[0].GetEta(), "nothing to wait for")

	b.ProbeOrders.Finished(store.TaskProbe, now.Add(-time.Minute))
	b.ProbeOrders.Finished(store.TaskProbe, now.Add(-time.Minute))
	res, err = b.Stats(ctx, connect.NewRequest(&sniffarrv1.StatsRequest{}))
	require.NoError(t, err)
	require.InDelta(t, 2.0, res.Msg.GetQueueProbes().GetPerMinute(), 1e-9)
	require.Equal(t, 30*time.Second, res.Msg.GetQueueProbes().GetLevels()[3].GetEta().AsDuration())
	require.Zero(t, res.Msg.GetQueueLookups().GetPerMinute())
}

// statsOnceQueued returns b's stats once its queues count n orders in all:
// a consumer's counts trail the publishing.
func statsOnceQueued(t *testing.T, b *Browser, n int64) *connect.Response[sniffarrv1.StatsResponse] {
	t.Helper()
	var res *connect.Response[sniffarrv1.StatsResponse]
	require.EventuallyWithT(t, func(c *assert.CollectT) {
		r, err := b.Stats(t.Context(), connect.NewRequest(&sniffarrv1.StatsRequest{}))
		if !assert.NoError(c, err) {
			return
		}
		var queued int64
		for _, q := range []*sniffarrv1.TaskQueue{r.Msg.GetQueueProbes(), r.Msg.GetQueueFetches(), r.Msg.GetQueueLookups()} {
			for _, l := range q.GetLevels() {
				queued += l.GetTasks()
			}
		}
		assert.Equal(c, n, queued)
		res = r
	}, 10*time.Second, 10*time.Millisecond)
	return res
}

// probeOrders returns the hand-out of the probe orders on a bus of its own,
// and the bus's JetStream.
func probeOrders(t *testing.T) (*orders.Queue, jetstream.JetStream) {
	t.Helper()
	js, err := jetstream.New(bustest.Conn(t))
	require.NoError(t, err)
	q := orders.New(orders.Config{Stream: bus.StreamProbeOrders, Lanes: bus.ProbeLanes})
	require.NoError(t, q.Start(t.Context(), js))
	return q, js
}

// fetches returns the hand-out of the fetch orders on a bus of its own, and
// the bus's JetStream.
func fetches(t *testing.T) (*orders.Queue, jetstream.JetStream) {
	t.Helper()
	js, err := jetstream.New(bustest.Conn(t))
	require.NoError(t, err)
	q := orders.New(orders.Config{Stream: bus.StreamFetchOrders, Lanes: bus.FetchLanes})
	require.NoError(t, q.Start(t.Context(), js))
	return q, js
}

// fakeMatcher matches a key to the TMDB ID in ids, or to nothing, recording
// the trigger, or fails with err.
type fakeMatcher struct {
	store    *store.Store
	ids      map[string]int
	err      error
	triggers []string
}

func (f *fakeMatcher) Matchable(ctx context.Context, keys []string) ([]store.TitleKey, error) {
	return f.store.UnmatchedTitles(ctx, keys, now.Add(time.Second), len(keys))
}

func (f *fakeMatcher) Match(ctx context.Context, k store.TitleKey, trigger string) error {
	if f.err != nil {
		return f.err
	}
	f.triggers = append(f.triggers, trigger)
	found := store.Found{Trigger: trigger}
	if id, ok := f.ids[k.Key]; ok {
		found.Hit, found.Confidence, found.Layer = &store.Hit{Type: store.TypeOf(k.Kind), TMDBID: id, Lang: "en", Title: k.Key}, 1, store.LayerTMDB
	}
	_, _, err := f.store.RecordMatch(ctx, k.Key, found, now)
	return err
}

func TestBrowserRequestMatch(t *testing.T) {
	ctx := context.Background()
	b := ranked(t)
	_, err := b.RequestMatch(ctx, connect.NewRequest(&sniffarrv1.RequestMatchRequest{Releases: byHash(7)}))
	require.Equal(t, connect.CodeFailedPrecondition, connect.CodeOf(err), "without TMDB")

	m := &fakeMatcher{store: b.Store}
	b.Matcher = m
	res, err := b.RequestMatch(ctx, connect.NewRequest(&sniffarrv1.RequestMatchRequest{Releases: byHash(7)}))
	require.NoError(t, err)
	require.Equal(t, int32(1), res.Msg.GetTitles())
	require.Empty(t, res.Msg.GetWorks(), "still nothing")
	res, err = b.RequestMatch(ctx, connect.NewRequest(&sniffarrv1.RequestMatchRequest{Releases: byHash(7)}))
	require.NoError(t, err)
	require.Equal(t, int32(1), res.Msg.GetTitles(), "nothing found is looked up again at once")

	m.ids = map[string]int{"y:unmatched 2020": 4242}
	res, err = b.RequestMatch(ctx, connect.NewRequest(&sniffarrv1.RequestMatchRequest{Releases: byHash(7), Lang: "en"}))
	require.NoError(t, err)
	require.Equal(t, int32(1), res.Msg.GetTitles())
	require.Len(t, res.Msg.GetWorks(), 1)
	require.Equal(t, "m4242", res.Msg.GetWorks()[0].GetId())
	require.Equal(t, []string{store.TriggerRequest, store.TriggerRequest, store.TriggerRequest}, m.triggers)

	res, err = b.RequestMatch(ctx, connect.NewRequest(&sniffarrv1.RequestMatchRequest{Releases: byWork("m693134"), Lang: "ru"}))
	require.NoError(t, err)
	require.Zero(t, res.Msg.GetTitles(), "a matched key is not looked up")
	require.Len(t, res.Msg.GetWorks(), 1)
	require.Equal(t, "Дюна: Часть вторая", res.Msg.GetWorks()[0].GetTmdb().GetTitle())

	_, _, err = b.Store.Insert(ctx, store.Torrent{Hash: hash(43), Name: "Heat.1995.1080p", Size: 1 << 30, Discovery: "sample", SeenAt: now,
		Kind: "movie", KindLayer: store.LayerRules, TitleKey: "y:heat 1995"})
	require.NoError(t, err)
	m.err = classify.ErrBudget
	_, err = b.RequestMatch(ctx, connect.NewRequest(&sniffarrv1.RequestMatchRequest{Releases: byHash(43)}))
	require.Equal(t, connect.CodeResourceExhausted, connect.CodeOf(err))
	m.err = errors.New("tmdb: 503")
	_, err = b.RequestMatch(ctx, connect.NewRequest(&sniffarrv1.RequestMatchRequest{Releases: byHash(43)}))
	require.Equal(t, connect.CodeUnavailable, connect.CodeOf(err))

	for _, tt := range []struct {
		name string
		r    *sniffarrv1.Releases
		lang string
		code connect.Code
	}{
		{"not stored", byHash(99), "", connect.CodeNotFound},
		{"no work", byWork("m1"), "", connect.CodeNotFound},
		{"none", nil, "", connect.CodeInvalidArgument},
		{"bad lang", byHash(7), "de", connect.CodeInvalidArgument},
	} {
		_, err := b.RequestMatch(ctx, connect.NewRequest(&sniffarrv1.RequestMatchRequest{Releases: tt.r, Lang: tt.lang}))
		require.Equal(t, tt.code, connect.CodeOf(err), tt.name)
	}
}
