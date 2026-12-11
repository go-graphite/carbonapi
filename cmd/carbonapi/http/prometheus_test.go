package http

import (
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"testing"

	"github.com/ansel1/merry"
	"github.com/go-graphite/carbonapi/cmd/carbonapi/config"
	"github.com/go-graphite/carbonapi/promapi"
	"github.com/go-graphite/carbonapi/util/ctx"
	"github.com/go-graphite/carbonapi/zipper/types"
	pb "github.com/go-graphite/protocol/carbonapi_v3_pb"
	"github.com/gorilla/handlers"
	uuid "github.com/satori/go.uuid"
)

func TestPrometheusPreservesClassicRoutes(t *testing.T) {
	original, requests := config.Config, ApiMetrics.RequestsH
	t.Cleanup(func() {
		config.Config = original
		ApiMetrics.RequestsH = requests
	})
	ApiMetrics.RequestsH = initRequestsHistogram()
	config.Config.Prefix = "/metrics"
	config.Config.Expvar.Enabled = true
	config.Config.Expvar.PProfEnabled = true
	config.Config.Expvar.Listen = ""
	zipper := &captureFindContext{}
	if err := config.Config.SetZipper(zipper); err != nil {
		t.Fatal(err)
	}

	pass, log := []string{"X-Example-Pass"}, []string{"X-Example-Log"}
	classic, disabled := InitHandlers(pass, log), InitHandlers(pass, log)
	if err := RegisterPrometheus(disabled, config.Config.Prefix, config.PrometheusConfig{}, nil); err != nil {
		t.Fatal(err)
	}
	paths := []string{
		"/render", "/render/", "/metrics/find", "/metrics/find/", "/metrics/expand", "/metrics/expand/",
		"/info", "/info/", "/lb_check", "/version", "/version/", "/functions", "/functions/",
		"/tags", "/tags/", "/_internal/capabilities", "/_internal/capabilities/", "/",
		"/debug/vars", "/debug/pprof/heap", "/debug/pprof/profile", "/debug/pprof/symbol", "/debug/pprof/trace",
	}
	for _, path := range paths {
		path = config.Config.Prefix + path
		req := httptest.NewRequest(http.MethodGet, path, nil)
		for _, mux := range []*http.ServeMux{classic, disabled} {
			if _, pattern := mux.Handler(req); pattern != path {
				t.Errorf("%q is registered as %q", path, pattern)
			}
		}
	}

	// Exercise the server's outer middleware and the find route's context chain.
	serve := func(handler http.Handler, method, path, encoding string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, config.Config.Prefix+path, nil)
		req.Header.Set("Origin", "https://example.org")
		req.Header.Set("Accept-Encoding", encoding)
		if method == http.MethodOptions {
			req.Header.Set("Access-Control-Request-Method", http.MethodGet)
		}
		req.Header.Set("X-Forwarded-For", "192.0.2.1")
		req.Header.Set("X-Example-Pass", "passed")
		req.Header.Set("X-Example-Log", "logged")
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, req)
		return w
	}
	baseline := handlers.ProxyHeaders(handlers.CORS()(handlers.CompressHandler(classic)))
	configured := WrapHandlers(disabled)
	digest := sha256.New()
	snapshot := json.NewEncoder(digest)
	record := func(method, path, encoding string, w *httptest.ResponseRecorder) {
		t.Helper()
		if err := snapshot.Encode([]any{method, path, encoding, w.Code, w.Header(), w.Body.Bytes()}); err != nil {
			t.Fatal(err)
		}
	}
	for _, path := range []string{
		"/version", "/metrics/find?query=foo.bar&format=json", "/api/v1/query?query=1", "/api/v1/query_range",
		"/api/v1/series", "/api/v1/labels", "/api/v1/label/room/values", "/api/v1/user_stats", "/prometheus/api/v1/labels",
	} {
		want, got := serve(baseline, http.MethodGet, path, "gzip"), serve(configured, http.MethodGet, path, "gzip")
		if path == "/metrics/find?query=foo.bar&format=json" {
			// The classic find handler generates a UUID for each request.
			for _, response := range []*httptest.ResponseRecorder{want, got} {
				if _, err := uuid.FromString(response.Header().Get(ctx.HeaderUUIDAPI)); err != nil {
					t.Errorf("find returned an invalid request UUID: %v", err)
				}
			}
			if got.Header().Get(ctx.HeaderUUIDAPI) != zipper.uuid {
				t.Errorf("disabled find request UUID did not reach the backend")
			}
			want.Header().Del(ctx.HeaderUUIDAPI)
			got.Header().Del(ctx.HeaderUUIDAPI)
		}
		if got.Code != want.Code || !reflect.DeepEqual(got.Header(), want.Header()) || !bytes.Equal(got.Body.Bytes(), want.Body.Bytes()) {
			t.Errorf("%s changed with Prometheus disabled", path)
		}
		record(http.MethodGet, path, "gzip", got)
		if got.Header().Get("Content-Encoding") != "gzip" || got.Header().Get("Access-Control-Allow-Origin") != "*" {
			t.Errorf("%s missing classic gzip or CORS headers: %v", path, got.Header())
		}
		if path == "/api/v1/query?query=1" || path == "/api/v1/query_range" {
			r, err := gzip.NewReader(got.Body)
			if err != nil {
				t.Fatal(err)
			}
			body, err := io.ReadAll(r)
			_ = r.Close()
			if err != nil || !bytes.Equal(body, usageMsg) {
				t.Errorf("disabled endpoint returned %q, %v; want classic usage body", body, err)
			}
		}
	}
	if zipper.passed != "passed" || zipper.logged != "logged" {
		t.Errorf("find middleware context = %+v", zipper)
	}

	t.Run("with Prometheus enabled", func(t *testing.T) {
		mux := http.NewServeMux()
		upstream := "http://127.0.0.1:19090"
		cfg := config.PrometheusConfig{Enabled: true, Backends: []string{upstream}, AllowedTenants: []string{"demo"}}
		if err := RegisterPrometheus(mux, config.Config.Prefix, cfg, []types.BackendServer{queryBackend{address: upstream}}); err != nil {
			t.Fatal(err)
		}
		configured := WithPrometheus(WrapHandlers(InitHandlers(pass, log)), mux)
		for _, path := range []string{
			"/", "/version", "/lb_check", "/render", "/metrics/find?query=foo.bar&format=json",
			"/metrics/expand?query=foo.bar", "/info", "/unknown", "/api/v1/unknown",
		} {
			for _, method := range []string{http.MethodGet, http.MethodOptions} {
				for _, encoding := range []string{"identity", "gzip", "deflate"} {
					want, got := serve(baseline, method, path, encoding), serve(configured, method, path, encoding)
					if want.Header().Get(ctx.HeaderUUIDAPI) != "" {
						for _, response := range []*httptest.ResponseRecorder{want, got} {
							if _, err := uuid.FromString(response.Header().Get(ctx.HeaderUUIDAPI)); err != nil {
								t.Fatal(err)
							}
							response.Header().Del(ctx.HeaderUUIDAPI)
						}
					}
					if got.Code != want.Code || !reflect.DeepEqual(got.Header(), want.Header()) || !bytes.Equal(got.Body.Bytes(), want.Body.Bytes()) {
						t.Errorf("%s %s with %s changed: old %d %v, new %d %v", method, path, encoding, want.Code, want.Header(), got.Code, got.Header())
					}
					record(method, path, encoding, got)
				}
			}
		}

		req := httptest.NewRequest(http.MethodGet, config.Config.Prefix+"/prometheus/api/v1/query?query=1&time=1", nil)
		req.Header.Set(promapi.TenantHeader, "demo")
		req.Header.Set("Origin", "https://example.org")
		req.Header.Set("Accept-Encoding", "gzip")
		w := httptest.NewRecorder()
		configured.ServeHTTP(w, req)
		if w.Code != http.StatusOK || w.Header().Get("Vary") != "Accept-Encoding" || w.Header().Get("Content-Encoding") != "" {
			t.Errorf("frontend did not receive its own middleware: %d %v %s", w.Code, w.Header(), w.Body)
		}
	})
	// Snapshot of the same routes with upstream Gorilla handlers v1.5.2.
	// Each row includes the status, complete header map and raw entity.
	const stockWire = "bc1ad7ce4370dced1d90deb3c5c2e743415ff42721615cb2c28d80112cbd61a7"
	if got := fmt.Sprintf("%x", digest.Sum(nil)); got != stockWire {
		t.Fatalf("classic wire digest %s, want %s", got, stockWire)
	}
	t.Logf("classic route wire SHA-256 %s", stockWire)
}

