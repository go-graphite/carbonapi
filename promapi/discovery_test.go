package promapi

import (
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-graphite/carbonapi/promapi/internal/promwire"
	"github.com/go-graphite/carbonapi/zipper/types"
	"github.com/prometheus/common/model"
	"github.com/prometheus/prometheus/model/labels"
	"google.golang.org/protobuf/encoding/protowire"
)

type discoveryRow struct {
	start, end int64
	labels     map[string]string
}

type discoveryCall struct {
	path, tenant, label   string
	start, end            int64
	labelsOnly, federated bool
	matchers              []*labels.Matcher
}

func decodeDiscoveryCall(r *http.Request) (discoveryCall, error) {
	out := discoveryCall{path: r.URL.Path, tenant: r.Header.Get(TenantHeader)}
	data, err := io.ReadAll(r.Body)
	if err != nil {
		return out, err
	}
	var version uint64
	var tenant, function string
	for len(data) > 0 {
		n, kind, size := protowire.ConsumeTag(data)
		if size < 0 {
			return out, protowire.ParseError(size)
		}
		data = data[size:]
		switch kind {
		case protowire.VarintType:
			var v uint64
			v, size = protowire.ConsumeVarint(data)
			switch n {
			case 1:
				version = v
			case 4:
				out.start = int64(v)
			case 5:
				out.end = int64(v)
			case 7:
				out.labelsOnly = v == 1
			case 16:
				out.federated = v == 1
			}
		case protowire.BytesType:
			var v []byte
			v, size = protowire.ConsumeBytes(data)
			if size >= 0 {
				switch n {
				case 2:
					tenant = string(v)
				case 3:
					var item [3]string
					for i := range item {
						if len(v) == 0 || v[0] != byte(protowire.EncodeTag(protowire.Number(i+1), protowire.BytesType)) {
							return out, fmt.Errorf("invalid matcher field %d", i+1)
						}
						part, used := protowire.ConsumeString(v[1:])
						if used < 0 {
							return out, protowire.ParseError(used)
						}
						item[i], v = part, v[1+used:]
					}
					kind, ok := map[string]labels.MatchType{"=": labels.MatchEqual, "!=": labels.MatchNotEqual, "=~": labels.MatchRegexp, "!~": labels.MatchNotRegexp}[item[2]]
					if !ok {
						return out, fmt.Errorf("invalid matcher operator %q", item[2])
					}
					m, err := labels.NewMatcher(kind, item[0], item[1])
					if err != nil {
						return out, err
					}
					out.matchers = append(out.matchers, m)
				case 8:
					out.label = string(v)
				case 11:
					function = string(v)
				}
			}
		default:
			return out, fmt.Errorf("invalid wire type %v", kind)
		}
		if size < 0 {
			return out, protowire.ParseError(size)
		}
		data = data[size:]
	}
	if r.Method != http.MethodPost || r.Header.Get("Content-Type") != promwire.ContentType || tenant != out.tenant || version != 1 {
		return out, fmt.Errorf("invalid method, tenant or protocol version")
	}
	if (out.path == "/prom/v1/select") != (out.labelsOnly && function == "series") {
		return out, fmt.Errorf("invalid discovery selector mode %v %q", out.labelsOnly, function)
	}
	return out, nil
}

