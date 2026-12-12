package promapi

import (
	"encoding/json"
	"io"
	"math"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/go-graphite/carbonapi/promapi/internal/promwire"
	"google.golang.org/protobuf/encoding/protowire"
)

type engineFixtureSeries struct {
	metric string
	labels []promwire.Label
	points []promwire.Sample
}

func engineCompatData() []engineFixtureSeries {
	point := []promwire.Sample{{Timestamp: 11000, Value: 1}}
	data := []engineFixtureSeries{
		{"demo_many", []promwire.Label{{Name: "key", Value: "clean"}}, point},
		{"demo_conflict", []promwire.Label{{Name: "key", Value: "used"}}, point},
		{"demo_one", []promwire.Label{{Name: "key", Value: "clean"}, {Name: "replica", Value: "a"}}, point},
		{"demo_one", []promwire.Label{{Name: "key", Value: "used"}, {Name: "replica", Value: "a"}}, point},
		{"demo_one", []promwire.Label{{Name: "key", Value: "used"}, {Name: "replica", Value: "b"}}, point},
		{"demo_window", nil, []promwire.Sample{
			{Timestamp: 10000, Value: 11}, {Timestamp: 10001, Value: math.Copysign(0, -1)},
			{Timestamp: 10500, Value: 3}, {Timestamp: 11000, Value: 4}, {Timestamp: 11500, Value: 5}, {Timestamp: 12500, Value: 8},
		}},
	}
	for i, zone := range []string{"a", "b", "b", "a", "c", "c"} {
		data = append(data, engineFixtureSeries{"demo_rank", []promwire.Label{
			{Name: "id", Value: string(rune('1' + i))}, {Name: "zone", Value: zone},
		}, point})
	}
	return data
}

// encodeEngineFixture emits only the samples inside the engine's inclusive
// fetch bounds. PromQL applies its own open-left window at every evaluation.
func encodeEngineFixture(data []engineFixtureSeries, request []byte, window rangeSplit) []byte {
	payload := []byte{0x08, 0x01}
	for i := len(data) - 1; i >= 0; i-- {
		input := data[i]
		matcher := fixtureBytes(nil, 1, []byte("__name__"))
		matcher = fixtureBytes(matcher, 2, []byte(input.metric))
		matcher = fixtureBytes(matcher, 3, []byte("="))
		if !strings.Contains(string(request), string(fixtureBytes(nil, 3, matcher))) {
			continue
		}
		var points []byte
		for _, p := range input.points {
			if p.Timestamp < window.start || p.Timestamp > window.end {
				continue
			}
			if p.Histogram != nil {
				point, err := p.Histogram.Marshal()
				if err != nil {
					panic(err)
				}
				payload[1] = 3
				points = fixtureBytes(points, 5, point)
				continue
			}
			point := protowire.AppendFixed64([]byte{9}, math.Float64bits(p.Value))
			point = protowire.AppendVarint(append(point, 16), uint64(p.Timestamp))
			points = fixtureBytes(points, 2, point)
		}
		if len(points) == 0 {
			continue
		}
		metric := promwire.Label{Name: "__name__", Value: input.metric}
		var series []byte
		for _, l := range append([]promwire.Label{metric}, input.labels...) {
			label := fixtureBytes(nil, 1, []byte(l.Name))
			label = fixtureBytes(label, 2, []byte(l.Value))
			series = fixtureBytes(series, 1, label)
		}
		payload = fixtureBytes(payload, 2, append(series, points...))
	}
	return payload
}

func engineFixtureBackend(t *testing.T, data []engineFixtureSeries) http.Handler {
	t.Helper()
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/prom/v1/select" || r.Header.Get(TenantHeader) != "demo" {
			t.Errorf("unexpected select request: %s %s", r.Method, r.URL.Path)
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
		w.Header().Set("Content-Type", promwire.ContentType)
		_, _ = w.Write(encodeEngineFixture(data, body, window))
	})
}

type engineRouteRequest struct {
	prefix   string
	endpoint string
	params   url.Values
}

func (r engineRouteRequest) serve(mux http.Handler) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodGet, r.prefix+"/api/v1/"+r.endpoint+"?"+r.params.Encode(), nil)
	req.Header.Set(TenantHeader, "demo")
	w := httptest.NewRecorder()
	mux.ServeHTTP(w, req)
	return w
}

func engineRouteAPI(t *testing.T, data []engineFixtureSeries, split time.Duration, mode string) *API {
	t.Helper()
	return engineRouteAPIWithOptions(t, data, split, FrontendOptions{Engine: mode})
}

func engineRouteAPIWithOptions(t *testing.T, data []engineFixtureSeries, split time.Duration, options FrontendOptions) *API {
	t.Helper()
	srv := httptest.NewServer(engineFixtureBackend(t, data))
	t.Cleanup(srv.Close)
	a, err := NewWithFrontendOptions(nil, []string{"demo"}, nil, split, DiscoveryOptions{}, QueryLimits{}, options)
	if err != nil {
		t.Fatal(err)
	}
	a.backends = []backend{{url: srv.URL, client: srv.Client()}}
	return a
}

func TestEngineRouteCompatibility(t *testing.T) {
	// Capture oracle: Mimir 3.0.1 direct querier and 24-hour query
	// frontend, with the input in engineCompatData. CarbonAPI retains
	// the existing experimental gates and the direct route preserves stored zero bits.
	type response struct {
		Status int
		Body   string
	}
	var rows []struct {
		Name, Endpoint, Query string
		Direct                response
		Frontend              *response
	}
	contents, err := os.ReadFile("testdata/engine-routes.json")
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(contents, &rows); err != nil {
		t.Fatal(err)
	}
	data := engineCompatData()
	for _, route := range []struct {
		prefix string
		split  time.Duration
		vary   string
	}{
		{"", 0, "Origin"},
		{"/prometheus", 24 * time.Hour, "Accept-Encoding"},
	} {
		t.Run(route.vary, func(t *testing.T) {
			mux := http.NewServeMux()
			engineRouteAPI(t, data, route.split, "prometheus").RegisterQueries(mux, "")
			for _, row := range rows {
				t.Run(row.Name, func(t *testing.T) {
					want := row.Direct
					if route.split != 0 && row.Frontend != nil {
						want = *row.Frontend
					}
					params := url.Values{"query": {row.Query}}
					switch row.Endpoint {
					case "query":
						params.Set("time", "11")
					case "query_range":
						params.Set("start", "11")
						params.Set("end", "12.61")
						params.Set("step", "0.7")
					}
					w := (engineRouteRequest{route.prefix, row.Endpoint, params}).serve(mux)
					wire, err := json.Marshal([]any{route.prefix, row.Name, w.Code, w.Header(), w.Body.String()})
					if err != nil {
						t.Fatal(err)
					}
					t.Logf("engine wire %s", wire)
					if w.Code != want.Status || w.Body.String() != want.Body {
						t.Fatalf("got HTTP %d %s, want HTTP %d %s", w.Code, w.Body, want.Status, want.Body)
					}
					vary := route.vary
					if row.Endpoint == "format_query" {
						vary = "Origin"
					}
					if w.Header().Get("Content-Type") != "application/json" || !slices.Equal(w.Header().Values("Vary"), []string{vary}) {
						t.Fatalf("unexpected response headers: %v", w.Header())
					}
				})
			}
		})
	}
}
