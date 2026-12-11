package promapi

import (
	"bytes"
	"compress/gzip"
	"compress/zlib"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"

	"github.com/go-graphite/carbonapi/zipper/types"
)

func controlTestMux(t *testing.T, options FrontendOptions, handlers ...http.HandlerFunc) *http.ServeMux {
	t.Helper()
	var urls []string
	var groups []types.BackendServer
	for _, handler := range handlers {
		server := httptest.NewServer(handler)
		t.Cleanup(server.Close)
		urls = append(urls, server.URL)
		groups = append(groups, demandTestBackend{server: server})
	}
	api, err := NewWithFrontendOptions(urls, []string{"demo"}, groups, 0, DiscoveryOptions{}, QueryLimits{}, options)
	if err != nil {
		t.Fatal(err)
	}
	mux := http.NewServeMux()
	api.RegisterQueries(mux, "")
	api.RegisterControl(mux, "")
	return mux
}

func TestMimirControlGoldens(t *testing.T) {
	// Captured against the official Mimir 3.0.1 binary with an empty head.
	raw, err := os.ReadFile("testdata/control-mimir-3.0.1.json")
	if err != nil {
		t.Fatal(err)
	}
	var cases []struct {
		Name, Method, Path, Tenant, Form, Accept, ContentType, Encoding, Body string
		Status                                                                int
	}
	if err := json.Unmarshal(raw, &cases); err != nil {
		t.Fatal(err)
	}
	if len(cases) == 0 {
		t.Fatal("empty control goldens")
	}
	mux := controlTestMux(t, FrontendOptions{
		Cardinality: CardinalityOptions{Enabled: true},
		BuildInfo: BuildInfo{
			Revision: "ded396d5", Branch: "HEAD", GoVersion: "go1.25.4",
			Features: BuildInfoFeatures{
				RulerConfigAPI: "true", AlertmanagerConfigAPI: "true", QuerySharding: "false", FederatedRules: "false",
			},
		},
	}, func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || r.URL.Path != "/prom/v1/cardinality" || r.Header.Get(TenantHeader) != "demo" {
			t.Errorf("unexpected backend request: %s %s", r.Method, r.URL)
		}
		switch r.URL.Query().Get("mode") {
		case "active", "inmemory", "combined":
		default:
			t.Errorf("unexpected head mode: %s", r.URL)
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, "[]")
	})
	for _, tc := range cases {
		t.Run(tc.Name, func(t *testing.T) {
			request := httptest.NewRequest(tc.Method, tc.Path, strings.NewReader(tc.Form))
			if tc.Method == http.MethodPost {
				request.Header.Set("Content-Type", "application/x-www-form-urlencoded")
			}
			if tc.Tenant != "" {
				request.Header.Set(TenantHeader, tc.Tenant)
			}
			request.Header.Set("Accept-Encoding", tc.Accept)
			recorder := httptest.NewRecorder()
			mux.ServeHTTP(recorder, request)
			// Compare entity bytes after HTTP decoding and check
			// Content-Encoding separately below.
			body := recorder.Body.Bytes()
			switch {
			case tc.Method == http.MethodHead:
				body = nil
			case tc.Encoding == "gzip":
				body = decodeControlBody(t, gzipReader, body)
			case tc.Encoding == "deflate":
				body = decodeControlBody(t, zlib.NewReader, body)
			}
			want := []byte(tc.Body)
			if recorder.Code != tc.Status || recorder.Header().Get("Content-Type") != tc.ContentType ||
				recorder.Header().Get("Content-Encoding") != tc.Encoding || !bytes.Equal(body, want) {
				t.Fatalf("got %d %q %q %q, want %d %q %q %q",
					recorder.Code, recorder.Header().Get("Content-Type"), recorder.Header().Get("Content-Encoding"), body,
					tc.Status, tc.ContentType, tc.Encoding, want)
			}
		})
	}
}

func gzipReader(r io.Reader) (io.ReadCloser, error) {
	return gzip.NewReader(r)
}

