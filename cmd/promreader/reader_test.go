package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/go-graphite/carbonapi/promapi"
	"github.com/go-graphite/go-carbon/prom"
	"github.com/golang/snappy"
	"github.com/prometheus/prometheus/prompb"
)

const sealedConfig = `
[common]
max-cpu = 2
[whisper]
enabled = false
[tcp]
enabled = false
[udp]
enabled = false
[pickle]
enabled = false
[grpc]
enabled = false
[carbonlink]
enabled = false
[buckyd]
enabled = false
[dump]
enabled = false
[carbonserver]
enabled = true
listen = %q
request-timeout = "2s"
[v2]
enabled = true
prom-read-only = true
%s
`

const fixtureTenant = "example.team"

func writeConfig(t *testing.T, dir, filename, content string) string {
	t.Helper()
	path := filepath.Join(dir, filename)
	if err := os.WriteFile(path, []byte(content), 0600); err != nil {
		t.Fatal(err)
	}
	return path
}

func fixtureRoot(t *testing.T) string {
	t.Helper()
	path, err := filepath.Abs("testdata")
	if err != nil {
		t.Fatal(err)
	}
	return path
}

func TestReaderConfig(t *testing.T) {
	dir := t.TempDir()
	const valid = "listen: '127.0.0.1:0'\nprefix: /metrics\nprometheus:\n  allowed_tenants: [example.team]\n"
	for _, tc := range []struct{ name, content, want string }{
		{"valid", valid + "  engine: strict\n  query_timeout: 2s\n  split_queries_by_interval: 24h\n", ""},
		{"unknown key", valid + "  backends: ['http://localhost']\n", "backends"},
		{"duration", valid + "  query_timeout: invalid\n", "invalid"},
		{"prefix", strings.Replace(valid, "/metrics", "/{name}", 1), "prefix"},
		{"tenant", strings.Replace(valid, fixtureTenant, "a|b", 1), "invalid tenant"},
		{"empty scope", strings.Replace(valid, fixtureTenant, "", 1), "allowed_tenants"},
		{"empty listen", strings.Replace(valid, "127.0.0.1:0", "", 1), "listen"},
		{"multiple documents", valid + "---\n{}\n", "single YAML document"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg, err := loadConfig(writeConfig(t, dir, "reader.yaml", tc.content))
			if tc.want == "" {
				if err != nil || cfg.Prometheus.Engine != "strict" || cfg.Prometheus.Timeout != 2*time.Second ||
					cfg.Prometheus.SplitQueriesByInterval != 24*time.Hour {
					t.Fatalf("config = %+v, %v", cfg, err)
				}
			} else if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("loadConfig returned %v, want %q", err, tc.want)
			}
		})
	}
}

func TestReaderParseCacheConfig(t *testing.T) {
	dir := t.TempDir()
	const config = "listen: '127.0.0.1:0'\nprometheus:\n  allowed_tenants: [example.team]\n"
	for _, tt := range []struct {
		name, options string
		want          promapi.ParseCacheOptions
	}{
		{name: "strict default", options: "  engine: strict\n", want: promapi.ParseCacheOptions{MaxEntries: 1024, MaxBytes: 8 << 20}},
		{name: "strict disabled", options: "  engine: strict\n  parse_cache: {max_entries: 0, max_bytes: 0}\n"},
		{name: "strict override", options: "  engine: strict\n  parse_cache: {max_entries: 32, max_bytes: 4096}\n", want: promapi.ParseCacheOptions{MaxEntries: 32, MaxBytes: 4096}},
		{name: "parallel", options: "  engine: parallel\n"},
		{name: "default engine"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			cfg, err := loadConfig(writeConfig(t, dir, "reader.yaml", config+tt.options))
			if err != nil {
				t.Fatal(err)
			}
			if got := cfg.Prometheus.ParseCache; got != tt.want {
				t.Fatalf("parse cache = %+v, want %+v", got, tt.want)
			}
		})
	}
}

