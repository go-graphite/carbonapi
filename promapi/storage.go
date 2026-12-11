package promapi

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"time"

	"github.com/go-graphite/carbonapi/promapi/internal/promwire"
	"github.com/prometheus/common/model"
	"github.com/prometheus/prometheus/model/histogram"
	"github.com/prometheus/prometheus/model/labels"
	"github.com/prometheus/prometheus/promql"
	"github.com/prometheus/prometheus/storage"
	"github.com/prometheus/prometheus/tsdb/chunkenc"
	"github.com/prometheus/prometheus/tsdb/chunks"
	"github.com/prometheus/prometheus/util/annotations"
)

type queryable struct {
	tenant      string
	backends    []backend
	splitBudget *rangeSplitBudget
	limits      QueryLimits
}

func (q queryable) Querier(mint, maxt int64) (storage.Querier, error) {
	return &querier{queryable: q, mint: mint, maxt: maxt}, nil
}

type querier struct {
	queryable
	mint, maxt int64
}

func (q *querier) Select(ctx context.Context, _ bool, hints *storage.SelectHints, matchers ...*labels.Matcher) storage.SeriesSet {
	req := promwire.SelectRequest{Tenant: q.tenant, Start: q.mint, End: q.maxt}
	// PromQL supplies the inclusive selector window, already widened for
	// lookback or range and shifted by offsets. The part start is an
	// evaluation boundary, never a lower limit on samples.
	if hints != nil {
		req.Start, req.End = hints.Start, hints.End
	}
	if req.Start > req.End {
		return storage.EmptySeriesSet()
	}
	if limit := q.limits.MaxPartialLength; limit > 0 {
		if span := time.UnixMilli(req.End).Sub(time.UnixMilli(req.Start)); span > limit {
			return storage.ErrSeriesSet(&queryLimitError{http.StatusUnprocessableEntity, fmt.Sprintf(
				"the query time range exceeds the limit (query length: %s, limit: %s) (err-mimir-max-query-length). To adjust the related per-tenant limit, configure -querier.max-partial-query-length, or contact your service administrator.",
				span, limit)})
		}
	}
	req.Matchers = wireMatchers(matchers)

	positions := make(map[string]int)
	var all []*series
	var count int
	sampleLimit := q.limits.defaults().MaxSamples
	for _, b := range q.backends {
		err := b.selectSeries(ctx, req, func(in promwire.Series) error {
			// Charge the samples received, including duplicates across backends.
			if len(in.Samples) > sampleLimit-count {
				return promql.ErrTooManySamples("query execution")
			}
			count += len(in.Samples)
			if len(in.Samples) == 0 {
				return nil
			}
			ls, err := selectLabels(in.Labels)
			if err != nil {
				return err
			}
			if b := q.splitBudget; b != nil {
				if !b.use(len(in.Samples)) || in.Samples[0].Timestamp < req.Start || in.Samples[len(in.Samples)-1].Timestamp > req.End {
					return errUnsafeRangeSplit
				}
				// Rate drops metadata labels. Disjoint parts must not hide
				// distinct input series that have the same output labels.
				if b.rateMetric != "" && (ls.Get(labels.MetricName) != b.rateMetric ||
					ls.Has(model.MetricTypeLabel) || ls.Has(model.MetricUnitLabel)) {
					return errUnsafeRangeSplit
				}
			}
			key := string(ls.Bytes(nil))
			if i, ok := positions[key]; ok {
				all[i].samples = mergeSamples(all[i].samples, in.Samples)
			} else {
				if limit := q.limits.MaxFetchedSeries; limit > 0 && len(all) >= limit {
					return fetchedSeriesLimitError(limit)
				}
				positions[key] = len(all)
				all = append(all, &series{labels: ls, samples: in.Samples})
			}
			return nil
		})
		if err != nil {
			var tooMany promql.ErrTooManySamples
			var status *selectHTTPError
			var fetched fetchedSeriesLimitError
			switch {
			case errors.As(err, &fetched):
				return storage.ErrSeriesSet(fetched)
			case errors.As(err, &status) && status.code == http.StatusGatewayTimeout &&
				status.message == backendQueryTimeout:
				return storage.ErrSeriesSet(status)
			case errors.As(err, &status) && (status.code == http.StatusBadRequest || status.code == http.StatusUnprocessableEntity):
				if limit := backendSeriesLimit(status.message); limit > 0 {
					return storage.ErrSeriesSet(fetchedSeriesLimitError(limit))
				}
				return storage.ErrSeriesSet(promql.ErrStorage{Err: err})
			case errors.Is(err, errUnsafeRangeSplit), errors.Is(err, context.DeadlineExceeded), errors.Is(err, context.Canceled), errors.As(err, &tooMany):
				return storage.ErrSeriesSet(err)
			default:
				return storage.ErrSeriesSet(promql.ErrStorage{Err: err})
			}
		}
	}
	// Individual shards are ordered, but their concatenation need not be.
	slices.SortFunc(all, func(a, b *series) int { return labels.Compare(a.labels, b.labels) })
	return &seriesSet{series: all}
}

