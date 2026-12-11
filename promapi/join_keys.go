package promapi

import (
	"encoding/binary"
	"maps"
	"math"
	"slices"
	"strings"
	"time"

	"github.com/prometheus/prometheus/model/labels"

	"github.com/prometheus/prometheus/promql/parser"
)

const (
	maxJoinLabels   = 8
	maxJoinKeys     = 4096
	maxJoinKeyBytes = 64 << 10
)

type joinKeyDemand struct {
	names       []string
	keys        []string
	steps       int64
	window      int64
	sampleLimit int64
	seriesLimit uint32
}

// The left selector is read first in engine order and always supplies the
// complete peer metadata. A peer that declines leaves the right Select
// untouched. Limit demand to arithmetic joins with stable raw label keys.
func planJoinKeys(expr parser.Expr, start, end, step int64, sampleLimit int) map[*parser.VectorSelector]*selectDemand {
	for {
		agg, ok := expr.(*parser.AggregateExpr)
		if !ok {
			break
		}
		if !joinKeyAggregate(agg.Op) {
			return nil
		}
		expr = unwrapDemandParens(agg.Expr)
	}
	bin, ok := expr.(*parser.BinaryExpr)
	if !ok {
		return nil
	}
	switch bin.Op {
	case parser.ADD, parser.SUB, parser.MUL, parser.DIV, parser.MOD, parser.POW, parser.ATAN2:
	default:
		return nil
	}
	m := bin.VectorMatching
	if m == nil || !m.On || len(m.MatchingLabels) == 0 || len(m.MatchingLabels) > maxJoinLabels ||
		m.FillValues.LHS != nil || m.FillValues.RHS != nil {
		return nil
	}
	for _, name := range m.MatchingLabels {
		if strings.HasPrefix(name, "__") {
			return nil
		}
	}
	left, leftRange := joinKeySelector(bin.LHS, m.MatchingLabels)
	right, rightRange := joinKeySelector(bin.RHS, m.MatchingLabels)
	if left == nil || right == nil {
		return nil
	}
	steps := int64(1)
	if step > 0 {
		span := uint64(end) - uint64(start)
		if span > math.MaxInt64-1 {
			return nil
		}
		steps += int64(span) / step
	}
	if steps > math.MaxInt64/2 {
		return nil
	}
	names := slices.Clone(m.MatchingLabels)
	slices.Sort(names)
	demand := &joinKeyDemand{
		names: names, steps: steps, window: max(leftRange, rightRange).Milliseconds(), sampleLimit: int64(sampleLimit),
	}
	return map[*parser.VectorSelector]*selectDemand{
		left:  {join: demand, peer: true},
		right: {join: demand},
	}
}

func joinKeyAggregate(op parser.ItemType) bool {
	switch op {
	case parser.SUM, parser.MIN, parser.MAX, parser.AVG:
		return true
	}
	return false
}

func joinKeySelector(expr parser.Expr, names []string) (*parser.VectorSelector, time.Duration) {
	expr = unwrapDemandParens(expr)
	if agg, ok := expr.(*parser.AggregateExpr); ok {
		if agg.Without || !joinKeyAggregate(agg.Op) {
			return nil, 0
		}
		for _, name := range names {
			if !slices.Contains(agg.Grouping, name) {
				return nil, 0
			}
		}
		expr = unwrapDemandParens(agg.Expr)
	}
	if sel, ok := expr.(*parser.VectorSelector); ok && demandSelector(sel) {
		return sel, 0
	}
	call, ok := expr.(*parser.Call)
	if !ok || len(call.Args) != 1 || call.Func.Name != "rate" && call.Func.Name != "increase" {
		return nil, 0
	}
	matrix, ok := call.Args[0].(*parser.MatrixSelector)
	if !ok {
		return nil, 0
	}
	sel, ok := matrix.VectorSelector.(*parser.VectorSelector)
	if !ok || !demandSelector(sel) {
		return nil, 0
	}
	// A filtered, unmatched counter still has to be incapable of emitting a
	// non-counter annotation. The backend also has to prove it is float-only.
	for _, m := range sel.LabelMatchers {
		if m.Name == labels.MetricName && m.Type == labels.MatchEqual &&
			(strings.HasSuffix(m.Value, "_total") || strings.HasSuffix(m.Value, "_sum") ||
				strings.HasSuffix(m.Value, "_count") || strings.HasSuffix(m.Value, "_bucket")) {
			return sel, matrix.Range
		}
	}
	return nil, 0
}

// Use a length-prefixed tuple so absent and empty labels match as in PromQL
// and embedded delimiters cannot collide. Do not retain oversized key sets.
func (d *joinKeyDemand) recordPeer(rows []*series) {
	if len(rows) == 0 || len(rows) > maxJoinKeys || d.window >= d.sampleLimit {
		return
	}
	available := (d.sampleLimit-d.window-1)/(2*d.steps) - int64(len(rows)) - 1
	if available <= 0 {
		return
	}
	var tuple []byte
	size := 0
	for _, name := range d.names {
		size += len(name)
	}
	if size > maxJoinKeyBytes {
		return
	}
	seen := make(map[string]struct{}, len(rows))
	for _, row := range rows {
		if !row.OrderedFloats() {
			return
		}
		tuple = tuple[:0]
		for _, name := range d.names {
			value := row.labels.Get(name)
			tuple = binary.AppendUvarint(tuple, uint64(len(value)))
			if len(value) > maxJoinKeyBytes-len(tuple) {
				return
			}
			tuple = append(tuple, value...)
		}
		if _, ok := seen[string(tuple)]; !ok {
			size += len(tuple)
			if size > maxJoinKeyBytes {
				return
			}
			seen[string(tuple)] = struct{}{}
		}
	}
	d.keys = slices.Sorted(maps.Keys(seen))
	d.seriesLimit = uint32(min(available, math.MaxUint32))
}
