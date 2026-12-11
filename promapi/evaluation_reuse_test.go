package promapi

import (
	"fmt"
	"math"
	"net/http"
	"net/http/httptest"
	"net/url"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/go-graphite/carbonapi/promapi/internal/promwire"
	"github.com/prometheus/prometheus/model/labels"
	"github.com/prometheus/prometheus/model/value"
	"github.com/prometheus/prometheus/prompb"
	"github.com/prometheus/prometheus/promql"
	"github.com/prometheus/prometheus/promql/parser"
	"github.com/prometheus/prometheus/storage"
)

func TestStrictEvaluationReuseDifferential(t *testing.T) {
	data := append(strictEngineData(), engineFixtureSeries{
		metric: "sparse_total",
		points: []promwire.Sample{
			{Timestamp: 0, Value: 12},
			{Timestamp: 1000, Value: 13},
			{Timestamp: 6000, Value: math.Float64frombits(value.StaleNaN)},
			{Timestamp: 41000, Value: 0},
			{Timestamp: 42000, Value: 1},
		},
	})
	data = append(data, groupingFixture(t, "testdata/grouping-series.json")...)
	api := engineRouteAPI(t, data, 0, "strict")
	store := queryable{tenant: "demo", backends: api.backends, limits: api.limits}
	for _, tc := range []struct {
		name, expr string
		instant    bool
		want       string
	}{
		{"empty join", "missing_a * on (id) missing_b", false, `"result":[]`},
		{"empty aggregation", "sum by (id) (missing_a)", false, `"result":[]`},
		{"empty parameterized aggregation", "quantile(2, missing_a)", false, `"warnings"`},
		{"absence", "absent_over_time(sum(missing_a)[5s:1s])", true, `"value":[49,"1"]`},
		{"cursor gaps and resets", "sum_over_time(increase(sparse_total[5s] offset 1s)[60s:2s])", false, `"metric":{}`},
		{"instant parent", "sum_over_time(resets(sparse_total[5s])[60s:2s])", true, `"value":[49,"0"]`},
		{"grouped subquery window", "last_over_time((sum by (zone) (increase(demo_counter_total[2s])))[3s:500ms])", false, `"metric":{"zone":"b"}`},
		{"singleton sum", "sum_over_time(sum by (key) (demo_many)[8s:1s])", false, `"metric":{"key":`},
		{"selector reuse with fixed time", "sum_over_time((sparse_total @ 42)[8s:1s])", true, `"value":[49,"8"]`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			type capture struct {
				status int
				body   string
				stats  any
			}
			run := func(disable bool) capture {
				t.Helper()
				engine := promql.NewEngine(promql.EngineOpts{
					Parser: parser.NewParser(parser.Options{}), MaxSamples: 10000, Timeout: time.Second,
					LookbackDelta: 4 * time.Second, StrictCompatibility: true, DisableRangeFastPaths: disable,
					EnablePerStepStats: true, EnableAtModifier: true, EnableNegativeOffset: true,
				})
				ctx := t.Context()
				opts := promql.NewPrometheusQueryOpts(true, 0)
				var q promql.Query
				var err error
				if tc.instant {
					q, err = engine.NewInstantQuery(ctx, store, opts, tc.expr, time.Unix(49, 0))
				} else {
					q, err = engine.NewRangeQuery(ctx, store, opts, tc.expr, time.Unix(-4, 0), time.Unix(59, 0), time.Second)
				}
				if err != nil {
					t.Fatal(err)
				}
				defer q.Close()
				w := httptest.NewRecorder()
				api.writeQueryResult(w, q.Exec(ctx), tc.expr, 0, queryJSON, false, true, strictAnnotationExpr(q))
				return capture{w.Code, w.Body.String(), q.Stats().Samples}
			}
			want, got := run(true), run(false)
			if want.status != http.StatusOK || !strings.Contains(want.body, tc.want) {
				t.Fatalf("reference returned %d %s, expected %q", want.status, want.body, tc.want)
			}
			if !reflect.DeepEqual(got, want) {
				t.Fatalf("reuse returned %d %s (%+v), want %d %s (%+v)", got.status, got.body, got.stats, want.status, want.body, want.stats)
			}
		})
	}
}

