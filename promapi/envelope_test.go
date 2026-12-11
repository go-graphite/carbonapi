package promapi

import (
	"bytes"
	"compress/gzip"
	"compress/zlib"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/go-graphite/carbonapi/promapi/internal/promwire"
	"github.com/go-graphite/carbonapi/zipper/types"
	"github.com/prometheus/prometheus/model/labels"
	"github.com/prometheus/prometheus/promql"
	"google.golang.org/protobuf/encoding/protowire"
)

type envelopeFixture struct {
	Name            string
	Path            string
	Method          string
	Params          map[string]string
	Headers         map[string]string
	Status          int
	Body            string
	ResponseHeaders map[string]string
	Root            bool
	Raw             []byte
	Padding         int
}

// The wire fixture represents the same two short series as the recording.
// It does not expose a second PromQL implementation to the test.
func envelopeStore(t *testing.T) *httptest.Server {
	t.Helper()
	payload := mustHex(t, scalarResponseHex)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/prom/v1/user_stats" {
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"ingestionRate":0,"numSeries":2,"APIIngestionRate":0,"RuleIngestionRate":0}`)
			return
		}
		data, err := io.ReadAll(r.Body)
		if err != nil {
			t.Error(err)
			return
		}
		window, err := decodeFixtureWindow(data)
		if err != nil {
			t.Error(err)
			return
		}
		w.Header().Set("Content-Type", promwire.ContentType)
		result := []byte{8, 1}
		if window.end < 1000010 || window.start > 1000100 {
			_, _ = w.Write(result)
			return
		}
		switch r.URL.Path {
		case "/prom/v1/labels":
			result = wireString(wireString(result, 3, "__name__"), 3, "room")
		case "/prom/v1/label_values":
			result = wireString(wireString(result, 3, "east"), 3, "west")
		case "/prom/v1/select":
			if bytes.Contains(data, []byte("demo_temperature_celsius")) {
				if !bytes.Contains(data, []byte("series")) {
					result = payload
				} else {
					for _, room := range []string{"east", "west"} {
						var series []byte
						for _, l := range []labels.Label{{Name: "__name__", Value: "demo_temperature_celsius"}, {Name: "room", Value: room}} {
							label := wireString(wireString(nil, 1, l.Name), 2, l.Value)
							series = protowire.AppendBytes(protowire.AppendTag(series, 1, protowire.BytesType), label)
						}
						result = protowire.AppendBytes(protowire.AppendTag(result, 2, protowire.BytesType), series)
					}
				}
			}
		default:
			t.Error("unexpected backend path", r.URL.Path)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		_, _ = w.Write(result)
	}))
	t.Cleanup(server.Close)
	return server
}

func envelopeAPI(t *testing.T, server *httptest.Server, limits QueryLimits, split time.Duration) *http.ServeMux {
	t.Helper()
	groups := backendGroups(t, types.BackendV2{
		GroupName: "envelopes", Protocol: "carbonapi_v3_pb", LBMethod: "roundrobin", Servers: []string{server.URL},
	})
	api, err := NewWithQueryLimits([]string{server.URL}, []string{"demo"}, groups, split, DiscoveryOptions{}, limits)
	if err != nil {
		t.Fatal(err)
	}
	mux := http.NewServeMux()
	api.RegisterQueries(mux, "")
	api.RegisterDiscovery(mux, "")
	return mux
}

func TestMimirHTTPEnvelope(t *testing.T) {
	server := envelopeStore(t)
	for _, profile := range []struct {
		name, mount string
		limits      QueryLimits
		split       time.Duration
	}{
		{"frontend", "/prometheus", QueryLimits{MaxTotalLength: 2 * time.Hour}, 24 * time.Hour},
		{"direct", "", QueryLimits{}, 0},
		{"limits", "/prometheus", QueryLimits{MaxPartialLength: 10 * time.Minute, MaxFetchedSeries: 1}, 24 * time.Hour},
		{"size", "/prometheus", QueryLimits{}, 24 * time.Hour},
		{"policy", "/prometheus", QueryLimits{}, 24 * time.Hour},
		{"timeout-direct", "", QueryLimits{Timeout: time.Nanosecond}, 0},
		{"timeout-front", "/prometheus", QueryLimits{Timeout: time.Nanosecond}, 24 * time.Hour},
	} {
		t.Run(profile.name, func(t *testing.T) {
			if profile.name == "size" && testing.Short() {
				t.Skip("full worker result; TestQueryResponseSizeBoundary covers the cutoff in short mode")
			}
			raw, err := os.ReadFile("testdata/envelopes-" + profile.name + ".json")
			if err != nil {
				t.Fatal(err)
			}
			var rows []envelopeFixture
			if err := json.Unmarshal(raw, &rows); err != nil {
				t.Fatal(err)
			}
			mux := envelopeAPI(t, server, profile.limits, profile.split)
			for _, row := range rows {
				t.Run(row.Name, func(t *testing.T) {
					testEnvelope(t, mux, profile.mount, row)
				})
			}
		})
	}
}

func testEnvelope(t *testing.T, mux *http.ServeMux, mount string, row envelopeFixture) {
	t.Helper()
	form := make(url.Values)
	for key, value := range row.Params {
		if key == "query" && row.Padding > 0 {
			value = strings.ReplaceAll(value, "{{padding}}", strings.Repeat("x", row.Padding))
		}
		form.Set(key, value)
	}
	if row.Root {
		mount = ""
	}
	path := mount + "/api/v1/" + row.Path
	var body io.Reader
	if row.Method == http.MethodPost {
		body = strings.NewReader(form.Encode())
	} else if len(form) > 0 {
		path += "?" + form.Encode()
	}
	req := httptest.NewRequest(row.Method, path, body)
	for key, value := range row.Headers {
		req.Header.Set(key, value)
	}
	w := httptest.NewRecorder()
	mux.ServeHTTP(w, req)
	for _, header := range []string{
		"vary", "content-type", "content-encoding", "access-control-allow-headers",
		"access-control-allow-methods", "access-control-allow-origin", "access-control-expose-headers",
	} {
		if got, want := w.Header().Get(header), row.ResponseHeaders[header]; got != want {
			t.Errorf("%s = %q, want %q", header, got, want)
		}
	}
	encoding := w.Header().Get("Content-Encoding")
	if row.Raw != nil && !bytes.Equal(w.Body.Bytes(), row.Raw) {
		t.Logf("%s frame differs (CarbonAPI %d bytes, Mimir %d bytes); comparing decoded entity", encoding, w.Body.Len(), len(row.Raw))
	}
	var result io.Reader = w.Body
	var decoded io.ReadCloser
	var decodeErr error
	switch encoding {
	case "gzip":
		decoded, decodeErr = gzip.NewReader(w.Body)
	case "deflate":
		decoded, decodeErr = zlib.NewReader(w.Body)
	}
	if decodeErr != nil {
		t.Fatal(decodeErr)
	}
	if decoded != nil {
		defer decoded.Close()
		result = decoded
	}
	got, err := io.ReadAll(result)
	if err != nil {
		t.Fatal(err)
	}
	if w.Code != row.Status || !bytes.Equal(got, []byte(row.Body)) {
		t.Errorf("got %d %s\nwant %d %s", w.Code, got, row.Status, row.Body)
	}
}

func TestQueryResponseSizeBoundary(t *testing.T) {
	// Reuse a single label value to exercise the 100 MiB cutoff without
	// allocating a discarded response or staging production samples.
	label := strings.Repeat("x", 64<<10)
	sample := promql.Sample{Metric: labels.FromStrings("example", label), T: 1000, F: 1}
	vector := make(promql.Vector, 1600)
	for i := range vector {
		vector[i] = sample
	}
	if size := queryResponseSize(vector[:1599], nil, nil); size >= maxResponseSize {
		t.Fatalf("shorter result should fit, got %d bytes", size)
	}
	const workerSize = 104904093
	if size := queryResponseSize(vector, nil, nil); size != workerSize {
		t.Fatalf("worker message size = %d, want %d", size, workerSize)
	}
	w := httptest.NewRecorder()
	(&API{}).writeQueryResult(w, &promql.Result{Value: vector}, "demo_total", 0, queryJSON, true, true, nil)
	want := fmt.Sprintf(`{"status":"error","errorType":"too_large_entry","error":"response larger than the max message size (%d vs 104857600)"}`, workerSize)
	if w.Code != 413 || w.Body.String() != want {
		t.Fatalf("got %d %s, want 413 %s", w.Code, w.Body, want)
	}
}

func TestQueryErrorTypeFromStore(t *testing.T) {
	for _, test := range []struct {
		name, storeBody, kind string
		storeStatus, status   int
	}{
		{"known timeout", backendQueryTimeout, "timeout", 504, 503},
		{"known series limit", "per-tenant limit exceeded: max_fetched_series_per_query (limit: 2)", "execution", 422, 422},
		{"upstream failure", "private diagnostic", "internal", 503, 500},
	} {
		t.Run(test.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				http.Error(w, test.storeBody, test.storeStatus)
			}))
			t.Cleanup(server.Close)
			mux := envelopeAPI(t, server, QueryLimits{}, 0)
			req := httptest.NewRequest(http.MethodGet, "/api/v1/query?query=demo_total&time=1000", nil)
			req.Header.Set(TenantHeader, "demo")
			w := httptest.NewRecorder()
			mux.ServeHTTP(w, req)
			var body response
			if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
				t.Fatal(err)
			}
			if w.Code != test.status || body.ErrorType != test.kind {
				t.Errorf("got %d %s, want %d %s", w.Code, w.Body, test.status, test.kind)
			}
			if strings.Contains(w.Body.String(), "private diagnostic") {
				t.Error("backend diagnostic leaked into public response")
			}
		})
	}
}

func TestConfiguredQueryLimits(t *testing.T) {
	store := envelopeStore(t)
	for _, test := range []struct {
		name, path, kind string
		limits           QueryLimits
	}{
		{
			name: "points", path: "query_range?query=1&start=1000&end=1002&step=1",
			limits: QueryLimits{MaxPoints: 2}, kind: "max_points_per_query",
		},
		{
			name: "evaluation samples", path: "query_range?query=vector(1)&start=1000&end=1002&step=1",
			limits: QueryLimits{MaxSamples: 1}, kind: "query processing would load too many samples into memory in query execution",
		},
		{
			name: "selector span", path: "query?query=rate(demo_temperature_celsius%5B4m%5D)&time=1000",
			limits: QueryLimits{MaxLength: 3 * time.Minute}, kind: "max_query_length",
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			mux := envelopeAPI(t, store, test.limits, 24*time.Hour)
			req := httptest.NewRequest(http.MethodGet, "/prometheus/api/v1/"+test.path, nil)
			req.Header.Set(TenantHeader, "demo")
			w := httptest.NewRecorder()
			mux.ServeHTTP(w, req)
			var body response
			if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
				t.Fatal(err)
			}
			if w.Code != http.StatusUnprocessableEntity || body.ErrorType != "execution" ||
				!strings.Contains(body.Error, test.kind) {
				t.Errorf("got %d %s, want 422 %s", w.Code, w.Body, test.kind)
			}
		})
	}
}

func TestQueryCancellation(t *testing.T) {
	mux := envelopeAPI(t, envelopeStore(t), QueryLimits{}, 0)
	r := httptest.NewRequest(http.MethodGet, "/api/v1/query?query=1&time=1000", nil)
	r.Header.Set(TenantHeader, "demo")
	ctx, cancel := context.WithCancel(r.Context())
	cancel()
	w := httptest.NewRecorder()
	mux.ServeHTTP(w, r.WithContext(ctx))
	if w.Code != 499 || w.Body.String() != `{"status":"error","errorType":"canceled","error":"context canceled"}` {
		t.Fatalf("got %d %s", w.Code, w.Body)
	}
}
