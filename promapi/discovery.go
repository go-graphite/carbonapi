package promapi

import (
	"context"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/go-graphite/carbonapi/promapi/internal/promwire"
	jsoniter "github.com/json-iterator/go"
	"github.com/prometheus/common/model"
	"github.com/prometheus/prometheus/model/labels"
	"github.com/prometheus/prometheus/promql"
	"github.com/prometheus/prometheus/promql/parser"
)

// DiscoveryOptions controls the discovery routes. Each zero value disables its control.
type DiscoveryOptions struct {
	MaxQueryLookback           time.Duration `mapstructure:"max_query_lookback"`
	MaxSeriesQueryLimit        int           `mapstructure:"max_series_query_limit"`
	TenantFederationMaxTenants int           `mapstructure:"tenant_federation_max_tenants"`
}

func (o DiscoveryOptions) Validate() error {
	switch {
	case o.MaxQueryLookback < 0 || o.MaxQueryLookback%time.Millisecond != 0:
		return errors.New("prometheus.max_query_lookback must be zero or a positive whole number of milliseconds")
	case o.MaxSeriesQueryLimit < 0:
		return errors.New("prometheus.max_series_query_limit must be non-negative")
	case o.TenantFederationMaxTenants < 0:
		return errors.New("prometheus.tenant_federation_max_tenants must be non-negative")
	}
	return nil
}

// These are the boundary timestamps accepted by the Prometheus discovery API.
var (
	discoveryParser           = parser.NewParser(parser.Options{})
	discoveryMinTime          = time.Unix(math.MinInt64/1000+62135596801, 0).UTC()
	discoveryMaxTime          = time.Unix(math.MaxInt64/1000-62135596801, 999999999).UTC()
	discoveryMinTimeFormatted = discoveryMinTime.Format(time.RFC3339Nano)
	discoveryMaxTimeFormatted = discoveryMaxTime.Format(time.RFC3339Nano)
)

const (
	selectPath        = "select"
	labelNamesPath    = "labels"
	labelValuesPath   = "label_values"
	truncationWarning = "results truncated due to limit"
)

type discoveryQuery struct {
	start, end int64
	selectors  [][]*labels.Matcher
	tenants    []string
}

// RegisterDiscovery mounts discovery at the direct and Prometheus-prefixed
// paths. Tenant stats belong to the separate, single-tenant intake API.
func (a *API) RegisterDiscovery(mux *http.ServeMux, prefix string) {
	for _, mount := range []string{"", "/prometheus"} {
		base := prefix + mount + "/api/v1/"
		frontend := mount != ""
		mux.HandleFunc(base+"labels", querierHTTP(a.labelNames, querierPolicy{discovery: true, frontend: frontend}))
		mux.HandleFunc(base+"label/{name}/values", querierHTTP(a.labelValues, querierPolicy{discovery: true, getOnly: true, frontend: frontend}))
		mux.HandleFunc(base+"series", querierHTTP(a.series, querierPolicy{discovery: true, frontend: frontend}))
	}
	mux.HandleFunc(prefix+"/api/v1/user_stats", frontendHTTP(a.userStats, true))
}

func (a *API) labelNames(w http.ResponseWriter, r *http.Request) {
	a.discover(w, r, labelNamesPath)
}

func (a *API) labelValues(w http.ResponseWriter, r *http.Request) {
	a.discover(w, r, labelValuesPath)
}

func (a *API) series(w http.ResponseWriter, r *http.Request) {
	a.discover(w, r, selectPath)
}

