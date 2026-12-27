package bus

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"github.com/nats-io/nats-server/v2/server"
	"github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"
	"github.com/stretchr/testify/require"
)

type limitTestServer struct {
	srv *server.Server
	nc  *nats.Conn
	js  jetstream.JetStream
}

func startLimitTestServer(t *testing.T, dir string, topology bool) *limitTestServer {
	t.Helper()
	srv, err := server.NewServer(&server.Options{JetStream: true, StoreDir: dir, DontListen: true, NoSigs: true})
	require.NoError(t, err)
	go srv.Start()
	require.True(t, srv.ReadyForConnections(10*time.Second))
	nc, err := nats.Connect("", nats.InProcessServer(srv))
	require.NoError(t, err)
	js, err := jetstream.New(nc)
	require.NoError(t, err)
	if topology {
		require.NoError(t, Ensure(t.Context(), js))
	}
	b := &limitTestServer{srv: srv, nc: nc, js: js}
	t.Cleanup(func() {
		nc.Close()
		if srv.Running() {
			srv.Shutdown()
			srv.WaitForShutdown()
		}
	})
	return b
}

func (b *limitTestServer) stop(t *testing.T) {
	t.Helper()
	b.nc.Close()
	b.srv.Shutdown()
	b.srv.WaitForShutdown()
}

func setFetchOrdersPerSubjectLimit(t *testing.T, js jetstream.JetStream, limit int64) {
	t.Helper()
	s, err := js.Stream(t.Context(), StreamFetchOrders)
	require.NoError(t, err)
	info, err := s.Info(t.Context())
	require.NoError(t, err)
	cfg := info.Config
	cfg.MaxMsgsPerSubject = limit
	_, err = js.CreateOrUpdateStream(t.Context(), cfg)
	require.NoError(t, err)
}

func publishOrder(t *testing.T, js jetstream.JetStream, l Lane, b byte) {
	t.Helper()
	_, err := js.PublishMsg(t.Context(), OrderMsg(l, [20]byte{b}, 0, "", ""))
	require.NoError(t, err)
}

func fetchOrderMessages(t *testing.T, js jetstream.JetStream) map[string][][]byte {
	t.Helper()
	s, err := js.Stream(t.Context(), StreamFetchOrders)
	require.NoError(t, err)
	info, err := s.Info(t.Context())
	require.NoError(t, err)
	out := map[string][][]byte{}
	for seq := info.State.FirstSeq; seq <= info.State.LastSeq && info.State.Msgs > 0; seq++ {
		m, err := s.GetMsg(t.Context(), seq)
		if errors.Is(err, jetstream.ErrMsgNotFound) {
			continue
		}
		require.NoError(t, err)
		out[m.Subject] = append(out[m.Subject], m.Data)
	}
	return out
}

func requireHashes(t *testing.T, msgs [][]byte, want ...byte) {
	t.Helper()
	got := make([]byte, len(msgs))
	for i, m := range msgs {
		require.Len(t, m, 20)
		got[i] = m[0]
	}
	require.Equal(t, want, got)
}

func TestFetchOrdersPerSubjectLimitDropsOldestWithinEachSubject(t *testing.T) {
	b := startLimitTestServer(t, t.TempDir(), true)
	setFetchOrdersPerSubjectLimit(t, b.js, 2)

	for i, l := range FetchLanes[:4] {
		publishOrder(t, b.js, l, byte(10+i))
	}
	retry := OrderMsg(FetchLanes[4], [20]byte{9}, 1, "retry:9", "")
	retry.Subject = RetrySubject(StreamFetchOrders, [20]byte{9})
	retry.Header.Set(jetstream.ScheduleHeader, "@at "+time.Now().Add(time.Hour).UTC().Format(time.RFC3339))
	retry.Header.Set(jetstream.ScheduleTargetHeader, SubjectFetchP3)
	_, err := b.js.PublishMsg(t.Context(), retry)
	require.NoError(t, err)
	for _, h := range []byte{1, 2, 3} {
		publishOrder(t, b.js, FetchLanes[4], h)
	}
	publishOrder(t, b.js, ProbeLanes[3], 4)

	msgs := fetchOrderMessages(t, b.js)
	requireHashes(t, msgs[SubjectFetchP3], 2, 3)
	for i, l := range FetchLanes[:4] {
		requireHashes(t, msgs[l.Subject], byte(10+i))
	}
	requireHashes(t, msgs[retry.Subject], 9)
	s, err := b.js.Stream(t.Context(), StreamProbeOrders)
	require.NoError(t, err)
	info, err := s.Info(t.Context())
	require.NoError(t, err)
	require.Equal(t, uint64(1), info.State.Msgs, "probe orders have no per-subject limit")
}

