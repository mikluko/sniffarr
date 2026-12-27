// Package bustest runs a NATS server with the bus topology for tests.
package bustest

import (
	"context"
	"testing"
	"time"

	"github.com/nats-io/nats-server/v2/server"
	"github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"
	"github.com/stretchr/testify/require"

	"sarak.sh/mikluko/sniffarr/internal/bus"
)

// Conn starts a server with JetStream in a temporary directory, with the bus
// topology ensured, and returns an in-process connection to it; both are
// closed at cleanup.
func Conn(t testing.TB) *nats.Conn {
	t.Helper()
	srv, err := server.NewServer(&server.Options{JetStream: true, StoreDir: t.TempDir(), DontListen: true, NoSigs: true})
	require.NoError(t, err)
	go srv.Start()
	t.Cleanup(func() {
		srv.Shutdown()
		srv.WaitForShutdown()
	})
	require.True(t, srv.ReadyForConnections(10*time.Second))
	nc, err := nats.Connect("", nats.InProcessServer(srv))
	require.NoError(t, err)
	t.Cleanup(nc.Close)
	js, err := jetstream.New(nc)
	require.NoError(t, err)
	require.NoError(t, bus.Ensure(t.Context(), js))
	return nc
}

// Settle waits until each consumer of the stream counts every message the
// stream holds on its subject. nats-server counts a message only after it has
// acknowledged the publish, and answers a pull without wait from that count,
// so a pull or a consumer's info right after a publish may miss it.
func Settle(t testing.TB, js jetstream.JetStream, stream string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	for {
		counted, err := counted(ctx, js, stream)
		if err != nil {
			t.Errorf("settle %s: %v", stream, err)
			return
		}
		if counted {
			return
		}
		select {
		case <-ctx.Done():
			t.Errorf("settle %s: a consumer does not count its messages", stream)
			return
		case <-time.After(time.Millisecond):
		}
	}
}

// counted reports whether every consumer of the stream counts, pending or
// unacknowledged, at least the messages on its subject.
func counted(ctx context.Context, js jetstream.JetStream, stream string) (bool, error) {
	s, err := js.Stream(ctx, stream)
	if err != nil {
		return false, err
	}
	info, err := s.Info(ctx, jetstream.WithSubjectFilter(">"))
	if err != nil {
		return false, err
	}
	for _, cfg := range bus.Consumers()[stream] {
		c, err := js.Consumer(ctx, stream, cfg.Durable)
		if err != nil {
			return false, err
		}
		n := c.CachedInfo()
		if n.NumPending+uint64(n.NumAckPending) < info.State.Subjects[cfg.FilterSubject] {
			return false, nil
		}
	}
	return true, nil
}