func wireMatchers(matchers []*labels.Matcher) []promwire.Matcher {
	var out []promwire.Matcher
	for _, m := range matchers {
		out = append(out, promwire.Matcher{Name: m.Name, Value: m.Value, Type: m.Type.String()})
	}
	return out
}

func selectLabels(in []promwire.Label) (labels.Labels, error) {
	builder := labels.NewScratchBuilder(len(in))
	for _, l := range in {
		builder.Add(l.Name, l.Value)
	}
	builder.Sort()
	ls := builder.Labels()
	if _, duplicate := ls.HasDuplicateLabelNames(); duplicate {
		return labels.EmptyLabels(), errors.New("select backend returned duplicate label names")
	}
	return ls, nil
}

// Configured backend order resolves samples with the same labels and timestamp.
// A sample unique to one backend is retained, including stale NaN markers.
func mergeSamples(a, b []promwire.Sample) []promwire.Sample {
	out := make([]promwire.Sample, 0, len(a)+len(b))
	for len(a) > 0 && len(b) > 0 {
		switch {
		case a[0].Timestamp < b[0].Timestamp:
			out, a = append(out, a[0]), a[1:]
		case a[0].Timestamp > b[0].Timestamp:
			out, b = append(out, b[0]), b[1:]
		default:
			out, a, b = append(out, a[0]), a[1:], b[1:]
		}
	}
	return append(append(out, a...), b...)
}

var errLabelQuery = errors.New("label queries are unavailable on the instant query backend")

func (*querier) LabelNames(context.Context, *storage.LabelHints, ...*labels.Matcher) ([]string, annotations.Annotations, error) {
	return nil, nil, errLabelQuery
}

func (*querier) LabelValues(context.Context, string, *storage.LabelHints, ...*labels.Matcher) ([]string, annotations.Annotations, error) {
	return nil, nil, errLabelQuery
}

func (*querier) Close() error { return nil }

type seriesSet struct {
	series []*series
	i      int
}

func (s *seriesSet) Next() bool {
	if s.i == len(s.series) {
		return false
	}
	s.i++
	return true
}

func (s *seriesSet) At() storage.Series              { return s.series[s.i-1] }
func (*seriesSet) Err() error                        { return nil }
func (*seriesSet) Warnings() annotations.Annotations { return nil }

type series struct {
	labels  labels.Labels
	samples []promwire.Sample
}

func (s *series) Labels() labels.Labels { return s.labels }

func (s *series) Iterator(reuse chunkenc.Iterator) chunkenc.Iterator {
	samples := floatSamples(s.samples)
	if it, ok := reuse.(interface{ Reset(storage.Samples) }); ok {
		it.Reset(samples)
		return reuse
	}
	return storage.NewListSeriesIterator(samples)
}

type floatSamples []promwire.Sample

func (s floatSamples) Len() int                { return len(s) }
func (s floatSamples) Get(i int) chunks.Sample { return (*floatSample)(&s[i]) }

type floatSample promwire.Sample

func (p *floatSample) T() int64                    { return p.Timestamp }
func (*floatSample) ST() int64                     { return 0 }
func (p *floatSample) F() float64                  { return p.Value }
func (*floatSample) H() *histogram.Histogram       { return nil }
func (*floatSample) FH() *histogram.FloatHistogram { return nil }
func (*floatSample) Type() chunkenc.ValueType      { return chunkenc.ValFloat }

func (p *floatSample) Copy() chunks.Sample {
	cloned := *p
	return &cloned
}
