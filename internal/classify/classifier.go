package classify

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strconv"
	"sync"
	"time"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"
	"golang.org/x/sync/singleflight"

	"sarak.sh/mikluko/libarr/names/jev"
	"sarak.sh/mikluko/libarr/typesafe"
	"sarak.sh/mikluko/sniffarr/internal/store"
)

// DefaultDailyTokens is the default daily token budget: at about 1,300
// tokens a torrent, some 1,500 torrents a day.
const DefaultDailyTokens = 2000000

// ErrBudget is returned by Classifier.Classify once the day's token budget
// is spent.
var ErrBudget = errors.New("daily token budget spent")

// Store is the part of the store classification uses.
type Store interface {
	Unclassified(ctx context.Context, after int64, limit, maxFiles int) ([]store.Pending, error)
	Classify(ctx context.Context, id int64, c store.Classification, at time.Time) (int, error)
	ClassifyFailed(ctx context.Context, id int64, reason string, at time.Time) error
	TokensUsed(ctx context.Context, day string) (int64, error)
	AddTokens(ctx context.Context, day string, n int64) error
}

// Model answers what a torrent is, and choice questions.
type Model interface {
	Classify(ctx context.Context, in Input) (Result, error)
	Choose(ctx context.Context, in ChoiceInput) (ChoiceResult, error)
}

// Classifier classifies stored torrents with the Model, within a daily token
// budget, and records the answers in the Store. It is safe for concurrent
// use; concurrent calls for one torrent share a single request.
type Classifier struct {
	Store Store
	Model Model
	// DailyTokens caps the classifier tokens spent per UTC day; 0 is no cap.
	// Requests in flight when the cap is reached may overshoot it.
	DailyTokens int64
	Log         *slog.Logger
	Now         func() time.Time
	// Meter records metrics; the global MeterProvider when nil.
	Meter metric.MeterProvider

	group       singleflight.Group
	metricsOnce sync.Once
	m           *metrics
}

type metrics struct {
	classifications, tokens, errors metric.Int64Counter
}

func (j *Classifier) metrics() *metrics {
	j.metricsOnce.Do(func() {
		mp := j.Meter
		if mp == nil {
			mp = otel.GetMeterProvider()
		}
		m := mp.Meter("sarak.sh/mikluko/sniffarr/internal/classify")
		counter := func(name, unit, desc string) metric.Int64Counter {
			c, err := m.Int64Counter(name, metric.WithUnit(unit), metric.WithDescription(desc))
			if err != nil {
				otel.Handle(err)
			}
			return c
		}
		j.m = &metrics{
			classifications: counter("sniffarr.classify.classifications", "{torrent}",
				"Torrents whose kind was decided, by kind and by the layer that decided it."),
			tokens: counter("sniffarr.classify.tokens", "{token}", "Classifier tokens spent, by direction."),
			errors: counter("sniffarr.classify.errors", "{error}", "Failed classifier requests, by whether a retry can succeed."),
		}
	})
	return j.m
}

func (j *Classifier) now() time.Time {
	if j.Now != nil {
		return j.Now()
	}
	return time.Now()
}

func layerAttrs(layer, kind string) metric.AddOption {
	return metric.WithAttributes(attribute.String("sniffarr.classify.layer", layer), attribute.String("sniffarr.kind", kind))
}

func direction(d string) metric.AddOption {
	return metric.WithAttributes(attribute.String("sniffarr.classify.direction", d))
}

func errorKind(k string) metric.AddOption {
	return metric.WithAttributes(attribute.String("sniffarr.classify.error", k))
}

// accountRefusal reports whether the endpoint returned 402 for insufficient
// credit or 403 for a spent budget. A 403 can also concern one torrent, so the
// Worker backs off without rewinding its cursor.
func accountRefusal(err error) bool {
	var apiErr *typesafe.Error
	return errors.As(err, &apiErr) && (apiErr.Status == http.StatusPaymentRequired || apiErr.Status == http.StatusForbidden)
}

// torrentRefusal reports whether the endpoint rejected the torrent itself:
// malformed (400), too large (413), or unprocessable (422).
func torrentRefusal(err error) bool {
	var apiErr *typesafe.Error
	if !errors.As(err, &apiErr) {
		return false
	}
	switch apiErr.Status {
	case http.StatusBadRequest, http.StatusRequestEntityTooLarge, http.StatusUnprocessableEntity:
		return true
	default:
		return false
	}
}

