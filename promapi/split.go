package promapi

import (
	"context"
	"errors"
	"sort"
	"time"

	"github.com/prometheus/prometheus/model/labels"
	"github.com/prometheus/prometheus/promql"
	"github.com/prometheus/prometheus/promql/parser"
)

type rangeSplit struct{ start, end int64 }

// Bound the number of backend round trips for unusually small configured intervals.
const maxRangeSplits = 128

// splitQueryByInterval cuts at epoch-aligned boundaries, keeping each
// evaluation timestamp on the original query's grid. The last partition
// retains the requested end, including any tail shorter than one step.
func splitQueryByInterval(start, end, step, width int64) []rangeSplit {
	var splits []rangeSplit
	for len(splits) < maxRangeSplits {
		untilBoundary := width - start%width
		if untilBoundary > width {
			untilBoundary -= width // Floor-based intervals also before the epoch.
		}
		last := start + (untilBoundary-1)/step*step
		if end-last < step {
			return append(splits, rangeSplit{start, end})
		}
		splits = append(splits, rangeSplit{start, last})
		start = last + step
	}
	return nil
}

// splitSelector admits only a bare selector and rate over a range selector
// for a single metric. These expressions have no dependency on the overall
// evaluation range. In particular, @ modifiers and subqueries run whole.
func splitSelector(stmt *parser.EvalStmt) (metric string, ok bool) {
	var selector *parser.VectorSelector
	window := stmt.LookbackDelta
	switch expr := stmt.Expr.(type) {
	case *parser.VectorSelector:
		selector = expr
	case *parser.Call:
		if expr.Func.Name != "rate" {
			return "", false
		}
		matrix, ok := expr.Args[0].(*parser.MatrixSelector)
		if !ok || matrix.RangeExpr != nil {
			return "", false
		}
		selector = matrix.VectorSelector.(*parser.VectorSelector)
		window = matrix.Range
		for _, matcher := range selector.LabelMatchers {
			if matcher.Name == labels.MetricName && matcher.Type == labels.MatchEqual {
				metric = matcher.Value
				break
			}
		}
		if metric == "" {
			return "", false
		}
	default:
		return "", false
	}
	// With wider steps, adjacent select windows may leave gaps in the
	// whole-query read, which could change backend errors or sample limits.
	return metric, selector.Timestamp == nil && selector.OriginalOffsetExpr == nil &&
		!selector.Anchored && !selector.Smoothed && stmt.Interval <= window
}

var errUnsafeRangeSplit = errors.New("range partition requires whole-query evaluation")

type rangeSplitBudget struct {
	remaining  int
	rateMetric string
}

func (b *rangeSplitBudget) use(samples int) bool {
	b.remaining -= samples
	return b.remaining >= 0
}

// splitRange returns nil when the original query must be evaluated whole.
func (a *API) splitRange(ctx context.Context, q queryable, opts promql.QueryOpts, expression string, stmt *parser.EvalStmt, frontend, cache bool) *promql.Result {
	if a.splitInterval == 0 || stmt.Start.Nanosecond()%int(time.Millisecond) != 0 || stmt.End.Nanosecond()%int(time.Millisecond) != 0 {
		return nil
	}
	metric, safe := splitSelector(stmt)
	if !safe {
		return nil
	}
	splits := splitQueryByInterval(stmt.Start.UnixMilli(), stmt.End.UnixMilli(), stmt.Interval.Milliseconds(), a.splitInterval.Milliseconds())
	if len(splits) < 2 {
		return nil
	}
	// The sum of raw inputs (including repeated lookback samples) and
	// output points bounds both whole-query limits for the admitted shapes.
	q.splitBudget = &rangeSplitBudget{remaining: a.limits.MaxSamples, rateMetric: metric}
	byMetric := make(map[string]promql.Series)
	for _, part := range splits {
		query, err := a.engine.NewRangeQuery(ctx, q, opts, expression, time.UnixMilli(part.start), time.UnixMilli(part.end), stmt.Interval)
		if err != nil {
			return nil
		}
		result := a.evalRangeExtent(ctx, q, query, expression, cache, frontend)
		if result.Err != nil || len(result.Warnings) != 0 {
			query.Close()
			if result.Err == nil || errors.Is(result.Err, errUnsafeRangeSplit) {
				return nil // Preserve whole-query annotation order and limits.
			}
			return result
		}
		if frontend {
			if size := queryResponseSize(result.Value, nil, nil); size >= maxResponseSize {
				query.Close()
				return &promql.Result{Err: &responseSizeError{size}}
			}
		}
		matrix := result.Value.(promql.Matrix)
		if !q.splitBudget.use(matrix.TotalSamples()) {
			query.Close()
			return nil
		}
		spliceRange(byMetric, matrix)
		query.Close()
	}
	out := make(promql.Matrix, 0, len(byMetric))
	for _, series := range byMetric {
		out = append(out, series)
	}
	sort.Sort(out) // Use the stock engine's label ordering before applying limit.
	return &promql.Result{Value: out}
}

// spliceRange copies each part before the engine returns its point slices to
// the pool. If a timestamp is already present, the earlier part owns it.
func spliceRange(byMetric map[string]promql.Series, part promql.Matrix) {
	var keyBuffer []byte
	for _, series := range part {
		keyBuffer = series.Metric.Bytes(keyBuffer)
		key := string(keyBuffer)
		merged, found := byMetric[key]
		if !found {
			merged.Metric, merged.DropName = series.Metric, series.DropName
		}
		points := series.Floats
		if n := len(merged.Floats); n > 0 {
			last := merged.Floats[n-1].T
			for len(points) > 0 && points[0].T <= last {
				points = points[1:]
			}
		}
		merged.Floats = append(merged.Floats, points...)
		byMetric[key] = merged
	}
}