func (a *API) discover(w http.ResponseWriter, r *http.Request, path string) {
	allow := "GET, POST"
	if path == labelValuesPath {
		allow = "GET"
	}
	if r.Method != http.MethodGet && (r.Method != http.MethodPost || path == labelValuesPath) {
		w.Header().Set("Allow", allow)
		w.WriteHeader(http.StatusMethodNotAllowed)
		return
	}
	tenants, ok := a.discoveryTenants(w, r)
	if !ok || !parsePrometheusForm(w, r) {
		return
	}

	var name string
	if path == labelValuesPath {
		name = r.PathValue("name")
		if strings.HasPrefix(name, "U__") {
			name = model.UnescapeName(name, model.ValueEncodingEscaping)
		}
		if !model.UTF8Validation.IsValidLabelName(name) {
			writeError(w, http.StatusBadRequest, "bad_data", fmt.Errorf("invalid label name: %q", name))
			return
		}
	}

	values := r.Form["match[]"]
	if path == selectPath && len(values) == 0 {
		writeError(w, http.StatusBadRequest, "bad_data", errors.New("no match[] parameter provided"))
		return
	}
	limit, err := parseLimit(r.Form.Get("limit"))
	if err != nil {
		writeInvalidParam(w, "limit", err)
		return
	}
	start, err := parseDiscoveryTime(r, "start", discoveryMinTime)
	if err != nil {
		writeInvalidParam(w, "start", err)
		return
	}
	end, err := parseDiscoveryTime(r, "end", discoveryMaxTime)
	if err != nil {
		writeInvalidParam(w, "end", err)
		return
	}
	if end.Before(start) {
		writeError(w, http.StatusBadRequest, "bad_data", errors.New("end before start"))
		return
	}
	selectors, err := discoveryMatchers(values)
	if err != nil {
		if path == selectPath {
			err = invalidParam("match[]", err)
		}
		writeError(w, http.StatusBadRequest, "bad_data", err)
		return
	}

	timeout := a.limits.defaults().Timeout
	if value := r.Form.Get("timeout"); value != "" {
		requested, err := parseDuration(value)
		if err != nil {
			writeInvalidParam(w, "timeout", err)
			return
		}
		timeout = min(timeout, requested)
	}
	ctx, cancel := context.WithTimeout(r.Context(), timeout)
	defer cancel()
	q := discoveryQuery{start: start.UnixMilli(), end: end.UnixMilli(), selectors: selectors, tenants: tenants}
	if window := a.discovery.MaxQueryLookback; window > 0 {
		q.start = max(q.start, time.Now().Add(-window).UnixMilli())
	}
	if path == selectPath {
		a.writeSeries(w, ctx, q, limit)
	} else {
		a.writeLabels(w, ctx, q, path, name, limit)
	}
}

func parseDiscoveryTime(r *http.Request, param string, fallback time.Time) (time.Time, error) {
	value := r.Form.Get(param)
	switch value {
	case discoveryMinTimeFormatted:
		return discoveryMinTime, nil
	case discoveryMaxTimeFormatted:
		return discoveryMaxTime, nil
	}
	t, err := parseTime(value, fallback)
	if err != nil {
		return time.Time{}, fmt.Errorf("invalid time value for '%s': %w", param, err)
	}
	return t, nil
}

func discoveryMatchers(values []string) ([][]*labels.Matcher, error) {
	if len(values) == 0 {
		return [][]*labels.Matcher{nil}, nil
	}
	var out [][]*labels.Matcher
	seen := make(map[string]struct{}, len(values))
	for _, value := range values {
		if _, ok := seen[value]; ok {
			continue
		}
		matchers, err := discoveryParser.ParseMetricSelector(value)
		if err != nil {
			return nil, err
		}
		out = append(out, matchers)
		seen[value] = struct{}{}
	}
	for _, matchers := range out {
		if !slices.ContainsFunc(matchers, func(m *labels.Matcher) bool { return !m.Matches("") }) {
			return nil, errors.New("match[] must contain at least one non-empty matcher")
		}
	}
	return out, nil
}

type discoveryAdmissionError struct{ error }

