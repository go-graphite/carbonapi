// Copyright The Prometheus Authors
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
// http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package promql

import (
	"context"
	"math"
	"runtime"
	"sync"

	"github.com/prometheus/prometheus/promql/parser"
	"github.com/prometheus/prometheus/storage"
	"github.com/prometheus/prometheus/util/annotations"
	"github.com/prometheus/prometheus/util/kahansum"
	"github.com/prometheus/prometheus/util/stats"
)

func (ng *Engine) parallelMinSteps() int {
	if ng.rangeParallelMinSteps > 0 {
		return max(2, ng.rangeParallelMinSteps)
	}
	return 64
}

// evalParallel partitions evaluation times, never series or partial sums. Each
// worker owns its expression, evaluator and iterators. Selector data is fetched
// once on the original grid and shared read-only. Unsupported expressions and
// evaluation failures use the original evaluator over the already fetched data.
func (ng *Engine) evalParallel(ctx context.Context, q *query, s *parser.EvalStmt, querier storage.Querier) (parser.Value, annotations.Annotations, bool) {
	eligible := !q.sampleStats.EnablePerStepStats
	var selectors []*parser.VectorSelector
	parser.Inspect(s.Expr, func(n parser.Node, _ []parser.Node) error {
		switch e := n.(type) {
		case *parser.SubqueryExpr, *parser.StepInvariantExpr:
			eligible = false
		case *parser.VectorSelector:
			selectors = append(selectors, e)
			if e.Timestamp != nil || e.OriginalOffset < 0 {
				eligible = false
			}
		case *parser.AggregateExpr:
			switch e.Op {
			case parser.SUM, parser.MIN, parser.MAX, parser.COUNT, parser.GROUP:
			default:
				eligible = false
			}
		case *parser.Call:
			switch e.Func.Name {
			case "rate", "increase", "delta", "irate", "idelta", "abs", "ceil", "floor", "sqrt", "exp", "ln", "log2", "log10", "clamp", "clamp_min", "clamp_max":
			default:
				eligible = false
			}
		}
		return nil
	})
	if !eligible || len(selectors) == 0 {
		return nil, nil, false
	}
	var warnings annotations.Annotations
	count := 0
	for _, vs := range selectors {
		ws, err := checkAndExpandSeriesSet(ctx, vs)
		warnings.Merge(ws)
		if err != nil {
			// Keep the failure visible to the serial evaluator, which supplies its
			// usual storage error wrapping and evaluation order.
			vs.Series = nil
			vs.UnexpandedSeriesSet = storage.ErrSeriesSet(err)
			return nil, warnings, false
		}
		if vs.Series == nil {
			vs.Series = []storage.Series{}
		}
		for _, series := range vs.Series {
			safe, ok := series.(interface{ ConcurrentIterators() bool })
			if !ok || !safe.ConcurrentIterators() {
				return nil, warnings, false
			}
		}
		count += len(vs.Series)
	}
	startTime, endTime, interval := timeMilliseconds(s.Start), timeMilliseconds(s.End), durationMilliseconds(s.Interval)
	steps := int((endTime-startTime)/interval) + 1
	minimum := ng.rangeParallelMinSamples
	if minimum == 0 {
		minimum = 1_000_000
	}
	workers := min(ng.rangeParallelism, runtime.GOMAXPROCS(0), steps/max(1, ng.parallelMinSteps()/4))
	if workers < 2 || count == 0 || int64(count)*int64(steps) < int64(minimum) {
		return nil, warnings, false
	}
	type part struct {
		expr     parser.Expr
		matrix   Matrix
		warnings annotations.Annotations
		err      error
		samples  *stats.QuerySamples
	}
	parts := make([]part, workers)
	for i := range parts {
		expr, err := ng.parser.ParseExpr(q.q)
		if err != nil {
			return nil, warnings, false
		}
		expr, err = PreprocessExpr(expr, s.Start, s.End, s.Interval)
		if err != nil {
			return nil, warnings, false
		}
		j := 0
		parser.Inspect(expr, func(n parser.Node, _ []parser.Node) error {
			if vs, ok := n.(*parser.VectorSelector); ok {
				vs.Series = selectors[j].Series
				j++
			}
			return nil
		})
		parts[i].expr = expr
	}
	var wg sync.WaitGroup
	for i := range parts {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			p := &parts[i]
			first, last := steps*i/workers, steps*(i+1)/workers-1
			start := startTime + int64(first)*interval
			end := startTime + int64(last)*interval
			setOffsetForAtModifier(start, p.expr)
			p.samples = stats.NewQuerySamples(false)
			p.samples.InitStepTracking(start, end, interval)
			ev := &evaluator{
				rangeOptimizations:       true,
				startTimestamp:           start,
				endTimestamp:             end,
				interval:                 interval,
				maxSamples:               ng.maxSamplesPerQuery,
				logger:                   ng.logger,
				lookbackDelta:            s.LookbackDelta,
				samplesStats:             p.samples,
				noStepSubqueryIntervalFn: ng.noStepSubqueryIntervalFn,
				enableDelayedNameRemoval: ng.enableDelayedNameRemoval,
				enableTypeAndUnitLabels:  ng.enableTypeAndUnitLabels,
				useStartTimestamps:       ng.useStartTimestamps,
				querier:                  querier,
			}
			val, ws, err := ev.Eval(ctx, p.expr)
			p.err, p.warnings = err, ws
			if err == nil {
				p.matrix = val.(Matrix)
			}
		}(i)
	}
	wg.Wait()
	// Summing worker peaks bounds the original evaluator's peak. Retry serially
	// if this bound crosses the unchanged sample limit, or any worker failed.
	peak := 0
	failed := ctx.Err() != nil
	for i := range parts {
		peak += parts[i].samples.PeakSamples
		failed = failed || parts[i].err != nil
	}
	if peak > ng.maxSamplesPerQuery {
		failed = true
	}
	if failed {
		for _, p := range parts {
			for _, series := range p.matrix {
				putFPointSlice(series.Floats, false)
				putHPointSlice(series.Histograms)
			}
		}
		return nil, warnings, false
	}
	var out Matrix
	byLabels := map[string]int{}
	for _, p := range parts {
		warnings.Merge(p.warnings)
		q.sampleStats.TotalSamples += p.samples.TotalSamples
		q.sampleStats.SamplesRead += p.samples.SamplesRead
		for _, series := range p.matrix {
			key := string(series.Metric.Bytes(nil))
			idx, ok := byLabels[key]
			if !ok {
				idx = len(out)
				byLabels[key] = idx
				out = append(out, Series{Metric: series.Metric, DropName: series.DropName})
			}
			out[idx].Floats = append(out[idx].Floats, series.Floats...)
			out[idx].Histograms = append(out[idx].Histograms, series.Histograms...)
			putFPointSlice(series.Floats, false)
			putHPointSlice(series.Histograms)
		}
	}
	q.rangeShards = workers
	q.sampleStats.UpdatePeak(peak)
	return out, warnings, true
}

