package promapi

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/go-graphite/carbonapi/promapi/internal/promwire"
	"github.com/prometheus/prometheus/model/labels"
	"github.com/prometheus/prometheus/promql"
	"github.com/prometheus/prometheus/promql/parser"
	"github.com/prometheus/prometheus/promql/parser/posrange"
	"github.com/prometheus/prometheus/storage"
	"github.com/prometheus/prometheus/util/annotations"
)

func TestStrictDisjointOrDemandError(t *testing.T) {
	for _, tc := range []struct {
		mode, matching string
		wantLimit      int
	}{
		{"strict", "on(kind)", 3},
		{"strict", "ignoring(kind)", 2},
		{"prometheus", "on(kind)", 2},
	} {
		t.Run(tc.mode+"/"+tc.matching, func(t *testing.T) {
			api := demandTestAPI(t, tc.mode, 0, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				raw, err := io.ReadAll(r.Body)
				if err != nil {
					t.Error(err)
				}
				limit := 2
				if strings.Contains(string(raw), "demo_right") {
					limit = 3
				}
				http.Error(w, fmt.Sprintf("per-tenant limit exceeded: max_fetched_series_per_query (limit: %d)", limit), http.StatusUnprocessableEntity)
			}))
			mux := http.NewServeMux()
			api.RegisterQueries(mux, "")
			expr := fmt.Sprintf(`label_replace(demo_left,"kind","left","","") or %s label_replace(demo_right,"kind","right","","")`, tc.matching)
			got := strictFixtureRequest("", "query", expr).serve(mux)
			want := fmt.Sprintf(`{"status":"error","errorType":"execution","error":%q}`, fetchedSeriesLimitError(tc.wantLimit).Error())
			if got.Code != 422 || got.Body.String() != want {
				t.Fatalf("got %d %s, want 422 %s", got.Code, got.Body, want)
			}
		})
	}
}

func TestStrictSelectSourceSeries(t *testing.T) {
	api := demandTestAPI(t, "strict", 0, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set(selectCapabilitiesHeader, "source-series")
		w.Header().Set("Content-Type", promwire.ContentType)
		empty := fixtureBytes(nil, 1, fixtureBytes(fixtureBytes(nil, 1, []byte("__name__")), 2, []byte("demo_header")))
		_, _ = w.Write(fixtureBytes([]byte{0x08, 0x01}, 2, empty))
	}))
	q := &querier{queryable: queryable{tenant: "demo", backends: api.backends}, mint: 0, maxt: 1}
	selector := &parser.VectorSelector{LabelMatchers: []*labels.Matcher{labels.MustNewMatcher(labels.MatchEqual, "__name__", "demo_header")}}
	hints := &storage.SelectHints{Start: 0, End: 1}
	legacy := q.SelectParsed(t.Context(), hints, 0, selector)
	if legacy.Next() || legacy.Err() != nil {
		t.Fatalf("legacy set must discard empty rows: %v", legacy.Err())
	}
	enhanced := q.SelectParsed(t.Context(), hints, 0, selector)
	if !enhanced.Next() || enhanced.At().Labels().Get("__name__") != "demo_header" {
		t.Fatalf("negotiated source header missing: %v", enhanced.Err())
	}
	if enhanced.Next() || enhanced.Err() != nil {
		t.Fatalf("unexpected additional rows: %v", enhanced.Err())
	}
}

func TestStrictAnnotationPositionContext(t *testing.T) {
	for _, tc := range []struct {
		expr string
		same bool
	}{
		{"rate(\n demo_window[1s]) + rate(\n demo_window[1s])", true},
		{`max_over_time(rate(demo_window[1s])[4s:1s]) + sum_over_time(rate(demo_window[1s])[4s:1s])`, true},
		{`max_over_time(rate(demo_window[1s])[4s:1s]) + max_over_time(rate(demo_window[1s])[4s:1s] offset 1s)`, false},
		{`rate(demo_window[1s] @ 10) + rate(demo_window[1s] @ 11)`, false},
	} {
		t.Run(tc.expr, func(t *testing.T) {
			expr, err := parser.NewParser(parser.Options{}).ParseExpr(tc.expr)
			if err != nil {
				t.Fatal(err)
			}
			last := strings.LastIndex(tc.expr, "demo_window")
			pos := posrange.PositionRange{Start: posrange.Pos(last)}
			var anns annotations.Annotations
			anns.Add(annotations.NewPossibleNonCounterInfo("demo_window", pos))
			_, infos := responseAnnotations(anns, tc.expr, false, false, commonExpressionPositions(expr, tc.expr))
			if tc.same {
				pos.Start = posrange.Pos(strings.Index(tc.expr, "demo_window"))
			}
			want := " (" + pos.StartPosInput(tc.expr, 0) + ")"
			if len(infos) != 1 || !strings.HasSuffix(infos[0], want) {
				t.Fatalf("got %q, want one info with position %s", infos, want)
			}
		})
	}
}