func decodeControlBody(t *testing.T, open func(io.Reader) (io.ReadCloser, error), body []byte) []byte {
	t.Helper()
	r, err := open(bytes.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	data, err := io.ReadAll(r)
	if err != nil {
		t.Fatal(err)
	}
	return data
}

func TestCardinalityHeadRows(t *testing.T) {
	const prefix = "/prometheus/api/v1/cardinality/"
	backend := func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		var rows string
		switch r.URL.Query().Get("mode") {
		case "combined":
			rows = `[{"labels":{"__name__":"demo_total","zone":"east"}},{"labels":{"__name__":"demo_other","zone":"east"},"active":true}]`
		case "inmemory":
			rows = `[{"labels":{"__name__":"demo_total","zone":"east"}},{"labels":{"__name__":"demo_other","zone":"east"}}]`
		case "active":
			rows = `[{"labels":{"__name__":"demo_other","zone":"east"},"active":true,"histogram_buckets":2}]`
		default:
			t.Errorf("unexpected head mode: %s", r.URL)
		}
		_, _ = io.WriteString(w, rows)
	}
	mux := controlTestMux(t, FrontendOptions{Cardinality: CardinalityOptions{Enabled: true}}, backend, backend)
	for _, tc := range []struct{ path, body string }{
		{"label_names?count_method=active&selector=demo_total", `{"label_values_count_total":1,"label_names_count":1,"cardinality":[{"label_name":"zone","label_values_count":1}]}`},
		{"label_values?label_names%5B%5D=zone&label_names%5B%5D=zone&selector=demo_total", `{"series_count_total":2,"labels":[{"label_name":"zone","label_values_count":1,"series_count":2,"cardinality":[{"label_value":"east","series_count":2}]}]}`},
		{"active_series?selector=demo_other", `{"data":[{"__name__":"demo_other","zone":"east"}]}`},
		{"active_native_histogram_metrics?selector=demo_other", `{"data":[{"metric":"demo_other","series_count":1,"bucket_count":2,"avg_bucket_count":2,"min_bucket_count":2,"max_bucket_count":2}]}`},
	} {
		t.Run(tc.path, func(t *testing.T) {
			r := httptest.NewRequest(http.MethodGet, prefix+tc.path, nil)
			r.Header.Set(TenantHeader, "demo")
			w := httptest.NewRecorder()
			mux.ServeHTTP(w, r)
			if w.Code != http.StatusOK || w.Body.String() != tc.body {
				t.Fatalf("got %d %s, want 200 %s", w.Code, w.Body, tc.body)
			}
		})
	}
}

func TestCardinalityIsScopedAndBounded(t *testing.T) {
	backend := func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `[{"labels":{"__name__":"demo_total"},"active":true}]`)
	}
	for _, tc := range []struct {
		name, path, tenant, body string
		enabled                  bool
		status                   int
	}{
		{"disabled", "label_names", "demo", "cardinality analysis is disabled for the tenant: demo\n", false, 400},
		{"unknown tenant", "label_names", "other", `{"status":"error","errorType":"unauthorized","error":"tenant is not authorized"}`, true, 401},
		{"label buffer limit", "label_names", "demo", "size of distinct label names and values is greater than 10 bytes\n", true, 500},
		{"active series buffer limit", "active_series?selector=demo_total", "demo", "response too large: try increasing the requested shard count\n", true, 413},
	} {
		t.Run(tc.name, func(t *testing.T) {
			mux := controlTestMux(t, FrontendOptions{
				Cardinality: CardinalityOptions{Enabled: tc.enabled, MaxLabelResultsBytes: 10, MaxActiveSeriesBytes: 10},
			}, backend)
			r := httptest.NewRequest(http.MethodGet, "/api/v1/cardinality/"+tc.path, nil)
			r.Header.Set(TenantHeader, tc.tenant)
			w := httptest.NewRecorder()
			mux.ServeHTTP(w, r)
			if w.Code != tc.status || w.Body.String() != tc.body {
				t.Fatalf("got %d %q, want %d %q", w.Code, w.Body, tc.status, tc.body)
			}
		})
	}
}
