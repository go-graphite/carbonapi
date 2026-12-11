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
	"strings"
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

// API serves the JSON query endpoints with a patched Prometheus engine.
type API struct {
	engine             *promql.Engine
	backends           []backend
	tenants            map[string]struct{}
	splitInterval      time.Duration
	discovery          DiscoveryOptions
	limits             QueryLimits
	admission          *queryAdmission
	coalescer          *queryCoalescer
	parser             parser.Parser
	resultsCache       *resultsCache
	engineMode         string
	buildInfo          BuildInfo
	cardinalityOptions CardinalityOptions
}

// FrontendOptions controls optional scheduling and reuse across Prometheus
// requests. The zero value leaves scheduling and reuse disabled and evaluates ranges serially.
type FrontendOptions struct {
	Admission    AdmissionOptions    `mapstructure:"admission"`
	Coalesce     CoalesceOptions     `mapstructure:"coalesce"`
	ParseCache   ParseCacheOptions   `mapstructure:"parse_cache"`
	ResultsCache ResultsCacheOptions `mapstructure:"results_cache"`
	BuildInfo    BuildInfo           `mapstructure:"build_info"`
	Cardinality  CardinalityOptions  `mapstructure:",squash"`
	// Engine selects serial Prometheus, parallel ranges, or strict compatibility.
	Engine string `mapstructure:"engine"`
}

func (o FrontendOptions) Validate() error {
	switch o.Engine {
	case "", "prometheus", "parallel", "strict":
	default:
		return fmt.Errorf("prometheus.engine must be prometheus, parallel, or strict, got %q", o.Engine)
	}
	if err := o.Admission.Validate(); err != nil {
		return err
	}
	if err := o.Coalesce.Validate(); err != nil {
		return err
	}
	if err := o.ParseCache.Validate(); err != nil {
		return err
	}
	if err := o.ResultsCache.Validate(); err != nil {
		return err
	}
	return o.Cardinality.Validate()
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
	return NewWithQueryLimits(urls, tenants, groups, splitInterval, discovery, QueryLimits{})
}

// NewWithQueryLimits also applies operator-supplied query ceilings.
func NewWithQueryLimits(urls, tenants []string, groups []types.BackendServer, splitInterval time.Duration, discovery DiscoveryOptions, limits QueryLimits) (*API, error) {
	return NewWithFrontendOptions(urls, tenants, groups, splitInterval, discovery, limits, FrontendOptions{})
}

// NewWithFrontendOptions configures the Prometheus frontend's scheduling and reuse budgets.
func NewWithFrontendOptions(urls, tenants []string, groups []types.BackendServer, splitInterval time.Duration, discovery DiscoveryOptions, limits QueryLimits, frontend FrontendOptions) (*API, error) {
	if err := frontend.Validate(); err != nil {
		return nil, err
	}
	if err := limits.Validate(); err != nil {
		return nil, err
	}
	limits = limits.defaults()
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
	p := newCachingParser(queryParser, frontend.ParseCache)
	parallelism := 0
	if frontend.Engine == "parallel" {
		parallelism = 4
	}
	engine := promql.NewEngine(promql.EngineOpts{
		RangeParallelism:         parallelism,
		StrictCompatibility:      frontend.Engine == "strict",
		Parser:                   p,
		MaxSamples:               limits.MaxSamples,
		Timeout:                  limits.Timeout,
		LookbackDelta:            defaultLookback,
		NoStepSubqueryIntervalFn: func(int64) int64 { return time.Minute.Milliseconds() },
		EnableAtModifier:         true,
		EnableNegativeOffset:     true,
	})
	return &API{
		engine: engine, backends: backends, tenants: allowed, splitInterval: splitInterval, discovery: discovery, limits: limits,
		admission: newQueryAdmission(frontend.Admission), coalescer: newQueryCoalescer(frontend.Coalesce), parser: p,
		resultsCache: newResultsCache(frontend.ResultsCache), engineMode: frontend.Engine,
		buildInfo: frontend.BuildInfo.defaults(), cardinalityOptions: frontend.Cardinality.defaults(),
	}, nil
}

// Query executes a GET or form POST to /api/v1/query.
func (a *API) Query(w http.ResponseWriter, r *http.Request) {
	a.query(w, r, false)
}

