package promapi

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"
	"time"

	"github.com/go-graphite/carbonapi/promapi/internal/promwire"
	"github.com/prometheus/prometheus/promql"
)

// The two short series reproduce the selector and window limits from a
// loopback Mimir 3.0.1 capture.
func estimatedMemoryFixture() []engineFixtureSeries {
	var series []engineFixtureSeries
	for _, id := range []string{"a", "b"} {
		row := engineFixtureSeries{metric: "up", labels: []promwire.Label{{Name: "id", Value: id}}}
		for second := int64(1); second <= 5; second++ {
			row.points = append(row.points, promwire.Sample{Timestamp: second * 1000, Value: float64(second)})
		}
		series = append(series, row)
	}
	return series
}

func newMemoryTestAPI(t *testing.T, data []engineFixtureSeries, engine string, split time.Duration, limit int64) (*API, http.Handler) {
	t.Helper()
	server := httptest.NewServer(engineFixtureBackend(t, data))
	t.Cleanup(server.Close)
	a, err := NewWithFrontendOptions(nil, []string{"demo"}, nil, split, DiscoveryOptions{},
		QueryLimits{MaxEstimatedMemoryConsumptionPerQuery: limit}, FrontendOptions{Engine: engine})
	if err != nil {
		t.Fatal(err)
	}
	a.backends = []backend{{url: server.URL, client: server.Client()}}
	mux := http.NewServeMux()
	a.RegisterQueries(mux, "")
	return a, mux
}

func memoryTestRequest(prefix, expr string, ranged bool) engineRouteRequest {
	params := url.Values{"query": {expr}, "time": {"5"}}
	endpoint := "query"
	if ranged {
		params = url.Values{"query": {expr}, "start": {"1"}, "end": {"5"}, "step": {"1"}}
		endpoint = "query_range"
	}
	return engineRouteRequest{prefix: prefix, endpoint: endpoint, params: params}
}

func assertEstimatedMemoryRejection(t *testing.T, got *httptest.ResponseRecorder, limit int64) {
	t.Helper()
	const body = `{"status":"error","errorType":"execution","error":"the query exceeded the maximum allowed estimated amount of memory consumed by a single query (limit: %d bytes) (err-mimir-max-estimated-memory-consumption-per-query). Consider reducing the time range and/or number of series selected by the query. One way to reduce the number of selected series is to add more label matchers to the query. Otherwise, to adjust the related per-tenant limit, configure -querier.max-estimated-memory-consumption-per-query, or contact your service administrator."}`
	if want := fmt.Sprintf(body, limit); got.Code != http.StatusUnprocessableEntity || got.Body.String() != want {
		t.Fatalf("limit %d: got %d %s; want 422 %s", limit, got.Code, got.Body, want)
	}
}

func assertMemoryTestAdmitted(t *testing.T, got, want *httptest.ResponseRecorder) {
	t.Helper()
	if want.Code != http.StatusOK || got.Code != want.Code || got.Body.String() != want.Body.String() {
		t.Fatalf("got %d %s; want successful baseline %d %s", got.Code, got.Body, want.Code, want.Body)
	}
}

