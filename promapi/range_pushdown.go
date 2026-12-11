package promapi

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"encoding/binary"
	"errors"
	"io"
	"math"
	"net/http"
	"slices"
	"time"

	"github.com/go-graphite/carbonapi/promapi/internal/promwire"
	"github.com/prometheus/prometheus/model/labels"
	"github.com/prometheus/prometheus/promql/parser"
	"github.com/prometheus/prometheus/storage"
	"github.com/prometheus/prometheus/tsdb/chunkenc"
	"github.com/prometheus/prometheus/util/annotations"
)

const selectRangeMode = "3"
const maxPushedRangeSteps = 11001

func rangeCapability(op promwire.AggregateOp) selectCapabilities {
	if op != promwire.AggregateNone {
		return selectRangeGroups
	}
	return selectRangePushdown
}

func rangeDemandFunction(name string) bool {
	switch name {
	case "rate", "increase", "irate", "delta", "idelta", "resets", "changes",
		"avg_over_time", "sum_over_time", "count_over_time", "min_over_time", "max_over_time",
		"first_over_time", "last_over_time", "present_over_time", "stddev_over_time", "stdvar_over_time",
		"mad_over_time", "ts_of_first_over_time", "ts_of_last_over_time", "ts_of_min_over_time", "ts_of_max_over_time":
		return true
	}
	return false
}

// Only grouped ranges and range operands of a vector join offer evaluation.
// Keep the existing join-key demand and the read order of deferred set operators.
func (q *querier) prepareRangeDemand(call *parser.Call, path []parser.Node, grid promwire.SelectAggregate, caps selectCapabilities) {
	if !rangeDemandFunction(call.Func.Name) {
		return
	}
	if len(call.Args) != 1 || len(path) == 0 {
		return
	}
	matrix, ok := call.Args[0].(*parser.MatrixSelector)
	if !ok || matrix.Range%time.Millisecond != 0 {
		return
	}
	selector, ok := matrix.VectorSelector.(*parser.VectorSelector)
	if !ok || q.demands[selector] != nil || selector.Anchored || selector.Smoothed || selector.SkipHistogramBuckets ||
		selector.OriginalOffsetExpr != nil || selector.OriginalOffset%time.Millisecond != 0 {
		return
	}

	joined := false
	for _, node := range path {
		if bin, ok := node.(*parser.BinaryExpr); ok {
			if bin.Op.IsSetOperator() {
				return
			}
			joined = joined || bin.VectorMatching != nil
		}
	}
	var spec promwire.SelectAggregate
	if agg, ok := path[len(path)-1].(*parser.AggregateExpr); ok && agg.Expr == call && agg.Param == nil &&
		(agg.Without || !slices.Contains(agg.Grouping, labels.MetricName)) {
		if op := aggregateOperator(agg.Op); op != promwire.AggregateNone {
			spec = grid
			spec.Op, spec.Grouping, spec.Without = op, slices.Clone(agg.Grouping), agg.Without
		}
	}
	if (spec.Op != promwire.AggregateNone || joined) && caps&rangeCapability(spec.Op) != 0 {
		q.addDemand(selector, &selectDemand{aggregate: spec, rangeFunc: call.Func.Name})
	}
}

func (d *selectDemand) rangeRequest(req promwire.SelectRequest, hints *storage.SelectHints) (promwire.SelectRequest, bool) {
	if hints == nil || req.AcceptXOR || hints.Func != d.rangeFunc || hints.Range <= 0 {
		return req, false
	}
	start, end, step, _, proven := hints.SampleWindows()
	if !proven || end < start || start < req.Start || end > req.End || step < 0 ||
		(step == 0 && start != end) || start < math.MinInt64+hints.Range {
		return req, false
	}
	span := uint64(end) - uint64(start)
	if span > math.MaxInt64 || step > 0 && (span%uint64(step) != 0 || span/uint64(step) >= maxPushedRangeSteps) {
		return req, false
	}
	req.Range = promwire.SelectRange{Function: d.rangeFunc, Start: start, End: end, Step: step, Width: hints.Range}
	req.Aggregate = d.aggregate
	req.Aggregate.Start, req.Aggregate.End, req.Aggregate.Step = start, end, step
	return req, true
}

type pushedRangeSet struct {
	seriesSet
	rows          []storage.Series
	grouped       bool
	source        selectInputCounts
	rateInfoNames []string
}

func (s *pushedRangeSet) RangePushdown() (planned, grouped, pushed bool, sourceSeries int) {
	return true, s.grouped, true, s.source.series
}

func (s *pushedRangeSet) RangeRateInfoNames() []string { return s.rateInfoNames }

func (s *pushedRangeSet) Next() bool {
	if s.i == len(s.rows) {
		return false
	}
	s.i++
	return true
}
func (s *pushedRangeSet) At() storage.Series { return s.rows[s.i-1] }