func (a *API) query(w http.ResponseWriter, r *http.Request, frontend bool) {
	a.serveQuery(w, r, frontend, false)
}

func (a *API) serveQuery(w http.ResponseWriter, r *http.Request, frontend, ranged bool) {
	tenant, ok := a.parseQueryForm(w, r)
	if !ok {
		return
	}
	query := a.queryInstant
	if ranged {
		query = a.evaluateRange
	}
	if a.coalescer != nil && r.Context().Err() == nil && a.limits.validateExpressionSize(r.Form.Get("query")) == nil {
		if key, ok := queryCoalesceKey(r, tenant, frontend, ranged); ok {
			err := a.coalescer.serve(w, r, key, func(w http.ResponseWriter, r *http.Request) {
				query(w, r, tenant, frontend)
			})
			if err != nil {
				writeQueryError(w, err)
			}
			return
		}
	}
	query(w, r, tenant, frontend)
}

func (a *API) queryInstant(w http.ResponseWriter, r *http.Request, tenant string, frontend bool) {
	limit, ok := queryResultLimits.read(w, r, frontend)
	if !ok {
		return
	}
	ts, err := parseTime(r.Form.Get("time"), time.Now())
	if err != nil {
		if frontend {
			err = invalidParam("time", err)
		} else {
			err = fmt.Errorf("invalid time value for 'time': %w", err)
		}
		writeInvalidParam(w, "time", err)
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
	query, err := a.engine.NewInstantQuery(ctx, q, opts, expression, ts)
	if err != nil {
		writeInvalidParam(w, "query", err)
		return
	}
	defer query.Close()
	if err := a.limits.validateQuery(query.Statement().(*parser.EvalStmt), !frontend && r.Form.Get("lookback_delta") != ""); err != nil {
		a.writeEvaluationError(w, err, frontend)
		return
	}
	release, ok := a.admit(w, ctx, tenant, true)
	if !ok {
		return
	}
	defer release()
	result := query.Exec(ctx)
	a.writeQueryResult(w, result, expression, limit, negotiateQueryFormat(strings.Join(r.Header.Values("Accept"), ",")), frontend, frontend, strictAnnotationExpr(query))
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
	if err := parseBoundedForm(w, r); err != nil {
		writeError(w, http.StatusBadRequest, "bad_data", err)
		return false
	}
	return true
}

func parseBoundedForm(w http.ResponseWriter, r *http.Request) error {
	if r.Method == http.MethodPost {
		r.Body = http.MaxBytesReader(w, r.Body, maxQueryFormSize)
	}
	return r.ParseForm()
}

func writeUnauthorized(w http.ResponseWriter) {
	writeError(w, http.StatusUnauthorized, "unauthorized", errors.New("tenant is not authorized"))
}

func (a *API) authorizedTenant(r *http.Request) (string, bool) {
	values := r.Header.Values(TenantHeader)
	if len(values) != 1 {
		return "", false
	}
	_, ok := a.tenants[values[0]]
	return values[0], ok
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
	writeErrorWithContentType(w, code, kind, err, "application/json")
}

func writeErrorWithContentType(w http.ResponseWriter, code int, kind string, err error, contentType string) {
	body, _ := json.Marshal(response{Status: "error", ErrorType: kind, Error: err.Error()})
	w.Header().Set("Content-Type", contentType)
	w.WriteHeader(code)
	_, _ = w.Write(body)
}

func writeJSON(w http.ResponseWriter, value response, escapeHTML bool) {
	w.Header().Set("Content-Type", "application/json")
	body := &jsonEntityWriter{ResponseWriter: w}
	encoder := json.NewEncoder(body)
	encoder.SetEscapeHTML(escapeHTML)
	if err := encoder.Encode(value); err != nil && !body.started {
		writeError(w, http.StatusInternalServerError, "internal", err)
	}
}

// Encoder writes a single JSON value followed by a newline. Send the value
// directly, without copying it into another buffer to trim the newline.
type jsonEntityWriter struct {
	http.ResponseWriter
	started bool
}

func (w *jsonEntityWriter) Write(p []byte) (int, error) {
	w.started = true
	n, err := w.ResponseWriter.Write(p[:len(p)-1])
	if err == nil && n == len(p)-1 {
		n++
	}
	return n, err
}
