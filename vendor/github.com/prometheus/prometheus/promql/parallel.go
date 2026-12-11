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
	"slices"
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
		if plan, ok := vs.UnexpandedSeriesSet.(rangePushdownPlan); ok {
			if planned, _, pushed, rawCount := plan.RangePushdown(); planned && pushed {
				count += rawCount
				continue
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
				// Preflight has expanded this set. Workers only read its
				// aggregate marker, so they do not aggregate those groups again.
				vs.UnexpandedSeriesSet = selectors[j].UnexpandedSeriesSet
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
	// This path consumes whole series. Unlike the step evaluator it
	// never advances input slice headers, so no restore copy is needed.
	defer func() {
		for _, series := range input {
			putFPointSlice(series.Floats, ev.strictCompatibility)
		}
	}()
	steps := ev.numSteps()
	reuseOutput := ev.memory == nil && ev.memoryPlan == nil && !ev.disableRangeFastPaths
	// Link each group's members in input order without allocating a slice
	// per group. Zero terminates a list. A member is encoded as its index + 1.
	groups := make([]int, len(output))
	next := make([]int, len(input))
	for i := len(seriesToResult) - 1; i >= 0; i-- {
		g := seriesToResult[i]
		next[i], groups[g] = groups[g], i+1
	}

	type accumulator struct {
		value, correction float64
		generation        int
		dropName          bool
	}
	values := make([]accumulator, steps)
	var occupied []int
	for g, head := range groups {
		if err := contextDone(ctx, "expression evaluation"); err != nil {
			ev.error(err)
		}
		owner := head - 1
		generation := g + 1
		occupied = occupied[:0]
		full := head != 0 && len(input[head-1].Floats) == steps
		one := op == parser.COUNT || op == parser.GROUP
		if full {
			s := &input[head-1]
			for i, p := range s.Floats {
				v := p.F
				if one {
					v = 1
				}
				values[i] = accumulator{value: v, generation: generation, dropName: s.DropName}
			}
			head = next[head-1]
		}
		for member, ordinal := head, 0; member != 0; member, ordinal = next[member-1], ordinal+1 {
			if ordinal%256 == 0 {
				if err := contextDone(ctx, "expression evaluation"); err != nil {
					ev.error(err)
				}
			}
			if reuseOutput && cap(input[member-1].Floats) > cap(input[owner].Floats) {
				owner = member - 1
			}
			s := &input[member-1]
			points := s.Floats
			if len(points) == 0 {
				continue
			}
			first := int((points[0].T - ev.startTimestamp) / ev.interval)
			last := int((points[len(points)-1].T - ev.startTimestamp) / ev.interval)
			contiguous := last-first+1 == len(points)
			for i, p := range points {
				index := first + i
				if !contiguous {
					index = int((p.T - ev.startTimestamp) / ev.interval)
				}
				a := &values[index]
				if a.generation != generation {
					occupied = append(occupied, index)
					v := p.F
					if one {
						v = 1
					}
					*a = accumulator{value: v, generation: generation, dropName: s.DropName}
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
		s := &output[g]
		count := len(occupied)
		if full {
			count = steps
		} else {
			slices.Sort(occupied)
		}
		if count == 0 {
			continue
		}
		if s.Floats == nil {
			// This group's inputs have all been read. Transfer a suitably
			// sized buffer to the result and release it with that result.
			if reuseOutput && cap(input[owner].Floats) >= count {
				s.Floats, input[owner].Floats = input[owner].Floats[:0], nil
			} else {
				s.Floats = ev.getFPointSliceExact(count)
			}
		}
		for i := range count {
			index := i
			if !full {
				index = occupied[i]
			}
			a := &values[index]
			v := a.value
			if op == parser.SUM {
				v = finishFloatSum(v, a.correction)
			}
			s.Floats = append(s.Floats, FPoint{T: ev.startTimestamp + int64(index)*ev.interval, F: v})
			s.DropName = a.dropName
		}
	}
	return true
}
