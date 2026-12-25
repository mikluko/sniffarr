package classify

import (
	"bytes"
	"context"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/require"

	"sarak.sh/mikluko/libarr/typesafe"
	"sarak.sh/mikluko/sniffarr/internal/store"
)

func worker(s *store.Store, c Model) *Worker {
	cl := &Classifier{Store: s, Model: c, Log: slog.New(slog.DiscardHandler)}
	return &Worker{Store: s, Classifier: cl, Concurrency: 2, Poll: 10 * time.Millisecond, Log: slog.New(slog.DiscardHandler)}
}

type workerModelCall struct {
	name string
	at   time.Time
}

// workerModel answers without network I/O so worker timing tests can run in a
// synctest bubble. status is immutable once the worker starts; refuse changes
// the answer for every subsequent request.
type workerModel struct {
	calls  chan workerModelCall
	status map[string]int
	refuse atomic.Int64
}

func newWorkerModel() *workerModel {
	return &workerModel{calls: make(chan workerModelCall, 128), status: map[string]int{}}
}

func (m *workerModel) Classify(_ context.Context, in Input) (Result, error) {
	status := int(m.refuse.Load())
	if status == 0 {
		status = m.status[in.Name]
	}
	m.calls <- workerModelCall{name: in.Name, at: time.Now()}
	if status != 0 {
		return Result{}, &typesafe.Error{Status: status, Message: "refused"}
	}
	return Result{Kind: "movie", Source: "remux", Audio: map[string]float64{"ru": 0.75}}, nil
}

func (m *workerModel) Choose(context.Context, ChoiceInput) (ChoiceResult, error) {
	panic("unexpected Choose call")
}

func TestWorker(t *testing.T) {
	f := newFake(t)
	f.status["Broken"] = http.StatusUnprocessableEntity
	s := setup(t, "Heat.1995", "Ronin.1998", "Broken", "Collateral.2004")
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error)
	go func() { done <- worker(s, f.client()).Run(ctx) }()

	require.Eventually(t, func() bool {
		p, err := s.Unclassified(ctx, 0, 10, 1)
		return err == nil && len(p) == 0
	}, 5*time.Second, 10*time.Millisecond)
	cancel()
	require.ErrorIs(t, <-done, context.Canceled)

	r, err := s.Get(context.Background(), store.Hash{2})
	require.NoError(t, err)
	require.Equal(t, "movie", r.Kind)
	require.Equal(t, "remux", r.Source)
	require.Len(t, r.Audio, 1)
	require.InDelta(t, 0.75, *r.Audio[0].Probability, 1e-9)
	r, err = s.Get(context.Background(), store.Hash{3})
	require.NoError(t, err)
	require.Empty(t, r.Kind, "a refused torrent stays without a kind")
	n, err := s.TokensUsed(context.Background(), day(time.Now()))
	require.NoError(t, err)
	require.EqualValues(t, 3000, n)
}

func TestWorkerRetriesAccountRefusal(t *testing.T) {
	for _, status := range []int{http.StatusPaymentRequired, http.StatusForbidden} {
		t.Run(http.StatusText(status), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				m := newWorkerModel()
				m.refuse.Store(int64(status))
				s := setup(t, "Heat.1995", "Ronin.1998")
				var logs bytes.Buffer
				log := slog.New(slog.NewTextHandler(&logs, nil))
				cl := &Classifier{Store: s, Model: m, Log: log}
				poll := time.Second
				w := &Worker{Store: s, Classifier: cl, Concurrency: 1, Poll: poll, Log: log}
				ctx, cancel := context.WithCancel(t.Context())
				done := make(chan error, 1)
				go func() { done <- w.Run(ctx) }()
				defer func() {
					cancel()
					require.ErrorIs(t, <-done, context.Canceled)
				}()

				first := <-m.calls
				require.Equal(t, "Heat.1995", first.name)
				second := <-m.calls
				require.Equal(t, "Ronin.1998", second.name, "the refusal does not rewind the cursor")
				require.Equal(t, 2*poll, second.at.Sub(first.at), "the first refusal wait is longer than Poll")
				third := <-m.calls
				require.Equal(t, "Heat.1995", third.name, "the list wraps after its other torrents")

				m.refuse.Store(0)
				fourth := <-m.calls
				require.Equal(t, "Ronin.1998", fourth.name)
				m.refuse.Store(int64(status)) // Ronin succeeds; later requests are refused again.
				fifth := <-m.calls
				require.Equal(t, "Heat.1995", fifth.name)
				m.refuse.Store(0)
				sixth := <-m.calls
				require.Equal(t, "Heat.1995", sixth.name, "a success restores the initial backoff")

				synctest.Wait()
				pending, err := s.Unclassified(ctx, 0, 10, MaxFiles)
				require.NoError(t, err)
				require.Empty(t, pending)
				require.Equal(t, 2, strings.Count(logs.String(), "wait=2s"), "initial wait, then initial wait again after success")
				require.Equal(t, 1, strings.Count(logs.String(), "wait=4s"))
				require.Equal(t, 1, strings.Count(logs.String(), "wait=8s"))
				require.NotContains(t, logs.String(), "wait=16s", "success resets the backoff")
				require.NotContains(t, logs.String(), "classifier refused torrent")
			})
		})
	}
}

