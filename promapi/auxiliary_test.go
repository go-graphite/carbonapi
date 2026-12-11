package promapi

import (
	"encoding/json"
	"math"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/prometheus/prometheus/prompb"
)

func TestAuxiliaryStatusAndOrder(t *testing.T) {
	var calls atomic.Int32
	mux := routedReadTestAPI(t, QueryLimits{}, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		var req auxiliaryRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil || r.Method != http.MethodPost || req.Version != 1 ||
			req.Tenant != "demo" || r.Header.Get(TenantHeader) != "demo" || r.Header.Get("Content-Type") != "application/json" {
			t.Errorf("invalid auxiliary request %s %s: %+v (%v)", r.Method, r.URL.Path, req, err)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		var result prompb.WriteRequest
		switch r.URL.Path {
		case "/prom/v1/metadata":
			if req.Metric == "unavailable" {
				w.WriteHeader(http.StatusNotFound)
				return
			}
			result.Metadata = []prompb.MetricMetadata{
				{MetricFamilyName: "demo_z", Type: prompb.MetricMetadata_GAUGE},
				{MetricFamilyName: "demo_a", Type: prompb.MetricMetadata_COUNTER, Help: "Second", Unit: "events"},
				{MetricFamilyName: "demo_a", Type: prompb.MetricMetadata_COUNTER, Help: "First", Unit: "events"},
				{MetricFamilyName: "demo_a", Type: prompb.MetricMetadata_COUNTER, Help: "First", Unit: "events"},
			}
		case "/prom/v1/exemplars":
			if len(req.Matchers) != 1 || len(req.Matchers[0]) != 1 || req.Matchers[0][0].Value != "demo" || req.Start != 2000 || req.End != 3000 {
				t.Errorf("wrong exemplar bounds or matchers: %+v", req)
			}
			ex := prompb.Exemplar{Labels: []prompb.Label{{Name: "trace_id", Value: "sample"}}, Timestamp: 2050, Value: math.Inf(1)}
			result.Timeseries = []prompb.TimeSeries{
				{Labels: []prompb.Label{{Name: "__name__", Value: "demo"}, {Name: "zone", Value: "west"}}, Exemplars: []prompb.Exemplar{ex}},
				{Labels: []prompb.Label{{Name: "__name__", Value: "demo_longer"}}, Exemplars: []prompb.Exemplar{ex}},
			}
		default:
			t.Errorf("invalid auxiliary route %s", r.URL.Path)
		}
		data, err := result.Marshal()
		if err != nil {
			t.Error(err)
		}
		w.Header().Set("Content-Type", "application/x-protobuf")
		_, _ = w.Write(data)
	}))
	for _, tc := range []struct {
		name, method, path, tenant, body string
		status, backendCalls             int
	}{
		{"metadata order", "GET", "/api/v1/metadata?limit=1&limit_per_metric=1", "demo", `{"status":"success","data":{"demo_a":[{"type":"counter","help":"First","unit":"events"}]}}`, 200, 1},
		{"metadata empty", "GET", "/prometheus/api/v1/metadata?limit=0", "demo", `{"status":"success","data":{}}`, 200, 1},
		{"metadata limit syntax", "GET", "/api/v1/metadata?limit_per_metric=x", "demo", `{"status":"error","error":"limit_per_metric must be a number"}`, 400, 0},
		{"metadata backend unavailable", "GET", "/api/v1/metadata?metric=unavailable", "demo", `{"status":"error","error":"metadata backend returned HTTP 404"}`, 400, 1},
		{"metadata method", "POST", "/api/v1/metadata", "demo", "", 405, 0},
		{"unknown tenant", "GET", "/api/v1/metadata", "unknown", `{"status":"error","errorType":"unauthorized","error":"tenant is not authorized"}`, 401, 0},
		{"missing frontend tenant", "GET", "/prometheus/api/v1/metadata", "", "no org id\n", 401, 0},
		{"exemplar order", "GET", "/prometheus/api/v1/query_exemplars?query=demo&start=2&end=3", "demo", `{"status":"success","data":[{"seriesLabels":{"__name__":"demo_longer"},"exemplars":[{"labels":{"trace_id":"sample"},"value":"+Inf","timestamp":2.050}]},{"seriesLabels":{"__name__":"demo","zone":"west"},"exemplars":[{"labels":{"trace_id":"sample"},"value":"+Inf","timestamp":2.050}]}]}`, 200, 1},
		{"exemplar empty selector", "GET", "/api/v1/query_exemplars?query=vector(1)", "demo", "", 204, 0},
		{"exemplar time order", "GET", "/api/v1/query_exemplars?query=demo&start=3&end=2", "demo", `{"status":"error","errorType":"bad_data","error":"end timestamp must not be before start timestamp"}`, 400, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			before := calls.Load()
			r := httptest.NewRequest(tc.method, tc.path, nil)
			r.Header.Set(TenantHeader, tc.tenant)
			w := httptest.NewRecorder()
			mux.ServeHTTP(w, r)
			if w.Code != tc.status || w.Body.String() != tc.body || int(calls.Load()-before) != tc.backendCalls {
				t.Fatalf("got HTTP %d %q, backend calls %d; want HTTP %d %q and %d calls", w.Code, w.Body.String(), calls.Load()-before, tc.status, tc.body, tc.backendCalls)
			}
		})
	}
	w := httptest.NewRecorder()
	r := httptest.NewRequest(http.MethodGet, "/api/v1/query_exemplars?query=demo&start=invalid", nil)
	r.Header.Set(TenantHeader, "demo")
	mux.ServeHTTP(w, r)
	if w.Code != 400 || !strings.Contains(w.Body.String(), "valid timestamp") {
		t.Fatalf("bad exemplar timestamp: %d %s", w.Code, w.Body)
	}
}
