package tmdb

import (
	"bytes"
	"context"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/require"

	"sarak.sh/mikluko/libarr/typesafe"
	"sarak.sh/mikluko/sniffarr/internal/classify"
	"sarak.sh/mikluko/sniffarr/internal/store"
)

func TestWorker(t *testing.T) {
	ctx := context.Background()
	f := newTMDB(t)
	f.results["/3/search/movie|Alien|en-US|1979"] = []result{{ID: 348, Title: "Alien", OriginalTitle: "Alien", ReleaseDate: "1979-05-25"}}
	f.alien(t)
	f.fixture(t, "/3/tv/106379", "en-US", "tv_en.json")
	f.fixture(t, "/3/tv/106379", "ru-RU", "tv_ru.json")
	s := setup(t,
		store.Torrent{Name: "Alien.1979.1080p.BluRay", Kind: "movie", TitleKey: "y:alien 1979"},
		store.Torrent{Name: "Severance.S02E01", Kind: "series", TitleKey: "s:severance"},
		store.Torrent{Name: "Moon.Safari.1998.FLAC", Kind: "music", TitleKey: "y:moon safari 1998"},
		store.Torrent{Name: "Fallout.S01.2160p", Kind: "series", TitleKey: "s:fallout"},
		store.Torrent{Name: "Ronin.1998.1080p", Kind: "movie", TitleKey: "y:ronin 1998"},
	)
	_, _, err := s.RecordMatch(ctx, "s:fallout", store.Found{Hit: &store.Hit{Type: store.TypeTV, TMDBID: 106379}, Confidence: 0.9, Layer: store.LayerTMDB}, now.Add(-time.Hour))
	require.NoError(t, err)
	_, _, err = s.RecordMatch(ctx, "y:ronin 1998", store.Found{Hit: &store.Hit{Type: store.TypeMovie, TMDBID: 8195}, Confidence: 1, Layer: store.LayerTMDB}, now.Add(-2*time.Hour))
	require.NoError(t, err)
	m := matcher(f, s)
	w := &Worker{Matcher: m, Concurrency: 2, Poll: 10 * time.Millisecond, Log: slog.New(slog.DiscardHandler)}
	ctx, cancel := context.WithCancel(ctx)
	done := make(chan error)
	go func() { done <- w.Run(ctx) }()
	require.Eventually(t, func() bool {
		keys, err := m.Unmatched(ctx, nil, 10)
		if err != nil || len(keys) > 0 {
			return false
		}
		due, err := s.WithoutDetails(ctx, 10)
		return err == nil && len(due) == 0
	}, 5*time.Second, 10*time.Millisecond)
	cancel()
	require.ErrorIs(t, <-done, context.Canceled)
	require.Equal(t, *alienDetails, outcomeOf(t, s, 1).Details, "matched with its details")
	require.Equal(t, store.Match{MatchedAt: now}, match(t, s, 2))
	fallout := match(t, s, 4)
	require.Equal(t, "Фоллаут", fallout.Work.Text("ru").Title, "a match from before got its details")
	require.Equal(t, []store.ExternalID{{Provider: "imdb", ID: "tt12637874"}, {Provider: "tmdb", ID: "106379"}, {Provider: "tvdb", ID: "416744"}, {Provider: "wikidata", ID: "Q113127312"}},
		fallout.Work.ExternalIDs(), "and its IDs")
	require.False(t, match(t, s, 5).Work.DetailsAt.IsZero(), "a work TMDB refuses to tell of left the backfill")
}

type chooserCall struct {
	name string
	at   time.Time
}

// timedChooser answers a millisecond later, so that every call dispatched
// beside it is in flight by then, and picks the first candidate. status is
// immutable once the worker starts; refuse changes the answer for every
// subsequent request.
type timedChooser struct {
	calls  chan chooserCall
	status map[string]int
	refuse atomic.Int64
}

func newTimedChooser() *timedChooser {
	return &timedChooser{calls: make(chan chooserCall, 128), status: map[string]int{}}
}

func (c *timedChooser) Choose(_ context.Context, in classify.ChoiceInput) (classify.ChoiceResult, error) {
	name := in.State["name"].(string)
	status := int(c.refuse.Load())
	if status == 0 {
		status = c.status[name]
	}
	c.calls <- chooserCall{name: name, at: time.Now()}
	time.Sleep(time.Millisecond)
	if status != 0 {
		return classify.ChoiceResult{}, &typesafe.Error{Status: status, Message: "refused"}
	}
	return classify.ChoiceResult{Choice: "1", Confidence: 0.7}, nil
}

// inProcess answers requests with the handler, without network I/O, which a
// synctest bubble cannot wait on.
type inProcess struct{ handler http.Handler }

func (p inProcess) RoundTrip(r *http.Request) (*http.Response, error) {
	w := httptest.NewRecorder()
	p.handler.ServeHTTP(w, r)
	return w.Result(), nil
}

// movie is a movie key's torrent name and the TMDB answer for it: one
// candidate, or two that only the Chooser can tell apart.
func movie(f *fakeTMDB, title string, id, candidates int) store.Torrent {
	for i := range candidates {
		k := "/3/search/movie|" + title + "|en-US|1995"
		f.results[k] = append(f.results[k], result{ID: 10*id + i, Title: title, OriginalTitle: title, ReleaseDate: "1995-01-01"})
	}
	return store.Torrent{Name: title + ".1995.1080p", Kind: "movie", TitleKey: "y:" + strings.ToLower(title) + " 1995"}
}

