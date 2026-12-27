package sniff

import (
	"context"
	"encoding/hex"
	"errors"
	"log/slog"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"connectrpc.com/connect"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/metric"

	sniffarrv1 "sarak.sh/mikluko/sniffarr/internal/apis/sniffarr/v1"
	"sarak.sh/mikluko/sniffarr/internal/apis/sniffarr/v1/sniffarrv1connect"
	"sarak.sh/mikluko/sniffarr/internal/rules"
)

// FetcherConfig tunes a Fetcher. Zero fields take the default named in their
// doc.
type FetcherConfig struct {
	Ingest sniffarrv1connect.IngestServiceClient
	// Workers is how many fetches run at once, and so the most tasks the
	// Fetcher holds; DefaultFetchers.
	Workers int
	// Backoff is the wait after a failed stream; DefaultBackoff.
	Backoff time.Duration
	// Report is the interval of progress logs; DefaultReport.
	Report time.Duration
	// Peers, unless nil, takes the peers each fetched torrent came through.
	Peers PeerSink
	// Log discards everything when nil.
	Log *slog.Logger
	// Meter records metrics; the global MeterProvider when nil.
	Meter metric.MeterProvider
}

type fetchMetrics struct {
	inFlight metric.Int64UpDownCounter
	outcomes metric.Int64Counter
	duration metric.Float64Histogram
}

func newFetchMetrics(mp metric.MeterProvider) fetchMetrics {
	m := meter(mp)
	inFlight, err := m.Int64UpDownCounter("sniffarr.sniff.fetch.in_flight", metric.WithUnit("{task}"),
		metric.WithDescription("Fetch tasks received and not finished."))
	if err != nil {
		otel.Handle(err)
	}
	duration, err := m.Float64Histogram("sniffarr.sniff.fetch.duration", metric.WithUnit("s"),
		metric.WithDescription("Time to finish a fetch task, from looking for peers to the outcome."),
		metric.WithExplicitBucketBoundaries(0.5, 1, 2, 4, 8, 12, 16, 20, 25, 30, 60))
	if err != nil {
		otel.Handle(err)
	}
	return fetchMetrics{
		inFlight: inFlight,
		outcomes: counter(m, "sniffarr.sniff.fetch.outcomes", "{task}", "Fetch tasks finished, by outcome."),
		duration: duration,
	}
}

// Fetcher takes tasks from the server's Fetch, gets their metadata from a
// MetadataSource, and returns the results on the same stream; a task asking
// for peers only gets them from the MetadataSource too, counts them in Peers
// and returns how many it found. It grants the server one unit of credit per
// idle worker.
type Fetcher struct {
	cfg     FetcherConfig
	source  MetadataSource
	tasks   chan task
	results chan *sniffarrv1.Result
	kick    chan struct{}

	mu   sync.Mutex
	busy int // tasks received and not yet finished
	free int // idle workers not yet granted as credit on the current stream

	stats   struct{ tasks, torrents, noPeers, timeouts atomic.Int64 }
	metrics fetchMetrics
}

// NewFetcher returns a Fetcher for cfg that fetches from source.
func NewFetcher(cfg FetcherConfig, source MetadataSource) *Fetcher {
	orDefault(&cfg.Workers, DefaultFetchers)
	orDefault(&cfg.Backoff, DefaultBackoff)
	orDefault(&cfg.Report, DefaultReport)
	if cfg.Log == nil {
		cfg.Log = slog.New(slog.DiscardHandler)
	}
	return &Fetcher{
		cfg:     cfg,
		source:  source,
		tasks:   make(chan task, cfg.Workers),
		results: make(chan *sniffarrv1.Result, cfg.Workers),
		kick:    make(chan struct{}, 1),
		metrics: newFetchMetrics(cfg.Meter),
	}
}

