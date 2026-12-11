package promapi

import (
	"encoding/json"
	"math"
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
)

func TestStrictRangeGroupingDifferential(t *testing.T) {
	data := append(strictEngineData(), groupingFixture(t, "testdata/grouping-series.json")...)
	for _, input := range data {
		if input.metric == "demo_counter_total" {
			input.metric = "demo_mixed_total"
			data = append(data, input)
		}
	}
	for _, input := range data {
		if input.metric == "demo_histogram" {
			last := input.points[0]
			firstHistogram := *last.Histogram
			firstHistogram.Timestamp = 10000
			data = append(data, engineFixtureSeries{
				metric: "demo_mixed_total",
				labels: []promwire.Label{{Name: "id", Value: "6"}, {Name: "zone", Value: "a"}},
				points: []promwire.Sample{{Timestamp: 10000, Histogram: &firstHistogram}, last},
			})
			break
		}
	}
	a := engineRouteAPI(t, data, 0, "strict")
	store := queryable{tenant: "demo", backends: a.backends, limits: a.limits}
	const groupedSum = `sum_over_time((sum by (zone) (increase(demo_counter_total[2s])))[3s:500ms])`
	for _, tc := range []struct {
		name, expr string
		startTimes bool
		maxSamples int
		annotation string
	}{
		{name: "last reset crosses open left boundary", expr: `resets(demo_window[1400ms])`},
		{name: "overlapping counters", expr: `rate(demo_counter_total[2s])`},
		{name: "offset counter", expr: `increase(demo_counter_total[2s] offset 100ms)`},
		{name: "non overlapping", expr: `resets(demo_window[700ms])`},
		{name: "fixed window", expr: `rate(demo_counter_total[2s] @ 11.1)`},
		{name: "start timestamps", expr: `rate(demo_counter_total[2s])`, startTimes: true},
		{name: "histogram path", expr: `resets(demo_histogram[2s])`},
		{name: "grouped sum", expr: groupedSum},
		{name: "mixed group fallback", expr: `sum_over_time((sum by (zone) (increase(demo_mixed_total[2s])))[3s:500ms])`, annotation: "mix of histograms and floats"},
		{name: "grouped sum limit", expr: groupedSum, maxSamples: 12},
		{name: "singleton groups", expr: `sum_over_time((sum by (id) (increase(demo_counter_total[2s])))[3s:500ms])`},
		{name: "signed zeros", expr: `-0 * resets(demo_counter_total[2s])`},
		{name: "non-counter annotation order", expr: `rate(demo_window[2s]) or rate(demo_mean_window[2s])`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			maxSamples := tc.maxSamples
			if maxSamples == 0 {
				maxSamples = 10000
			}
			type result struct {
				status int
				body   string
				stats  any
				bits   [][]uint64
			}
			run := func(disable bool) result {
				t.Helper()
				engine := promql.NewEngine(promql.EngineOpts{
					Parser: parser.NewParser(parser.Options{}), MaxSamples: maxSamples, Timeout: maxQueryTime,
					LookbackDelta: defaultLookback, StrictCompatibility: true, DisableRangeFastPaths: disable,
					EnablePerStepStats: true, EnableAtModifier: true, EnableNegativeOffset: true,
					UseStartTimestamps: tc.startTimes,
				})
				ctx := t.Context()
				q, err := engine.NewRangeQuery(ctx, store, promql.NewPrometheusQueryOpts(true, defaultLookback),
					tc.expr, time.UnixMilli(11000), time.UnixMilli(13100), 700*time.Millisecond)
				if err != nil {
					t.Fatal(err)
				}
				defer q.Close()
				res := q.Exec(ctx)
				var bits [][]uint64
				if mat, ok := res.Value.(promql.Matrix); ok {
					for _, row := range mat {
						var points []uint64
						for _, point := range row.Floats {
							points = append(points, math.Float64bits(point.F))
						}
						bits = append(bits, points)
					}
				}
				w := httptest.NewRecorder()
				a.writeQueryResult(w, res, tc.expr, 0, queryJSON, false, true, strictAnnotationExpr(q))
				return result{w.Code, w.Body.String(), q.Stats().Samples, bits}
			}
			want, got := run(true), run(false)
			if tc.maxSamples != 0 && want.status != http.StatusUnprocessableEntity {
				t.Fatalf("slow path did not reach sample limit: %d %s", want.status, want.body)
			}
			if tc.annotation != "" && !strings.Contains(want.body, tc.annotation) {
				t.Fatalf("ordinary evaluator omitted %q: %s", tc.annotation, want.body)
			}
			if !reflect.DeepEqual(got, want) {
				t.Fatalf("fast path returned %d %s, bits %x, stats %+v; want %d %s, bits %x, stats %+v",
					got.status, got.body, got.bits, got.stats, want.status, want.body, want.bits, want.stats)
			}
		})
	}
}