func TestStrictRangeOrdinalsDifferential(t *testing.T) {
	a := engineRouteAPI(t, strictEngineData(), 0, "strict")
	store := queryable{tenant: "demo", backends: a.backends, limits: a.limits}
	for _, tc := range []struct {
		expr       string
		maxSamples int
	}{
		{`0 * demo_window`, 1000},
		{`3 - demo_rank`, 1000},
		{`3 < bool demo_window`, 1000},
		{`demo_many + on(key) demo_one`, 1000},
		{`demo_one + on(key) group_right(replica) demo_many`, 1000},
		{`demo_conflict + on(key) group_left demo_one`, 1000},
		{`demo_histogram * 2`, 1000},
		{`(demo_rank + 1) > bool 0`, 1000},
		{`demo_window + 1`, 6},
	} {
		t.Run(tc.expr, func(t *testing.T) {
			type result struct {
				status int
				body   string
				stats  any
			}
			run := func(disable bool) result {
				t.Helper()
				engine := promql.NewEngine(promql.EngineOpts{
					Parser: parser.NewParser(parser.Options{}), MaxSamples: tc.maxSamples, Timeout: maxQueryTime,
					LookbackDelta: defaultLookback, StrictCompatibility: true, DisableRangeFastPaths: disable, EnablePerStepStats: true,
				})
				at := time.UnixMilli(10001)
				q, err := engine.NewRangeQuery(t.Context(), store, promql.NewPrometheusQueryOpts(true, defaultLookback),
					tc.expr, at, at.Add(2100*time.Millisecond), 700*time.Millisecond)
				if err != nil {
					t.Fatal(err)
				}
				defer q.Close()
				w := httptest.NewRecorder()
				a.writeQueryResult(w, q.Exec(t.Context()), tc.expr, 0, queryJSON, false, true, strictAnnotationExpr(q))
				return result{w.Code, w.Body.String(), q.Stats().Samples}
			}
			want, got := run(true), run(false)
			if !reflect.DeepEqual(got, want) {
				t.Fatalf("ordinals returned %d %s (%+v), want %d %s (%+v)", got.status, got.body, got.stats, want.status, want.body, want.stats)
			}
		})
	}
}

func TestStrictSelectorDemandRouteDifferential(t *testing.T) {
	// Exact Mimir 3.0.1 responses for the synthetic strictEngineData fixture.
	var rows []struct {
		Name, Endpoint, Query string
		Direct, Frontend      struct {
			Status int
			Body   string
		}
	}
	raw, err := os.ReadFile("testdata/selector-demand-routes.json")
	if err != nil {
		t.Fatal(err)
	}
	if err = json.Unmarshal(raw, &rows); err != nil || len(rows) == 0 {
		t.Fatalf("invalid selector demand fixture: %v", err)
	}

	for _, route := range []struct {
		name, prefix string
		split        time.Duration
	}{
		{"direct", "", 0},
		{"frontend", "/prometheus", 24 * time.Hour},
	} {
		for _, negotiated := range []bool{false, true} {
			mux := http.NewServeMux()
			backend := engineFixtureBackend(t, strictEngineData())
			api := demandTestAPI(t, "strict", route.split, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if negotiated {
					w.Header().Set(selectCapabilitiesHeader, "aligned-bounds, source-series")
				}
				backend.ServeHTTP(w, r)
			}))
			api.RegisterQueries(mux, "")
			if got := strictFixtureRequest(route.prefix, "query", "demo_window").serve(mux); got.Code != 200 {
				t.Fatalf("warm-up %d %s", got.Code, got.Body)
			}
			for _, row := range rows {
				t.Run(fmt.Sprintf("%s/negotiated=%t/%s", route.name, negotiated, row.Name), func(t *testing.T) {
					want := row.Direct
					if route.split > 0 {
						want = row.Frontend
					}
					got := strictFixtureRequest(route.prefix, row.Endpoint, row.Query).serve(mux)
					if got.Code != want.Status || got.Body.String() != want.Body {
						t.Fatalf("got %d %s, want %d %s", got.Code, got.Body, want.Status, want.Body)
					}
				})
			}
		}
	}
}