func (s *pushedRangeSet) ExpandSeriesSet(ctx context.Context) ([]storage.Series, annotations.Annotations, error) {
	return s.rows, nil, ctx.Err()
}

type rangeResultSeries struct {
	series
	order        []uint32
	points       int
	rangeSamples storage.Samples
}

func (s *rangeResultSeries) Iterator(reuse chunkenc.Iterator) chunkenc.Iterator {
	if s.rangeSamples != nil {
		if it, ok := reuse.(interface{ Reset(storage.Samples) }); ok {
			it.Reset(s.rangeSamples)
			return reuse
		}
		return storage.NewListSeriesIterator(s.rangeSamples)
	}
	return s.series.Iterator(reuse)
}

func (s *rangeResultSeries) RangeGroupOrder() ([]uint32, int) { return s.order, s.points }

// RangeGroupConstantGrid recognizes the regular, constant subset of XOR.
// The first delta is byte-aligned. Each subsequent pair of control bits
// is zero when neither the delta nor the value changes.
func (s *rangeResultSeries) RangeGroupConstantGrid() (start, step int64, value float64, ok bool) {
	if s.points < 2 || len(s.xorChunks) == 0 {
		return 0, 0, 0, false
	}
	chunk, rest, err := promwire.XORChunk(s.xorChunks)
	if err != nil || len(rest) != 0 || int(binary.BigEndian.Uint16(chunk)) != s.points {
		return 0, 0, 0, false
	}
	start, n := binary.Varint(chunk[2:])
	if n <= 0 || n+10 >= len(chunk) {
		return 0, 0, 0, false
	}
	value = math.Float64frombits(binary.BigEndian.Uint64(chunk[2+n:]))
	tail := chunk[10+n:]
	delta, n := binary.Uvarint(tail)
	if n <= 0 || delta == 0 || delta > math.MaxInt64 ||
		delta > (uint64(math.MaxInt64)-uint64(start))/uint64(s.points-1) {
		return 0, 0, 0, false
	}
	tail = tail[n:]
	if len(tail) != (2*(s.points-2)+1+7)/8 || bytes.Count(tail, []byte{0}) != len(tail) {
		return 0, 0, 0, false
	}
	return start, int64(delta), value, true
}

var errInvalidRangeResult = errors.New("invalid Select range result")