func discoveryStore(t *testing.T, data map[string][]discoveryRow, calls chan<- discoveryCall) *httptest.Server {
	t.Helper()
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		call, err := decodeDiscoveryCall(r)
		if err != nil {
			t.Errorf("decode backend lookup: %v", err)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		calls <- call
		payload := []byte{8, 1}
		for _, row := range data[call.tenant] {
			if row.start > call.end || row.end < call.start {
				continue
			}
			matches := true
			for _, m := range call.matchers {
				matches = matches && m.Matches(row.labels[m.Name])
			}
			if !matches {
				continue
			}
			switch call.path {
			case "/prom/v1/select":
				var series []byte
				for key, value := range row.labels {
					label := wireString(nil, 1, key)
					label = wireString(label, 2, value)
					series = protowire.AppendBytes(protowire.AppendTag(series, 1, protowire.BytesType), label)
				}
				payload = protowire.AppendBytes(protowire.AppendTag(payload, 2, protowire.BytesType), series)
			case "/prom/v1/labels":
				for key := range row.labels {
					payload = wireString(payload, 3, key)
				}
			case "/prom/v1/label_values":
				if value, ok := row.labels[call.label]; ok {
					payload = wireString(payload, 3, value)
				}
			default:
				t.Errorf("unexpected backend path %q", call.path)
				w.WriteHeader(http.StatusNotFound)
				return
			}
		}
		w.Header().Set("Content-Type", promwire.ContentType)
		_, _ = w.Write(payload)
	}))
	t.Cleanup(s.Close)
	return s
}

func wireString(out []byte, n protowire.Number, value string) []byte {
	return protowire.AppendString(protowire.AppendTag(out, n, protowire.BytesType), value)
}

func discoveryAPI(t *testing.T, opts DiscoveryOptions, tenants []string, stores ...*httptest.Server) *http.ServeMux {
	t.Helper()
	var addresses []string
	for _, s := range stores {
		addresses = append(addresses, s.URL)
	}
	groups := backendGroups(t, types.BackendV2{
		GroupName: "discovery", Protocol: "carbonapi_v3_pb", LBMethod: "broadcast", Servers: addresses,
	})
	api, err := NewWithOptions(addresses, tenants, groups, 0, opts)
	if err != nil {
		t.Fatal(err)
	}
	mux := http.NewServeMux()
	api.RegisterDiscovery(mux, "/metrics")
	mux.HandleFunc("/metrics/api/v1/query", api.Query)
	return mux
}

func discoveryRequest(mux http.Handler, method, path string, form url.Values, tenants ...string) *httptest.ResponseRecorder {
	var input io.Reader
	if method == http.MethodPost {
		input = strings.NewReader(form.Encode())
	} else if len(form) > 0 {
		path += "?" + form.Encode()
	}
	r := httptest.NewRequest(method, "/metrics"+path, input)
	if method == http.MethodPost {
		r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	}
	for _, tenant := range tenants {
		r.Header.Add(TenantHeader, tenant)
	}
	w := httptest.NewRecorder()
	mux.ServeHTTP(w, r)
	return w
}

func expectDiscovery(t *testing.T, w *httptest.ResponseRecorder, status int, body string) {
	t.Helper()
	if w.Code != status || w.Body.String() != body {
		t.Fatalf("got (%d, %s), want (%d, %s)", w.Code, w.Body, status, body)
	}
	if body != "" && strings.HasPrefix(body, "{") && w.Header().Get("Content-Type") != "application/json" {
		t.Fatalf("content type %q, want application/json", w.Header().Get("Content-Type"))
	}
}