// rangeAggregationFloat visits each group's series in their original order,
// accumulating all its timestamps while the points are hot. The summation order
// and compensation at every timestamp match aggregation; no partial sums merge.
func (ev *evaluator) rangeAggregationFloat(ctx context.Context, op parser.ItemType, input, output Matrix, seriesToResult []int) bool {
	switch op {
	case parser.SUM, parser.MIN, parser.MAX, parser.COUNT, parser.GROUP:
	default:
		return false
	}
	for _, s := range input {
		if len(s.Histograms) > 0 {
			return false
		}
	}
	steps := int((ev.endTimestamp-ev.startTimestamp)/ev.interval) + 1
	groups := make([][]int, len(output))
	for i, g := range seriesToResult {
		groups[g] = append(groups[g], i)
	}
	type accumulator struct {
		value, correction float64
		seen, dropName    bool
	}
	values := make([]accumulator, steps)
	for g, indices := range groups {
		if err := contextDone(ctx, "expression evaluation"); err != nil {
			ev.error(err)
		}
		clear(values)
		for j, i := range indices {
			if j%256 == 0 {
				if err := contextDone(ctx, "expression evaluation"); err != nil {
					ev.error(err)
				}
			}
			s := &input[i]
			for _, p := range s.Floats {
				index := int((p.T - ev.startTimestamp) / ev.interval)
				a := &values[index]
				if !a.seen {
					*a = accumulator{value: p.F, seen: true, dropName: s.DropName}
					if op == parser.COUNT || op == parser.GROUP {
						a.value = 1
					}
					continue
				}
				a.dropName = a.dropName || s.DropName
				switch op {
				case parser.SUM:
					a.value, a.correction = kahansum.Inc(p.F, a.value, a.correction)
				case parser.COUNT:
					a.value++
				case parser.MIN:
					if a.value > p.F || math.IsNaN(a.value) {
						a.value = p.F
					}
				case parser.MAX:
					if a.value < p.F || math.IsNaN(a.value) {
						a.value = p.F
					}
				}
			}
		}
		for i, a := range values {
			if !a.seen {
				continue
			}
			v := a.value
			if op == parser.SUM {
				v += a.correction
			}
			ev.addToSeries(&output[g], ev.startTimestamp+int64(i)*ev.interval, v, nil, steps)
			output[g].DropName = a.dropName
		}
	}
	return true
}