func TestFetchOrdersPerSubjectLimitDropsDeliveredSample(t *testing.T) {
	b := startLimitTestServer(t, t.TempDir(), true)
	setFetchOrdersPerSubjectLimit(t, b.js, 2)
	publishOrder(t, b.js, FetchLanes[4], 1)
	publishOrder(t, b.js, FetchLanes[4], 2)

	c, err := b.js.Consumer(t.Context(), StreamFetchOrders, OrderConsumers[3])
	require.NoError(t, err)
	var delivered jetstream.Msg
	// A pull without wait may come before the orders.
	require.Eventually(t, func() bool {
		batch, err := c.FetchNoWait(1)
		require.NoError(t, err)
		for m := range batch.Messages() {
			delivered = m
		}
		require.NoError(t, batch.Error())
		return delivered != nil
	}, 10*time.Second, 10*time.Millisecond, "the oldest sample is delivered but not acknowledged")

	publishOrder(t, b.js, FetchLanes[4], 3)
	requireHashes(t, fetchOrderMessages(t, b.js)[SubjectFetchP3], 2, 3)
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
	defer cancel()
	require.NoError(t, delivered.DoubleAck(ctx), "the API's late acknowledgement of an evicted sample is harmless")
}

// TestFetchOrdersPerSubjectLimitShrinksOversizedStreamAtStart lets a publish
// stalled on the async pending cap wait out the test's own 30 s budget for an
// acknowledgement, so the test does not depend on how fast the server
// acknowledges.
func TestFetchOrdersPerSubjectLimitShrinksOversizedStreamAtStart(t *testing.T) {
	dir := t.TempDir()
	b := startLimitTestServer(t, dir, false)
	var cfg jetstream.StreamConfig
	for _, c := range Streams() {
		if c.Name == StreamFetchOrders {
			cfg = c
		}
	}
	cfg.MaxMsgsPerSubject = 0
	_, err := b.js.CreateStream(t.Context(), cfg)
	require.NoError(t, err)

	var failed atomic.Int64
	js, err := jetstream.New(b.nc,
		jetstream.WithPublishAsyncMaxPending(4096),
		jetstream.WithPublishAsyncErrHandler(func(jetstream.JetStream, *nats.Msg, error) { failed.Add(1) }))
	require.NoError(t, err)
	for range FetchOrdersPerSubjectLimit + 2 {
		_, err := js.PublishAsync(SubjectFetchP3, make([]byte, 20), jetstream.WithStallWait(30*time.Second))
		require.NoError(t, err)
	}
	select {
	case <-js.PublishAsyncComplete():
	case <-time.After(30 * time.Second):
		t.Fatal("publishing the oversized stream did not finish")
	}
	require.Zero(t, failed.Load())
	b.stop(t)

	started := time.Now()
	b = startLimitTestServer(t, dir, true)
	t.Logf("recovery and truncation took %s", time.Since(started).Round(time.Millisecond))
	s, err := b.js.Stream(t.Context(), StreamFetchOrders)
	require.NoError(t, err)
	info, err := s.Info(t.Context())
	require.NoError(t, err)
	require.Equal(t, uint64(FetchOrdersPerSubjectLimit), info.State.Msgs)
	require.Equal(t, uint64(3), info.State.FirstSeq, "the two oldest samples are gone")
	require.Equal(t, uint64(FetchOrdersPerSubjectLimit+2), info.State.LastSeq)
}
