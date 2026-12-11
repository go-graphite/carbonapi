// Package promapi serves Prometheus queries against CarbonAPI upstreams.
package promapi

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/http"
	"strconv"
	"time"

	"github.com/go-graphite/carbonapi/zipper/types"
	"github.com/prometheus/common/model"
	"github.com/prometheus/prometheus/promql"
	"github.com/prometheus/prometheus/promql/parser"
)

// TenantHeader carries the tenant identity supplied by the authenticating proxy.
const TenantHeader = "X-Scope-OrgID"

const (
	maxSamples       = 50_000_000
	maxQueryTime     = 2 * time.Minute
	maxQueryFormSize = 1 << 20
	defaultLookback  = 5 * time.Minute
)

// API serves the JSON query endpoints with a stock Prometheus engine.
type API struct {
	engine        *promql.Engine
	backends      []backend
	tenants       map[string]struct{}
	splitInterval time.Duration
	discovery     DiscoveryOptions
}

// New binds the enabled endpoints to explicit upstream URLs and tenant IDs.
func New(urls, tenants []string, groups []types.BackendServer) (*API, error) {
	return NewWithSplitInterval(urls, tenants, groups, 0)
}

// NewWithSplitInterval enables range splitting at the supplied interval. Zero uses whole queries.
func NewWithSplitInterval(urls, tenants []string, groups []types.BackendServer, splitInterval time.Duration) (*API, error) {
	return NewWithOptions(urls, tenants, groups, splitInterval, DiscoveryOptions{})
}

// NewWithOptions configures the optional discovery controls alongside range splitting.
func NewWithOptions(urls, tenants []string, groups []types.BackendServer, splitInterval time.Duration, discovery DiscoveryOptions) (*API, error) {
	if err := discovery.Validate(); err != nil {
		return nil, err
	}
	if splitInterval < 0 || splitInterval%time.Millisecond != 0 {
		return nil, errors.New("split interval must be zero or a positive whole number of milliseconds")
	}
	backends, err := selectBackends(urls, groups)
	if err != nil {
		return nil, err
	}
	allowed := make(map[string]struct{}, len(tenants))
	for _, tenant := range tenants {
		allowed[tenant] = struct{}{}
	}
	engine := promql.NewEngine(promql.EngineOpts{
		MaxSamples:               maxSamples,
		Timeout:                  maxQueryTime,
		LookbackDelta:            defaultLookback,
		NoStepSubqueryIntervalFn: func(int64) int64 { return time.Minute.Milliseconds() },
		EnableAtModifier:         true,
		EnableNegativeOffset:     true,
	})
	return &API{engine: engine, backends: backends, tenants: allowed, splitInterval: splitInterval, discovery: discovery}, nil
}

// Query executes a GET or form POST to /api/v1/query.
func (a *API) Query(w http.ResponseWriter, r *http.Request) {
	tenant, ok := a.parseQueryForm(w, r)
	if !ok {
		return
	}
	limit, err := parseLimit(r.Form.Get("limit"))
	if err != nil {
		writeInvalidParam(w, "limit", err)
		return
	}
	ts, err := parseTime(r.Form.Get("time"), time.Now())
	if err != nil {
		writeInvalidParam(w, "time", fmt.Errorf("invalid time value for 'time': %w", err))
		return
	}
	ctx, cancel, opts := queryOptions(w, r)
	if opts == nil {
		return
	}
	defer cancel()
	expression := r.Form.Get("query")
	q := queryable{tenant: tenant, backends: a.backends}
	query, err := a.engine.NewInstantQuery(ctx, q, opts, expression, ts)
	if err != nil {
		writeInvalidParam(w, "query", err)
		return
	}
	defer query.Close()
	result := query.Exec(ctx)
	if result.Err != nil {
		writeQueryError(w, result.Err)
		return
	}
	writeResult(w, result, expression, limit)
}

func (a *API) parseQueryForm(w http.ResponseWriter, r *http.Request) (string, bool) {
	if r.Method != http.MethodGet && r.Method != http.MethodPost {
		w.Header().Set("Allow", "GET, POST")
		w.WriteHeader(http.StatusMethodNotAllowed)
		return "", false
	}
	tenant, ok := a.authorizedTenant(r)
	if !ok {
		writeUnauthorized(w)
		return "", false
	}
	return tenant, parsePrometheusForm(w, r)
}

func parsePrometheusForm(w http.ResponseWriter, r *http.Request) bool {
	if r.Method == http.MethodPost {
		r.Body = http.MaxBytesReader(w, r.Body, maxQueryFormSize)
	}
	if err := r.ParseForm(); err != nil {
		writeError(w, http.StatusBadRequest, "bad_data", err)
		return false
	}
	return true
}

func writeUnauthorized(w http.ResponseWriter) {
	writeError(w, http.StatusUnauthorized, "unauthorized", errors.New("tenant is not authorized"))
}