type captureFindContext struct {
	mockCarbonZipper
	passed, logged, uuid string
}

func (z *captureFindContext) Find(c context.Context, req pb.MultiGlobRequest) (*pb.MultiGlobResponse, *types.Stats, merry.Error) {
	z.passed = ctx.GetPassHeaders(c)["X-Example-Pass"]
	z.logged = ctx.GetLogHeaders(c)["X-Example-Log"]
	z.uuid = ctx.GetUUID(c)
	return z.mockCarbonZipper.Find(c, req)
}

func TestEnabledPrometheusRouteRequiresTenant(t *testing.T) {
	mux := http.NewServeMux()
	upstream := "http://127.0.0.1:19090"
	cfg := config.PrometheusConfig{Enabled: true, Backends: []string{upstream}, AllowedTenants: []string{"demo"}}
	if err := RegisterPrometheus(mux, "/metrics", cfg, nil); err == nil {
		t.Fatal("enabled with missing upstream")
	}
	if err := RegisterPrometheus(mux, "/metrics", cfg, []types.BackendServer{queryBackend{address: upstream}}); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		method string
		path   string
		tenant string
		status int
	}{
		{http.MethodGet, "/metrics/api/v1/query?query=1&time=1", "demo", 200},
		{http.MethodGet, "/metrics/api/v1/query?query=1&time=1", "other", 401},
		{http.MethodPut, "/metrics/api/v1/query", "demo", 405},
		{http.MethodGet, "/metrics/api/v1/query_range?query=1&start=0&end=2&step=1", "demo", 200},
		{http.MethodGet, "/metrics/api/v1/query_range", "other", 401},
		{http.MethodPut, "/metrics/api/v1/query_range", "demo", 405},
		{http.MethodGet, "/metrics/api/v1/series", "demo", 400},
		{http.MethodGet, "/metrics/api/v1/series", "other", 401},
		{http.MethodPost, "/metrics/api/v1/labels?start=invalid", "demo", 400},
		{http.MethodGet, "/metrics/api/v1/label/room/values?limit=-1", "demo", 400},
		{http.MethodGet, "/metrics/prometheus/api/v1/labels", "other", 401},
		{http.MethodGet, "/metrics/api/v1/user_stats", "other", 401},
		{http.MethodGet, "/api/v1/series", "demo", 404},
		{http.MethodGet, "/api/v1/query_range", "demo", 404},
		{http.MethodGet, "/api/v1/query", "demo", 404},
	} {
		req := httptest.NewRequest(tc.method, tc.path, nil)
		req.Header.Set(promapi.TenantHeader, tc.tenant)
		w := httptest.NewRecorder()
		mux.ServeHTTP(w, req)
		if w.Code != tc.status {
			t.Errorf("%s %s tenant %q: got %d %s, want status %d", tc.method, tc.path, tc.tenant, w.Code, w.Body, tc.status)
		}
	}
}

type queryBackend struct {
	types.BackendServer
	address string
}

func (b queryBackend) Backends() []string               { return []string{b.address} }
func (queryBackend) PrometheusHTTPClient() *http.Client { return http.DefaultClient }
