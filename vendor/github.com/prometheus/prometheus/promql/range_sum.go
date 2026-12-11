// Copyright The Prometheus Authors
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
// http://www.apache.org/licenses/LICENSE-2.0

package promql

import (
	"context"
	"slices"

	"github.com/prometheus/prometheus/model/labels"
	"github.com/prometheus/prometheus/promql/parser"
	"github.com/prometheus/prometheus/schema"
	"github.com/prometheus/prometheus/storage"
	"github.com/prometheus/prometheus/util/kahansum"
)

type rangeSum struct {
	agg    *parser.AggregateExpr
	call   *parser.Call
	input  []rangeSumInput
	groups []*rangeSumGroup
	free   [][]rangeSumPoint
	steps  int
	enh    EvalNodeHelper
}

type rangeSumInput struct {
	metric labels.Labels
	group  *rangeSumGroup
}

type rangeSumGroup struct {
	output      Series
	points      []rangeSumPoint
	first, last int
	order       int
}

type rangeSumPoint struct {
	value, correction float64
	seen              bool
}

func (ev *evaluator) planRangeSum(agg *parser.AggregateExpr) *rangeSum {
	if !ev.strictCompatibility || !ev.inSubquery || ev.disableRangeFastPaths || ev.enableDelayedNameRemoval || ev.useStartTimestamps ||
		agg.Op != parser.SUM || agg.Without || len(agg.Grouping) == 0 {
		return nil
	}
	expr := agg.Expr
	unwrapParenExpr(&expr)
	call, ok := expr.(*parser.Call)
	if !ok || call.Func.Name != "increase" {
		return nil
	}
	selector, ok := call.Args[0].(*parser.MatrixSelector)
	if !ok {
		return nil
	}
	vs, ok := selector.VectorSelector.(*parser.VectorSelector)
	if !ok || vs.Timestamp != nil || vs.Anchored || vs.Smoothed {
		return nil
	}
	return &rangeSum{agg: agg, call: call}
}

// A float-only series can be evaluated once and folded into its group's grid
// in selector order. The ordinary call metadata follows the same order when
// the labels are unique after removing the metric schema.
func (ev *evaluator) prepareRangeSum(ctx context.Context, call *parser.Call, series []storage.Series, steps int) *rangeSum {
	sum := ev.rangeSum
	if sum == nil || sum.call != call || steps < 2 || len(series) < 2 {
		return nil
	}
	input := make([]rangeSumInput, len(series))
	seen := make(map[uint64]struct{}, len(series))
	groups := make(map[uint64]*rangeSumGroup)
	var ordered []*rangeSumGroup
	buf := make([]byte, 0, 1024)
	for i, s := range series {
		if i%256 == 0 {
			if err := contextDone(ctx, "expression evaluation"); err != nil {
				ev.error(err)
			}
		}
		floats, ok := s.(interface{ FloatOnly() bool })
		if !ok || !floats.FloatOnly() {
			return nil
		}
		metric := s.Labels().DropReserved(schema.IsMetadataLabel)
		hash := metric.Hash()
		if _, ok := seen[hash]; ok {
			return nil
		}
		seen[hash] = struct{}{}
		var key uint64
		key, buf = generateGroupingKey(metric, sum.agg.Grouping, false, buf)
		group := groups[key]
		if group == nil {
			group = &rangeSumGroup{output: Series{DropName: true}, first: i}
			groups[key] = group
			ordered = append(ordered, group)
		}
		group.last = i
		input[i] = rangeSumInput{metric: metric, group: group}
	}
	if len(groups) == len(series) {
		return nil
	}
	// A grid is reused after its last input. Bound the scratch space by
	// the number of groups open at once, accounting for interleaved inputs.
	maxOpen := min(len(series)/2, (16<<20)/steps)
	if len(groups) > maxOpen {
		open := 0
		for i, s := range input {
			if s.group.first == i {
				open++
				if open > maxOpen {
					return nil
				}
			}
			if s.group.last == i {
				open--
			}
		}
	}
	sum.input, sum.groups, sum.steps = input, ordered, steps
	return sum
}

func (s *rangeSum) add(group *rangeSumGroup, step int, value float64) {
	if group.points == nil {
		if n := len(s.free); n != 0 {
			group.points = s.free[n-1]
			s.free = s.free[:n-1]
		} else {
			group.points = make([]rangeSumPoint, s.steps)
		}
	}
	p := &group.points[step]
	if p.seen {
		p.value, p.correction = kahansum.Inc(value, p.value, p.correction)
	} else {
		*p = rangeSumPoint{value: value, seen: true}
	}
}

func (s *rangeSum) finishSeries(ev *evaluator, i, count int) {
	group := s.input[i].group
	if count > 0 {
		group.order = i
	}
	if group.last != i || group.points == nil {
		return
	}
	// The last contributor may precede the last header if that series is empty.
	group.output.Metric = generateGroupingLabels(&s.enh, s.input[group.order].metric, false, s.agg.Grouping)
	n := 0
	for _, p := range group.points {
		if p.seen {
			n++
		}
	}
	group.output.Floats = ev.getFPointSliceExact(n)
	for step, p := range group.points {
		if p.seen {
			group.output.Floats = append(group.output.Floats, FPoint{T: ev.startTimestamp + int64(step)*ev.interval, F: finishFloatSum(p.value, p.correction)})
		}
	}
	clear(group.points)
	s.free = append(s.free, group.points)
	group.points = nil
}

func (s *rangeSum) result(ctx context.Context, ev *evaluator) Matrix {
	if err := contextDone(ctx, "expression evaluation"); err != nil {
		ev.error(err)
	}
	slices.SortFunc(s.groups, func(a, b *rangeSumGroup) int { return a.order - b.order })
	result := make(Matrix, 0, len(s.groups))
	for _, group := range s.groups {
		if len(group.output.Floats) != 0 {
			result = append(result, group.output)
		}
	}
	return result
}