func queryOptions(w http.ResponseWriter, r *http.Request) (context.Context, context.CancelFunc, promql.QueryOpts) {
	ctx := r.Context()
	cancel := func() {}
	if value := r.Form.Get("timeout"); value != "" {
		timeout, err := parseDuration(value)
		if err != nil {
			writeInvalidParam(w, "timeout", err)
			cancel()
			return nil, nil, nil
		}
		ctx, cancel = context.WithTimeout(ctx, timeout)
	}
	var lookback time.Duration
	if value := r.Form.Get("lookback_delta"); value != "" {
		var err error
		lookback, err = parseDuration(value)
		if err != nil {
			writeError(w, http.StatusBadRequest, "bad_data", fmt.Errorf("error parsing lookback delta duration: %w", err))
			cancel()
			return nil, nil, nil
		}
	}
	// Prometheus rejects an expired request while admitting it for preparation.
	if err := ctx.Err(); err != nil {
		writeInvalidParam(w, "query", err)
		cancel()
		return nil, nil, nil
	}
	return ctx, cancel, promql.NewPrometheusQueryOpts(false, lookback)
}

func (a *API) authorizedTenant(r *http.Request) (string, bool) {
	values := r.Header.Values(TenantHeader)
	if len(values) != 1 {
		return "", false
	}
	_, ok := a.tenants[values[0]]
	return values[0], ok
}

func parseLimit(s string) (int, error) {
	if s == "" {
		return 0, nil
	}
	n, err := strconv.Atoi(s)
	if err == nil && n < 0 {
		err = errors.New("limit must be non-negative")
	}
	return n, err
}

func parseTime(s string, fallback time.Time) (time.Time, error) {
	if s == "" {
		return fallback, nil
	}
	if f, err := strconv.ParseFloat(s, 64); err == nil {
		if !math.IsNaN(f) && f > float64(math.MinInt64/1000) && f < float64(math.MaxInt64/1000) {
			sec, frac := math.Modf(f)
			return time.Unix(int64(sec), int64(math.Round(frac*1000))*int64(time.Millisecond)).UTC(), nil
		}
	} else if t, err := time.Parse(time.RFC3339Nano, s); err == nil {
		return t, nil
	}
	return time.Time{}, fmt.Errorf("cannot parse %q to a valid timestamp", s)
}

func parseDuration(s string) (time.Duration, error) {
	if seconds, err := strconv.ParseFloat(s, 64); err == nil && !math.IsNaN(seconds) {
		nanos := seconds * float64(time.Second)
		if nanos >= float64(math.MaxInt64) || nanos < float64(math.MinInt64) {
			return 0, fmt.Errorf("cannot parse %q to a valid duration. It overflows int64", s)
		}
		return time.Duration(nanos), nil
	}
	if d, err := model.ParseDuration(s); err == nil {
		return time.Duration(d), nil
	}
	return 0, fmt.Errorf("cannot parse %q to a valid duration", s)
}

type response struct {
	Status    string   `json:"status"`
	Data      any      `json:"data,omitempty"`
	ErrorType string   `json:"errorType,omitempty"`
	Error     string   `json:"error,omitempty"`
	Warnings  []string `json:"warnings,omitempty"`
	Infos     []string `json:"infos,omitempty"`
}

type queryData struct {
	ResultType parser.ValueType `json:"resultType"`
	Result     any              `json:"result"`
}

func writeResult(w http.ResponseWriter, result *promql.Result, expression string, limit int) {
	d := queryData{ResultType: result.Value.Type(), Result: result.Value}
	warnings := result.Warnings
	switch v := result.Value.(type) {
	case promql.Vector:
		if limit > 0 && len(v) > limit {
			v = v[:limit]
			warnings = warnings.Add(errors.New("results truncated due to limit"))
		}
		d.Result = vectorJSON(v)
	case promql.Matrix:
		if limit > 0 && len(v) > limit {
			v = v[:limit]
			warnings = warnings.Add(errors.New("results truncated due to limit"))
		}
		d.Result = matrixJSON(v)
	}
	warn, info := warnings.AsStrings(expression, 10, 10)
	body, err := json.Marshal(response{Status: "success", Data: d, Warnings: warn, Infos: info})
	if err != nil {
		writeError(w, http.StatusInternalServerError, "internal", err)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_, _ = w.Write(body)
}

func writeQueryError(w http.ResponseWriter, err error) {
	var canceled promql.ErrQueryCanceled
	var timeout promql.ErrQueryTimeout
	var storageErr promql.ErrStorage
	switch {
	case errors.As(err, &canceled), errors.Is(err, context.Canceled):
		writeError(w, 499, "canceled", err)
	case errors.As(err, &timeout), errors.Is(err, context.DeadlineExceeded):
		writeError(w, http.StatusServiceUnavailable, "timeout", err)
	case errors.As(err, &storageErr):
		writeError(w, http.StatusInternalServerError, "internal", err)
	default:
		writeError(w, http.StatusUnprocessableEntity, "execution", err)
	}
}

func writeInvalidParam(w http.ResponseWriter, name string, err error) {
	writeError(w, http.StatusBadRequest, "bad_data", invalidParam(name, err))
}

func invalidParam(name string, err error) error {
	return fmt.Errorf("invalid parameter %q: %w", name, err)
}

func writeError(w http.ResponseWriter, code int, kind string, err error) {
	body, _ := json.Marshal(response{Status: "error", ErrorType: kind, Error: err.Error()})
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	_, _ = w.Write(body)
}