func TestStrictConcurrentEvaluationReuse(t *testing.T) {
	data := strictEngineData()
	for i, group := range []string{"a", strings.Repeat("b", 1200), "c"} {
		data = append(data, engineFixtureSeries{
			metric: "demo_grouped",
			labels: []promwire.Label{{Name: "group", Value: group}, {Name: "unused", Value: strings.Repeat("x", 1600-i)}},
			points: []promwire.Sample{{Timestamp: 10000, Value: float64(i + 1)}},
		})
	}
	api := engineRouteAPI(t, data, 0, "strict")
	mux := http.NewServeMux()
	api.RegisterQueries(mux, "")
	for _, expr := range []string{
		"sum by (group) (demo_grouped)",
		"demo_grouped * on (group) sum by (group) (demo_grouped)",
		"sum_over_time((sum by (group) (demo_grouped))[3s:500ms])",
	} {
		req := engineRouteRequest{"", "query_range", url.Values{
			"query": {expr}, "start": {"10"}, "end": {"12"}, "step": {"0.5"},
		}}
		want := req.serve(mux)
		if want.Code != http.StatusOK || !strings.Contains(want.Body.String(), `"group":"c"`) {
			t.Fatalf("%q returned %d %s", expr, want.Code, want.Body)
		}
		for run := range 4 {
			t.Run(fmt.Sprintf("%s/%d", expr, run), func(t *testing.T) {
				t.Parallel()
				got := req.serve(mux)
				if got.Code != want.Code || got.Body.String() != want.Body.String() {
					t.Fatalf("concurrent query returned %d %s, want %d %s", got.Code, got.Body, want.Code, want.Body)
				}
			})
		}
	}
}

func TestStrictSubqueryReleasesSelectors(t *testing.T) {
	api := engineRouteAPI(t, strictEngineData(), 0, "strict")
	store := queryable{tenant: "demo", backends: api.backends, limits: api.limits}
	for _, expr := range []string{
		"sum_over_time(demo_window[3s:500ms])",
		"sum_over_time(increase(demo_window[2s])[3s:500ms])",
	} {
		t.Run(expr, func(t *testing.T) {
			ctx := t.Context()
			q, err := api.engine.NewInstantQuery(ctx, store, nil, expr, time.Unix(12, 0))
			if err != nil {
				t.Fatal(err)
			}
			defer q.Close()
			res := q.Exec(ctx)
			if res.Err != nil {
				t.Fatal(res.Err)
			}
			if len(res.Value.(promql.Vector)) == 0 {
				t.Fatal("expected a populated subquery")
			}
			selectors := 0
			parser.Inspect(q.Statement(), func(n parser.Node, _ []parser.Node) error {
				if sel, ok := n.(*parser.VectorSelector); ok {
					selectors++
					if sel.Series != nil || sel.UnexpandedSeriesSet != nil {
						t.Errorf("selector %s retains the consumed series", sel.Name)
					}
				}
				return nil
			})
			if selectors != 1 {
				t.Fatalf("inspected %d selectors, want one", selectors)
			}
		})
	}
}

func TestSeriesOrderedFloats(t *testing.T) {
	floatPoint := promwire.Sample{Timestamp: 1, Value: 3}
	for _, tc := range []struct {
		name    string
		samples []promwire.Sample
		ordered bool
	}{
		{"empty", nil, false},
		{"single", []promwire.Sample{floatPoint}, true},
		{"increasing", []promwire.Sample{floatPoint, {Timestamp: 2}}, true},
		{"duplicate", []promwire.Sample{floatPoint, floatPoint}, false},
		{"reverse", []promwire.Sample{floatPoint, {Timestamp: 0}}, false},
		{"mixed", []promwire.Sample{floatPoint, {Timestamp: 2, Histogram: &prompb.Histogram{}}}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := &series{labels: labels.EmptyLabels(), samples: tc.samples}
			if got := s.OrderedFloats(); got != tc.ordered {
				t.Fatalf("OrderedFloats() = %t, want %t", got, tc.ordered)
			}
		})
	}
}

