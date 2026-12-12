package promapi

import (
	"context"
	"errors"
	"fmt"
	"math"
	"net/http"
	"slices"
	"time"

	"github.com/go-graphite/carbonapi/promapi/internal/promwire"
	"github.com/prometheus/common/model"
	"github.com/prometheus/prometheus/model/histogram"
	"github.com/prometheus/prometheus/model/labels"
	"github.com/prometheus/prometheus/promql"
	"github.com/prometheus/prometheus/promql/parser"
	"github.com/prometheus/prometheus/storage"
	"github.com/prometheus/prometheus/tsdb/chunkenc"
	"github.com/prometheus/prometheus/tsdb/chunks"
	"github.com/prometheus/prometheus/util/annotations"
)

type queryable struct {
	tenant          string
	backends        []backend
	splitBudget     *rangeSplitBudget
	limits          QueryLimits
	remoteRead      bool
	readXOR         bool
	readSamplesLeft *int
}

func (q queryable) Querier(mint, maxt int64) (storage.Querier, error) {
	return &querier{queryable: q, mint: mint, maxt: maxt}, nil
}

type querier struct {
	queryable
	mint, maxt   int64
	demands      map[*parser.VectorSelector]*selectDemand
	demandBudget *selectDemandBudget
}

func (q *querier) Select(ctx context.Context, _ bool, hints *storage.SelectHints, matchers ...*labels.Matcher) storage.SeriesSet {
	return q.selectSeries(ctx, hints, matchers, nil, nil, nil)
}

// SelectParsed is called by the strict evaluator with the original matcher
// slice. Keep its order and repeated matchers when constructing the request.
func (q *querier) SelectParsed(ctx context.Context, hints *storage.SelectHints, alignedStart int64, selector *parser.VectorSelector) storage.SeriesSet {
	return q.selectParsedDemand(ctx, hints, &alignedStart, selector)
}

// SelectDemandParsed keeps the ordinary bounds and metadata choices of the
// parallel engine. Only the optional operation differs.
func (q *querier) SelectDemandParsed(ctx context.Context, hints *storage.SelectHints, selector *parser.VectorSelector) storage.SeriesSet {
	return q.selectParsedDemand(ctx, hints, nil, selector)
}

func (q *querier) selectParsedDemand(ctx context.Context, hints *storage.SelectHints, alignedStart *int64, selector *parser.VectorSelector) storage.SeriesSet {
	demand := q.demands[selector]
	if q.demandBudget == nil {
		return q.selectSeries(ctx, hints, selector.LabelMatchers, alignedStart, demand, nil)
	}
	var counts selectInputCounts
	set := q.selectSeries(ctx, hints, selector.LabelMatchers, alignedStart, demand, &counts)
	read := selectDemandRead{selector: selector, counts: counts}
	if counts.changed {
		read.raw = func() storage.SeriesSet {
			return q.selectSeries(ctx, hints, selector.LabelMatchers, alignedStart, nil, nil)
		}
	}
	q.demandBudget.reads = append(q.demandBudget.reads, read)
	return set
}

