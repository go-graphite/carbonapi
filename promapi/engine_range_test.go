package promapi

import (
	"context"
	"encoding/json"
	"math"
	"net/http"
	"net/url"
	"reflect"
	"runtime"
	"testing"
	"time"

	"github.com/go-graphite/carbonapi/promapi/internal/promwire"
	"github.com/prometheus/prometheus/model/labels"
	"github.com/prometheus/prometheus/promql"
	"github.com/prometheus/prometheus/storage"
)

func TestParallelRangeMatchesSerial(t *testing.T) {
	if runtime.GOMAXPROCS(0) < 2 {
		t.Skip("time slicing requires at least two processors")
	}
	data := engineCompatData()
	for i, value := range []float64{1e16, 1, -1e16, math.Copysign(0, -1)} {
		data = append(data, engineFixtureSeries{"demo_sum", []promwire.Label{{Name: "id", Value: string(rune('a' + i))}}, []promwire.Sample{
			{Timestamp: 11000, Value: value},
			{Timestamp: 11500, Value: value},
		}})
	}
	serial := engineRouteAPI(t, data, 0, "prometheus")
	parallel := engineRouteAPI(t, data, 0, "parallel")
	// Small fixtures drive the same worker path without its production
	// work threshold. The HTTP comparison uses each engine's real routes.
	parallel.engine = promql.NewEngine(promql.EngineOpts{
		Parser:                   parallel.parser,
		RangeParallelism:         4,
		RangeParallelMinSteps:    2,
		RangeParallelMinSamples:  1,
		MaxSamples:               parallel.limits.MaxSamples,
		Timeout:                  parallel.limits.Timeout,
		LookbackDelta:            defaultLookback,
		NoStepSubqueryIntervalFn: func(int64) int64 { return time.Minute.Milliseconds() },
		EnableAtModifier:         true,
		EnableNegativeOffset:     true,
	})
	plainMux, parallelMux := http.NewServeMux(), http.NewServeMux()
	serial.RegisterQueries(plainMux, "")
	parallel.RegisterQueries(parallelMux, "")
	for _, tc := range []struct {
		query string
		shard bool
		code  int
	}{
		{"sum(demo_sum)", true, 200},
		{"min(demo_sum)", true, 200},
		{"max(demo_sum)", true, 200},
		{"count(demo_sum)", true, 200},
		{"group(demo_sum)", true, 200},
		{"rate(demo_window[1s])", true, 200},
		{"demo_window offset 250ms", true, 200},
		{"demo_many * on(key) group_left(replica) demo_one", true, 200},
		{"demo_conflict * on(key) demo_one", false, 422},
		{"demo_window @ 11", false, 200},
		{"sum_over_time(demo_window[1s:100ms])", false, 200},
		{"topk(1,demo_rank)", false, 200},
	} {
		t.Run(tc.query, func(t *testing.T) {
			ctx := context.Background()
			store := queryable{tenant: "demo", backends: parallel.backends, limits: parallel.limits}
			query, err := parallel.engine.NewRangeQuery(ctx, store, nil, tc.query, time.UnixMilli(11000), time.UnixMilli(12610), 100*time.Millisecond)
			if err != nil {
				t.Fatal(err)
			}
			defer query.Close()
			result := query.Exec(ctx)
			if (result.Err == nil) != (tc.code == 200) {
				t.Fatalf("unexpected result error: %v", result.Err)
			}
			got := query.(interface{ RangeShards() int }).RangeShards()
			if (got > 1) != tc.shard {
				t.Fatalf("used %d shards, parallel evaluation wanted: %t", got, tc.shard)
			}
			for _, prefix := range []string{"", "/prometheus"} {
				req := engineRouteRequest{prefix, "query_range", url.Values{
					"query": {tc.query}, "start": {"11"}, "end": {"12.61"}, "step": {"0.1"},
				}}
				plain, parallel := req.serve(plainMux), req.serve(parallelMux)
				if plain.Code != tc.code || parallel.Code != plain.Code || !reflect.DeepEqual(parallel.Header(), plain.Header()) || parallel.Body.String() != plain.Body.String() {
					t.Fatalf("%s parallel HTTP %d %v %s; serial HTTP %d %v %s", prefix, parallel.Code, parallel.Header(), parallel.Body, plain.Code, plain.Header(), plain.Body)
				}
			}
		})
	}
}

type windowQueryable struct {
	storage.Queryable
	prune   bool
	hints   storage.SelectHints
	dropped int
}

