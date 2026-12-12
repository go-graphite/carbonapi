package promapi

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/prometheus/prometheus/promql"
	"github.com/prometheus/prometheus/promql/parser"
)

func TestStrictEngineSelection(t *testing.T) {
	for _, mode := range []string{"", "prometheus", "parallel", "strict"} {
		name := mode
		if name == "" {
			name = "default"
		}
		t.Run(name, func(t *testing.T) {
			a := engineRouteAPI(t, strictEngineData(), 0, mode)
			q := queryable{tenant: "demo", backends: a.backends, limits: a.limits}
			for _, ranged := range []bool{false, true} {
				query, err := newStrictTestQuery(t.Context(), a.engine, q, "avg(demo_precise)", ranged)
				if err != nil {
					t.Fatal(err)
				}
				if usesStrict(query) != (mode == "strict") {
					t.Fatalf("engine mode %q selected strict=%v", mode, usesStrict(query))
				}
				query.Close()
			}
		})
	}
	if err := (FrontendOptions{Engine: "unknown"}).Validate(); err == nil {
		t.Fatal("an unknown engine mode was accepted")
	}
}

func TestStrictEngineRouteDifferential(t *testing.T) {
	type wire struct {
		Status int
		Body   string
	}
	var rows []struct {
		Name, Endpoint, Query      string
		Direct, Frontend           wire
		StockDirect, StockFrontend *wire
	}
	fixture, err := os.ReadFile("testdata/strict-engine-routes.json")
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(fixture, &rows); err != nil {
		t.Fatal(err)
	}
	if len(rows) == 0 {
		t.Fatal("strict differential has no requests")
	}
	// Strict expectations are the Mimir 3.0.1 loopback response bodies. The
	// two trim operators use the corresponding stock Prometheus responses.
	for _, route := range []struct {
		name, prefix string
		split        time.Duration
	}{
		{"direct", "", 0}, {"frontend", "/prometheus", 24 * time.Hour},
	} {
		for _, variant := range []struct {
			name    string
			options FrontendOptions
			passes  int
		}{
			{"prometheus", FrontendOptions{Engine: "prometheus"}, 1},
			{"strict", FrontendOptions{Engine: "strict"}, 1},
			{"strict-cache", FrontendOptions{Engine: "strict", ParseCache: ParseCacheOptions{MaxEntries: 128, MaxBytes: 1 << 20}}, 2},
		} {
			mux := http.NewServeMux()
			engineRouteAPIWithOptions(t, strictEngineData(), route.split, variant.options).RegisterQueries(mux, "")
			for _, row := range rows {
				t.Run(route.name+"/"+variant.name+"/"+row.Name, func(t *testing.T) {
					want, stock := row.Direct, row.StockDirect
					if route.split != 0 {
						want, stock = row.Frontend, row.StockFrontend
					}
					if variant.options.Engine == "prometheus" && stock != nil {
						want = *stock
					}
					req := strictFixtureRequest(route.prefix, row.Endpoint, row.Query)
					for pass := range variant.passes {
						got := req.serve(mux)
						if got.Code != want.Status || got.Body.String() != want.Body {
							t.Fatalf("pass %d: got HTTP %d %s, want HTTP %d %s", pass+1, got.Code, got.Body, want.Status, want.Body)
						}
					}
				})
			}
		}
	}
}

func TestStrictEngineDefersEmptyRightRead(t *testing.T) {
	for _, mode := range []string{"prometheus", "strict"} {
		t.Run(mode, func(t *testing.T) {
			a, err := NewWithFrontendOptions(nil, []string{"demo"}, nil, 0, DiscoveryOptions{}, QueryLimits{}, FrontendOptions{Engine: mode})
			if err != nil {
				t.Fatal(err)
			}
			var rightReads atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				body, err := io.ReadAll(r.Body)
				if err != nil {
					t.Error(err)
					http.Error(w, "fixture read failed", http.StatusInternalServerError)
					return
				}
				if strings.Contains(string(body), "demo_right") {
					rightReads.Add(1)
					http.Error(w, "fixture store unavailable", http.StatusServiceUnavailable)
					return
				}
				w.Header().Set("Content-Type", "application/x-carbon-prometheus-protobuf")
				_, _ = w.Write([]byte{8, 1})
			}))
			defer srv.Close()
			a.backends = []backend{{url: srv.URL, client: srv.Client()}}
			mux := http.NewServeMux()
			a.RegisterQueries(mux, "")
			const failure = `{"status":"error","errorType":"internal","error":"expanding series: select backend returned HTTP 503"}`
			for _, expression := range []string{"demo_empty and demo_right", "demo_empty unless demo_right"} {
				before := rightReads.Load()
				got := strictFixtureRequest("", "query", expression).serve(mux)
				code, body, reads := 500, failure, int32(1)
				if mode == "strict" {
					code, body, reads = 200, `{"status":"success","data":{"resultType":"vector","result":[]}}`, 0
				}
				if got.Code != code || got.Body.String() != body || rightReads.Load()-before != reads {
					t.Fatalf("%q: got HTTP %d %s and %d right reads, want HTTP %d %s and %d reads", expression, got.Code, got.Body, rightReads.Load()-before, code, body, reads)
				}
			}
			// With the broken backend on the left, its error remains terminal.
			got := strictFixtureRequest("", "query", "demo_right and demo_empty").serve(mux)
			if got.Code != 500 || got.Body.String() != failure {
				t.Fatalf("left storage error: HTTP %d %s", got.Code, got.Body)
			}
		})
	}
}