func TestEstimatedMemoryThresholds(t *testing.T) {
	data := estimatedMemoryFixture()
	for _, tc := range []struct {
		name, expr string
		ranged     bool
		peak       int64
	}{
		{"instant selector", "up", false, 194},
		{"range selector", "up", true, 338},
		{"range vector", "up[5s]", false, 466},
		{"selector subquery", "up[5s:1s]", false, 530},
		{"instant sum", "sum(up)", false, 106},
		{"range sum", "sum(up)", true, 288},
		{"range count", "count(up)", true, 216},
		{"instant scalar product", "up * 2", false, 186},
		{"range scalar product", "up * 2", true, 442},
		{"range function", "last_over_time(up[5s])", false, 322},
		{"range sum of rate", "sum(rate(up[5s]))", true, 352},
		{"metricless range function", `last_over_time({__name__="up"}[5s])`, false, 322},
		{"constant range vector", "vector(1)", true, 168},
		{"instant comparison", "up > 0", false, 210},
		{"range comparison", "up > 0", true, 466},
		{"range comparison without matches", "0 > up", true, 338},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, base := newMemoryTestAPI(t, data, "strict", 24*time.Hour, 0)
			for _, cap := range []int64{tc.peak - 1, tc.peak, tc.peak + 1} {
				_, mux := newMemoryTestAPI(t, data, "strict", 24*time.Hour, cap)
				for _, prefix := range []string{"", "/prometheus"} {
					req := memoryTestRequest(prefix, tc.expr, tc.ranged)
					got := req.serve(mux)
					if cap < tc.peak {
						assertEstimatedMemoryRejection(t, got, cap)
					} else {
						assertMemoryTestAdmitted(t, got, req.serve(base))
					}
				}
			}
		})
	}
}

func TestEstimatedMemoryReset(t *testing.T) {
	data := estimatedMemoryFixture()
	_, base := newMemoryTestAPI(t, data, "strict", 0, 0)
	a, mux := newMemoryTestAPI(t, data, "strict", 0, 194)
	instant := memoryTestRequest("", "up", false)
	rejected := memoryTestRequest("", "up", true)
	want := instant.serve(base)
	for range 3 {
		assertMemoryTestAdmitted(t, instant.serve(mux), want)
		assertEstimatedMemoryRejection(t, rejected.serve(mux), 194)
	}
	assertMemoryTestAdmitted(t, instant.serve(mux), want)

	ctx := context.Background()
	q := queryable{tenant: "demo", backends: a.backends, limits: a.limits}
	opts := promql.WithEstimatedMemoryLimit(promql.NewPrometheusQueryOpts(false, 0), 193)
	query, err := a.engine.NewInstantQuery(ctx, q, opts, "up", time.Unix(5, 0))
	if err != nil {
		t.Fatal(err)
	}
	defer query.Close()
	var rejectedMemory promql.ErrEstimatedMemoryLimit
	if err := query.Exec(ctx).Err; !errors.As(err, &rejectedMemory) ||
		rejectedMemory.Limit != 193 || rejectedMemory.Estimated != 194 {
		t.Fatalf("expected limit 193 and observed estimate 194, got %+v (%v)", rejectedMemory, err)
	}
}

func TestEstimatedMemoryStockEngineDifferential(t *testing.T) {
	data := estimatedMemoryFixture()
	for _, mode := range []string{"", "prometheus", "parallel", "strict"} {
		_, base := newMemoryTestAPI(t, data, mode, 0, 0)
		_, capped := newMemoryTestAPI(t, data, mode, 0, 1)
		query := "up"
		if mode == "strict" {
			query = "up </ 2" // Uses the stock evaluator as a strict-mode fallback.
		}
		for _, prefix := range []string{"", "/prometheus"} {
			req := memoryTestRequest(prefix, query, false)
			assertMemoryTestAdmitted(t, req.serve(capped), req.serve(base))
		}
	}
	if err := (QueryLimits{MaxEstimatedMemoryConsumptionPerQuery: -1}).Validate(); err == nil {
		t.Fatal("negative memory limit passed validation")
	}
}

func TestEstimatedMemoryRangeSplit(t *testing.T) {
	data := estimatedMemoryFixture()
	_, base := newMemoryTestAPI(t, data, "strict", 4*time.Second, 0)
	_, capped := newMemoryTestAPI(t, data, "strict", 4*time.Second, 280)
	_, whole := newMemoryTestAPI(t, data, "strict", 0, 280)
	req := memoryTestRequest("/prometheus", "up", true)
	assertMemoryTestAdmitted(t, req.serve(capped), req.serve(base))
	assertEstimatedMemoryRejection(t, req.serve(whole), 280)
}
