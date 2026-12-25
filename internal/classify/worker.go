package classify

import (
	"context"
	"errors"
	"log/slog"
	"sync"
	"time"

	"sarak.sh/mikluko/sniffarr/internal/store"
)

// MaxFiles is how many of a torrent's files the classifier is shown.
const MaxFiles = 100

// DefaultSearchReserve is the default Worker.Reserve.
const DefaultSearchReserve = 25

// maxAccountRefusalWait caps the backoff after a 402 or 403 response.
const maxAccountRefusalWait = 5 * time.Minute

// Worker classifies in the background the stored torrents Store.Unclassified
// returns: those of unknown kind whose names hint at an audio track in one of
// the audio languages. A 402 or 403 response leaves its torrent pending and
// backs the Worker off without making it revisit earlier torrents.
type Worker struct {
	Store       Store
	Classifier  *Classifier
	Concurrency int
	// Reserve is the percentage of Classifier.DailyTokens the Worker leaves for
	// Search to spend.
	Reserve int
	// Poll is how long the Worker waits when nothing is left to classify or
	// after a failed request other than a 402 or 403 account refusal. Those
	// refusals use an exponential backoff, starting at twice Poll and capped at
	// five minutes; any successful classification resets it.
	Poll time.Duration
	Log  *slog.Logger
}

// Run classifies until ctx is done. Failures that leave a torrent pending are
// retried later. After a 402 or 403 the Worker continues past the torrents it
// dispatched, wrapping through Store.Unclassified rather than returning to the
// first pending torrent.
func (w *Worker) Run(ctx context.Context) error {
	var after int64
	accountWait := min(2*w.Poll, maxAccountRefusalWait)
	for {
		if err := w.waitBudget(ctx); err != nil {
			return err
		}
		batch, err := w.Store.Unclassified(ctx, after, 4*w.Concurrency, MaxFiles)
		if err != nil && ctx.Err() == nil {
			w.Log.Error("list unclassified", "err", err)
		}
		if len(batch) == 0 || err != nil {
			after = 0
			if err := sleep(ctx, w.Poll); err != nil {
				return err
			}
			continue
		}
		result := w.classifyAll(ctx, batch)
		if result.after != 0 {
			after = result.after
		}
		if result.succeeded {
			accountWait = min(2*w.Poll, maxAccountRefusalWait)
		}
		if accountRefusal(result.err) {
			wait := accountWait
			accountWait = min(2*accountWait, maxAccountRefusalWait)
			w.Log.Warn("classifier account refused; waiting to retry", "err", result.err, "wait", wait)
			if err := sleep(ctx, wait); err != nil {
				return err
			}
			continue
		}
		if result.err != nil {
			if err := sleep(ctx, w.Poll); err != nil {
				return err
			}
		}
	}
}

// classifyResult is what a batch did: the last torrent actually dispatched,
// whether any classification succeeded, and the first retryable request error.
type classifyResult struct {
	after     int64
	succeeded bool
	err       error
}

// classifyAll classifies the batch. An account refusal stops dispatch but does
// not discard the progress already made; permanent refusals of the torrents
// themselves do not stop the batch.
func (w *Worker) classifyAll(ctx context.Context, batch []store.Pending) classifyResult {
	var (
		wg         sync.WaitGroup
		mu         sync.Mutex
		result     classifyResult
		accountErr error
	)
	refused := func() bool {
		mu.Lock()
		defer mu.Unlock()
		return accountErr != nil
	}
	sem := make(chan struct{}, w.Concurrency)
	release := func() { <-sem }
loop:
	for _, p := range batch {
		if refused() {
			break
		}
		select {
		case <-ctx.Done():
			break loop
		case sem <- struct{}{}:
		}
		stop := refused()
		if !stop {
			ok, err := w.underBudget(ctx)
			stop = ctx.Err() != nil || err != nil || !ok
		}
		if stop {
			release()
			break
		}
		result.after = p.ID
		wg.Go(func() {
			defer release()
			err := w.Classifier.Classify(ctx, p, store.TriggerWorker)
			if err == nil {
				mu.Lock()
				result.succeeded = true
				mu.Unlock()
				return
			}
			if ctx.Err() != nil || errors.Is(err, ErrBudget) {
				return
			}
			if accountRefusal(err) {
				mu.Lock()
				if accountErr == nil {
					accountErr = err
				}
				mu.Unlock()
				return
			}
			if torrentRefusal(err) {
				return
			}
			w.Log.Warn("classify", "id", p.ID, "err", err)
			mu.Lock()
			if result.err == nil {
				result.err = err
			}
			mu.Unlock()
		})
	}
	wg.Wait()
	if accountErr != nil {
		result.err = accountErr
	}
	return result
}

// underBudget reports whether today's budget has room outside the Reserve.
func (w *Worker) underBudget(ctx context.Context) (bool, error) {
	return w.Classifier.UnderBudgetLeaving(ctx, w.Reserve)
}

// waitBudget returns once the day's budget has room outside the Reserve,
// sleeping until the next UTC midnight when it has none.
func (w *Worker) waitBudget(ctx context.Context) error {
	ok, err := w.underBudget(ctx)
	if err != nil && ctx.Err() == nil {
		w.Log.Error("read token usage", "err", err)
		return sleep(ctx, w.Poll)
	}
	if ok {
		return ctx.Err()
	}
	t := w.Classifier.now()
	midnight := t.UTC().Truncate(24 * time.Hour).Add(24 * time.Hour)
	w.Log.Info("background share of the daily token budget spent", "until", midnight)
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