func (q *windowQueryable) Querier(min, max int64) (storage.Querier, error) {
	querier, err := q.Queryable.Querier(min, max)
	if err != nil {
		return nil, err
	}
	return &windowQuerier{Querier: querier, window: q}, nil
}

type windowQuerier struct {
	storage.Querier
	window *windowQueryable
}

func (q *windowQuerier) Select(ctx context.Context, sorted bool, hints *storage.SelectHints, matchers ...*labels.Matcher) storage.SeriesSet {
	q.window.hints = *hints
	base := q.Querier.Select(ctx, sorted, hints, matchers...)
	start, end, step, lookback, proven := hints.SampleWindows()
	if !q.window.prune || !proven || base.Err() != nil {
		return base
	}
	width := hints.Range
	if width == 0 {
		width = lookback
	}
	var out seriesSet
	for base.Next() {
		input := base.At().(*series)
		filtered := &series{labels: input.labels}
		for _, sample := range input.samples {
			if sampleInEvaluationWindow(sample.Timestamp, start, end, step, width) {
				filtered.samples = append(filtered.samples, sample)
			} else {
				q.window.dropped++
			}
		}
		out.series = append(out.series, filtered)
	}
	return &out
}

func sampleInEvaluationWindow(t, start, end, step, width int64) bool {
	for at := start; at <= end; at += step {
		if t <= at && t > at-width {
			return true
		}
		if step == 0 {
			break
		}
	}
	return false
}

func TestSelectorWindowsMatchFullSelection(t *testing.T) {
	data := []engineFixtureSeries{{"demo_window", nil, []promwire.Sample{
		{Timestamp: 10000, Value: 11}, {Timestamp: 10001, Value: math.Copysign(0, -1)},
		{Timestamp: 10500, Value: 3}, {Timestamp: 10750, Value: 4}, {Timestamp: 11000, Value: 5},
		{Timestamp: 11200, Value: 99}, {Timestamp: 11500, Value: 6}, {Timestamp: 12150, Value: 10}, {Timestamp: 12500, Value: 8},
	}}}
	a := engineRouteAPI(t, data, 0, "prometheus")
	for _, tc := range []struct {
		query            string
		start, end, step int64
		stockStep, width int64
		latest, mustDrop bool
	}{
		{"demo_window offset 250ms", 10750, 12150, 700, 700, 0, true, false},
		{"sum_over_time(demo_window[250ms])", 11000, 12400, 700, 700, 250, false, true},
		{"sum_over_time(demo_window[250ms] @ 11 offset 500ms)", 10500, 10500, 0, 700, 250, false, false},
		{"sum_over_time(demo_window[1400ms:500ms] offset 100ms)", 10000, 12000, 500, 500, 0, true, false},
	} {
		t.Run(tc.query, func(t *testing.T) {
			base := queryable{tenant: "demo", backends: a.backends, limits: a.limits}
			run := func(prune bool) (string, *windowQueryable) {
				t.Helper()
				ctx := context.Background()
				store := &windowQueryable{Queryable: base, prune: prune}
				opts := promql.NewPrometheusQueryOpts(false, 750*time.Millisecond)
				q, err := a.engine.NewRangeQuery(ctx, store, opts, tc.query, time.UnixMilli(11000), time.UnixMilli(12610), 700*time.Millisecond)
				if err != nil {
					t.Fatal(err)
				}
				defer q.Close()
				result := q.Exec(ctx)
				if result.Err != nil {
					t.Fatal(result.Err)
				}
				wire, err := json.Marshal(result.Value)
				if err != nil {
					t.Fatal(err)
				}
				return string(wire), store
			}
			fullResult, full := run(false)
			prunedResult, pruned := run(true)
			if prunedResult != fullResult {
				t.Fatalf("filtered: %s; full: %s", prunedResult, fullResult)
			}
			start, end, step, lookback, proven := pruned.hints.SampleWindows()
			if !proven || start != tc.start || end != tc.end || step != tc.step || lookback != 750 ||
				pruned.hints.Step != tc.stockStep || pruned.hints.Range != tc.width || pruned.hints.SelectLatest != tc.latest ||
				!reflect.DeepEqual(pruned.hints, full.hints) {
				t.Fatalf("unexpected selector hints: %+v", pruned.hints)
			}
			if tc.mustDrop && pruned.dropped == 0 {
				t.Fatal("filter retained all samples despite a gap between windows")
			}
		})
	}
}
