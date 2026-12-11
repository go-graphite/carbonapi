package promapi

import (
	"context"
	"errors"
	"math"

	"github.com/prometheus/prometheus/promql"
	"github.com/prometheus/prometheus/promql/parser"
)

var errUncacheableExpression = errors.New("expression depends on evaluation boundaries")

func cacheableRangeExpression(expr parser.Expr) bool {
	ok := true
	parser.Inspect(expr, func(n parser.Node, _ []parser.Node) error {
		switch n := n.(type) {
		case *parser.VectorSelector:
			ok = n.Timestamp == nil && n.StartOrEnd == 0 && n.OriginalOffsetExpr == nil
		case *parser.MatrixSelector:
			ok = n.RangeExpr == nil
		case *parser.SubqueryExpr:
			ok = n.Timestamp == nil && n.StartOrEnd == 0 && n.RangeExpr == nil && n.StepExpr == nil && n.OriginalOffsetExpr == nil
		case *parser.DurationExpr:
			ok = false
		}
		if !ok {
			return errUncacheableExpression
		}
		return nil
	})
	return ok
}

// evalRangeExtent runs the same query on misses. Its context collects the
// actual Select bounds after negotiation, including any offset or lookback.
func (a *API) evalRangeExtent(ctx context.Context, q queryable, query promql.Query, expression string, cache, checkSize bool) *promql.Result {
	if !cache {
		return query.Exec(ctx)
	}
	c := a.resultsCache
	stmt := query.Statement().(*parser.EvalStmt)
	cutoff := c.now().Add(-c.opts.Freshness)
	if stmt.End.After(cutoff) || rangeIntervals(stmt.Start, stmt.End, stmt.Interval)+1 < int64(c.opts.MinPoints) {
		return query.Exec(ctx)
	}
	key := rangeCacheKey{
		tenant: q.tenant, expression: expression, engine: a.engineMode,
		start: stmt.Start.UnixNano(), end: stmt.End.UnixNano(), step: int64(stmt.Interval),
		lookback: stmt.LookbackDelta, splitInterval: a.splitInterval, limits: q.limits,
		partition: q.splitBudget != nil,
	}
	if e := c.lookup(key); e != nil {
		// Splits share a sample budget. Debit the cached Selects before the
		// caller accounts for the points in the returned matrix.
		fits := q.splitBudget == nil || e.spent <= q.splitBudget.remaining
		if fits && validateCacheReads(ctx, q, e.deps) {
			if q.splitBudget != nil {
				q.splitBudget.use(e.spent)
			}
			c.touch(e)
			resultsCacheStats().Add("hits", 1)
			return &promql.Result{Value: copyCachedMatrix(e.matrix)}
		}
		if fits && ctx.Err() == nil {
			c.invalidate(e)
		}
	}
	resultsCacheStats().Add("misses", 1)
	reads := &cacheReadCollector{through: cutoff.UnixMilli(), mode: "1"}
	if q.limits.MaxFetchedSeries > 0 || q.limits.MaxSamples != math.MaxInt {
		reads.mode = "2"
	}
	before := 0
	if q.splitBudget != nil {
		before = q.splitBudget.remaining
	}
	result := query.Exec(context.WithValue(ctx, cacheReadContextKey{}, reads))
	if result.Err != nil || len(result.Warnings) != 0 || ctx.Err() != nil {
		return result
	}
	matrix, ok := result.Value.(promql.Matrix)
	if !ok {
		return result
	}
	if deps := reads.dependencies(); len(deps) != 0 && (!checkSize || queryResponseSize(matrix, nil, nil) < maxResponseSize) {
		spent := 0
		if q.splitBudget != nil {
			spent = before - q.splitBudget.remaining
		}
		c.store(ctx, key, matrix, deps, spent)
	}
	return result
}
