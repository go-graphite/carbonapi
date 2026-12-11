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
	"cmp"
	"context"
	"math"
	"slices"

	"github.com/prometheus/prometheus/model/labels"
	"github.com/prometheus/prometheus/promql/parser"
)

type rangeBinarySeries struct {
	Series
	rightOrdinal int
	hash         uint64
}

func (ev *evaluator) rangeEvalFloatBinary(ctx context.Context, expr *parser.BinaryExpr, matrices []Matrix, numSteps int) (Matrix, bool) {
	op := expr.Op
	switch op {
	case parser.ADD, parser.SUB, parser.MUL, parser.DIV, parser.POW, parser.MOD, parser.ATAN2,
		parser.EQLC, parser.NEQ, parser.GTR, parser.LSS, parser.GTE, parser.LTE:
	default:
		return nil, false
	}

	matching := expr.VectorMatching
	swap := expr.LHS.Type() == parser.ValueTypeScalar || matching != nil && matching.Card == parser.CardOneToMany
	left, right := matrices[0], matrices[1]
	if swap {
		left, right = right, left
	}
	// The scalar always contributes exactly one float per step.
	if matching == nil && (len(right) != 1 || len(right[0].Floats) != numSteps) {
		return nil, false
	}
	// Leave sample-limit failures and their partial peak accounting to the
	// ordinary evaluator. There is at most one result per left input point.
	budget := ev.maxSamples - ev.currentSamples - len(left) - len(right)
	for _, series := range left {
		budget -= len(series.Floats)
		if len(series.Histograms) != 0 || budget < 0 {
			return nil, false
		}
	}
	for _, series := range right {
		if len(series.Histograms) != 0 {
			return nil, false
		}
	}
	if budget < 0 {
		return nil, false
	}

	slots, byHash, ok := ev.planFloatBinary(expr, left, right)
	if !ok {
		return nil, false
	}

	// Keep the original bounded-scratch path for unusually long subquery grids.
	if numSteps > 32768 {
		return ev.rangeEvalFloatBinarySteps(ctx, expr, left, right, slots, byHash, swap), true
	}
	return ev.rangeEvalFloatBinaryPairs(ctx, expr, left, right, slots, byHash, swap, numSteps), true
}

func (ev *evaluator) rangeEvalFloatBinarySteps(ctx context.Context, expr *parser.BinaryExpr, left, right Matrix, slots []rangeBinarySeries, byHash map[uint64]int, swap bool) Matrix {
	op, matching := expr.Op, expr.VectorMatching
	// Each left point can produce at most one result. Write into the part
	// of its slice already consumed by the cursor, preserving the original
	// traversal order (after the same swap as VectorBinop).
	cursors := make([]int, len(left)+len(right))
	leftNext, rightNext := cursors[:len(left)], cursors[len(left):]
	tempNumSamples := ev.currentSamples
	pos := expr.PositionRange()
	scalarComparisonSwapped := matching == nil && swap && op.IsComparisonOperator()
	for ts := ev.startTimestamp; ts <= ev.endTimestamp; ts += ev.interval {
		if err := contextDone(ctx, "expression evaluation"); err != nil {
			ev.error(err)
		}
		gathered := 0
		for i, next := range rightNext {
			if points := right[i].Floats; next < len(points) && points[next].T == ts {
				rightNext[i]++
				gathered++
			}
		}

		written := 0
		for i, next := range leftNext {
			points := left[i].Floats
			if next == len(points) || points[next].T != ts {
				continue
			}
			leftNext[i]++
			gathered++
			slot := &slots[i]
			j := slot.rightOrdinal
			if j < 0 || rightNext[j] == 0 {
				continue
			}
			rp := right[j].Floats[rightNext[j]-1]
			if rp.T != ts {
				continue
			}
			lf, rf := points[next].F, rp.F
			if swap {
				lf, rf = rf, lf
			}
			f, _, keep, _, _ := vectorElemBinop(op, lf, rf, nil, nil, pos, ev.strictCompatibility)
			if expr.ReturnBool {
				f = btos(keep)
			} else if !keep {
				continue
			} else if scalarComparisonSwapped {
				f = rf
			}

			if slot.Floats == nil {
				slot.Floats = points[:0]
				byHash[slot.hash] = i
			}
			slot.Floats = append(slot.Floats, FPoint{T: ts, F: f})
			written++
		}
		// Gathered samples count even when there is no match. Output points
		// stay live for the rest of the range, just as in rangeEvalWithMetadata.
		tempNumSamples += written
		ev.samplesStats.UpdatePeak(tempNumSamples + gathered)
	}

	// Only unmatched inputs remain owned by this evaluator. The outputs
	// own the other left buffers until their consumer releases them.
	for i, series := range left {
		if slots[i].Floats == nil {
			putFPointSlice(series.Floats, ev.strictCompatibility)
		}
	}
	for _, series := range right {
		putFPointSlice(series.Floats, ev.strictCompatibility)
	}
	// Use the original first-emission map assembly. The caller still applies
	// MQE metadata order where needed and sorts the public range result.
	out := make(Matrix, 0, len(byHash))
	for _, i := range byHash {
		out = append(out, slots[i].Series)
	}
	return out
}

