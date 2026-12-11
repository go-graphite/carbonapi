// Copyright The Prometheus Authors
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at http://www.apache.org/licenses/LICENSE-2.0.

package promql

import (
	"context"
	"fmt"
	"slices"

	"github.com/prometheus/prometheus/promql/parser"
	"github.com/prometheus/prometheus/schema"
	"github.com/prometheus/prometheus/storage"
	"github.com/prometheus/prometheus/tsdb/chunkenc"
	"github.com/prometheus/prometheus/util/annotations"
)

type rangePushdownPlan interface {
	RangePushdown() (planned, grouped, pushed bool, sourceSeries int)
}

func rangePushdownSelector(expr parser.Expr) (*parser.VectorSelector, rangePushdownPlan) {
	call, ok := expr.(*parser.Call)
	if !ok || len(call.Args) != 1 {
		return nil, nil
	}
	ms, ok := call.Args[0].(*parser.MatrixSelector)
	if !ok {
		return nil, nil
	}
	vs, ok := ms.VectorSelector.(*parser.VectorSelector)
	if !ok {
		return nil, nil
	}
	plan, _ := vs.UnexpandedSeriesSet.(rangePushdownPlan)
	return vs, plan
}

// Acknowledged rows are evaluated values on the selector's grid. Reading them
// as an instant selector would carry values across empty steps and filter float
// bits that happen to equal a staleness marker.
func (ev *evaluator) evalPushedRange(ctx context.Context, expr parser.Expr, grouped bool) (Matrix, annotations.Annotations, bool) {
	vs, plan := rangePushdownSelector(expr)
	if !ev.strictCompatibility || plan == nil {
		return nil, nil, false
	}
	if planned, aggregating, _, _ := plan.RangePushdown(); !planned || grouped != aggregating {
		return nil, nil, false
	}
	warnings, err := checkAndExpandSeriesSet(ctx, vs)
	if err != nil {
		ev.error(errWithWarnings{fmt.Errorf("expanding series: %w", err), warnings})
	}
	if _, _, pushed, _ := plan.RangePushdown(); !pushed {
		return nil, nil, false
	}

	fn := expr.(*parser.Call).Func.Name
	dropName := fn != "first_over_time" && fn != "last_over_time"
	offset := durationMilliseconds(vs.Offset)
	steps := ev.numSteps()
	mat := make(Matrix, 0, len(vs.Series))
	var lastInputs map[string]uint32
	if grouped {
		lastInputs = make(map[string]uint32, len(vs.Series))
	}
	var it chunkenc.Iterator
	for _, s := range vs.Series {
		if err := contextDone(ctx, "expression evaluation"); err != nil {
			ev.error(err)
		}
		metric := s.Labels()
		if dropName && !grouped {
			metric = metric.DropReserved(schema.IsMetadataLabel)
		}
		var order []uint32
		capacity := min(steps, 16)
		var count int
		if grouped {
			order, count = s.(interface{ RangeGroupOrder() ([]uint32, int) }).RangeGroupOrder()
			// The Select decoder already counted the evaluated points. A
			// shard can keep at most its own number of grid steps.
			capacity = min(steps, count)
		}
		var points []FPoint
		var last uint32
		if grouped && vs.Timestamp == nil && len(order) == 2 {
			points = ev.pushedConstantGrid(s, offset, count)
			last = order[0]
		}
		if points == nil {
			points, last, it = ev.pushedRangePoints(s, it, order, grouped, vs.Timestamp != nil, offset, capacity, steps)
		}
		if len(points) > 0 {
			mat = append(mat, Series{Metric: metric, Floats: points, DropName: dropName && !grouped})
			ev.currentSamples += len(points)
			if grouped {
				lastInputs[metric.MapKey()] = last
			}
		}
	}
	if grouped {
		// Metadata includes even empty input series. Actual aggregation
		// values follow the last sampled input in this evaluator's grid,
		// which can be a shard of the grid fetched from storage.
		slices.SortFunc(mat, func(a, b Series) int {
			return int(lastInputs[a.Metric.MapKey()]) - int(lastInputs[b.Metric.MapKey()])
		})
	} else if mat.ContainsSameLabelset() {
		ev.errorf("vector cannot contain metrics with the same labelset")
	}
	// The transport verified these names against the complete evaluated
	// grid. Emit them here, in the same expression order as local evaluation,
	// even when an earlier metadata pass already expanded the selector.
	if info, ok := plan.(interface{ RangeRateInfoNames() []string }); ok {
		pos := expr.(*parser.Call).Args[0].PositionRange()
		for _, name := range info.RangeRateInfoNames() {
			warnings.Add(annotations.NewPossibleNonCounterInfo(name, pos))
		}
	}
	ev.samplesStats.UpdatePeak(ev.currentSamples)
	return mat, warnings, true
}

// The transport can supply an entire constant grid without per-point iteration.
// Leave clipped grids, @ replication and other encodings to the iterator.
func (ev *evaluator) pushedConstantGrid(s storage.Series, offset int64, count int) []FPoint {
	grid, ok := s.(interface {
		RangeGroupConstantGrid() (int64, int64, float64, bool)
	})
	if !ok {
		return nil
	}
	start, step, value, ok := grid.RangeGroupConstantGrid()
	if !ok || step != ev.interval || count < 2 {
		return nil
	}
	first := start + offset
	if (offset > 0 && first < start) || (offset < 0 && first > start) ||
		first < ev.startTimestamp || first > ev.endTimestamp ||
		uint64(count-1) > (uint64(ev.endTimestamp)-uint64(first))/uint64(step) {
		return nil
	}
	points := ev.getFPointSliceExact(count)[:count]
	for i := range points {
		points[i] = FPoint{T: first + int64(i)*step, F: value}
	}
	return points
}

func (ev *evaluator) pushedRangePoints(s storage.Series, it chunkenc.Iterator, order []uint32, grouped, fixed bool, offset int64, capacity, steps int) ([]FPoint, uint32, chunkenc.Iterator) {
	var points []FPoint
	var rank, last uint32
	nextOrder := 0
	it = s.Iterator(it)
	for i, typ := 0, it.Next(); typ != chunkenc.ValNone; i, typ = i+1, it.Next() {
		if typ != chunkenc.ValFloat {
			ev.errorf("invalid pushed range sample type")
		}

		if grouped && i == nextOrder {
			if len(order) < 2 {
				ev.errorf("truncated pushed range order")
			}
			rank = order[0]
			nextOrder += int(order[1])
			order = order[2:]
		}
		t, f := it.At()
		ts := t + offset
		if ts < ev.startTimestamp {
			continue
		}
		if ts > ev.endTimestamp {
			break
		}
		if points == nil {
			if fixed {
				capacity = steps
			}
			points = ev.getFPointSliceExact(capacity)
		}
		points = append(points, FPoint{T: ts, F: f})
		if grouped {
			last = max(last, rank)
		}
		if fixed {
			// The range function sees the same window at every step.
			for step := 1; step < steps; step++ {
				points = append(points, FPoint{T: ts + int64(step)*ev.interval, F: f})
			}
			break
		}
	}
	if err := it.Err(); err != nil {
		ev.error(err)
	}
	return points, last, it
}