func TestSealedBackendConfig(t *testing.T) {
	dir := t.TempDir()
	local := fmt.Sprintf("prom-parts-path = %q", fixtureRoot(t))
	const s3 = `
[v2.prom-parts-s3]
bucket = "test-bucket"
endpoint = "http://127.0.0.1:9876"
region = "us-east-1"
path-style = true
[v2.prom-parts-s3.manifests]
fixture = "0000000000000000000000000000000000000000000000000000000000000001"
`
	for _, tc := range []struct{ name, text, want string }{
		{"local", fmt.Sprintf(sealedConfig, "127.0.0.1:0", local), ""},
		{"s3", fmt.Sprintf(sealedConfig, "[::1]:0", s3), ""},
		{"both sources", fmt.Sprintf(sealedConfig, "127.0.0.1:0", local+s3), "mutually exclusive"},
		{"no sealed mode", strings.Split(fmt.Sprintf(sealedConfig, "127.0.0.1:0", local), "[v2]")[0], "explicit sealed"},
		{"wildcard listener", fmt.Sprintf(sealedConfig, "0.0.0.0:0", local), "loopback"},
		{"writer", strings.Replace(fmt.Sprintf(sealedConfig, "127.0.0.1:0", local), "[tcp]\nenabled = false", "[tcp]\nenabled = true", 1), "disabling"},
		{"history", fmt.Sprintf(sealedConfig, "127.0.0.1:0", local+"\n[v2.prom-history.tenants.example]\nfile-bucket = "+fmt.Sprintf("%q", dir)), "explicit sealed"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := sealedBackend(writeConfig(t, dir, "carbon.conf", tc.text))
			if tc.want == "" && err != nil || tc.want != "" && (err == nil || !strings.Contains(err.Error(), tc.want)) {
				t.Fatalf("sealedBackend returned %v, want %q", err, tc.want)
			}
		})
	}
}

func TestSealedSeriesLimitHTTPDifferential(t *testing.T) {
	maxCPU := runtime.GOMAXPROCS(0)
	t.Cleanup(func() { runtime.GOMAXPROCS(maxCPU) })
	storage := fmt.Sprintf("prom-parts-path = %q", fixtureRoot(t)) + "\n[v2.prom-query]\nmax_fetched_series_per_query = 1\n"
	config := writeConfig(t, t.TempDir(), "carbon.conf", fmt.Sprintf(sealedConfig, "127.0.0.1:0", storage))
	app, err := sealedBackend(config)
	if err != nil {
		t.Fatal(err)
	}
	if err := app.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(app.Stop)
	wire := &http.Transport{}
	t.Cleanup(wire.CloseIdleConnections)
	local := localSelectTransport{selectRows: app.Carbonserver.SelectInProcess, wire: wire}
	address := "http://" + app.Carbonserver.HTTPListener().Addr().String()
	const want = `{"status":"error","errorType":"execution","error":"rpc error: code = Code(422) desc = expand series set: rpc error: code = Code(422) desc = the query exceeded the maximum number of series (limit: 1 series) (err-mimir-max-series-per-query). Consider reducing the time range and/or number of series selected by the query. One way to reduce the number of selected series is to add more label matchers to the query. Otherwise, to adjust the related per-tenant limit, configure -querier.max-fetched-series-per-query, or contact your service administrator."}`
	for _, tc := range []struct {
		name      string
		transport http.RoundTripper
	}{{"in-process", local}, {"HTTP", wire}} {
		t.Run(tc.name, func(t *testing.T) {
			api, err := promapi.NewWithBackendTransport(address, tc.transport, []string{fixtureTenant}, 0,
				promapi.DiscoveryOptions{}, promapi.QueryLimits{}, promapi.FrontendOptions{Engine: "strict"})
			if err != nil {
				t.Fatal(err)
			}
			query := url.QueryEscape(`{__name__=~".+"}`)
			r := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/api/v1/query?query="+query+"&time=0.005", nil)
			r.Header.Set(promapi.TenantHeader, fixtureTenant)
			w := httptest.NewRecorder()
			readerHandler(api, "").ServeHTTP(w, r)
			if w.Code != http.StatusUnprocessableEntity || w.Body.String() != want {
				t.Fatalf("got %d %s, want 422 %s", w.Code, w.Body, want)
			}
		})
	}
}