// A contiguous run contributes a constant to the samples gathered (inputs) or
// retained (outputs) at each step in the run. Record only its boundaries.
// A full-grid run needs no per-step storage.
type rangeBinarySampleCounts struct {
	start, interval int64
	steps           int
	full            [2]int
	deltas          [][2]int
}

func (c *rangeBinarySampleCounts) add(points []FPoint, output int) {
	switch len(points) {
	case 0:
		return
	case c.steps:
		c.full[output]++
		return
	}
	if c.deltas == nil {
		c.deltas = make([][2]int, c.steps+1)
	}
	first := int((points[0].T - c.start) / c.interval)
	last := int((points[len(points)-1].T - c.start) / c.interval)
	if last-first+1 == len(points) {
		c.deltas[first][output]++
		c.deltas[last+1][output]--
		return
	}
	for _, p := range points {
		step := int((p.T - c.start) / c.interval)
		c.deltas[step][output]++
		c.deltas[step+1][output]--
	}
}

func (c *rangeBinarySampleCounts) peak(samples int) int {
	if c.deltas == nil {
		return samples + c.full[0] + c.full[1]*c.steps
	}
	gathered, written := c.full[0], c.full[1]
	peak := samples
	for _, step := range c.deltas[:c.steps] {
		gathered += step[0]
		written += step[1]
		samples += written
		peak = max(peak, samples+gathered)
	}
	return peak
}

// Match one pair at a time after the plan has ruled out step-dependent errors.
// A cursor visits only the pair's points. With a full right grid, its timestamp
// determines the matching index directly, including across gaps on the left.
func (ev *evaluator) rangeEvalFloatBinaryPairs(ctx context.Context, expr *parser.BinaryExpr, left, right Matrix, slots []rangeBinarySeries, byHash map[uint64]int, swap bool, numSteps int) Matrix {
	if err := contextDone(ctx, "expression evaluation"); err != nil {
		ev.error(err)
	}
	counts := rangeBinarySampleCounts{start: ev.startTimestamp, interval: ev.interval, steps: numSteps}
	op, pos := expr.Op, expr.PositionRange()
	scalarComparisonSwapped := expr.VectorMatching == nil && swap && op.IsComparisonOperator()
	var divisor float64
	divideByConstant := expr.VectorMatching == nil && !swap && op == parser.DIV
	if divideByConstant {
		scalar := right[0].Floats
		divisor = scalar[0].F
		bits := math.Float64bits(divisor)
		for _, point := range scalar[1:] {
			if math.Float64bits(point.F) != bits {
				divideByConstant = false
				break
			}
		}
	}
	emitted := make([]int, 0, len(left))
	for i, series := range left {
		if err := contextDone(ctx, "expression evaluation"); err != nil {
			ev.error(err)
		}
		points := series.Floats
		counts.add(points, 0)
		slot := &slots[i]
		if slot.rightOrdinal < 0 {
			putFPointSlice(points, ev.strictCompatibility)
			continue
		}
		other := right[slot.rightOrdinal].Floats
		result := points[:0]
		if divideByConstant {
			// Division by a fixed scalar keeps all points on the input
			// grid. Retain the usual sample accounting and ordering.
			for i := range points {
				if i%256 == 0 {
					if err := contextDone(ctx, "expression evaluation"); err != nil {
						ev.error(err)
					}
				}
				points[i].F /= divisor
			}
			result = points
		} else {
			j := 0
			for k, p := range points {
				if k%256 == 0 {
					if err := contextDone(ctx, "expression evaluation"); err != nil {
						ev.error(err)
					}
				}
				switch {
				case len(other) == numSteps && len(points) == numSteps:
					j = k
				case len(other) == numSteps:
					j = int((p.T - ev.startTimestamp) / ev.interval)
				default:
					for j < len(other) && other[j].T < p.T {
						j++
					}
					if j < len(other) && other[j].T != p.T {
						continue
					}
				}
				if j == len(other) {
					break
				}
				lf, rf := p.F, other[j].F
				if swap {
					lf, rf = rf, lf
				}
				f, _, keep, _, _ := vectorElemBinop(op, lf, rf, nil, nil, pos, ev.strictCompatibility)
				if expr.ReturnBool {
					f = btos(keep)
				} else if !keep {
					continue
				} else if scalarComparisonSwapped {
					f = rf
				}
				result = append(result, FPoint{T: p.T, F: f})
			}
		}
		if len(result) == 0 {
			putFPointSlice(points, ev.strictCompatibility)
			continue
		}
		slot.Floats = result
		counts.add(result, 1)
		emitted = append(emitted, i)
	}
	for _, series := range right {
		counts.add(series.Floats, 0)
		putFPointSlice(series.Floats, ev.strictCompatibility)
	}
	ev.samplesStats.UpdatePeak(counts.peak(ev.currentSamples))

	// Preserve first-emission order, with left ordinal breaking ties, before
	// assembling the same label-hash map as the step evaluator.
	slices.SortStableFunc(emitted, func(i, j int) int {
		return cmp.Compare(slots[i].Floats[0].T, slots[j].Floats[0].T)
	})
	for _, i := range emitted {
		byHash[slots[i].hash] = i
	}
	// The input is consumed. Reuse its series headers when the result is
	// at least half as large, without retaining its unused points.
	reuseLeft := len(byHash) > 0 && len(byHash) >= len(left)-len(byHash)
	var out Matrix
	if reuseLeft {
		out = left[:0]
	} else {
		out = make(Matrix, 0, len(byHash))
	}
	for _, i := range byHash {
		out = append(out, slots[i].Series)
	}
	if reuseLeft {
		clear(left[len(out):])
	}
	return out
}