func TestStrictEngineUnsupportedFallback(t *testing.T) {
	a := engineRouteAPI(t, strictEngineData(), 0, "strict")
	q := queryable{tenant: "demo", backends: a.backends, limits: a.limits}
	// Exercise the evaluator's fallback even for syntax the HTTP parser gates.
	options := promql.EngineOpts{
		Parser: parser.NewParser(parser.Options{
			EnableExperimentalFunctions: true, ExperimentalDurationExpr: true,
			EnableExtendedRangeSelectors: true, EnableBinopFillModifiers: true,
		}),
		MaxSamples: maxSamples, Timeout: maxQueryTime, LookbackDelta: defaultLookback,
		EnableAtModifier: true, EnableNegativeOffset: true,
		NoStepSubqueryIntervalFn: func(int64) int64 { return time.Minute.Milliseconds() },
	}
	stock := promql.NewEngine(options)
	options.StrictCompatibility = true
	strict := promql.NewEngine(options)
	for _, expression := range []string{
		`(demo_window </ 5) or avg(demo_precise)`, `(demo_window >/ 5) or avg(demo_precise)`,
		`rate(demo_window[1s] anchored)`, `rate(demo_window[1s] smoothed)`,
		`demo_many + on(key) fill(0) demo_conflict`,
		`demo_many + on(key) fill_left(0) demo_conflict`, `demo_many + on(key) fill_right(0) demo_conflict`,
		`demo_window offset (2s-1s)`, `avg_over_time(demo_window[2s-1s])`,
		`avg_over_time(demo_window[2s-1s:1s])`, `avg_over_time(demo_window[2s:2s-1s])`,
		`avg_over_time(demo_window[2s:1s] offset (2s-1s))`,
		`limitk(1, demo_rank)`, `limit_ratio(0, demo_rank)`,
		`end()`, `range()`, `start()`, `step()`, `max_of(1,2)`, `min_of(1,2)`,
		`info(demo_window)`, `histogram_quantiles(demo_window,"q",0.1,0.9)`, `start_timestamp(demo_window)`,
		`sort_by_label(demo_rank,"id")`, `sort_by_label_desc(demo_rank,"id")`,
		`ts_of_first_over_time(demo_window[1s])`, `ts_of_last_over_time(demo_window[1s])`,
		`ts_of_min_over_time(demo_window[1s])`, `ts_of_max_over_time(demo_window[1s])`,
	} {
		t.Run(expression, func(t *testing.T) {
			for _, ranged := range []bool{false, true} {
				responses := make([]*httptest.ResponseRecorder, 0, 2)
				for _, ng := range []*promql.Engine{stock, strict} {
					query, err := newStrictTestQuery(t.Context(), ng, q, expression, ranged)
					if err != nil {
						t.Fatal(err)
					}
					if usesStrict(query) {
						t.Fatalf("unsupported expression selected strict evaluation (range=%v)", ranged)
					}
					w := httptest.NewRecorder()
					a.writeQueryResult(w, query.Exec(t.Context()), expression, 0, queryJSON, ranged, ranged, strictAnnotationExpr(query))
					query.Close()
					responses = append(responses, w)
				}
				want, got := responses[0], responses[1]
				if got.Code != want.Code || got.Body.String() != want.Body.String() || !reflect.DeepEqual(got.Header(), want.Header()) {
					t.Fatalf("fallback range=%v differs from stock: HTTP %d %v %s versus HTTP %d %v %s", ranged, got.Code, got.Header(), got.Body, want.Code, want.Header(), want.Body)
				}
			}
		})
	}
}

func usesStrict(q promql.Query) bool {
	return q.(interface{ UsesStrictCompatibility() bool }).UsesStrictCompatibility()
}

func newStrictTestQuery(ctx context.Context, ng *promql.Engine, store queryable, expression string, ranged bool) (promql.Query, error) {
	at := time.UnixMilli(11000)
	if ranged {
		return ng.NewRangeQuery(ctx, store, nil, expression, at, at.Add(1610*time.Millisecond), 700*time.Millisecond)
	}
	return ng.NewInstantQuery(ctx, store, nil, expression, at)
}
