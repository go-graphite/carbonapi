package promapi

import (
	"context"
	"fmt"
	"math"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/go-graphite/carbonapi/promapi/internal/promwire"
	"github.com/prometheus/prometheus/model/labels"
	"github.com/prometheus/prometheus/promql/parser"
	"github.com/prometheus/prometheus/storage"
)

const (
	selectAggregateHeader       = "X-Prom-Select-Aggregate"
	selectAggregateCountsHeader = "X-Prom-Select-Aggregate-Counts"
	selectJoinPeerHeader        = "X-Prom-Join-Peer"
)

type selectDemand struct {
	aggregate promwire.SelectAggregate
	join      *joinKeyDemand
	peer      bool
	rangeFunc string
}

// PrepareSelectDemand is called by the strict engine before selector loading.
// Keep limit-sensitive queries on the ordinary path. Source counts alone
// cannot reproduce the evaluator's intermediate sample and memory peaks.
func (q *querier) PrepareSelectDemand(stmt *parser.EvalStmt, sampleLimit int) {
	if q.remoteRead || q.splitBudget != nil || len(q.backends) != 1 ||
		q.limits.MaxFetchedSeries != 0 || q.limits.MaxFetchedChunkBytes != 0 || sampleLimit != math.MaxInt {
		return
	}
	grid := promwire.SelectAggregate{
		Start: stmt.Start.UnixMilli(), End: stmt.End.UnixMilli(),
		Step: stmt.Interval.Milliseconds(), Lookback: stmt.LookbackDelta.Milliseconds(), MQEOrder: true,
	}
	if stmt.Start.UnixNano()/int64(time.Millisecond) != grid.Start ||
		stmt.End.UnixNano()/int64(time.Millisecond) != grid.End ||
		grid.Lookback <= 0 || grid.End < grid.Start || grid.Step == 0 && grid.Start != grid.End {
		return
	}
	q.demands = planJoinKeys(unwrapDemandParens(stmt.Expr), grid.Start, grid.End, grid.Step, sampleLimit)
	rangeCaps := q.backends[0].selectCapabilities() & selectRangeCapabilities
	parser.Inspect(stmt.Expr, func(n parser.Node, path []parser.Node) error {
		if call, ok := n.(*parser.Call); rangeCaps != 0 && ok {
			q.prepareRangeDemand(call, path, grid, rangeCaps)
		}
		agg, ok := n.(*parser.AggregateExpr)
		if !ok || agg.Param != nil {
			return nil
		}
		selector, ok := agg.Expr.(*parser.VectorSelector)
		if !ok || q.demands[selector] != nil || !demandSelector(selector) ||
			!agg.Without && slices.Contains(agg.Grouping, labels.MetricName) {
			return nil
		}
		op := aggregateOperator(agg.Op)
		if op == promwire.AggregateNone {
			return nil
		}
		for _, node := range path {
			switch parent := node.(type) {
			case *parser.SubqueryExpr, *parser.StepInvariantExpr:
				return nil
			case *parser.BinaryExpr:
				// Strict set operators can defer selectors. Keep those
				// reads under their ordinary evaluation and error order.
				if parent.Op.IsSetOperator() {
					return nil
				}
			}
		}
		spec := grid
		spec.Op, spec.Grouping, spec.Without = op, slices.Clone(agg.Grouping), agg.Without
		q.addDemand(selector, &selectDemand{aggregate: spec})
		return nil
	})
}

func (q *querier) addDemand(selector *parser.VectorSelector, demand *selectDemand) {
	if q.demands == nil {
		q.demands = make(map[*parser.VectorSelector]*selectDemand)
	}
	q.demands[selector] = demand
}

func aggregateOperator(op parser.ItemType) promwire.AggregateOp {
	switch op {
	case parser.SUM:
		return promwire.AggregateSum
	case parser.COUNT:
		return promwire.AggregateCount
	case parser.MIN:
		return promwire.AggregateMin
	case parser.MAX:
		return promwire.AggregateMax
	}
	return promwire.AggregateNone
}

func demandSelector(sel *parser.VectorSelector) bool {
	return sel.Timestamp == nil && sel.StartOrEnd == 0 && sel.OriginalOffset == 0 &&
		sel.OriginalOffsetExpr == nil && !sel.Anchored && !sel.Smoothed && !sel.SkipHistogramBuckets
}

func unwrapDemandParens(expr parser.Expr) parser.Expr {
	for {
		p, ok := expr.(*parser.ParenExpr)
		if !ok {
			return expr
		}
		expr = p.Expr
	}
}

func (d *selectDemand) request(req promwire.SelectRequest) (promwire.SelectRequest, bool) {
	if d == nil || req.AcceptXOR || req.LabelsOnly {
		return req, false
	}
	switch {
	case d.aggregate.Op != promwire.AggregateNone:
		req.Aggregate = d.aggregate
	case d.peer:
		req.KeepSourceSeries = true
		req.JoinPeer = true
	case len(d.join.keys) != 0:
		req.KeepSourceSeries = true
		req.JoinLabels, req.JoinKeys, req.JoinSeriesLimit = d.join.names, d.join.keys, d.join.seriesLimit
	default:
		return req, false
	}
	return req, true
}

type pushedAggregateSet struct{ storage.SeriesSet }

func (pushedAggregateSet) AggregatePushedDown() bool { return true }

// A successful reply without an aggregate echo carries ordinary samples.
// Treat invalid acknowledged replies as failed offers and retry the original
// Select without carrying any partial decode state into it.
func (b backend) selectPlanned(ctx context.Context, req promwire.SelectRequest, alignedStart int64, sampleLimit int, pushed *bool, visit func(promwire.Series, bool) error) (bool, error) {
	var peer, sourceSeries bool
	req, required := b.applySelectCapabilities(req, alignedStart)
	inspect := func(header http.Header) error {
		sourceSeries = required&selectSourceSeries != 0
		peer = req.JoinPeer && header.Get(selectJoinPeerHeader) == "1"
		*pushed = req.Aggregate.Op != promwire.AggregateNone && header.Get(selectAggregateHeader) == "1"
		if !*pushed {
			return nil
		}
		fields := strings.Fields(header.Get(selectAggregateCountsHeader))
		if len(fields) == 2 {
			series, seriesErr := strconv.Atoi(fields[0])
			samples, samplesErr := strconv.Atoi(fields[1])
			if seriesErr == nil && samplesErr == nil && series >= 0 && samples >= 0 && samples <= sampleLimit {
				return nil
			}
		}
		return fmt.Errorf("invalid Select aggregate source counts")
	}
	decode := selectDecoder(req, func(row promwire.Series) error { return visit(row, sourceSeries) })
	err := b.readSelectWithCapabilities(ctx, selectPath, req, decode, selectAllCapabilities, required, inspect)
	return peer, err
}
