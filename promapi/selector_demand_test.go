package promapi

import (
	"bytes"
	"encoding/hex"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"sync"
	"testing"
	"time"

	"github.com/go-graphite/carbonapi/promapi/internal/promwire"
	"github.com/go-graphite/carbonapi/zipper/types"
)

type demandTestBackend struct {
	types.BackendServer
	server *httptest.Server
}

func (b demandTestBackend) Backends() []string { return []string{b.server.URL} }

func (b demandTestBackend) PrometheusHTTPClient() *http.Client { return b.server.Client() }

func demandTestAPI(t *testing.T, mode string, split time.Duration, handler http.Handler) *API {
	t.Helper()
	server := httptest.NewServer(handler)
	t.Cleanup(server.Close)
	api, err := NewWithFrontendOptions([]string{server.URL}, []string{"demo"},
		[]types.BackendServer{demandTestBackend{server: server}}, split, DiscoveryOptions{}, QueryLimits{}, FrontendOptions{Engine: mode})
	if err != nil {
		t.Fatal(err)
	}
	return api
}

type selectTestRequest struct {
	method, path, body string
	header             http.Header
}

func readSelectTestRequest(t *testing.T, r *http.Request) selectTestRequest {
	t.Helper()
	body, err := io.ReadAll(r.Body)
	if err != nil {
		t.Error(err)
	}
	r.Body = io.NopCloser(bytes.NewReader(body))
	return selectTestRequest{r.Method, r.URL.Path, hex.EncodeToString(body), r.Header.Clone()}
}

func TestStrictSelectorDemand(t *testing.T) {
	const advertise = "aligned-bounds, source-series"
	for _, tc := range []struct {
		name, query   string
		legacy, bound int64
		end           int64
		advertise     string
		downgrade     bool
	}{
		{"legacy", `max_over_time(demo_window{z!="x",a=~".*",z!="x",a!~"bad"}[2s:700ms])`, -290999, -290999, 11000, "", false},
		{"alignment only", `max_over_time(demo_window{z!="x",a=~".*",z!="x",a!~"bad"}[2s:700ms])`, -290999, -290899, 11000, "aligned-bounds", false},
		{"source only", `max_over_time(demo_window{z!="x",a=~".*",z!="x",a!~"bad"}[2s:700ms])`, -290999, -290999, 11000, "source-series", false},
		{"offset", `max_over_time(demo_window{z!="x",a=~".*",z!="x",a!~"bad"}[2s:700ms] offset 100ms)`, -291099, -290899, 10900, advertise, false},
		{"negative pre-epoch", `max_over_time(demo_window{z!="x",a=~".*",z!="x",a!~"bad"}[2s:700ms] @ 1.5)`, -300499, -299999, 1500, advertise, false},
		{"declined", `max_over_time(demo_window{z!="x",a=~".*",z!="x",a!~"bad"}[2s:700ms])`, -290999, -290899, 11000, advertise, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var mu sync.Mutex
			var recorded []selectTestRequest
			fixture := engineFixtureBackend(t, strictEngineData())
			api := demandTestAPI(t, "strict", 0, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				mu.Lock()
				defer mu.Unlock()
				recorded = append(recorded, readSelectTestRequest(t, r))
				if tc.downgrade && len(recorded) == 2 {
					// The decline must be handled before the body is decoded or mapped to an API error.
					http.Error(w, "unconfirmed endpoint", http.StatusBadRequest)
					return
				}
				if !tc.downgrade || len(recorded) == 1 {
					w.Header().Set(selectCapabilitiesHeader, tc.advertise)
				}
				fixture.ServeHTTP(w, r)
			}))
			mux := http.NewServeMux()
			api.RegisterQueries(mux, "")
			request := strictFixtureRequest("", "query", tc.query)
			baseline, candidate := request.serve(mux), request.serve(mux)
			if baseline.Code != 200 || candidate.Code != baseline.Code || candidate.Body.String() != baseline.Body.String() {
				t.Fatalf("first %d %s, second %d %s", baseline.Code, baseline.Body, candidate.Code, candidate.Body)
			}
			mu.Lock()
			defer mu.Unlock()
			wantLen := 2
			if tc.downgrade {
				wantLen++
			}
			if len(recorded) != wantLen {
				t.Fatalf("got %d requests, want %d", len(recorded), wantLen)
			}
			req := promwire.SelectRequest{Tenant: "demo", Start: tc.legacy, End: tc.end, Matchers: []promwire.Matcher{
				{Name: "z", Type: "!=", Value: "x"}, {Name: "a", Type: "=~", Value: ".*"},
				{Name: "z", Type: "!=", Value: "x"}, {Name: "a", Type: "!~", Value: "bad"},
				{Name: "__name__", Type: "=", Value: "demo_window"},
			}}
			legacy, enhanced := recorded[0], recorded[1]
			if want := hex.EncodeToString(promwire.EncodeSelectRequest(req)); legacy.body != want {
				t.Fatalf("C11 wire body\n got %s\nwant %s", legacy.body, want)
			}
			req.Start = tc.bound
			wantHeader := legacy.header.Clone()
			if tc.advertise == "source-series" || tc.advertise == advertise {
				wantHeader.Set("X-Prom-Select-Metadata", "chunks")
			}
			want := selectTestRequest{http.MethodPost, "/prom/v1/select", hex.EncodeToString(promwire.EncodeSelectRequest(req)), wantHeader}
			if !reflect.DeepEqual(enhanced, want) {
				t.Errorf("enhanced request\n got %#v\nwant %#v", enhanced, want)
			}
			if tc.downgrade && !reflect.DeepEqual(recorded[2], legacy) {
				t.Errorf("downgrade request %#v, want exact C11 request %#v", recorded[2], legacy)
			}
		})
	}
}

func TestStrictNegotiatedSelectorError(t *testing.T) {
	for _, mode := range []string{"prometheus", "strict"} {
		t.Run(mode, func(t *testing.T) {
			start := make(chan struct{}, 1)
			api := demandTestAPI(t, mode, 0, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set(selectCapabilitiesHeader, "source-series")
				select {
				case start <- struct{}{}:
					w.Header().Set("Content-Type", promwire.ContentType)
					_, _ = w.Write([]byte{0x08, 0x01})
				default:
					if got := r.Header.Get("X-Prom-Select-Metadata"); (got == "chunks") != (mode == "strict") {
						t.Errorf("%s metadata = %q", mode, got)
					}
					http.Error(w, backendQueryTimeout, http.StatusGatewayTimeout)
				}
			}))
			mux := http.NewServeMux()
			api.RegisterQueries(mux, "")
			query := strictFixtureRequest("", "query", "demo_window")
			if got := query.serve(mux); got.Code != 200 {
				t.Fatalf("warm-up %d %s", got.Code, got.Body)
			}
			got := query.serve(mux)
			const want = `{"status":"error","errorType":"timeout","error":"query timed out (query_timeout)"}`
			if got.Code != 503 || got.Body.String() != want {
				t.Fatalf("got %d %s, want 503 %s", got.Code, got.Body, want)
			}
		})
	}
}