// Classify asks the classifier about the torrent, reading its name for the
// kind too when the kind is unknown, and records the answer and the reading
// with the trigger, who asked:
// store.TriggerWorker, store.TriggerSearch or store.TriggerTorznab. It
// returns ErrBudget, without a request, once the day's budget is spent. Only
// a 400, 413 or 422 refusal marks the torrent failed and stops it being asked
// about again. Every other refusal, including 402 and 403, leaves it
// unclassified.
func (j *Classifier) Classify(ctx context.Context, p store.Pending, trigger string) error {
	_, err, _ := j.group.Do(strconv.FormatInt(p.ID, 10), func() (any, error) {
		return nil, j.classify(ctx, p, trigger)
	})
	return err
}

func (j *Classifier) classify(ctx context.Context, p store.Pending, trigger string) error {
	if ok, err := j.UnderBudget(ctx); err != nil || !ok {
		return errors.Join(err, ErrBudget)
	}
	r, err := j.Model.Classify(ctx, Input{Name: p.Name, Size: p.Size, Files: p.Files, AskKind: !p.KindKnown})
	switch {
	case ctx.Err() != nil:
		return ctx.Err()
	case torrentRefusal(err):
		j.metrics().errors.Add(ctx, 1, errorKind("permanent"))
		j.Log.Warn("classifier refused torrent", "id", p.ID, "err", err)
		if err := j.Store.ClassifyFailed(ctx, p.ID, err.Error(), j.now()); err != nil {
			return fmt.Errorf("mark classify failed: %w", err)
		}
		return err
	case err != nil:
		j.metrics().errors.Add(ctx, 1, errorKind("transient"))
		return err
	}
	j.spend(ctx, r.Usage)
	copied, err := j.Store.Classify(ctx, p.ID, store.Classification{
		Kind:             r.Kind,
		KindConfidence:   r.KindConfidence,
		Source:           r.Source,
		SourceConfidence: r.SourceConfidence,
		Audio:            r.Audio,
		Trigger:          trigger,
		Reading:          reading(r.Reading),
	}, j.now())
	if err != nil {
		return fmt.Errorf("store classification: %w", err)
	}
	if r.Kind != "" {
		j.metrics().classifications.Add(ctx, 1, layerAttrs(store.LayerClassifier, r.Kind))
		j.metrics().classifications.Add(ctx, int64(copied), layerAttrs(store.LayerReuse, r.Kind))
	}
	return nil
}

// Choose asks the classifier a choice question within the day's budget,
// and records the tokens spent. It returns ErrBudget, without a request,
// once the budget is spent.
func (j *Classifier) Choose(ctx context.Context, in ChoiceInput) (ChoiceResult, error) {
	if ok, err := j.UnderBudget(ctx); err != nil || !ok {
		return ChoiceResult{}, errors.Join(err, ErrBudget)
	}
	r, err := j.Model.Choose(ctx, in)
	if err != nil {
		return ChoiceResult{}, err
	}
	j.spend(ctx, r.Usage)
	return r, nil
}

// spend counts u against today's budget and in the tokens metric by
// direction.
func (j *Classifier) spend(ctx context.Context, u typesafe.Usage) {
	j.metrics().tokens.Add(ctx, int64(u.Input), direction("input"))
	j.metrics().tokens.Add(ctx, int64(u.Output), direction("output"))
	if err := j.Store.AddTokens(ctx, day(j.now()), int64(u.Input+u.Output)); err != nil {
		j.Log.Error("record tokens", "err", err)
	}
}

// reading is what the store keeps of r: its spans, and its title only after
// a prefix; nil for a nil r.
func reading(r *jev.Reading) *store.Reading {
	if r == nil {
		return nil
	}
	out := &store.Reading{PrefixEnd: r.Prefix.End, TitlePos: r.TitleSpan.Pos, TitleEnd: r.TitleSpan.End}
	if r.Prefix.End > 0 && r.Title != "" {
		out.Title, out.TitleConfidence = r.Title, r.TitleConfidence
	}
	return out
}

// UnderBudget reports whether today's budget has room.
func (j *Classifier) UnderBudget(ctx context.Context) (bool, error) {
	return j.UnderBudgetLeaving(ctx, 0)
}

// UnderBudgetLeaving reports whether today's budget has room outside reserve
// percent of DailyTokens.
func (j *Classifier) UnderBudgetLeaving(ctx context.Context, reserve int) (bool, error) {
	if j.DailyTokens <= 0 {
		return true, nil
	}
	return j.under(ctx, int64(float64(j.DailyTokens)*float64(100-reserve)/100))
}

// under reports whether fewer than limit tokens were spent today.
func (j *Classifier) under(ctx context.Context, limit int64) (bool, error) {
	used, err := j.Store.TokensUsed(ctx, day(j.now()))
	return used < limit, err
}

func day(t time.Time) string {
	return t.UTC().Format(time.DateOnly)
}