func TestStrictScalarMetadataWire(t *testing.T) {
	data := []engineFixtureSeries{{
		metric: "demo_temperature_celsius",
		labels: []promwire.Label{
			{Name: "__type__", Value: "gauge"},
			{Name: "__unit__", Value: "celsius"},
			{Name: "room", Value: "north"},
		},
		points: []promwire.Sample{
			{Timestamp: 1000, Value: 3},
			{Timestamp: 2000, Value: 4},
			{Timestamp: 3000, Value: 6},
			{Timestamp: 4000, Value: 7},
		},
	}}
	// Expected bodies were captured from Mimir 3.0.1 with the same fixture.
	for _, route := range []struct {
		prefix string
		split  time.Duration
	}{
		{"", 0}, {"/prometheus", 24 * time.Hour},
	} {
		mux := http.NewServeMux()
		engineRouteAPI(t, data, route.split, "strict").RegisterQueries(mux, "")
		for _, tc := range []struct {
			expr    string
			instant string
			ranged  string
		}{
			{"demo_temperature_celsius + 2",
				`{"metric":{"__type__":"gauge","__unit__":"celsius","room":"north"},"value":[4,"9"]}`,
				`{"metric":{"__type__":"gauge","__unit__":"celsius","room":"north"},"values":[[1,"5"],[2,"6"],[3,"8"],[4,"9"]]}`},
			{"12 / demo_temperature_celsius",
				`{"metric":{"__type__":"gauge","__unit__":"celsius","room":"north"},"value":[4,"1.7142857142857142"]}`,
				`{"metric":{"__type__":"gauge","__unit__":"celsius","room":"north"},"values":[[1,"4"],[2,"3"],[3,"2"],[4,"1.7142857142857142"]]}`},
			{"demo_temperature_celsius > bool 5",
				`{"metric":{"__type__":"gauge","__unit__":"celsius","room":"north"},"value":[4,"1"]}`,
				`{"metric":{"__type__":"gauge","__unit__":"celsius","room":"north"},"values":[[1,"0"],[2,"0"],[3,"1"],[4,"1"]]}`},
		} {
			for _, request := range []struct {
				endpoint, kind string
				params         url.Values
				result         string
			}{
				{"query", "vector", url.Values{"query": {tc.expr}, "time": {"4"}}, tc.instant},
				{"query_range", "matrix", url.Values{"query": {tc.expr}, "start": {"1"}, "end": {"4"}, "step": {"1"}}, tc.ranged},
			} {
				got := (engineRouteRequest{route.prefix, request.endpoint, request.params}).serve(mux)
				want := `{"status":"success","data":{"resultType":"` + request.kind + `","result":[` + request.result + `]}}`
				if got.Code != http.StatusOK || strings.TrimSuffix(got.Body.String(), "\n") != want {
					t.Errorf("%s/%s %q returned HTTP %d %s, want HTTP 200 %s",
						route.prefix, request.endpoint, tc.expr, got.Code, got.Body.String(), want)
				}
			}
		}
	}
}

type cursorTestSeries struct {
	*series
	probes int
}

func (s *cursorTestSeries) OrderedFloats() bool {
	s.probes++
	return s.series.OrderedFloats()
}

type cursorTestSet struct {
	storage.SeriesSet
	input storage.Series
	read  bool
}

func (s *cursorTestSet) Next() bool {
	next := !s.read
	s.read = true
	return next
}

func (s *cursorTestSet) At() storage.Series { return s.input }

func TestStrictSubqueryCursorActivation(t *testing.T) {
	input := &cursorTestSeries{series: &series{
		labels: labels.FromStrings(labels.MetricName, "demo_cursor_total"),
		samples: []promwire.Sample{
			{Timestamp: 0, Value: 12},
			{Timestamp: 1000, Value: 13},
			{Timestamp: 1500, Value: 14},
			{Timestamp: 6000, Value: math.Float64frombits(value.StaleNaN)},
			{Timestamp: 41000, Value: 0},
			{Timestamp: 42000, Value: 1},
		},
	}}
	store := &storage.MockQueryable{MockQuerier: &storage.MockQuerier{
		SelectMockFunction: func(bool, *storage.SelectHints, ...*labels.Matcher) storage.SeriesSet {
			return &cursorTestSet{SeriesSet: storage.EmptySeriesSet(), input: input}
		},
	}}
	for _, tc := range []struct {
		name       string
		disable    bool
		maxBytes   uint64
		wantProbes int
	}{
		{"ordered", false, 0, 1},
		{"buffered", true, 0, 0},
		{"capped", false, 1 << 20, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			input.probes = 0
			engine := promql.NewEngine(promql.EngineOpts{
				MaxSamples: 10000, Timeout: time.Second, StrictCompatibility: true, DisableRangeFastPaths: tc.disable,
			})
			opts := promql.WithEstimatedMemoryLimit(promql.NewPrometheusQueryOpts(false, 0), tc.maxBytes)
			q, err := engine.NewInstantQuery(t.Context(), store, opts,
				"sum_over_time(increase(demo_cursor_total[5s] offset 1s)[60s:2s])", time.Unix(49, 0))
			if err != nil {
				t.Fatal(err)
			}
			defer q.Close()
			res := q.Exec(t.Context())
			if res.Err != nil || len(res.Value.(promql.Vector)) != 1 {
				t.Fatalf("expected a populated vector, got %v, %v", res.Value, res.Err)
			}
			if input.probes != tc.wantProbes {
				t.Fatalf("ordered capability probed %d times, want %d", input.probes, tc.wantProbes)
			}
		})
	}
}