func TestSelectHTTPDifferential(t *testing.T) {
	maxCPU := runtime.GOMAXPROCS(0)
	t.Cleanup(func() { runtime.GOMAXPROCS(maxCPU) })
	const frontend = "listen: '127.0.0.1:0'\nprefix: /metrics\nprometheus:\n  allowed_tenants: [example.team]\n  engine: strict\n  split_queries_by_interval: 0s\n"
	cfg, err := loadConfig(writeConfig(t, t.TempDir(), "reader.yaml", frontend))
	if err != nil {
		t.Fatal(err)
	}
	instant := func(query, at string) string {
		return "/api/v1/query?query=" + url.QueryEscape(query) + "&time=" + at
	}
	const rangeMean = `avg(gamma * 0.1
		or label_replace(gamma * 0.2, "id", "b", "", "")
		or label_replace(gamma * 0.3, "id", "c", "", ""))`
	const groupedSubquery = `sum_over_time((sum by (id) (
		label_replace(gamma, "id", "a", "__name__", "gamma")
		or label_replace(gamma, "id", "b", "__name__", "gamma")))[3ms:1ms])`
	const emptyRatio = `sum(increase(gamma[20ms])) /
		(sum(increase(gamma[20ms])) + sum(increase(missing[20ms])))`
	meanPath := "/api/v1/query_range?query=" + url.QueryEscape(rangeMean) + "&start=0.004&end=0.005&step=0.001"
	for _, source := range []string{"local", "s3"} {
		t.Run(source, func(t *testing.T) {
			storage := fmt.Sprintf("prom-parts-path = %q", fixtureRoot(t))
			if source == "s3" {
				storage = fixtureS3(t)
			}
			config := writeConfig(t, t.TempDir(), "carbon.conf", fmt.Sprintf(sealedConfig, "127.0.0.1:0", storage))
			app, err := sealedBackend(config)
			if err != nil {
				t.Fatal(err)
			}
			if err := app.Start(); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(app.Stop)
			base := "http://" + app.Carbonserver.HTTPListener().Addr().String()
			wire := &http.Transport{}
			t.Cleanup(wire.CloseIdleConnections)
			local := localSelectTransport{selectRows: app.Carbonserver.SelectInProcess, wire: wire}
			var typed, offers, evaluated, chunkReads int
			start := func(transport http.RoundTripper, frontend promapi.FrontendOptions) *promapi.API {
				t.Helper()
				p := cfg.Prometheus
				api, err := promapi.NewWithBackendTransport(base, transport, p.AllowedTenants, p.SplitQueriesByInterval, p.DiscoveryOptions, p.QueryLimits, frontend)
				if err != nil {
					t.Fatal(err)
				}
				return api
			}
			candidate := readerHandler(start(roundTripFunc(func(r *http.Request) (*http.Response, error) {
				if r.Header.Get(prom.SelectAggregateHeader) == prom.SelectRangePushdownMode {
					offers++
				}
				res, err := local.RoundTrip(r)
				if err == nil {
					if _, ok := res.Body.(promapi.SelectRows); ok {
						typed++
						if r.Header.Get(prom.SelectChunksHeader) == "xor" {
							chunkReads++
						}
					}
					if _, ok := res.Body.(promapi.SelectRangeRows); ok {
						evaluated++
					}
				}
				return res, err
			}), cfg.Prometheus.FrontendOptions), cfg.Prefix)
			reference := http.NewServeMux()
			referenceAPI := start(wire, promapi.FrontendOptions{Engine: "strict"})
			referenceAPI.RegisterQueries(reference, cfg.Prefix)
			referenceAPI.RegisterDiscovery(reference, cfg.Prefix)
			referenceAPI.RegisterControl(reference, cfg.Prefix)
			for _, tc := range []struct {
				name, path, tenant, encoding, marker string
				status                               int
				route                                selectRoute
			}{
				{"instant", "/api/v1/query?query=gamma&time=0.004", fixtureTenant, "", "1.25", 200, routeTyped},
				{"range", "/api/v1/query_range?query=gamma&start=0.004&end=0.005&step=0.001", fixtureTenant, "", "+Inf", 200, routeTyped},
				{"ungrouped range join offer", instant("last_over_time(gamma[20ms]) / last_over_time(gamma[20ms])", "0.005"), fixtureTenant, "", "NaN", 200, routeEvaluated},
				{"grouped range offer", instant("sum(last_over_time(gamma[20ms]))", "0.005"), fixtureTenant, "", "+Inf", 200, routeEvaluated},
				{"empty join suppresses unused annotations", instant(emptyRatio, "0.005"), fixtureTenant, "", `"result":[]}}`, 200, routeEvaluated},
				{"annotation from first equivalent expression", instant("increase(gamma[20ms]) /\n increase(gamma[20ms])", "0.005"), fixtureTenant, "", `\"gamma\" (1:10)`, 200, routeEvaluated},
				{"grouped range mean", meanPath, fixtureTenant, "", `"0.25"`, 200, routeTyped},
				{"grouped subquery order", instant(groupedSubquery, "0.004"), fixtureTenant, "", `"id":"b"},"value":[0.004,"1.25"]},{"metric":{"id":"a"`, 200, routeTyped},
				{"stale and signed zero", "/api/v1/query?query=alpha%5B20ms%5D&time=0.011", fixtureTenant, "", "NaN", 200, routeTyped},
				{"series", "/api/v1/series?match%5B%5D=gamma&start=0&end=1", fixtureTenant, "", "gamma", 200, routeTyped},
				{"label values", "/api/v1/label/__name__/values?start=0&end=1", fixtureTenant, "gzip", "", 200, routeOther},
				{"frontend", "/prometheus/api/v1/query?query=gamma&time=0.004", fixtureTenant, "gzip, identity;q=0", "", 200, routeTyped},
				{"build info", "/api/v1/status/buildinfo", fixtureTenant, "", "Grafana Mimir", 200, routeOther},
				{"frontend build info", "/prometheus/api/v1/status/buildinfo", fixtureTenant, "", "Grafana Mimir", 200, routeOther},
				{"invalid query", "/api/v1/query?query=%28&time=1", fixtureTenant, "", "parse error", 400, routeOther},
				{"unauthorized", "/api/v1/query?query=gamma&time=0.004", "other", "", "", 401, routeOther},
			} {
				t.Run(tc.name, func(t *testing.T) {
					request := func(h http.Handler) *httptest.ResponseRecorder {
						r := httptest.NewRequestWithContext(t.Context(), http.MethodGet, cfg.Prefix+tc.path, nil)
						r.Header.Set(promapi.TenantHeader, tc.tenant)
						r.Header.Set("Accept-Encoding", tc.encoding)
						w := httptest.NewRecorder()
						h.ServeHTTP(w, r)
						return w
					}
					before, beforeOffers, beforeEvaluated := typed, offers, evaluated
					got, want := request(candidate), request(reference)
					route := routeOther
					if evaluated > beforeEvaluated {
						route = routeEvaluated
					} else if typed > before {
						route = routeTyped
					} else if offers > beforeOffers {
						route = routeOffer
					}
					if got.Code != tc.status || want.Code != got.Code || !bytes.Equal(got.Body.Bytes(), want.Body.Bytes()) ||
						got.Header().Get("Content-Encoding") != want.Header().Get("Content-Encoding") ||
						!strings.Contains(got.Body.String(), tc.marker) || route != tc.route {
						t.Fatalf("typed %d %q (route %d, want %d), wire %d %q", got.Code, got.Body, route, tc.route, want.Code, want.Body)
					}
				})
			}
			t.Run("streamed XOR", func(t *testing.T) {
				raw, err := (&prompb.ReadRequest{
					Queries: []*prompb.Query{{StartTimestampMs: 1, EndTimestampMs: 11,
						Matchers: []*prompb.LabelMatcher{{Name: "__name__", Value: "gamma"}}}},
					AcceptedResponseTypes: []prompb.ReadRequest_ResponseType{prompb.ReadRequest_STREAMED_XOR_CHUNKS},
				}).Marshal()
				if err != nil {
					t.Fatal(err)
				}
				read := func(h http.Handler) *httptest.ResponseRecorder {
					r := httptest.NewRequestWithContext(t.Context(), http.MethodPost, cfg.Prefix+"/api/v1/read",
						bytes.NewReader(snappy.Encode(nil, raw)))
					r.Header.Set(promapi.TenantHeader, fixtureTenant)
					r.Header.Set("Content-Encoding", "snappy")
					w := httptest.NewRecorder()
					h.ServeHTTP(w, r)
					return w
				}
				before := chunkReads
				got, want := read(candidate), read(reference)
				if got.Code != 200 || got.Code != want.Code || !bytes.Equal(got.Body.Bytes(), want.Body.Bytes()) ||
					got.Header().Get("Content-Type") != want.Header().Get("Content-Type") || chunkReads <= before {
					t.Fatalf("typed remote read %d %x (%d chunk reads), wire %d %x", got.Code, got.Body, chunkReads-before, want.Code, want.Body)
				}
			})
		})
	}
}

