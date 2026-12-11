package promapi

import (
	"errors"
	"fmt"
	"math"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/prometheus/prometheus/promql/parser"
)

// QueryRange executes a GET or form POST to /api/v1/query_range.
func (a *API) QueryRange(w http.ResponseWriter, r *http.Request) {
	a.queryRange(w, r, false)
}

func (a *API) queryRange(w http.ResponseWriter, r *http.Request, frontend bool) {
	a.serveQuery(w, r, frontend, true)
}

func (a *API) evaluateRange(w http.ResponseWriter, r *http.Request, tenant string, frontend bool) {
	limit, ok := queryResultLimits.read(w, r, frontend)
	if !ok {
		return
	}
	start, end, step, err := rangeParams(r.Form, frontend)
	if err != nil {
		writeError(w, http.StatusBadRequest, "bad_data", err)
		return
	}
	if maxPoints := a.limits.MaxPoints; maxPoints > 0 && rangeIntervals(start, end, step) >= int64(maxPoints) {
		a.writeEvaluationError(w, exceededQueryLimit("max_points_per_query", "max-points-per-query", maxPoints))
		return
	}
	ctx, cancel, opts := a.queryOptions(w, r, frontend)
	if opts == nil {
		return
	}
	defer cancel()

	expression, err := a.queryExpression(r.Form.Get("query"), frontend)
	if err != nil {
		writeInvalidParam(w, "query", err)
		return
	}
	q := queryable{tenant: tenant, backends: a.backends, limits: a.limits}
	query, err := a.engine.NewRangeQuery(ctx, q, opts, expression, start, end, step)
	if err != nil {
		writeInvalidParam(w, "query", a.rangeExpressionError(expression, err))
		return
	}
	defer query.Close()
	stmt := query.Statement().(*parser.EvalStmt)

	if err := a.limits.validateQuery(stmt, !frontend && r.Form.Get("lookback_delta") != ""); err != nil {
		a.writeEvaluationError(w, err)
		return
	}
	release, ok := a.admit(w, ctx, tenant, true)
	if !ok {
		return
	}
	defer release()
	format := negotiateQueryFormat(strings.Join(r.Header.Values("Accept"), ","))
	cache := a.resultsCache != nil && a.limits.MaxEstimatedMemoryConsumptionPerQuery == 0 && a.limits.MaxFetchedChunkBytes == 0 &&
		format != queryUnsupported && limit == 0 && (frontend || r.Form.Get("timeout") == "") &&
		!queryCacheDisabled(r) && cacheableRangeExpression(stmt.Expr)
	result := a.splitRange(ctx, q, opts, expression, stmt, frontend, cache)
	split := result != nil
	if !split {
		result = a.evalRangeExtent(ctx, q, query, expression, cache, frontend)
	}
	a.writeQueryResult(w, result, expression, limit, format, frontend, frontend && !split, strictAnnotationExpr(query))
}

func rangeParams(form url.Values, frontend bool) (time.Time, time.Time, time.Duration, error) {
	parseBound := func(name string) (time.Time, error) {
		value := form.Get(name)
		if frontend && value == "" {
			return time.Time{}, fmt.Errorf("missing required parameter %q", name)
		}
		t, err := parseRangeTime(value)
		if err != nil {
			return time.Time{}, invalidParam(name, err)
		}
		return t, nil
	}
	start, err := parseBound("start")
	if err != nil {
		return time.Time{}, time.Time{}, 0, err
	}
	end, err := parseBound("end")
	if err != nil {
		return time.Time{}, time.Time{}, 0, err
	}
	if end.Before(start) {
		return time.Time{}, time.Time{}, 0, invalidParam("end", errors.New("end timestamp must not be before start time"))
	}
	step, err := parseDuration(form.Get("step"))
	if err != nil {
		return time.Time{}, time.Time{}, 0, invalidParam("step", err)
	}
	// The stock evaluator steps in whole milliseconds. Reject a step that
	// becomes zero, and apply the resolution limit to its actual step grid.
	step = step.Truncate(time.Millisecond)
	if step <= 0 {
		return time.Time{}, time.Time{}, 0, invalidParam("step", errors.New("zero or negative query resolution step widths are not accepted. Try a positive integer"))
	}
	if rangeIntervals(start, end, step) > 11000 {
		return time.Time{}, time.Time{}, 0, errors.New("exceeded maximum resolution of 11,000 points per timeseries. Try decreasing the query resolution (?step=XX)")
	}
	return start, end, step, nil
}

func parseRangeTime(s string) (time.Time, error) {
	// The engine's evaluator converts through UnixNano, so reject dates
	// outside its representable range before it can wrap their timestamps.
	if s != "" {
		if t, err := parseTime(s, time.Time{}); err == nil &&
			!t.Before(time.Unix(0, math.MinInt64)) && !t.After(time.Unix(0, math.MaxInt64)) {
			return t, nil
		}
	}
	return time.Time{}, fmt.Errorf("cannot parse %q to a valid timestamp", s)
}

func rangeIntervals(start, end time.Time, step time.Duration) int64 {
	// Use the same millisecond grid as the stock engine.
	startMS := start.UnixNano() / int64(time.Millisecond)
	endMS := end.UnixNano() / int64(time.Millisecond)
	return (endMS - startMS) / step.Milliseconds()
}