func (q *querier) selectSeries(ctx context.Context, hints *storage.SelectHints, matchers []*labels.Matcher, alignedStart *int64, demand *selectDemand, proof *selectInputCounts) storage.SeriesSet {
	req := promwire.SelectRequest{Tenant: q.tenant, Start: q.mint, End: q.maxt,
		KeepSourceSeries: q.remoteRead, AcceptXOR: q.readXOR && len(q.backends) == 1}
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
	var chunkBytesLeft int64
	if !q.remoteRead {
		req.MaxChunkBytes = q.limits.MaxFetchedChunkBytes
		chunkBytesLeft = req.MaxChunkBytes
	}
	positions := make(map[string]int)
	var all []*series
	var count int
	sampleLimit := 0
	if q.readSamplesLeft != nil {
		sampleLimit = *q.readSamplesLeft
	}
	decodeLabels := selectLabels
	if alignedStart != nil {
		decoder := selectLabelDecoder{builder: labels.NewScratchBuilder(16)}
		decodeLabels = decoder.decode
	}
	var pushed, joinPeer bool
	var original selectInputCounts
	demandSampleLimit := math.MaxInt
	if q.demandBudget != nil {
		demandSampleLimit = int(q.demandBudget.limit)
	}
	for _, b := range q.backends {
		visit := func(in promwire.Series, sourceSeries bool) error {
			// Remote read has its own sample budget. Query evaluation accounts
			// for samples in the selected engine, after the storage fetch.
			n := len(in.Samples) + in.ChunkSamples
			if q.readSamplesLeft != nil && n > sampleLimit-count {
				return promql.ErrTooManySamples("query execution")
			}
			count += n
			if n == 0 && !pushed && !q.remoteRead && !sourceSeries {
				return nil
			}
			ls, err := selectRowLabels(in, decodeLabels)
			if err != nil {
				return err
			}
			if b := q.splitBudget; b != nil && n != 0 {
				for _, sample := range in.Samples {
					if sample.Histogram != nil {
						return errUnsafeRangeSplit
					}
				}
				if !b.use(n) || in.Samples[0].Timestamp < req.Start || in.Samples[len(in.Samples)-1].Timestamp > req.End {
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
				if len(all[i].xorChunks) != 0 || len(in.XORChunks) != 0 {
					return errors.New("duplicate series in select chunk stream")
				}
				all[i].samples = mergeSamples(all[i].samples, in.Samples)
			} else {
				if limit := q.limits.MaxFetchedSeries; limit > 0 && len(all) >= limit {
					return fetchedSeriesLimitError(limit)
				}
				positions[key] = len(all)
				all = append(all, &series{labels: ls, samples: in.Samples, xorChunks: in.XORChunks})
			}
			return nil
		}
		var declinedRange selectCapabilities
		if req.MaxChunkBytes == 0 && demand != nil && demand.rangeFunc != "" {
			rangeDemand := demand
			demand = nil
			capability := rangeCapability(rangeDemand.aggregate.Op)
			if b.selectCapabilities()&capability != 0 {
				ordinary := req
				var required selectCapabilities
				if alignedStart != nil {
					ordinary, required = b.applySelectCapabilities(req, *alignedStart)
				}
				if offer, ok := rangeDemand.rangeRequest(ordinary, hints); ok {
					key := b.rangeRateInfoKey(offer.Range.Function, matchers)
					offer.Range.RateInfo = key != nil
					set, err := b.selectRange(ctx, offer, required, key, q.limits.MaxFetchedSeries, demandSampleLimit, func(row promwire.Series) error {
						return visit(row, required&selectSourceSeries != 0)
					})
					if err == nil {
						if set != nil {
							if proof != nil {
								*proof = set.source
							}
							return set
						}
						break
					}
					if ctx.Err() != nil {
						return storage.ErrSeriesSet(ctx.Err())
					}
					if errors.Is(err, errSelectDemandLimit) {
						return q.selectSeries(ctx, hints, matchers, alignedStart, nil, proof)
					}
					declinedRange = capability
					if errors.Is(err, errInvalidRangeRateInfo) {
						declinedRange = selectRangeRateInfo
					}
					if !errors.Is(err, errSelectCapabilityDeclined) {
						b.capabilities.And(^uint32(declinedRange))
					}
					// Discard any ordinary rows decoded before a bad frame.
					clear(positions)
					all, count = nil, 0
				}
			}
		}

		var err error
		offered, enhanced := demand.request(req)
		switch {
		case req.MaxChunkBytes > 0:
			req.KeepSourceSeries = alignedStart != nil
			err = b.selectWithChunkBytes(ctx, req, &chunkBytesLeft, func(row promwire.Series) error {
				return visit(row, req.KeepSourceSeries)
			})
		case enhanced:
			joinPeer, original, err = b.selectPlanned(ctx, offered, alignedStart, demandSampleLimit, q.limits.MaxFetchedSeries, proof != nil, &pushed, visit)
			if err != nil && ctx.Err() == nil {
				// Enhanced reads have private state. Retry from the original
				// bounds and matcher order before exposing any rows or error.
				return q.selectSeries(ctx, hints, matchers, alignedStart, nil, proof)
			}
		case alignedStart == nil:
			err = b.selectSeries(ctx, req, func(in promwire.Series) error { return visit(in, false) })
		default:
			err = b.selectWithDemand(ctx, req, *alignedStart, declinedRange, visit)
		}
		if err != nil {
			var tooMany promql.ErrTooManySamples
			var status *selectHTTPError
			var fetched fetchedSeriesLimitError
			var gateway storeGatewayLimitError
			var limit *queryLimitError
			var chunkBytes fetchedChunkBytesLimitError
			switch {
			case errors.As(err, &gateway):
				if fetched, ok := gateway.cause.(fetchedSeriesLimitError); q.remoteRead && ok {
					return storage.ErrSeriesSet(fetched)
				}
				return storage.ErrSeriesSet(gateway)
			case errors.As(err, &limit):
				return storage.ErrSeriesSet(limit)
			case errors.As(err, &chunkBytes):
				return storage.ErrSeriesSet(chunkBytes)
			case errors.As(err, &fetched):
				return storage.ErrSeriesSet(fetched)
			case errors.As(err, &status) && status.code == http.StatusGatewayTimeout &&
				status.message == backendQueryTimeout:
				return storage.ErrSeriesSet(status)
			case errors.Is(err, errUnsafeRangeSplit), errors.Is(err, context.DeadlineExceeded), errors.Is(err, context.Canceled), errors.As(err, &tooMany):
				return storage.ErrSeriesSet(err)
			default:
				return storage.ErrSeriesSet(promql.ErrStorage{Err: err})
			}
		}
	}
	if q.readSamplesLeft != nil {
		*q.readSamplesLeft -= count
	}
	if joinPeer {
		demand.join.recordPeer(all)
	}
	if proof != nil {
		switch {
		case pushed:
			*proof = original
		case original.changed:
			*proof = selectInputCounts{series: len(all), samples: original.samples, proven: original.samples >= count, changed: true}
		default:
			*proof = selectInputCounts{series: len(all), samples: count, proven: !slices.ContainsFunc(all, func(row *series) bool {
				return !row.FloatOnly()
			})}
		}
	}
	if pushed {
		return pushedAggregateSet{SeriesSet: &seriesSet{series: all}}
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
	labels    labels.Labels
	samples   []promwire.Sample
	xorChunks []byte
}

func (s *series) Labels() labels.Labels { return s.labels }

// Each evaluator owns its iterator over the immutable selected samples.
func (*series) ConcurrentIterators() bool { return true }

// FloatOnly reports whether the range evaluator can use a float accumulator.
// The chunk encoding accepted here carries floats only.
func (s *series) FloatOnly() bool {
	for _, sample := range s.samples {
		if sample.Histogram != nil {
			return false
		}
	}
	return true
}

// OrderedFloats permits a forward-only range cursor over decoded float samples.
// XOR chunks stay on the buffered path, which already handles chunk boundaries.
func (s *series) OrderedFloats() bool {
	if len(s.xorChunks) != 0 || len(s.samples) == 0 {
		return false
	}
	for i, sample := range s.samples {
		if sample.Histogram != nil || i > 0 && sample.Timestamp <= s.samples[i-1].Timestamp {
			return false
		}
	}
	return true
}

func (s *series) Iterator(reuse chunkenc.Iterator) chunkenc.Iterator {
	if len(s.xorChunks) != 0 {
		it, ok := reuse.(*xorIterator)
		if !ok {
			it = &xorIterator{}
		}
		it.reset(s.xorChunks)
		return it
	}
	samples := selectSamples(s.samples)
	if it, ok := reuse.(interface{ Reset(storage.Samples) }); ok {
		it.Reset(samples)
		return reuse
	}
	return storage.NewListSeriesIterator(samples)
}

type selectSamples []promwire.Sample

func (s selectSamples) Len() int                { return len(s) }
func (s selectSamples) Get(i int) chunks.Sample { return (*selectSample)(&s[i]) }

type selectSample promwire.Sample

func (p *selectSample) T() int64   { return p.Timestamp }
func (*selectSample) ST() int64    { return 0 }
func (p *selectSample) F() float64 { return p.Value }
func (p *selectSample) H() *histogram.Histogram {
	if p.Histogram == nil || p.Histogram.IsFloatHistogram() {
		return nil
	}
	h := p.Histogram.ToIntHistogram()
	h.PositiveBuckets = slices.Clone(h.PositiveBuckets)
	h.NegativeBuckets = slices.Clone(h.NegativeBuckets)
	return h
}

func (p *selectSample) FH() *histogram.FloatHistogram {
	if p.Histogram == nil {
		return nil
	}
	h := p.Histogram.ToFloatHistogram()
	if p.Histogram.IsFloatHistogram() {
		h.PositiveBuckets = slices.Clone(h.PositiveBuckets)
		h.NegativeBuckets = slices.Clone(h.NegativeBuckets)
	}
	return h
}

func (p *selectSample) Type() chunkenc.ValueType {
	if p.Histogram == nil {
		return chunkenc.ValFloat
	}
	if p.Histogram.IsFloatHistogram() {
		return chunkenc.ValFloatHistogram
	}
	return chunkenc.ValHistogram
}

func (p *selectSample) Copy() chunks.Sample {
	cloned := *p
	return &cloned
}