func TestDiscoveryMergesSelectorsAndReplicas(t *testing.T) {
	west := discoveryRow{1000, 2000, map[string]string{"__name__": "demo_temperature_celsius", "room": "west", "detail": "<cold>"}}
	east := discoveryRow{2000, 3000, map[string]string{"__name__": "demo_temperature_celsius", "room": "east", "zone": "upper"}}
	old := discoveryRow{-2000, -1000, map[string]string{"__name__": "demo_temperature_celsius", "room": "attic"}}
	calls := make(chan discoveryCall, 96)
	left := discoveryStore(t, map[string][]discoveryRow{"demo": {west, old}}, calls)
	right := discoveryStore(t, map[string][]discoveryRow{"demo": {east, west}}, calls)
	combined := discoveryStore(t, map[string][]discoveryRow{"demo": {east, old, west}}, calls)
	mux := discoveryAPI(t, DiscoveryOptions{}, []string{"demo"}, left, right)
	oracle := discoveryAPI(t, DiscoveryOptions{}, []string{"demo"}, combined)
	const start, end = "1970-01-01T00:00:02Z", "3"

	for _, tc := range []struct {
		name, path, method, limit string
		match                     []string
		want                      string
	}{
		{"label union", "/api/v1/labels", http.MethodPost, "", nil, `{"status":"success","data":["__name__","detail","room","zone"]}`},
		{"value union", "/api/v1/label/room/values", http.MethodGet, "", []string{"demo_temperature_celsius", `{room=~"e.*|w.*"}`, "demo_temperature_celsius"}, `{"status":"success","data":["east","west"]}`},
		{"absent label negative comparison", "/api/v1/label/room/values", http.MethodGet, "", []string{`demo_temperature_celsius{zone!="upper",room=~"e.*|w.*"}`}, `{"status":"success","data":["west"]}`},
		{"absent label values", "/api/v1/label/zone/values", http.MethodGet, "", []string{`demo_temperature_celsius{room!~"e.*"}`}, `{"status":"success","data":[]}`},
		{"missing selector results", "/api/v1/series", http.MethodGet, "", []string{"demo_absent"}, `{"status":"success","data":[]}`},
		{"form series union", "/api/v1/series", http.MethodPost, "", []string{`demo_temperature_celsius{room=~"e.*|w.*"}`, `{room="east"}`}, `{"status":"success","data":[{"__name__":"demo_temperature_celsius","detail":"<cold>","room":"west"},{"__name__":"demo_temperature_celsius","room":"east","zone":"upper"}]}`},
		{"series prefix and limit", "/prometheus/api/v1/series", http.MethodGet, "1", []string{"demo_temperature_celsius"}, `{"status":"success","data":[{"__name__":"demo_temperature_celsius","detail":"<cold>","room":"west"}],"warnings":["results truncated due to limit"]}`},
		{"values limit", "/api/v1/label/room/values", http.MethodGet, "1", nil, `{"status":"success","data":["east"],"warnings":["results truncated due to limit"]}`},
		{"label value escaping", "/api/v1/label/detail/values", http.MethodGet, "", nil, `{"status":"success","data":["\u003ccold\u003e"]}`},
		{"escaped label name", "/api/v1/label/" + model.EscapeName("missing.name", model.ValueEncodingEscaping) + "/values", http.MethodGet, "", nil, `{"status":"success","data":[]}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			form := url.Values{"start": {start}, "end": {end}, "limit": {tc.limit}, "match[]": tc.match}
			want := discoveryRequest(oracle, tc.method, tc.path, form, "demo")
			expectDiscovery(t, want, http.StatusOK, tc.want)
			expectDiscovery(t, discoveryRequest(mux, tc.method, tc.path, form, "demo"), want.Code, want.Body.String())
		})
	}
	for len(calls) > 0 {
		call := <-calls
		if call.start != 2000 || call.end != 3000 || call.federated {
			t.Errorf("unexpected backend bounds or scope %+v", call)
		}
	}
	older := url.Values{"start": {"-2"}, "end": {"-1"}, "match[]": {"demo_temperature_celsius"}}
	expectDiscovery(t, discoveryRequest(mux, http.MethodGet, "/api/v1/label/room/values", older, "demo"),
		http.StatusOK, `{"status":"success","data":["attic"]}`)
	expectDiscovery(t, discoveryRequest(mux, http.MethodGet, "/api/v1/label/room/values", nil, "demo"),
		http.StatusOK, `{"status":"success","data":["attic","east","west"]}`)
}

func TestDiscoveryValidationAndLimits(t *testing.T) {
	calls := make(chan discoveryCall, 16)
	a := discoveryRow{1000, 3000, map[string]string{"__name__": "demo_temperature_celsius", "room": "east"}}
	b := discoveryRow{1000, 3000, map[string]string{"__name__": "demo_temperature_celsius", "room": "west"}}
	left := discoveryStore(t, map[string][]discoveryRow{"demo": {a}}, calls)
	right := discoveryStore(t, map[string][]discoveryRow{"demo": {a, b}}, calls)
	mux := discoveryAPI(t, DiscoveryOptions{MaxSeriesQueryLimit: 1}, []string{"demo"}, left, right)
	const series = "/api/v1/series"
	for _, tc := range []struct {
		method, path string
		form         url.Values
		status       int
		want         string
	}{
		{http.MethodGet, series, nil, 400, `{"status":"error","errorType":"bad_data","error":"no match[] parameter provided"}`},
		{http.MethodGet, series, url.Values{"limit": {"-2"}, "match[]": {"demo_temperature_celsius"}}, 400, `{"status":"error","errorType":"bad_data","error":"invalid parameter \"limit\": limit must be non-negative"}`},
		{http.MethodGet, series, url.Values{"match[]": {`{room=~".*"}`}}, 400, `{"status":"error","errorType":"bad_data","error":"invalid parameter \"match[]\": match[] must contain at least one non-empty matcher"}`},
		{http.MethodGet, "/api/v1/labels", url.Values{"match[]": {`{room!="west"}`}}, 400, `{"status":"error","errorType":"bad_data","error":"match[] must contain at least one non-empty matcher"}`},
		{http.MethodGet, "/api/v1/labels", url.Values{"start": {"yesterday"}}, 400, `{"status":"error","errorType":"bad_data","error":"invalid parameter \"start\": invalid time value for 'start': cannot parse \"yesterday\" to a valid timestamp"}`},
		{http.MethodGet, "/api/v1/labels", url.Values{"start": {"2"}, "end": {"1"}}, 400, `{"status":"error","errorType":"bad_data","error":"end before start"}`},
		{http.MethodPost, "/api/v1/label/room/values", nil, 405, ""},
		{http.MethodDelete, series, nil, 405, ""},
	} {
		expectDiscovery(t, discoveryRequest(mux, tc.method, tc.path, tc.form, "demo"), tc.status, tc.want)
	}
	if len(calls) != 0 {
		t.Fatal("invalid request reached a backend")
	}
	form := url.Values{"match[]": {`{room=~"east"}`, `{room="east"}`}, "limit": {"1"}}
	expectDiscovery(t, discoveryRequest(mux, http.MethodPost, series, form, "demo"), 200,
		`{"status":"success","data":[{"__name__":"demo_temperature_celsius","room":"east"}]}`)
	form["match[]"] = []string{`{room=~"east"}`, `{room="west"}`}
	expectDiscovery(t, discoveryRequest(mux, http.MethodPost, series, form, "demo"), 422,
		`{"status":"error","errorType":"execution","error":"the query exceeded the max_series_query_limit limit (limit: 1) (err-mimir-max-series-query-limit)"}`)
}

func TestDiscoveryFederationAuthorizesBeforeReads(t *testing.T) {
	example := map[string]string{"__name__": "demo_temperature_celsius", "room": "east", "__tenant_id__": "local"}
	calls := make(chan discoveryCall, 16)
	store := discoveryStore(t, map[string][]discoveryRow{
		"demo": {{1000, 2000, example}}, "team": {{1000, 2000, example}}, "another": {{1000, 2000, example}},
	}, calls)
	const series = "/api/v1/series"
	noScope := discoveryAPI(t, DiscoveryOptions{}, []string{"demo", "team"}, store)
	mux := discoveryAPI(t, DiscoveryOptions{TenantFederationMaxTenants: 2}, []string{"demo", "team", "another"}, store)
	const unauthorized = `{"status":"error","errorType":"unauthorized","error":"tenant is not authorized"}`
	form := url.Values{"match[]": {"demo_temperature_celsius"}}
	expectDiscovery(t, discoveryRequest(noScope, http.MethodGet, series, form, "demo|team"), 401, unauthorized)
	for _, scope := range [][]string{nil, {"demo|outside"}, {"demo|"}, {"demo", "team"}, {"demo,team"}} {
		expectDiscovery(t, discoveryRequest(mux, http.MethodGet, series, form, scope...), 401, unauthorized)
	}
	expectDiscovery(t, discoveryRequest(mux, http.MethodGet, series, form, "demo|team|another"), 422,
		`{"status":"error","errorType":"execution","error":"too many tenant IDs present in the request. max: 2 actual: 3"}`)
	expectDiscovery(t, discoveryRequest(mux, http.MethodGet, "/api/v1/query", url.Values{"query": {"1"}}, "demo|team"), 401, unauthorized)
	expectDiscovery(t, discoveryRequest(mux, http.MethodGet, "/api/v1/user_stats", nil, "demo|team"), 401, unauthorized)
	if len(calls) != 0 {
		t.Fatal("unauthorized or oversized scope reached a backend")
	}
	form["match[]"] = []string{`demo_temperature_celsius{__tenant_id__!~"demo|outside",original___tenant_id__="local"}`}
	expectDiscovery(t, discoveryRequest(mux, http.MethodPost, series, form, "team|demo|team"), 200,
		`{"status":"success","data":[{"__name__":"demo_temperature_celsius","__tenant_id__":"team","original___tenant_id__":"local","room":"east"}]}`)
	if len(calls) != 1 {
		t.Fatalf("got %d backend calls, want 1", len(calls))
	}
	call := <-calls
	hasOriginalMatcher := slices.ContainsFunc(call.matchers, func(m *labels.Matcher) bool {
		return m.Name == "__tenant_id__" && m.Type == labels.MatchEqual && m.Value == "local"
	})
	if call.tenant != "team" || !call.federated || len(call.matchers) != 2 || !hasOriginalMatcher {
		t.Fatalf("incorrect tenant predicate pushdown %+v", call)
	}
	expectDiscovery(t, discoveryRequest(mux, http.MethodGet, "/api/v1/label/__tenant_id__/values", nil, "team|demo"), 200,
		`{"status":"success","data":["demo","team"]}`)
	if len(calls) != 0 {
		t.Fatal("virtual label values read from the backend")
	}
	expectDiscovery(t, discoveryRequest(mux, http.MethodGet, "/api/v1/labels", nil, "team|demo"), 200,
		`{"status":"success","data":["__name__","__tenant_id__","original___tenant_id__","room"]}`)
	expectDiscovery(t, discoveryRequest(mux, http.MethodGet, "/api/v1/label/original___tenant_id__/values", nil, "team|demo"), 200,
		`{"status":"success","data":["local"]}`)
	expectDiscovery(t, discoveryRequest(mux, http.MethodGet, "/api/v1/label/__tenant_id__/values", nil, "demo|demo"), 200,
		`{"status":"success","data":["local"]}`)
}

func TestDiscoveryHistoryWindowAndBackendErrors(t *testing.T) {
	calls := make(chan discoveryCall, 16)
	store := discoveryStore(t, nil, calls)
	mux := discoveryAPI(t, DiscoveryOptions{MaxQueryLookback: time.Hour}, []string{"demo"}, store)
	path := "/api/v1/labels"
	expectDiscovery(t, discoveryRequest(mux, http.MethodGet, path, url.Values{"start": {"1"}, "end": {"2"}}, "demo"), 200,
		`{"status":"success","data":[]}`)
	if len(calls) != 0 {
		t.Fatal("expired lookup contacted the backend")
	}
	before := time.Now().Add(-time.Hour).UnixMilli()
	expectDiscovery(t, discoveryRequest(mux, http.MethodGet, path, url.Values{"start": {"1"}}, "demo"), 200,
		`{"status":"success","data":[]}`)
	call := <-calls
	if call.start < before || call.start > time.Now().Add(-time.Hour).UnixMilli() {
		t.Fatalf("unexpected archive discovery bound %d", call.start)
	}

	for _, tc := range []struct {
		name, body, want   string
		status, wantStatus int
	}{
		{"missing discovery endpoint", "backend detail", `{"status":"error","errorType":"internal","error":"select backend returned HTTP 404"}`, 404, 500},
		{"backend timeout", "per-tenant limit exceeded: query_timeout (limit: request deadline)", `{"status":"error","errorType":"timeout","error":"context deadline exceeded"}`, 504, 503},
		{"backend series quota", "per-tenant limit exceeded: max_fetched_series_per_query (limit: 6)", `{"status":"error","errorType":"execution","error":"rpc error: code = Code(422) desc = expand series set: rpc error: code = Code(422) desc = the query exceeded the maximum number of series (limit: 6 series) (err-mimir-max-series-per-query). Consider reducing the time range and/or number of series selected by the query. One way to reduce the number of selected series is to add more label matchers to the query. Otherwise, to adjust the related per-tenant limit, configure -querier.max-fetched-series-per-query, or contact your service administrator."}`, 400, 422},
	} {
		t.Run(tc.name, func(t *testing.T) {
			failure := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				http.Error(w, tc.body, tc.status)
			}))
			t.Cleanup(failure.Close)
			api := discoveryAPI(t, DiscoveryOptions{}, []string{"demo"}, store, failure)
			expectDiscovery(t, discoveryRequest(api, http.MethodGet, "/api/v1/series",
				url.Values{"match[]": {"demo_temperature_celsius"}}, "demo"), tc.wantStatus, tc.want)
		})
	}
}

func TestDiscoveryUserStats(t *testing.T) {
	var calls atomic.Int64
	peer := func(body string) *httptest.Server {
		s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			calls.Add(1)
			if r.Method != http.MethodGet || r.URL.Path != "/prom/v1/user_stats" || r.Header.Get(TenantHeader) != "demo" {
				t.Errorf("unexpected stats request %s %s tenant %q", r.Method, r.URL.Path, r.Header.Get(TenantHeader))
			}
			_, _ = io.WriteString(w, body)
		}))
		t.Cleanup(s.Close)
		return s
	}
	left := peer(`{"ingestionRate":2.5,"numSeries":3,"APIIngestionRate":2,"RuleIngestionRate":0.5}`)
	right := peer(`{"ingestionRate":1,"numSeries":9,"APIIngestionRate":1,"RuleIngestionRate":0}`)
	mux := discoveryAPI(t, DiscoveryOptions{}, []string{"demo"}, left, right)
	const path = "/api/v1/user_stats"
	expectDiscovery(t, discoveryRequest(mux, http.MethodGet, path, nil, "other"), 401,
		`{"status":"error","errorType":"unauthorized","error":"tenant is not authorized"}`)
	expectDiscovery(t, discoveryRequest(mux, http.MethodPost, path, nil, "demo"), 405, "")
	expectDiscovery(t, discoveryRequest(mux, http.MethodGet, "/prometheus"+path, nil, "demo"), 404, "404 page not found\n")
	if calls.Load() != 0 {
		t.Fatal("unauthorized or unsupported stats request reached a backend")
	}
	expectDiscovery(t, discoveryRequest(mux, http.MethodGet, path, nil, "demo"), 200,
		`{"ingestionRate":3.5,"numSeries":12,"APIIngestionRate":3,"RuleIngestionRate":0.5}`)
	broken := discoveryAPI(t, DiscoveryOptions{}, []string{"demo"}, left, peer(`{"ingestionRate":`))
	expectDiscovery(t, discoveryRequest(broken, http.MethodGet, path, nil, "demo"), 500,
		`{"status":"error","errorType":"internal","error":"invalid stats backend response"}`)
}