// Run fetches until ctx is done, reconnecting after a failed stream. Results
// that a failed stream did not carry go on the next one; tasks in flight at
// shutdown are abandoned, and the server leases them again.
func (f *Fetcher) Run(ctx context.Context) error {
	var wg sync.WaitGroup
	for range f.cfg.Workers {
		wg.Go(func() { f.work(ctx) })
	}
	go every(ctx, f.cfg.Report, func() { f.log("fetching") })
	var pending *sniffarrv1.Result
	for ctx.Err() == nil {
		var err error
		pending, err = f.stream(ctx, pending)
		if ctx.Err() != nil {
			break
		}
		f.cfg.Log.Warn("fetch stream", "err", err)
		if sleep(ctx, f.cfg.Backoff) != nil {
			break
		}
	}
	wg.Wait()
	f.log("fetching stopped")
	return ctx.Err()
}

// stream runs one Fetch stream until it fails or ctx is done, and returns
// the result it could not send.
func (f *Fetcher) stream(ctx context.Context, pending *sniffarrv1.Result) (*sniffarrv1.Result, error) {
	stream := f.cfg.Ingest.Fetch(ctx)
	defer func() {
		_ = stream.CloseRequest()
		_ = stream.CloseResponse()
	}()
	f.mu.Lock()
	f.free = f.cfg.Workers - f.busy
	f.mu.Unlock()
	f.signal()

	errc := make(chan error, 1)
	go func() { errc <- f.receive(ctx, stream) }()
	for {
		if pending != nil {
			if err := stream.Send(&sniffarrv1.FetchRequest{Kind: &sniffarrv1.FetchRequest_Result{Result: pending}}); err != nil {
				return pending, err
			}
			pending = nil
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case err := <-errc:
			return nil, err
		case pending = <-f.results:
		case <-f.kick:
			if r, err := f.flush(stream); err != nil {
				return r, err
			}
			f.mu.Lock()
			n := f.free
			f.free = 0
			f.mu.Unlock()
			if n == 0 {
				continue
			}
			if err := stream.Send(&sniffarrv1.FetchRequest{Kind: &sniffarrv1.FetchRequest_Credit{Credit: &sniffarrv1.Credit{N: int32(n)}}}); err != nil {
				return nil, err
			}
		}
	}
}

// flush sends the results waiting to be sent. A worker queues its result
// before it frees its credit, so flushing before granting credit keeps the
// server from holding more tasks than there are workers.
// It returns the result it could not send.
func (f *Fetcher) flush(stream *connect.BidiStreamForClient[sniffarrv1.FetchRequest, sniffarrv1.FetchResponse]) (*sniffarrv1.Result, error) {
	for {
		select {
		case r := <-f.results:
			if err := stream.Send(&sniffarrv1.FetchRequest{Kind: &sniffarrv1.FetchRequest_Result{Result: r}}); err != nil {
				return r, err
			}
		default:
			return nil, nil
		}
	}
}