func (ev *evaluator) planFloatBinary(expr *parser.BinaryExpr, left, right Matrix) ([]rangeBinarySeries, map[uint64]int, bool) {
	matching := expr.VectorMatching
	var rightBySignature map[string]int
	var signature func(labels.Labels) []byte
	if matching != nil {
		if matching.FillValues.LHS != nil || matching.FillValues.RHS != nil {
			return nil, nil, false
		}
		signature = vectorMatchKeyBytes(matching, make([]byte, 0, 1024), true)
		rightBySignature = make(map[string]int, len(right))
		for i, series := range right {
			key := signature(series.Metric)
			if _, duplicate := rightBySignature[string(key)]; duplicate {
				return nil, nil, false
			}
			rightBySignature[string(key)] = i
		}
	}

	slots := make([]rangeBinarySeries, len(left))
	byHash := make(map[uint64]int, len(left))
	enh := &EvalNodeHelper{}
	for i, series := range left {
		slot := &slots[i]
		var cached cachedResultMetric
		dropName := expr.ReturnBool
		if matching == nil {
			metric := series.Metric
			changeSchema := changesMetricSchema(expr.Op) || expr.ReturnBool
			if changeSchema && !ev.enableDelayedNameRemoval {
				metric = dropScalarMetricName(metric, ev.strictCompatibility)
			}
			dropName = series.DropName || changeSchema
			cached = cachedResultMetric{metric: metric, hash: metric.Hash()}
		} else {
			key := signature(series.Metric)
			j, found := rightBySignature[string(key)]
			if !found {
				slot.rightOrdinal = -1
				continue
			}
			slot.rightOrdinal = j
			if matching.Card == parser.CardOneToOne {
				// A second left series for the same right series needs
				// the step-level duplicate diagnostics.
				rightBySignature[string(key)] = -1
				if j < 0 {
					return nil, nil, false
				}
			}
			cached = cacheResultMetric(series.Metric, right[j].Metric, expr.Op, matching, !ev.enableDelayedNameRemoval && dropName, enh)
		}
		if _, duplicate := byHash[cached.hash]; duplicate {
			return nil, nil, false
		}
		byHash[cached.hash] = i
		slot.Series = Series{Metric: cached.metric, DropName: dropName}
		slot.hash = cached.hash
	}
	clear(byHash)
	return slots, byHash, true
}