func TestStrictGroupingBufferOwnership(t *testing.T) {
	a := engineRouteAPI(t, strictEngineData(), 0, "strict")
	store := queryable{tenant: "demo", backends: a.backends, limits: a.limits}
	engine := promql.NewEngine(promql.EngineOpts{
		MaxSamples: 100000, Timeout: maxQueryTime, LookbackDelta: defaultLookback, StrictCompatibility: true,
	})
	ctx := t.Context()
	run := func(expr string, steps int) (promql.Query, promql.Series) {
		t.Helper()
		start := time.UnixMilli(11000)
		q, err := engine.NewRangeQuery(ctx, store, nil, expr, start, start.Add(time.Duration(steps-1)*time.Millisecond), time.Millisecond)
		if err != nil {
			t.Fatal(err)
		}
		result := q.Exec(ctx)
		if result.Err != nil {
			q.Close()
			t.Fatal(result.Err)
		}
		matrix := result.Value.(promql.Matrix)
		if len(matrix) != 1 || len(matrix[0].Floats) != steps {
			q.Close()
			t.Fatalf("%q did not produce one series with %d steps", expr, steps)
		}
		return q, matrix[0]
	}
	long, _ := run("demo_window + 37", 7000)
	long.Close()
	first, live := run("demo_window + 10", 5)
	defer first.Close()
	second, other := run("demo_window + 50", 5)
	other.Floats[0].F = -99
	second.Close()
	third, later := run("demo_window + 70", 5)
	defer third.Close()
	if later.Floats[0].F != 74 {
		t.Fatalf("mutated result affected a later query: %+v", later.Floats[0])
	}
	if cap(live.Floats) >= 16 || cap(other.Floats) >= 16 {
		t.Fatalf("short queries kept large buffers: %d and %d", cap(live.Floats), cap(other.Floats))
	}
	if !labels.Equal(live.Metric, labels.EmptyLabels()) {
		t.Fatalf("short query result labels changed: %s", live.Metric)
	}
	for i, point := range live.Floats {
		if point.T != int64(11000+i) || point.F != 14 {
			t.Fatalf("live value was overwritten at step %d: %+v", i, point)
		}
	}
}

func TestStrictGroupingRouteDifferential(t *testing.T) {
	// Mimir 3.0.1 responses from the synthetic grouping fixture. Mimir
	// emits both info orders for the two-annotation row. Pin the observed
	// order that matches CarbonAPI's stable sort.
	var rows []struct {
		Name, Endpoint, Query string
		Direct, Frontend      struct {
			Status int
			Body   string
		}
	}
	raw, err := os.ReadFile("testdata/grouping-routes.json")
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(raw, &rows); err != nil || len(rows) == 0 {
		t.Fatalf("invalid grouping route fixture: %v", err)
	}
	data := append(strictEngineData(), groupingFixture(t, "testdata/grouping-series.json")...)
	for _, route := range []struct {
		name, prefix string
		split        time.Duration
	}{
		{"direct", "", 0}, {"frontend", "/prometheus", 24 * time.Hour},
	} {
		api := engineRouteAPI(t, data, route.split, "strict")
		mux := http.NewServeMux()
		api.RegisterQueries(mux, "")
		for _, row := range rows {
			t.Run(route.name+"/"+row.Name, func(t *testing.T) {
				want := row.Direct
				if route.split != 0 {
					want = row.Frontend
				}
				got := strictFixtureRequest(route.prefix, row.Endpoint, row.Query).serve(mux)
				if got.Code != want.Status || got.Body.String() != want.Body {
					t.Fatalf("%q returned %d %s, want %d %s", row.Query, got.Code, got.Body, want.Status, want.Body)
				}
			})
		}
	}
}
