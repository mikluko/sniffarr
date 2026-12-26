package tmdb

import (
	"context"
	"errors"
	"log/slog"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"golang.org/x/sync/errgroup"

	"sarak.sh/mikluko/sniffarr/internal/classify"
	"sarak.sh/mikluko/sniffarr/internal/store"
)

// DefaultConcurrency is the default Worker.Concurrency.
const DefaultConcurrency = 2

// Budget is the classifier budget the Chooser spends; classify.Classifier is one.
type Budget interface {
	UnderBudgetLeaving(ctx context.Context, reserve int) (bool, error)
}

// Worker matches in the background the title keys Matcher.Unmatched
// returns, newest first, and fetches the details of the works that lack
// them, those with releases first.
type Worker struct {
	Matcher     *Matcher
	Concurrency int
	// Poll is how long the Worker waits when nothing is due or after a
	// failed match or fetch. A classify.AccountRefusal is waited out by
	// classify.AccountWait instead, which any answer of the Chooser resets.
	Poll time.Duration
	// Budget, when set, holds matching back while its spending leaves no
	// room outside Reserve percent; fetching details spends none.
	Budget  Budget
	Reserve int
	Log     *slog.Logger
}

// Run matches and fetches details until ctx is done.
func (w *Worker) Run(ctx context.Context) error {
	g, ctx := errgroup.WithContext(ctx)
	g.Go(func() error { return w.match(ctx) })
	g.Go(func() error { return w.backfill(ctx) })
	return g.Wait()
}

// match matches the title keys due for a match until ctx is done. A key the
// classifier's account refused is left out until no other key is due.
func (w *Worker) match(ctx context.Context) error {
	wait := classify.AccountWait{Poll: w.Poll, Log: w.Log}
	refused := map[string]bool{}
	for {
		if err := w.waitBudget(ctx); err != nil {
			return err
		}
		keys, err := w.Matcher.Unmatched(ctx, nil, w.batch()+len(refused))
		if err != nil && ctx.Err() == nil {
			w.Log.Error("list unmatched titles", "err", err)
		}
		keys = slices.DeleteFunc(keys, func(k store.TitleKey) bool { return refused[k.Key] })
		keys = keys[:min(len(keys), w.batch())]
		if len(keys) == 0 || err != nil {
			clear(refused)
			if err := sleep(ctx, w.Poll); err != nil {
				return err
			}
			continue
		}
		result := w.matchAll(ctx, keys)
		for _, key := range result.refused {
			refused[key] = true
		}
		if result.answered {
			wait.Reset()
		}
		switch {
		case result.refusal != nil:
			err = wait.Sleep(ctx, result.refusal)
		case result.failed:
			err = sleep(ctx, w.Poll)
		}
		if err != nil {
			return err
		}
	}
}

// backfill fetches the details of the matches that lack them until ctx is
// done.
func (w *Worker) backfill(ctx context.Context) error {
	for {
		due, err := w.Matcher.Store.WithoutDetails(ctx, w.batch())
		if err != nil && ctx.Err() == nil {
			w.Log.Error("list matches without details", "err", err)
		}
		var failed atomic.Bool
		_, _ = classify.Dispatch(ctx, w.Concurrency, due, nil, func(d store.Due) error {
			err := w.Matcher.Details(ctx, d)
			if err != nil && ctx.Err() == nil {
				w.Log.Warn("fetch details", "type", d.Type, "id", d.TMDBID, "err", err)
				failed.Store(true)
			}
			return err
		})
		if len(due) == 0 || err != nil || failed.Load() {
			if err := sleep(ctx, w.Poll); err != nil {
				return err
			}
		}
	}
}

// batch is how many keys a round takes.
func (w *Worker) batch() int {
	return 4 * max(w.Concurrency, 1)
}

// matchResult is what a batch did.
type matchResult struct {
	refused  []string
	refusal  error
	answered bool
	failed   bool
}

// matchAll matches the keys, starting no more once the classifier's account
// refuses one.
func (w *Worker) matchAll(ctx context.Context, keys []store.TitleKey) matchResult {
	var (
		mu     sync.Mutex
		result matchResult
	)
	_, refusal := classify.Dispatch(ctx, w.Concurrency, keys, nil, func(k store.TitleKey) error {
		answered, err := w.Matcher.matchShared(ctx, k, store.TriggerWorker)
		if ctx.Err() != nil {
			return err
		}
		mu.Lock()
		defer mu.Unlock()
		result.answered = result.answered || answered
		switch {
		case err == nil:
		case classify.AccountRefusal(err):
			result.refused = append(result.refused, k.Key)
		default:
			result.failed = true
			if !errors.Is(err, classify.ErrBudget) {
				w.Log.Warn("match title", "key", k.Key, "err", err)
			}
		}
		return err
	})
	result.refusal = refusal
	return result
}

// waitBudget returns once the Budget has room, sleeping until the next UTC
// midnight when it has none.
func (w *Worker) waitBudget(ctx context.Context) error {
	if w.Budget == nil {
		return ctx.Err()
	}
	ok, err := w.Budget.UnderBudgetLeaving(ctx, w.Reserve)
	if err != nil && ctx.Err() == nil {
		w.Log.Error("read token usage", "err", err)
		return sleep(ctx, w.Poll)
	}
	if ok {
		return ctx.Err()
	}
	t := w.Matcher.now()
	midnight := t.UTC().Truncate(24 * time.Hour).Add(24 * time.Hour)
	w.Log.Info("background share of the daily token budget spent; title matching waits", "until", midnight)
	return sleep(ctx, midnight.Sub(t))
}

func sleep(ctx context.Context, d time.Duration) error {
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}
