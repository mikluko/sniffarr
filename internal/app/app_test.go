package app

import (
	"context"
	"io"
	"log/slog"
	"net"
	"net/http"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.uber.org/fx"
	"go.uber.org/fx/fxtest"
)

func TestServeStopsWithAStreamOpen(t *testing.T) {
	var p http.Protocols
	p.SetUnencryptedHTTP2(true)
	ended := make(chan struct{})
	srv := &http.Server{Protocols: &p, Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		defer close(ended)
		w.WriteHeader(http.StatusOK)
		_ = http.NewResponseController(w).Flush()
		_, _ = io.Copy(io.Discard, r.Body)
	})}
	l, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	a := fxtest.New(t, fx.Invoke(func(lc fx.Lifecycle, sd fx.Shutdowner) {
		Serve(lc, sd, slog.New(slog.DiscardHandler), "test", srv, Ready(l))
	}))
	a.RequireStart()

	body, send := io.Pipe()
	t.Cleanup(func() { _ = send.Close() })
	client := &http.Client{Transport: &http.Transport{Protocols: &p}}
	req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, "http://"+l.Addr().String(), body)
	require.NoError(t, err)
	res, err := client.Do(req)
	require.NoError(t, err)
	t.Cleanup(func() { _ = res.Body.Close() })

	ctx, cancel := context.WithTimeout(t.Context(), fx.DefaultTimeout)
	defer cancel()
	require.NoError(t, a.Stop(ctx))
	select {
	case <-ended:
	case <-time.After(time.Second):
		t.Fatal("the stream is still open")
	}
}