func (a *API) forEachDiscoveryRequest(ctx context.Context, q discoveryQuery, visit func(promwire.SelectRequest) error) error {
	if q.start > q.end {
		return nil
	}
	federated := len(q.tenants) > 1
	for _, selector := range q.selectors {
		backendMatchers := selector
		var tenantMatchers []*labels.Matcher
		if federated {
			tenantMatchers, backendMatchers = federationMatchers(selector)
		}
		req := promwire.SelectRequest{
			Start: q.start, End: q.end, Matchers: wireMatchers(backendMatchers), FederatedDiscovery: federated,
		}
		for _, tenant := range q.tenants {
			if !eligibleTenant(tenant, tenantMatchers) {
				continue
			}
			if err := ctx.Err(); err != nil {
				return err
			}
			req.Tenant = tenant
			// A federated request acquires capacity for each actual tenant.
			// Overlapping federation scopes then use the same tenant cap.
			release, err := a.admission.acquire(ctx, tenant)
			if err != nil {
				return discoveryAdmissionError{err}
			}
			err = func() error {
				defer release()
				return visit(req)
			}()
			if err != nil {
				return err
			}
		}
	}
	return ctx.Err()
}

func (a *API) writeSeries(w http.ResponseWriter, ctx context.Context, q discoveryQuery, limit int) {
	sets := make(map[string]labels.Labels)
	err := a.forEachDiscoveryRequest(ctx, q, func(req promwire.SelectRequest) error {
		req.LabelsOnly = true
		for _, b := range a.backends {
			err := b.selectSeries(ctx, req, func(in promwire.Series) error {
				if len(in.Samples) != 0 {
					return errors.New("select backend returned samples for series discovery")
				}
				ls, err := selectLabels(in.Labels)
				if err != nil {
					return err
				}
				if req.FederatedDiscovery {
					ls = withTenantLabel(ls, req.Tenant)
				}
				sets[string(ls.Bytes(nil))] = ls
				if maxSeries := a.discovery.MaxSeriesQueryLimit; maxSeries > 0 && len(sets) > maxSeries {
					return seriesLimitError(maxSeries)
				}
				return nil
			})
			if err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		writeDiscoveryError(w, err)
		return
	}
	out := make([]labels.Labels, 0, len(sets))
	for _, ls := range sets {
		out = append(out, ls)
	}
	slices.SortFunc(out, labels.Compare)
	out, truncated := limitDiscovery(out, limit)
	writeDiscoveryData(w, truncated, func(stream *jsoniter.Stream) {
		stream.WriteArrayStart()
		for i, ls := range out {
			if i > 0 {
				stream.WriteMore()
			}
			writeLabelSet(stream, ls)
			if stream.Buffered() >= 32<<10 {
				if err := stream.Flush(); err != nil {
					return
				}
			}
		}
		stream.WriteArrayEnd()
	})
}

func (a *API) writeLabels(w http.ResponseWriter, ctx context.Context, q discoveryQuery, path, name string, limit int) {
	set := make(map[string]struct{})
	err := a.forEachDiscoveryRequest(ctx, q, func(req promwire.SelectRequest) error {
		req.Label = name
		if req.FederatedDiscovery {
			switch name {
			case tenantLabel:
				set[req.Tenant] = struct{}{}
				return nil
			case originalTenantLabel:
				req.Label = tenantLabel
			}
		}
		for _, b := range a.backends {
			err := b.readSelect(ctx, path, req, func(body io.Reader) error {
				return promwire.ReadLabelResponse(body, func(value string) error {
					if req.FederatedDiscovery && path == labelNamesPath && value == tenantLabel {
						value = originalTenantLabel
					}
					set[value] = struct{}{}
					return nil
				})
			})
			if err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		writeDiscoveryError(w, err)
		return
	}
	if len(q.tenants) > 1 && path == labelNamesPath && q.start <= q.end {
		set[tenantLabel] = struct{}{}
	}
	values := make([]string, 0, len(set))
	for v := range set {
		values = append(values, v)
	}
	slices.Sort(values)
	values, truncated := limitDiscovery(values, limit)
	writeDiscoveryData(w, truncated, func(stream *jsoniter.Stream) { stream.WriteVal(values) })
}

func limitDiscovery[T any](values []T, limit int) ([]T, bool) {
	if limit > 0 && len(values) > limit {
		return values[:limit], true
	}
	return values, false
}

type seriesLimitError int

func (e seriesLimitError) Error() string {
	return fmt.Sprintf("the query exceeded the max_series_query_limit limit (limit: %d) (err-mimir-max-series-query-limit)", int(e))
}

func writeDiscoveryError(w http.ResponseWriter, err error) {
	var admission discoveryAdmissionError
	if errors.As(err, &admission) {
		writeAdmissionError(w, admission.error, false)
		return
	}
	var exceeded seriesLimitError
	var status *selectHTTPError
	switch {
	case errors.As(err, &exceeded):
		writeQueryError(w, err)
	case errors.Is(err, context.DeadlineExceeded), errors.Is(err, context.Canceled):
		writeQueryError(w, err)
	case errors.As(err, &status) && status.code == http.StatusGatewayTimeout &&
		status.message == backendQueryTimeout:
		writeQueryError(w, context.DeadlineExceeded)
	case errors.As(err, &status) && (status.code == http.StatusBadRequest || status.code == http.StatusUnprocessableEntity):
		if limit := backendSeriesLimit(status.message); limit > 0 {
			if status.path == selectPath {
				writeQueryError(w, fetchedSeriesError(limit))
			} else {
				writeQueryError(w, errors.New("query rejected by go-carbon: "+status.message))
			}
			return
		}
		writeQueryError(w, promql.ErrStorage{Err: err})
	default:
		writeQueryError(w, promql.ErrStorage{Err: err})
	}
}

// Accept only the known store limit shape. Never echo arbitrary backend bodies.
func backendSeriesLimit(message string) int {
	var limit int
	const format = "per-tenant limit exceeded: max_fetched_series_per_query (limit: %d)"
	if n, _ := fmt.Sscanf(message, format, &limit); n == 1 && limit > 0 && message == fmt.Sprintf(format, limit) {
		return limit
	}
	return 0
}

type fetchedSeriesLimitError int

func (e fetchedSeriesLimitError) Error() string {
	return fmt.Sprintf("the query exceeded the maximum number of series (limit: %d series) (err-mimir-max-series-per-query)."+
		" Consider reducing the time range and/or number of series selected by the query. One way to reduce the number of selected series is to add more label matchers to the query."+
		" Otherwise, to adjust the related per-tenant limit, configure -querier.max-fetched-series-per-query, or contact your service administrator.", int(e))
}

func fetchedSeriesError(limit int) error {
	const rpc = "rpc error: code = Code(422) desc = "
	return errors.New(rpc + "expand series set: " + rpc + fetchedSeriesLimitError(limit).Error())
}

// Write series labels in label order and with the Prometheus label JSON escaping.
func writeLabelSet(stream *jsoniter.Stream, ls labels.Labels) {
	stream.WriteObjectStart()
	first := true
	ls.Range(func(l labels.Label) {
		if !first {
			stream.WriteMore()
		}
		first = false
		stream.WriteObjectField(l.Name)
		stream.WriteString(l.Value)
	})
	stream.WriteObjectEnd()
}

func writeDiscoveryData(w http.ResponseWriter, truncated bool, write func(*jsoniter.Stream)) {
	w.Header().Set("Content-Type", "application/json")
	stream := jsoniter.NewStream(jsoniter.ConfigCompatibleWithStandardLibrary, w, 512)
	stream.WriteRaw(`{"status":"success","data":`)
	write(stream)
	if truncated {
		stream.WriteRaw(`,"warnings":[`)
		stream.WriteString(truncationWarning)
		stream.WriteArrayEnd()
	}
	stream.WriteObjectEnd()
	_ = stream.Flush()
}
