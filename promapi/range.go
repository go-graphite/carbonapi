package promapi

import (
	"context"
	"errors"
	"fmt"
	"math"
	"net/http"
	"net/url"
	"time"

	"github.com/prometheus/prometheus/promql/parser"
)

// QueryRange executes a GET or form POST to /api/v1/query_range.
func (a *API) QueryRange(w http.ResponseWriter, r *http.Request) {
	tenant, ok := a.parseQueryForm(w, r)
	if !ok {
		return
	}
	limit, err := parseLimit(r.Form.Get("limit"))
	if err != nil {
		writeInvalidParam(w, "limit", err)
		return
	}
	start, end, step, err := rangeParams(r.Form)
	if err != nil {
		writeError(w, http.StatusBadRequest, "bad_data", err)
		return
	}
	ctx, cancel, opts := queryOptions(w, r)
	if opts == nil {
		return
	}
	defer cancel()

	expression := r.Form.Get("query")
	q := queryable{tenant: tenant, backends: a.backends}
	query, err := a.engine.NewRangeQuery(ctx, q, opts, expression, start, end, step)
	if err != nil {
		writeInvalidParam(w, "query", err)
		return
	}
	defer query.Close()
	stmt := query.Statement().(*parser.EvalStmt)

	// All partitions and any whole-query fallback share the engine's normal
	// request timeout, as well as any shorter timeout supplied by the caller.
	ctx, cancelEval := context.WithTimeout(ctx, maxQueryTime)
	defer cancelEval()
	result := a.splitRange(ctx, q, opts, expression, stmt)
	if result == nil {
		result = query.Exec(ctx)
	}
	if result.Err != nil {
		writeQueryError(w, result.Err)
		return
	}
	writeResult(w, result, expression, limit)
}

func rangeParams(form url.Values) (time.Time, time.Time, time.Duration, error) {
	start, err := parseRangeTime(form.Get("start"))
	if err != nil {
		return time.Time{}, time.Time{}, 0, invalidParam("start", err)
	}
	end, err := parseRangeTime(form.Get("end"))
	if err != nil {
		return time.Time{}, time.Time{}, 0, invalidParam("end", err)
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
	startMS := start.UnixNano() / int64(time.Millisecond)
	endMS := end.UnixNano() / int64(time.Millisecond)
	if (endMS-startMS)/step.Milliseconds() > 11000 {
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