// receive passes the stream's tasks to the workers until the stream fails.
func (f *Fetcher) receive(ctx context.Context, stream *connect.BidiStreamForClient[sniffarrv1.FetchRequest, sniffarrv1.FetchResponse]) error {
	for {
		m, err := stream.Receive()
		if err != nil {
			return err
		}
		b := m.GetTask().GetInfohash()
		if len(b) != len(Hash{}) {
			continue
		}
		f.stats.tasks.Add(1)
		f.metrics.inFlight.Add(ctx, 1)
		f.mu.Lock()
		f.busy++
		f.mu.Unlock()
		select {
		case f.tasks <- task{hash: Hash(b), peers: m.GetTask().GetPeers()}:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
}

// task is one task of the server's: the metadata of hash, or its peers only.
type task struct {
	hash  Hash
	peers bool
}

func (f *Fetcher) work(ctx context.Context) {
	for {
		var t task
		select {
		case <-ctx.Done():
			return
		case t = <-f.tasks:
		}
		start := time.Now()
		var r *sniffarrv1.Result
		var outcome string
		if t.peers {
			r, outcome = f.lookup(ctx, t.hash)
		} else {
			r, outcome = f.fetch(ctx, t.hash)
		}
		if ctx.Err() != nil {
			return
		}
		f.metrics.outcomes.Add(ctx, 1, outcomeAttr(outcome))
		f.metrics.duration.Record(ctx, time.Since(start).Seconds(), outcomeAttr(outcome))
		f.metrics.inFlight.Add(ctx, -1)
		select {
		case f.results <- r:
		case <-ctx.Done():
			return
		}
		f.mu.Lock()
		f.busy--
		f.free++
		f.mu.Unlock()
		f.signal()
	}
}

// fetch gets the metadata of h, counts the peers it came through, and
// returns the result and the name of its outcome.
func (f *Fetcher) fetch(ctx context.Context, h Hash) (*sniffarrv1.Result, string) {
	m, err := f.source.Metadata(ctx, h)
	if err == nil && f.cfg.Peers != nil {
		f.cfg.Peers.Add(h, m.Peers)
	}
	return f.result(ctx, h, m, err)
}

// lookup gets the peers of h, counts them, and returns the result and the
// name of its outcome.
func (f *Fetcher) lookup(ctx context.Context, h Hash) (*sniffarrv1.Result, string) {
	peers, err := f.source.Peers(ctx, h)
	if err != nil {
		peers = nil
	}
	if f.cfg.Peers != nil {
		f.cfg.Peers.Add(h, peers)
	}
	f.cfg.Log.DebugContext(ctx, "looked up", slog.String("infohash", hex.EncodeToString(h[:])), "peers", len(peers))
	outcome := "lookup"
	if len(peers) == 0 {
		outcome = "lookup_no_peers"
	}
	return &sniffarrv1.Result{Infohash: h[:], Outcome: &sniffarrv1.Result_Lookup{Lookup: &sniffarrv1.Lookup{Peers: int32(len(peers))}}}, outcome
}

func (f *Fetcher) signal() {
	select {
	case f.kick <- struct{}{}:
	default:
	}
}

// result returns the task's result and the name of its outcome, and logs
// the outcome at Debug. Invalid UTF-8 in the name and paths is replaced by U+FFFD,
// which a proto string requires.
func (f *Fetcher) result(ctx context.Context, h Hash, m Metadata, err error) (*sniffarrv1.Result, string) {
	r := &sniffarrv1.Result{Infohash: h[:]}
	infohash := slog.String("infohash", hex.EncodeToString(h[:]))
	switch {
	case err == nil:
		f.stats.torrents.Add(1)
		t := &sniffarrv1.Torrent{Name: strings.ToValidUTF8(m.Name, "\uFFFD"), Size: m.Size, Files: make([]*sniffarrv1.File, len(m.Files))}
		for i, file := range m.Files {
			t.Files[i] = &sniffarrv1.File{Path: strings.ToValidUTF8(file.Path, "\uFFFD"), Size: file.Size}
		}
		r.Outcome = &sniffarrv1.Result_Torrent{Torrent: t}
		if judge(t.Name, m.Files) != rules.Accept {
			f.cfg.Log.DebugContext(ctx, "fetched", infohash, "outcome", "torrent")
		} else {
			f.cfg.Log.DebugContext(ctx, "fetched", infohash, "outcome", "torrent", "name", t.Name, "size", t.Size, "files", len(t.Files))
		}
		return r, "torrent"
	case errors.Is(err, ErrNoPeers):
		f.stats.noPeers.Add(1)
		r.Outcome = &sniffarrv1.Result_Failure{Failure: sniffarrv1.Failure_FAILURE_NO_PEERS}
		f.cfg.Log.DebugContext(ctx, "fetched", infohash, "outcome", "no_peers")
		return r, "no_peers"
	default:
		f.stats.timeouts.Add(1)
		r.Outcome = &sniffarrv1.Result_Failure{Failure: sniffarrv1.Failure_FAILURE_TIMEOUT}
		f.cfg.Log.DebugContext(ctx, "fetched", infohash, "outcome", "timeout")
		return r, "timeout"
	}
}

func (f *Fetcher) log(msg string) {
	f.mu.Lock()
	busy := f.busy
	f.mu.Unlock()
	f.cfg.Log.Info(msg, "tasks", f.stats.tasks.Load(), "busy", busy, "torrents", f.stats.torrents.Load(),
		"no_peers", f.stats.noPeers.Load(), "timeouts", f.stats.timeouts.Load())
}