// startMatch runs the matching loop of a Worker with a Poll of one second
// until the test ends.
func startMatch(t *testing.T, f *fakeTMDB, s *store.Store, c Chooser, concurrency int, logs *bytes.Buffer) {
	t.Helper()
	m := matcher(f, s)
	m.Chooser = c
	m.Client.HTTP = &http.Client{Transport: inProcess{f.Config.Handler}}
	w := &Worker{Matcher: m, Concurrency: concurrency, Poll: time.Second, Log: slog.New(slog.NewTextHandler(logs, nil))}
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() { done <- w.match(ctx) }()
	t.Cleanup(func() {
		cancel()
		require.ErrorIs(t, <-done, context.Canceled)
	})
}

func TestWorkerRetriesAccountRefusal(t *testing.T) {
	for _, status := range []int{http.StatusPaymentRequired, http.StatusForbidden} {
		t.Run(http.StatusText(status), func(t *testing.T) {
			f := newTMDB(t)
			// The last torrent is the newest, so the first one asked about.
			torrents := []store.Torrent{movie(f, "Ronin", 1, 2), movie(f, "Thief", 2, 1), movie(f, "Heat", 3, 2)}
			synctest.Test(t, func(t *testing.T) {
				c := newTimedChooser()
				c.refuse.Store(int64(status))
				s := setup(t, torrents...)
				var logs bytes.Buffer
				startMatch(t, f, s, c, 1, &logs)
				poll := time.Second

				first := <-c.calls
				require.Equal(t, "Heat.1995.1080p", first.name)
				second := <-c.calls
				require.Equal(t, "Ronin.1995.1080p", second.name, "the refused key does not block those behind it")
				require.Equal(t, 2*poll, second.at.Sub(first.at).Truncate(poll), "the first refusal wait is longer than Poll")
				third := <-c.calls
				require.Equal(t, "Heat.1995.1080p", third.name, "a refused key returns once no other is due")
				require.Equal(t, 5*poll, third.at.Sub(second.at).Truncate(poll), "a match without the classifier does not reset the backoff")

				c.refuse.Store(0)
				fourth := <-c.calls
				require.Equal(t, "Ronin.1995.1080p", fourth.name)
				c.refuse.Store(int64(status)) // Ronin succeeds; later requests are refused again.
				fifth := <-c.calls
				require.Equal(t, "Heat.1995.1080p", fifth.name)
				c.refuse.Store(0)
				sixth := <-c.calls
				require.Equal(t, "Heat.1995.1080p", sixth.name)

				time.Sleep(time.Millisecond)
				synctest.Wait()
				keys, err := s.UnmatchedTitles(t.Context(), nil, now, 10)
				require.NoError(t, err)
				require.Empty(t, keys)
				require.Equal(t, 2, strings.Count(logs.String(), "wait=2s"), "initial wait, then initial wait again after success")
				require.Equal(t, 1, strings.Count(logs.String(), "wait=4s"))
				require.Equal(t, 1, strings.Count(logs.String(), "wait=8s"))
				require.NotContains(t, logs.String(), "wait=16s", "success resets the backoff")
				require.NotContains(t, logs.String(), "match title")
			})
		})
	}
}

func TestWorkerPassesAccountRefusals(t *testing.T) {
	for _, tt := range []struct{ concurrency, refused int }{
		{concurrency: 1, refused: 5}, // more than a batch
		{concurrency: 4, refused: 4},
	} {
		t.Run(strconv.Itoa(tt.concurrency), func(t *testing.T) {
			f := newTMDB(t)
			later := map[string]bool{}
			var torrents []store.Torrent
			for i, title := range []string{"Heat", "Ronin"} {
				torrents = append(torrents, movie(f, title, i+1, 2))
				later[title+".1995.1080p"] = true
			}
			var refused []string
			for i, title := range []string{"Sicario", "Arrival", "Gravity", "Thief", "Collateral"}[:tt.refused] {
				torrents = append(torrents, movie(f, title, i+3, 2))
				refused = append(refused, title+".1995.1080p")
			}
			synctest.Test(t, func(t *testing.T) {
				c := newTimedChooser()
				for _, name := range refused {
					c.status[name] = http.StatusForbidden
				}
				s := setup(t, torrents...)
				var logs bytes.Buffer
				startMatch(t, f, s, c, tt.concurrency, &logs)

				seen := map[string]bool{}
				for len(later) > 0 {
					call := <-c.calls
					require.Falsef(t, seen[call.name], "%s was retried before every later key was matched", call.name)
					seen[call.name] = true
					delete(later, call.name)
				}
				time.Sleep(time.Millisecond)
				synctest.Wait()
				keys, err := s.UnmatchedTitles(t.Context(), nil, now, 20)
				require.NoError(t, err)
				require.Len(t, keys, tt.refused, "only the refused keys stay unmatched")
				tries := (tt.refused + tt.concurrency - 1) / tt.concurrency
				require.Equal(t, tries, strings.Count(logs.String(), "classifier account refused"), "one line per try")
				require.NotContains(t, logs.String(), "match title")
			})
		})
	}
}