func TestWorkerPassesAccountRefusals(t *testing.T) {
	for _, concurrency := range []int{1, 4} {
		t.Run(strconv.Itoa(concurrency), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				m := newWorkerModel()
				names := make([]string, 0, concurrency+4)
				for i := range concurrency {
					name := "Refused." + strconv.Itoa(i+1)
					names = append(names, name)
					m.status[name] = http.StatusForbidden
				}
				later := map[string]bool{
					"Heat.1995":       true,
					"Ronin.1998":      true,
					"Collateral.2004": true,
					"Thief.1981":      true,
				}
				for name := range later {
					names = append(names, name)
				}
				s := setup(t, names...)
				w := worker(s, m)
				w.Concurrency = concurrency
				w.Poll = time.Second
				ctx, cancel := context.WithCancel(t.Context())
				done := make(chan error, 1)
				go func() { done <- w.Run(ctx) }()
				defer func() {
					cancel()
					require.ErrorIs(t, <-done, context.Canceled)
				}()

				seen := map[string]bool{}
				for len(later) > 0 {
					call := <-m.calls
					require.Falsef(t, seen[call.name], "%s was retried before every later torrent was classified", call.name)
					seen[call.name] = true
					delete(later, call.name)
				}
				synctest.Wait()
				pending, err := s.Unclassified(ctx, 0, 20, MaxFiles)
				require.NoError(t, err)
				require.Len(t, pending, concurrency, "only the refused torrents stay pending")
				for _, p := range pending {
					require.Equal(t, http.StatusForbidden, m.status[p.Name])
				}
			})
		})
	}
}

func TestWorkerBudget(t *testing.T) {
	f := newFake(t)
	s := setup(t, "Heat.1995", "Ronin.1998", "Collateral.2004")
	w := worker(s, f.client())
	w.Concurrency = 1
	w.Classifier.DailyTokens = 1500
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error)
	go func() { done <- w.Run(ctx) }()

	require.Eventually(t, func() bool {
		p, err := s.Unclassified(ctx, 0, 10, 1)
		return err == nil && len(p) == 1
	}, 5*time.Second, 10*time.Millisecond)
	time.Sleep(100 * time.Millisecond)
	cancel()
	require.ErrorIs(t, <-done, context.Canceled)
	require.EqualValues(t, 2, f.requests.Load(), "the budget stops requests once spent")
}

func TestWorkerReserve(t *testing.T) {
	f := newFake(t)
	s := setup(t, "Heat.1995", "Ronin.1998", "Collateral.2004", "Thief.1981")
	w := worker(s, f.client())
	w.Concurrency = 1
	w.Classifier.DailyTokens = 3000
	w.Reserve = 50
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error)
	go func() { done <- w.Run(ctx) }()

	require.Eventually(t, func() bool {
		p, err := s.Unclassified(ctx, 0, 10, 1)
		return err == nil && len(p) == 2
	}, 5*time.Second, 10*time.Millisecond)
	time.Sleep(100 * time.Millisecond)
	cancel()
	require.ErrorIs(t, <-done, context.Canceled)
	require.EqualValues(t, 2, f.requests.Load(), "the Worker stops at the reserve")

	p, err := s.Unclassified(context.Background(), 0, 10, 1)
	require.NoError(t, err)
	require.NoError(t, w.Classifier.Classify(context.Background(), p[0], store.TriggerSearch), "Search spends the reserve")
	require.ErrorIs(t, w.Classifier.Classify(context.Background(), p[1], store.TriggerSearch), ErrBudget)
	require.EqualValues(t, 3, f.requests.Load())
}