// selectRoute records which response path the candidate exercised.
type selectRoute int

const (
	routeOther selectRoute = iota
	routeTyped
	routeOffer
	routeEvaluated
)

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func fixtureS3(t *testing.T) string {
	t.Helper()
	t.Setenv("AWS_ACCESS_KEY_ID", "fixture-key")
	t.Setenv("AWS_SECRET_ACCESS_KEY", "fixture-secret")
	t.Setenv("AWS_SESSION_TOKEN", "")
	inventory := filepath.Join(fixtureRoot(t), "prometheus", "imported", "00000000000000000000000001")
	part := filepath.Join(inventory, "part-000000000000-000000000003")
	objects := make(map[string][]byte)
	put := func(kind, path string) string {
		t.Helper()
		data, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		digest := fmt.Sprintf("%x", sha256.Sum256(data))
		key := fmt.Sprintf("/test-bucket/prom-pub-v1/%x/%s/%s", "fixture", kind, digest)
		objects[key] = data
		return digest
	}
	put("data", filepath.Join(part, "data.part"))
	put("index", filepath.Join(part, "index.bin"))
	put("descriptor", filepath.Join(part, "descriptor.json"))
	pin := put("manifest", filepath.Join(inventory, "block.json"))
	s3 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		data, ok := objects[r.URL.Path]
		if !ok {
			http.NotFound(w, r)
			return
		}
		http.ServeContent(w, r, "", time.Time{}, bytes.NewReader(data))
	}))
	t.Cleanup(s3.Close)
	return fmt.Sprintf(`
[v2.prom-parts-s3]
bucket = "test-bucket"
endpoint = %q
region = "us-east-1"
path-style = true
startup-timeout = "2s"
request-timeout = "2s"
[v2.prom-parts-s3.manifests]
fixture = %q
`, s3.URL, pin)
}

