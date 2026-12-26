package classify

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"sync"
	"time"

	"sarak.sh/mikluko/libarr/typesafe"
)

// maxAccountRefusalWait caps the backoff after a 402 or 403 response.
const maxAccountRefusalWait = 5 * time.Minute

// AccountRefusal reports whether the endpoint returned 402 for insufficient
// credit or 403 for a spent budget. A 403 can also concern one request, so a
// background worker goes on to others rather than repeat the refused one.
func AccountRefusal(err error) bool {
	var apiErr *typesafe.Error
	return errors.As(err, &apiErr) && (apiErr.Status == http.StatusPaymentRequired || apiErr.Status == http.StatusForbidden)
}

// Dispatch calls f on the items in order, at most concurrency at a time, and
// starts no further call once one returned an AccountRefusal, ctx is done or
// admit, when not nil, reports false. After the calls end it returns how many
// it started and the first AccountRefusal among their errors.
func Dispatch[T any](ctx context.Context, concurrency int, items []T, admit func() bool, f func(T) error) (started int, refusal error) {
	var (
		wg sync.WaitGroup
		mu sync.Mutex
	)
	refused := func() bool {
		mu.Lock()
		defer mu.Unlock()
		return refusal != nil
	}
	sem := make(chan struct{}, max(concurrency, 1))
	for _, item := range items {
		select {
		case <-ctx.Done():
		case sem <- struct{}{}:
		}
		if ctx.Err() != nil || refused() || admit != nil && !admit() {
			break
		}
		started++
		wg.Go(func() {
			defer func() { <-sem }()
			if err := f(item); AccountRefusal(err) {
				mu.Lock()
				defer mu.Unlock()
				if refusal == nil {
					refusal = err
				}
			}
		})
	}
	wg.Wait()
	return started, refusal
}

// AccountWait is a background worker's backoff after an AccountRefusal: twice
// Poll at first, doubling with each further Sleep up to five minutes.
type AccountWait struct {
	Poll time.Duration
	Log  *slog.Logger

	next time.Duration
}

// Sleep logs the refusal and waits, returning ctx's error if it ends first.
func (a *AccountWait) Sleep(ctx context.Context, refusal error) error {
	wait := a.next
	if wait == 0 {
		wait = min(2*a.Poll, maxAccountRefusalWait)
	}
	a.next = min(2*wait, maxAccountRefusalWait)
	a.Log.Warn("classifier account refused; waiting to retry", "err", refusal, "wait", wait)
	return sleep(ctx, wait)
}

// Reset makes the next Sleep wait as the first one did; call it once the
// classifier answers again.
func (a *AccountWait) Reset() { a.next = 0 }