// A nil set and nil error means the ordinary response was consumed by visit.
func (b backend) selectRange(ctx context.Context, req promwire.SelectRequest, required selectCapabilities, key *[ed25519.PublicKeySize]byte, seriesLimit, sampleLimit int, visit func(promwire.Series) error) (*pushedRangeSet, error) {
	set := &pushedRangeSet{grouped: req.Aggregate.Op != promwire.AggregateNone}
	var declined bool
	var info *signedRangeRateInfo
	var rangeHeader http.Header
	var advertised selectCapabilities
	const ordinaryCapabilities = selectAlignedBounds | selectSourceSeries
	inspect := func(header http.Header) error {
		switch header.Get(selectAggregateHeader) {
		case "":
			declined = true
			advertised = advertisedSelectCapabilities(header)
			// A backend still advertising this range mode promises an
			// ordinary fetch on decline. It can omit the source-series
			// echo even when it returns the requested source rows.
			if advertised&rangeCapability(req.Aggregate.Op) != 0 {
				advertised |= required & selectSourceSeries
			}
			// A decline can reuse the ordinary fetch only if the backend
			// also honored the ordinary request's negotiated options.
			if advertised&required != required {
				b.learnSelectCapabilities(advertised, ordinaryCapabilities)
				return errSelectCapabilityDeclined
			}
			return nil
		case selectRangeMode:
		default:
			return errInvalidRangeResult
		}
		rangeHeader = header
		return nil
	}
	decodeLabels := selectLabelDecoder{builder: labels.NewScratchBuilder(16)}
	seen := make(map[string]struct{})
	var it chunkenc.Iterator
	read := func(body io.Reader) error {
		if declined {
			return selectDecoder(req, visit)(body)
		}
		var counts selectInputCounts
		local, typed := body.(SelectRangeRows)
		if typed {
			metadata := local.SelectRangeMetadata()
			series, samples := int(metadata.SourceSeries), int(metadata.SourceSamples)
			if series < 0 || samples < series || int64(series) != metadata.SourceSeries || int64(samples) != metadata.SourceSamples {
				return errInvalidRangeResult
			}
			counts = selectInputCounts{series: series, samples: samples, proven: true, changed: true}
			set.rateInfoNames = metadata.RateInfoNames
		} else {
			var ok bool
			counts, ok = parseSelectInputCounts(rangeHeader.Get(selectAggregateCountsHeader))
			if !ok {
				return errInvalidRangeResult
			}
		}
		if err := counts.check(seriesLimit, sampleLimit); err != nil {
			return err
		}
		set.source = counts
		if !typed && req.Range.RateInfo {
			var err error
			info, err = readSignedRangeRateInfo(rangeHeader, req, counts.series, counts.samples)
			if err != nil {
				return err
			}
		}
		readRow := func(row promwire.Series) error {
			ls, err := selectRowLabels(row, decodeLabels.decode)
			if err != nil {
				return err
			}
			key := ls.MapKey()
			if _, duplicate := seen[key]; duplicate || len(set.rows) >= set.source.series {
				return errInvalidRangeResult
			}
			count := len(row.Samples) + row.ChunkSamples
			if row.RangeSamples != nil {
				if !typed || count != 0 || len(row.XORChunks) != 0 {
					return errInvalidRangeResult
				}
				count = row.RangeSamples.Len()
			}
			if !validRangeOrder(row.RangeOrder, set.grouped, count, set.source.series) {
				return errInvalidRangeResult
			}
			s := &rangeResultSeries{
				series: series{labels: ls, samples: row.Samples, xorChunks: row.XORChunks},
				order:  row.RangeOrder, points: count, rangeSamples: row.RangeSamples,
			}
			it, err = s.validateGrid(req.Range, it)
			if err != nil {
				return err
			}
			if info != nil {
				it, err = info.addRow(ctx, s, it)
				if err != nil {
					return err
				}
			}
			seen[key] = struct{}{}
			set.rows = append(set.rows, s)
			return nil
		}
		if typed {
			if err := local.ReadSelectRows(readRow); err != nil {
				return err
			}
			if !set.grouped && len(set.rows) != counts.series {
				return errInvalidRangeResult
			}
			return nil
		}
		return promwire.ReadRangeSelectResponse(body, readRow)
	}
	if err := b.readSelectWithCapabilities(ctx, selectPath, req, read, 0, 0, inspect); err != nil {
		return nil, err
	}
	if declined {
		b.learnSelectCapabilities(advertised, ordinaryCapabilities)
		return nil, nil
	}
	if info != nil {
		if key == nil || !ed25519.Verify(key[:], info.hash.Sum(nil), info.signature) ||
			!set.grouped && len(set.rows) != set.source.series {
			return nil, errInvalidRangeRateInfo
		}
		set.rateInfoNames = info.names
	}
	if !set.grouped {
		slices.SortFunc(set.rows, func(a, b storage.Series) int { return labels.Compare(a.Labels(), b.Labels()) })
	}
	return set, nil
}

func validRangeOrder(order []uint32, grouped bool, points, sourceSeries int) bool {
	if !grouped {
		return len(order) == 0
	}
	if len(order)%2 != 0 {
		return false
	}
	for i := 0; i < len(order); i += 2 {
		if uint64(order[i]) > uint64(sourceSeries) || uint64(order[i+1]) > uint64(points) {
			return false
		}
		points -= int(order[i+1])
	}
	return points == 0
}

func (s *rangeResultSeries) validateGrid(grid promwire.SelectRange, it chunkenc.Iterator) (chunkenc.Iterator, error) {
	onGrid := func(t int64) bool {
		return t >= grid.Start && t <= grid.End && (grid.Step == 0 || (t-grid.Start)%grid.Step == 0)
	}
	if s.points < 0 || s.points > maxPushedRangeSteps {
		return it, errInvalidRangeResult
	}
	if start, step, _, ok := s.RangeGroupConstantGrid(); ok && grid.Step == step {
		if !onGrid(start) || uint64(s.points-1) > (uint64(grid.End)-uint64(start))/uint64(step) {
			return it, errInvalidRangeResult
		}
		return it, nil
	}
	if s.rangeSamples != nil {
		for i := 0; i < s.points; i++ {
			sample := s.rangeSamples.Get(i)
			if sample.Type() != chunkenc.ValFloat || !onGrid(sample.T()) {
				return it, errInvalidRangeResult
			}
		}
		return it, nil
	}
	if len(s.xorChunks) == 0 {
		for _, sample := range s.samples {
			if sample.Histogram != nil || !onGrid(sample.Timestamp) {
				return it, errInvalidRangeResult
			}
		}
		return it, nil
	}
	it = s.Iterator(it)
	var previous int64
	count := 0
	for typ := it.Next(); typ != chunkenc.ValNone; typ = it.Next() {
		t := it.AtT()
		if typ != chunkenc.ValFloat || !onGrid(t) || count > 0 && t <= previous {
			return it, errInvalidRangeResult
		}
		previous = t
		count++
	}
	if it.Err() != nil || count != s.points {
		return it, errInvalidRangeResult
	}
	return it, nil
}