func TestReaderStartupAndClose(t *testing.T) {
	maxCPU := runtime.GOMAXPROCS(0)
	t.Cleanup(func() { runtime.GOMAXPROCS(maxCPU) })
	tcpAddress := func() string {
		t.Helper()
		conn, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		defer conn.Close()
		return conn.Addr().String()
	}
	dir := t.TempDir()
	frontend, backend := tcpAddress(), tcpAddress()
	reader := writeConfig(t, dir, "reader.yaml", fmt.Sprintf("listen: %q\nprometheus:\n  allowed_tenants: [%s]\n", frontend, fixtureTenant))
	store := writeConfig(t, dir, "carbon.conf", fmt.Sprintf(sealedConfig, backend, fmt.Sprintf("prom-parts-path = %q", fixtureRoot(t))))
	serverCtx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() { done <- run(serverCtx, reader, store) }()
	ctx, deadline := context.WithTimeout(t.Context(), 3*time.Second)
	defer deadline()
	t.Cleanup(func() {
		cancel()
		select {
		case err := <-done:
			if err != nil {
				t.Errorf("run: %v", err)
			}
		case <-time.After(2 * time.Second):
			t.Error("frontend did not stop after cancellation")
		}
		for _, addr := range []string{frontend, backend} {
			listener, err := net.Listen("tcp", addr)
			if err != nil {
				t.Errorf("listener %s was not released: %v", addr, err)
			} else {
				listener.Close()
			}
		}
	})
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://"+frontend+"/ready", nil)
	if err != nil {
		t.Fatal(err)
	}
	client := &http.Client{Timeout: 250 * time.Millisecond}
	defer client.CloseIdleConnections()
	ticker := time.NewTicker(5 * time.Millisecond)
	defer ticker.Stop()
	for {
		res, err := client.Do(req)
		if err == nil {
			res.Body.Close()
			if res.StatusCode != http.StatusOK {
				t.Fatalf("readiness status = %d", res.StatusCode)
			}
			return
		}
		select {
		case <-ctx.Done():
			t.Fatalf("reader failed to start: %v", err)
		case <-ticker.C:
		}
	}
}

func TestTypedDeclineReplaysBodyOverHTTP(t *testing.T) {
	const payload = "select request"
	calls := 0
	transport := localSelectTransport{
		selectRows: func(w http.ResponseWriter, r *http.Request) (*prom.SelectResponse, *prom.LimitError) {
			calls++
			body, err := io.ReadAll(r.Body)
			if err != nil || string(body) != payload || r.RequestURI != prom.SelectPath {
				t.Fatalf("typed request %s %q: %v", r.RequestURI, body, err)
			}
			w.WriteHeader(http.StatusOK)
			return nil, nil
		},
		wire: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			calls++
			defer r.Body.Close()
			body, err := io.ReadAll(r.Body)
			if err != nil || string(body) != payload || r.RequestURI != "" {
				t.Fatalf("wire request %s %q: %v", r.RequestURI, body, err)
			}
			return &http.Response{StatusCode: http.StatusOK, Body: http.NoBody}, nil
		}),
	}
	req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, "http://127.0.0.1"+prom.SelectPath, strings.NewReader(payload))
	if err != nil {
		t.Fatal(err)
	}
	res, err := transport.RoundTrip(req)
	if err != nil || res.StatusCode != http.StatusOK || calls != 2 {
		t.Fatalf("response %v, %v, calls %d", res, err, calls)
	}
	res.Body.Close()
}
