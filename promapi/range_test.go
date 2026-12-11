package promapi

import (
	"bytes"
	"fmt"
	"io"
	"maps"
	"math"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/go-graphite/carbonapi/promapi/internal/promwire"
	"github.com/go-graphite/carbonapi/zipper/types"
	"github.com/prometheus/prometheus/model/value"
	"google.golang.org/protobuf/encoding/protowire"
)

func rangeRequest(a *API, method string, params map[string]string, tenants ...string) *httptest.ResponseRecorder {
	return queryRequest(a.QueryRange, "/api/v1/query_range", method, params, tenants...)
}

func TestRangeHTTPContract(t *testing.T) {
	a, err := NewWithSplitInterval(nil, []string{"demo"}, nil, time.Second)
	if err != nil {
		t.Fatal(err)
	}
	base := map[string]string{"query": "1", "start": "1.125", "end": "2.5", "step": "500ms"}
	const success = `{"status":"success","data":{"resultType":"matrix","result":[{"metric":{},"values":[[1.125,"1"],[1.625,"1"],[2.125,"1"]]}]}}`
	for _, tc := range []struct {
		name, method, tenant string
		param, value         string
		status               int
		body                 string
	}{
		{name: "GET", method: http.MethodGet, tenant: "demo", status: 200, body: success},
		{name: "form POST", method: http.MethodPost, tenant: "demo", status: 200, body: success},
		{name: "RFC3339", method: http.MethodGet, tenant: "demo", param: "start", value: "1970-01-01T01:00:01.125+01:00", status: 200, body: success},
		{name: "unauthorized", method: http.MethodPost, tenant: "other", status: 401, body: `{"status":"error","errorType":"unauthorized","error":"tenant is not authorized"}`},
		{name: "bad step", method: http.MethodGet, tenant: "demo", param: "step", value: "abc", status: 400, body: `{"status":"error","errorType":"bad_data","error":"invalid parameter \"step\": cannot parse \"abc\" to a valid duration"}`},
		{name: "zero step", method: http.MethodGet, tenant: "demo", param: "step", value: "0", status: 400, body: `{"status":"error","errorType":"bad_data","error":"invalid parameter \"step\": zero or negative query resolution step widths are not accepted. Try a positive integer"}`},
		{name: "negative step", method: http.MethodGet, tenant: "demo", param: "step", value: "-0.1", status: 400, body: `{"status":"error","errorType":"bad_data","error":"invalid parameter \"step\": zero or negative query resolution step widths are not accepted. Try a positive integer"}`},
		{name: "submillisecond step", method: http.MethodGet, tenant: "demo", param: "step", value: "0.0009", status: 400, body: `{"status":"error","errorType":"bad_data","error":"invalid parameter \"step\": zero or negative query resolution step widths are not accepted. Try a positive integer"}`},
		{name: "end before start", method: http.MethodGet, tenant: "demo", param: "end", value: "1", status: 400, body: `{"status":"error","errorType":"bad_data","error":"invalid parameter \"end\": end timestamp must not be before start time"}`},
		{name: "resolution", method: http.MethodGet, tenant: "demo", param: "end", value: "5502", status: 400, body: `{"status":"error","errorType":"bad_data","error":"exceeded maximum resolution of 11,000 points per timeseries. Try decreasing the query resolution (?step=XX)"}`},
		{name: "missing start", method: http.MethodGet, tenant: "demo", param: "start", value: "", status: 400, body: `{"status":"error","errorType":"bad_data","error":"invalid parameter \"start\": cannot parse \"\" to a valid timestamp"}`},
		{name: "unrepresentable start", method: http.MethodGet, tenant: "demo", param: "start", value: "2500-01-01T00:00:00Z", status: 400, body: `{"status":"error","errorType":"bad_data","error":"invalid parameter \"start\": cannot parse \"2500-01-01T00:00:00Z\" to a valid timestamp"}`},
		{name: "bad timeout", method: http.MethodPost, tenant: "demo", param: "timeout", value: "later", status: 400, body: `{"status":"error","errorType":"bad_data","error":"invalid parameter \"timeout\": cannot parse \"later\" to a valid duration"}`},
		{name: "invalid expression type", method: http.MethodGet, tenant: "demo", param: "query", value: "demo_requests_total[1s]", status: 400, body: `{"status":"error","errorType":"bad_data","error":"invalid parameter \"query\": query expression produces a range vector, but expression for range queries must produce an instant vector or scalar"}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			params := maps.Clone(base)
			if tc.param != "" {
				params[tc.param] = tc.value
			}
			w := rangeRequest(a, tc.method, params, tc.tenant)
			if w.Code != tc.status || w.Body.String() != tc.body || w.Header().Get("Content-Type") != "application/json" {
				t.Fatalf("got %d %s %s\nwant %d application/json %s", w.Code, w.Header().Get("Content-Type"), w.Body, tc.status, tc.body)
			}
		})
	}
	w := rangeRequest(a, http.MethodGet, map[string]string{"query": "1", "start": "0", "end": "11000", "step": "1"}, "demo")
	if w.Code != http.StatusOK || strings.Count(w.Body.String(), `,"1"]`) != 11001 || !strings.Contains(w.Body.String(), `[11000,"1"]`) {
		t.Fatalf("resolution boundary: status %d, response size %d", w.Code, w.Body.Len())
	}
}

func TestRangeSplitMatchesWholeQuery(t *testing.T) {
	fixture := newRangeFixture(t, "demo_requests_total", 0)
	whole, split := fixture.api(t, 0), fixture.api(t, 10*time.Second)
	for _, tc := range []struct {
		name, query, start, end, step string
		windows                       []rangeSplit
	}{
		{"unaligned end and fractional step", "demo_requests_total", "8.125", "24.749", "2.5", []rangeSplit{{2126, 8125}, {4626, 18125}, {14626, 24749}}},
		{"rate across split", "rate(demo_requests_total[6500ms])", "8.125", "24.749", "2500ms", []rangeSplit{{1626, 8125}, {4126, 18125}, {14126, 24749}}},
		{"positive offset", "rate(demo_requests_total[6500ms] offset 1250ms)", "8.125", "24.749", "2.5", []rangeSplit{{376, 6875}, {2876, 16875}, {12876, 23499}}},
		{"negative offset", "rate(demo_requests_total[6500ms] offset -1250ms)", "8.125", "24.749", "2.5", []rangeSplit{{2876, 9375}, {5376, 19375}, {15376, 25999}}},
		{"aligned end", "demo_requests_total offset 1s", "8", "24", "2", []rangeSplit{{1001, 7000}, {3001, 17000}, {13001, 23000}}},
		{"across epoch", "demo_requests_total", "-1.25", "0.940", "0.5", []rangeSplit{{-7249, -250}, {-5749, 940}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			params := map[string]string{"query": tc.query, "start": tc.start, "end": tc.end, "step": tc.step, "lookback_delta": "6s"}
			want := rangeRequest(whole, http.MethodGet, params, "demo")
			if windows := fixture.takeWindows(); !reflect.DeepEqual(windows, []rangeSplit{{tc.windows[0].start, tc.windows[len(tc.windows)-1].end}}) {
				t.Fatalf("whole-query window %v", windows)
			}
			got := rangeRequest(split, http.MethodPost, params, "demo")
			if got.Code != 200 || want.Code != got.Code || !bytes.Equal(want.Body.Bytes(), got.Body.Bytes()) || strings.Contains(got.Body.String(), `"result":[]`) {
				t.Fatalf("split %d %s\nwhole %d %s", got.Code, got.Body, want.Code, want.Body)
			}
			if windows := fixture.takeWindows(); !reflect.DeepEqual(windows, tc.windows) {
				t.Fatalf("split windows %v, want %v", windows, tc.windows)
			}
		})
	}

	params := map[string]string{"query": "demo_requests_total", "start": "8", "end": "24", "step": "2", "limit": "1"}
	want := rangeRequest(whole, http.MethodGet, params, "demo")
	fixture.takeWindows()
	got := rangeRequest(split, http.MethodGet, params, "demo")
	if got.Code != 200 || want.Code != got.Code || !bytes.Equal(want.Body.Bytes(), got.Body.Bytes()) ||
		!strings.Contains(got.Body.String(), `"room":"alpine"`) || strings.Contains(got.Body.String(), `"room":"east"`) ||
		!strings.Contains(got.Body.String(), `"warnings":["results truncated due to limit"]`) {
		t.Fatalf("global limit: split %d %s\nwhole %d %s", got.Code, got.Body, want.Code, want.Body)
	}
	if windows := fixture.takeWindows(); len(windows) != 3 {
		t.Fatalf("limit bypassed splitting: %v", windows)
	}
}

func TestRangeSplitFallback(t *testing.T) {
	fixture := newRangeFixture(t, "demo_requests_total", 0)
	whole, split := fixture.api(t, 0), fixture.api(t, 10*time.Second)
	for _, query := range []string{
		"demo_requests_total @ start()", "demo_requests_total @ end() offset 1s", "demo_requests_total @ 11",
		"avg_over_time(demo_requests_total[5s:1s])", `rate({__name__=~"demo_requests_.*"}[5s])`,
		"sum(rate(demo_requests_total[6s]))", "rate(demo_requests_total[1s])",
	} {
		t.Run(query, func(t *testing.T) {
			params := map[string]string{"query": query, "start": "8", "end": "24", "step": "2"}
			want := rangeRequest(whole, http.MethodGet, params, "demo")
			wantWindows := fixture.takeWindows()
			got := rangeRequest(split, http.MethodGet, params, "demo")
			if want.Code != 200 || got.Code != want.Code || !bytes.Equal(want.Body.Bytes(), got.Body.Bytes()) {
				t.Fatalf("fallback %d %s\nwhole %d %s", got.Code, got.Body, want.Code, want.Body)
			}
			if windows := fixture.takeWindows(); len(wantWindows) != 1 || !reflect.DeepEqual(windows, wantWindows) {
				t.Fatalf("fallback windows %v, whole %v", windows, wantWindows)
			}
		})
	}
}

func TestRangeSplitFailureAndAnnotations(t *testing.T) {
	params := map[string]string{"query": "rate(demo_requests_total[6s])", "start": "8", "end": "24", "step": "2"}
	fixture := newRangeFixture(t, "demo_requests_total", 18000)
	w := rangeRequest(fixture.api(t, 10*time.Second), http.MethodGet, params, "demo")
	if w.Code != 500 || w.Body.String() != `{"status":"error","errorType":"internal","error":"expanding series: select backend returned HTTP 503"}` {
		t.Fatalf("split backend failure: %d %s", w.Code, w.Body)
	}
	if windows := fixture.takeWindows(); len(windows) != 2 || windows[1].end != 18000 {
		t.Fatalf("expected the second select to fail without a retry: %v", windows)
	}

	params["query"] = "rate( demo_temperature_celsius[6s] )"
	fixture = newRangeFixture(t, "demo_temperature_celsius", 0)
	want := rangeRequest(fixture.api(t, 0), http.MethodGet, params, "demo")
	fixture.takeWindows()
	got := rangeRequest(fixture.api(t, 10*time.Second), http.MethodGet, params, "demo")
	if want.Code != 200 || got.Code != want.Code || !bytes.Equal(want.Body.Bytes(), got.Body.Bytes()) || !strings.Contains(got.Body.String(), `"infos"`) {
		t.Fatalf("annotation fallback %d %s\nwhole %d %s", got.Code, got.Body, want.Code, want.Body)
	}
	if windows := fixture.takeWindows(); len(windows) != 2 || windows[0].end != 8000 || windows[1].end != 24000 {
		t.Fatalf("expected an annotated first part followed by whole evaluation: %v", windows)
	}
}

// The loopback backend uses invented counters with resets, a stale marker,
// and a series that becomes visible late. It only returns samples in the
// requested inclusive window, so the differential test depends on select bounds.
type rangeFixture struct {
	address string
	mu      sync.Mutex
	windows []rangeSplit
}

func newRangeFixture(t *testing.T, metric string, failEnd int64) *rangeFixture {
	t.Helper()
	f := &rangeFixture{}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/prom/v1/select" || r.Header.Get(TenantHeader) != "demo" || r.Header.Get("Content-Type") != promwire.ContentType {
			t.Error("received unexpected select request", r.Method, r.URL.Path, r.Header)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		body, err := io.ReadAll(r.Body)
		if err != nil {
			t.Error(err)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		window, err := decodeFixtureWindow(body)
		if err != nil {
			t.Error(err)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		f.mu.Lock()
		f.windows = append(f.windows, window)
		f.mu.Unlock()
		if failEnd != 0 && window.end == failEnd {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		w.Header().Set("Content-Type", promwire.ContentType)
		_, _ = w.Write(fixtureRangeResponse(metric, window))
	}))
	t.Cleanup(server.Close)
	f.address = server.URL
	return f
}

func (f *rangeFixture) api(t *testing.T, interval time.Duration) *API {
	t.Helper()
	groups := backendGroups(t, types.BackendV2{
		GroupName: "range", Protocol: "carbonapi_v3_pb", LBMethod: "roundrobin", Servers: []string{f.address},
	})
	a, err := NewWithSplitInterval([]string{f.address}, []string{"demo"}, groups, interval)
	if err != nil {
		t.Fatal(err)
	}
	return a
}

func (f *rangeFixture) takeWindows() []rangeSplit {
	f.mu.Lock()
	defer f.mu.Unlock()
	windows := f.windows
	f.windows = nil
	return windows
}

func decodeFixtureWindow(body []byte) (rangeSplit, error) {
	var window rangeSplit
	var count int
	for len(body) != 0 {
		num, kind, n := protowire.ConsumeTag(body)
		if n < 0 {
			return window, protowire.ParseError(n)
		}
		body = body[n:]
		n = protowire.ConsumeFieldValue(num, kind, body)
		if n < 0 {
			return window, protowire.ParseError(n)
		}
		if num == 4 || num == 5 {
			ts, size := protowire.ConsumeVarint(body[:n])
			if kind != protowire.VarintType || size != n {
				return window, fmt.Errorf("select bound %d has invalid type", num)
			}
			if num == 4 {
				window.start = int64(ts)
			} else {
				window.end = int64(ts)
			}
			count++
		}
		body = body[n:]
	}
	if count != 2 || window.start > window.end {
		return window, fmt.Errorf("invalid select window %+v", window)
	}
	return window, nil
}

func fixtureRangeResponse(metric string, window rangeSplit) []byte {
	payload := []byte{0x08, 0x01}
	// Reverse lexical order to test the result order independently of the wire.
	for i, room := range []string{"west", "east", "alpine"} {
		start := int64(-9000)
		if room == "alpine" {
			start = 19000
		}
		var series []byte
		for _, l := range []promwire.Label{{Name: "room", Value: room}, {Name: "__name__", Value: metric}} {
			label := fixtureBytes(nil, 1, []byte(l.Name))
			label = fixtureBytes(label, 2, []byte(l.Value))
			series = fixtureBytes(series, 1, label)
		}
		empty := true
		for ts := start; ts <= 31000; ts += 500 {
			if ts < window.start || ts > window.end {
				continue
			}
			bits := math.Float64bits(float64((ts-start)/500%19 + int64(i)))
			if room == "west" && ts == 10500 {
				bits = value.StaleNaN
			}
			sample := protowire.AppendFixed64(protowire.AppendTag(nil, 1, protowire.Fixed64Type), bits)
			sample = protowire.AppendVarint(protowire.AppendTag(sample, 2, protowire.VarintType), uint64(ts))
			series = fixtureBytes(series, 2, sample)
			empty = false
		}
		if !empty {
			payload = fixtureBytes(payload, 2, series)
		}
	}
	return payload
}

func fixtureBytes(out []byte, field protowire.Number, payload []byte) []byte {
	return protowire.AppendBytes(protowire.AppendTag(out, field, protowire.BytesType), payload)
}
