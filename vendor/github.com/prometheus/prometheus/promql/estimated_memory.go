package promql

import (
	"fmt"
	"math/bits"

	"github.com/prometheus/prometheus/model/labels"
	"github.com/prometheus/prometheus/promql/parser"
	"github.com/prometheus/prometheus/storage"
)

// ErrEstimatedMemoryLimit records the configured limit and the estimate at the
// rejected allocation. The serving layer owns the public error message.
type ErrEstimatedMemoryLimit struct {
	Limit     uint64
	Estimated uint64
}

func (e ErrEstimatedMemoryLimit) Error() string {
	return fmt.Sprintf("estimated query memory limit exceeded (%d bytes)", e.Limit)
}

type estimatedMemoryOpts struct {
	QueryOpts
	limit uint64
}

// WithEstimatedMemoryLimit adds an estimated-memory budget to a query's options.
// Zero disables the budget. The options can be reused across queries.
func WithEstimatedMemoryLimit(opts QueryOpts, limit uint64) QueryOpts {
	if limit == 0 {
		return opts
	}
	if opts == nil {
		opts = NewPrometheusQueryOpts(false, 0)
	}
	return estimatedMemoryOpts{QueryOpts: opts, limit: limit}
}

func estimatedMemoryLimit(opts QueryOpts) uint64 {
	if o, ok := opts.(estimatedMemoryOpts); ok {
		return o.limit
	}
	return 0
}

// These are MQE 3.0.1's charges on 64-bit hosts with packed string labels.
// They describe its estimated memory, independently of our slice capacities.
const (
	memoryFloatPoint     = 16
	memoryHistogramPoint = 16 + 288
	memoryMetadata       = 24
	memoryVectorSample   = 48
)

func memoryBucket(n int) uint64 {
	if n == 0 {
		return 0
	}
	return uint64(1) << bits.Len(uint(n-1))
}

func memoryLabels(ls labels.Labels) uint64 {
	// ByteSize is the packed representation in the default build. Preserve
	// that estimate in builds using one of Prometheus' other label layouts.
	if labels.ImplementationName == "stringlabels" {
		return ls.ByteSize()
	}
	var bytes uint64
	ls.Range(func(l labels.Label) {
		bytes += memoryLabelString(l.Name) + memoryLabelString(l.Value)
	})
	return bytes
}

func memoryLabelString(s string) uint64 {
	if len(s) < 255 {
		return uint64(len(s)) + 1
	}
	return uint64(len(s)) + 4
}

type estimatedMemory struct {
	limit, used uint64
	instant     bool
	plan        *memoryPlan

	// These root shapes can account in MQE's series order while the existing
	// evaluator computes the values. Compound expressions use the lifetimes
	// of the evaluator's materialized inputs.
	selector      *parser.VectorSelector
	window        *parser.MatrixSelector
	rangeCall     *parser.Call
	subquery      *parser.SubqueryExpr
	literalBinary *parser.BinaryExpr
	literal       float64
	scalarLeft    bool
	aggregation   *parser.AggregateExpr
}

func unwrapMemoryExpr(expr parser.Expr) parser.Expr {
	for {
		switch e := expr.(type) {
		case *parser.ParenExpr:
			expr = e.Expr
		default:
			return expr
		}
	}
}

func newEstimatedMemory(limit uint64, expr parser.Expr, instant bool) *estimatedMemory {
	if limit == 0 {
		return nil
	}
	m := &estimatedMemory{limit: limit, instant: instant, plan: buildMemoryPlan(expr)}
	switch e := unwrapMemoryExpr(expr).(type) {
	case *parser.VectorSelector:
		if !e.Smoothed {
			m.selector = e
		}
	case *parser.MatrixSelector:
		m.window = e
	case *parser.SubqueryExpr:
		if selector, ok := unwrapMemoryExpr(e.Expr).(*parser.VectorSelector); ok && selector.Timestamp == nil && !selector.Smoothed {
			m.selector, m.subquery = selector, e
		}
	case *parser.AggregateExpr:
		if e.Op == parser.SUM || e.Op == parser.COUNT || e.Op == parser.GROUP {
			switch child := unwrapMemoryExpr(e.Expr).(type) {
			case *parser.VectorSelector:
				if child.Timestamp == nil && !child.Smoothed {
					m.selector, m.aggregation = child, e
				}
			case *parser.Call:
				if m.setRangeCall(child) {
					m.aggregation = e
				}
			}
		}
	case *parser.BinaryExpr:
		vector, scalar := unwrapMemoryExpr(e.LHS), unwrapMemoryExpr(e.RHS)
		left := vector.Type() == parser.ValueTypeScalar
		if left {
			vector, scalar = scalar, vector
		}
		if sel, ok := vector.(*parser.VectorSelector); ok && sel.Timestamp == nil && !sel.Smoothed {
			if literal, ok := scalar.(*parser.NumberLiteral); ok {
				m.selector, m.literalBinary, m.literal, m.scalarLeft = sel, e, literal.Val, left
			}
		}
	case *parser.Call:
		m.setRangeCall(e)
	}
	return m
}

// These unary range functions need only the input window and the output
// points. Other functions can have additional state.
func (m *estimatedMemory) setRangeCall(e *parser.Call) bool {
	switch e.Func.Name {
	case "rate", "increase", "irate", "delta", "idelta", "sum_over_time", "avg_over_time",
		"count_over_time", "present_over_time", "min_over_time", "max_over_time", "last_over_time", "resets":
		if matrix, ok := unwrapMemoryExpr(e.Args[0]).(*parser.MatrixSelector); ok && meterRangeSelector(matrix) {
			m.window, m.rangeCall = matrix, e
			return true
		}
	}
	return false
}

func meterRangeSelector(matrix *parser.MatrixSelector) bool {
	sel := matrix.VectorSelector.(*parser.VectorSelector)
	// A matrix synthesized from a subquery has no label matchers.
	return len(sel.LabelMatchers) > 0 && !sel.Anchored && !sel.Smoothed
}

func (m *estimatedMemory) modeled() bool {
	return m.selector != nil || m.window != nil
}

func (m *estimatedMemory) add(bytes uint64) uint64 {
	if bytes > m.limit-m.used {
		estimate, carry := bits.Add64(m.used, bytes, 0)
		if carry != 0 {
			estimate = ^uint64(0)
		}
		panic(ErrEstimatedMemoryLimit{Limit: m.limit, Estimated: estimate})
	}
	m.used += bytes
	return bytes
}

func (m *estimatedMemory) release(bytes uint64) {
	m.used -= bytes
}

func (m *estimatedMemory) slice(n int, unit uint64) uint64 {
	// Check the multiplication without an overflowing intermediate value.
	high, size := bits.Mul64(memoryBucket(n), unit)
	if high != 0 {
		panic(ErrEstimatedMemoryLimit{Limit: m.limit, Estimated: ^uint64(0)})
	}
	return m.add(size)
}

func (m *estimatedMemory) seriesMetadata(series []storage.Series) uint64 {
	bytes := m.slice(len(series), memoryMetadata)
	for _, s := range series {
		bytes += m.add(memoryLabels(s.Labels()))
	}
	return bytes
}

func (m *estimatedMemory) matrixResult(ev *evaluator, expr parser.Expr, mat Matrix, base uint64) {
	// Selectors and matrix functions account as they build the matrix.
	// Parentheses and subqueries pass ownership of the child's result.
	switch e := expr.(type) {
	case *parser.ParenExpr, *parser.SubqueryExpr, *parser.MatrixSelector:
		return
	case *parser.VectorSelector:
		if !e.Smoothed {
			return
		}
	case *parser.Call:
		if len(e.Args) == 1 && e.Func.Name != "absent_over_time" {
			if ms, ok := unwrapMemoryExpr(e.Args[0]).(*parser.MatrixSelector); ok && meterRangeSelector(ms) {
				return
			}
		}
	case *parser.StepInvariantExpr:
		if expr.Type() == parser.ValueTypeMatrix || ev.numSteps() == 1 {
			return
		}
	case *parser.UnaryExpr:
		m.used = base
	}

	before := m.used
	_, repeats := expr.(*parser.StepInvariantExpr)
	var metadata uint64
	if expr.Type() != parser.ValueTypeScalar {
		metadata = memoryBucket(len(mat)) * memoryMetadata
		for _, s := range mat {
			metadata += memoryLabels(s.Metric)
		}
		if !repeats {
			m.add(metadata)
		}
	}
	for _, s := range mat {
		if len(s.Floats) > 0 {
			m.slice(ev.memoryRemaining(s.Floats[0].T, len(s.Floats)), memoryFloatPoint)
		}
		if len(s.Histograms) > 0 {
			m.slice(ev.memoryRemaining(s.Histograms[0].T, len(s.Histograms)), memoryHistogramPoint)
		}
	}
	m.used = base + (m.used - before)
	if repeats {
		// The expanded points replace the single-step points. Metadata is reused.
		m.add(metadata)
	}
}

func (ev *evaluator) memoryRemaining(first int64, count int) int {
	return max(count, int((ev.endTimestamp-first)/ev.interval)+1)
}

// memorySeries handles the ownership of a series' point slices. MQE frees
// instant-vector points after copying to its result vector. A range query
// retains the slices with the matrix result.
type memorySeries struct {
	*estimatedMemory
	steps, count    int
	rootVector      bool
	vectorAllocated bool
	groups          []*memoryGroup
}

func (ev *evaluator) startMemorySeries(series []storage.Series, selector *parser.VectorSelector, window *parser.MatrixSelector, call *parser.Call) *memorySeries {
	m := ev.memory
	if m == nil || ev.startTimestamp > ev.endTimestamp {
		return nil
	}
	if m.modeled() && (m.selector != selector || m.window != window || m.rangeCall != call) {
		return nil
	}
	sink := &memorySeries{estimatedMemory: m, steps: ev.numSteps(), count: len(series)}
	metadata := m.seriesMetadata(series)
	dropName := m.literalBinary != nil && (!m.literalBinary.Op.IsComparisonOperator() || m.literalBinary.ReturnBool) ||
		call != nil && call.Func.Name != "last_over_time" && call.Func.Name != "first_over_time"
	if dropName {
		for _, s := range series {
			ls := s.Labels()
			if ls.Has(labels.MetricName) {
				bytes := memoryLabelString(labels.MetricName) + memoryLabelString(ls.Get(labels.MetricName))
				m.release(bytes)
				metadata -= bytes
			}
		}
	}
	if m.aggregation != nil {
		sink.startGroups(series, dropName)
		m.release(metadata)
	}

	sink.rootVector = m.instant && (m.selector != nil && m.subquery == nil || m.rangeCall != nil)
	return sink
}

type memorySeriesPoints struct {
	floats, histograms uint64
}

func (s *memorySeries) finish(i int, series Series, ev *evaluator, points memorySeriesPoints) {
	if s.aggregation != nil {
		s.accumulateGroup(i, series, ev, points)
		return
	}
	if s.subquery != nil {
		s.slice(len(series.Floats), memoryFloatPoint)
		s.slice(len(series.Histograms), memoryHistogramPoint)
		s.release(points.floats + points.histograms)
		return
	}
	if s.literalBinary != nil {
		points = s.binaryOutput(series, points)
	}
	if s.rootVector {
		if points.floats+points.histograms != 0 {
			s.resultVector()
		}
		s.release(points.floats + points.histograms)
	}
}

// Scalar operations can reuse a homogeneous series' points. Mixed series
// need new output slices before returning their input slices.
func (s *memorySeries) binaryOutput(series Series, in memorySeriesPoints) memorySeriesPoints {
	op := s.literalBinary.Op
	floats := len(series.Floats) > 0
	if floats && op.IsComparisonOperator() && !s.literalBinary.ReturnBool {
		floats = false
		for _, p := range series.Floats {
			lhs, rhs := p.F, s.literal
			if s.scalarLeft {
				lhs, rhs = rhs, lhs
			}
			_, _, keep, _, _ := vectorElemBinop(op, lhs, rhs, nil, nil, s.literalBinary.PositionRange(), true)
			if keep {
				floats = true
				break
			}
		}
	}
	histograms := len(series.Histograms) > 0 && (op == parser.MUL || op == parser.DIV && !s.scalarLeft)
	var out memorySeriesPoints
	if in.floats != 0 && in.histograms != 0 {
		count := len(series.Floats) + len(series.Histograms)
		if floats {
			out.floats = s.slice(count, memoryFloatPoint)
		}
		if histograms {
			out.histograms = s.slice(count, memoryHistogramPoint)
		}
		s.release(in.floats + in.histograms)
		return out
	}
	if floats {
		out.floats = in.floats
	}
	if histograms {
		out.histograms = in.histograms
	}
	s.release(in.floats + in.histograms - out.floats - out.histograms)
	return out
}

func (s *memorySeries) resultVector() {
	if !s.vectorAllocated {
		s.slice(s.count, memoryVectorSample)
		s.vectorAllocated = true
	}
}

type memoryGroup struct {
	last               int
	state              uint64
	floats, histograms []uint64
}

func (s *memorySeries) startGroups(series []storage.Series, dropName bool) {
	groups := make(map[string]*memoryGroup)
	s.groups = make([]*memoryGroup, len(series))
	a := s.aggregation
	enh := &EvalNodeHelper{}
	for i, entry := range series {
		ls := entry.Labels()
		if dropName {
			ls = ls.DropMetricName()
		}
		ls = generateGroupingLabels(enh, ls, a.Without, a.Grouping)
		key := string(ls.Bytes(nil))
		g := groups[key]
		if g == nil {
			g = &memoryGroup{}
			groups[key] = g
			s.add(memoryLabels(ls))
		}
		g.last = i
		s.groups[i] = g
	}
	s.count = len(groups)
	s.slice(s.count, memoryMetadata)
}

func (s *memorySeries) accumulateGroup(i int, series Series, ev *evaluator, points memorySeriesPoints) {
	g := s.groups[i]
	words := (s.steps-1)/64 + 1
	op := s.aggregation.Op
	if op != parser.SUM {
		if g.floats == nil && len(series.Floats)+len(series.Histograms) > 0 {
			g.state += s.slice(s.steps, 8)
			g.floats = make([]uint64, words)
		}
		for _, p := range series.Histograms {
			markMemoryStep(g.floats, ev, p.T)
		}
	} else {
		if g.floats == nil && len(series.Floats) > 0 {
			g.state += s.slice(s.steps, 8)
			g.state += s.slice(s.steps, 8)
			g.state += s.slice(s.steps, 1)
			g.floats = make([]uint64, words)
		}
		if g.histograms == nil && len(series.Histograms) > 0 {
			g.state += s.slice(s.steps, 8)
			g.histograms = make([]uint64, words)
		}
		for _, p := range series.Histograms {
			markMemoryStep(g.histograms, ev, p.T)
		}
	}
	for _, p := range series.Floats {
		markMemoryStep(g.floats, ev, p.T)
	}
	s.release(points.floats + points.histograms)
	if i != g.last {
		return
	}

	var floats, histograms int
	if g.floats != nil && g.histograms != nil {
		for j := range g.floats {
			// Sum omits steps that contain both sample types.
			floats += bits.OnesCount64(g.floats[j] &^ g.histograms[j])
			histograms += bits.OnesCount64(g.histograms[j] &^ g.floats[j])
		}
	} else {
		for _, word := range g.floats {
			floats += bits.OnesCount64(word)
		}
		for _, word := range g.histograms {
			histograms += bits.OnesCount64(word)
		}
	}
	out := s.slice(floats, memoryFloatPoint) + s.slice(histograms, memoryHistogramPoint)
	s.release(g.state)
	g.floats, g.histograms = nil, nil
	if s.rootVector && out != 0 {
		s.resultVector()
		s.release(out)
	}
}

func markMemoryStep(words []uint64, ev *evaluator, timestamp int64) {
	step := (timestamp - ev.startTimestamp) / ev.interval
	words[step/64] |= uint64(1) << (step % 64)
}

// A range selector reuses the same ring for successive windows and series.
// Growth temporarily holds both the new buffer and the previous buffer.
type memoryWindow struct {
	*estimatedMemory
	floatCap, histogramCap int
}

func newMemoryWindow(series *memorySeries) *memoryWindow {
	if series == nil {
		return nil
	}
	return &memoryWindow{estimatedMemory: series.estimatedMemory}
}

func (m *memoryWindow) grow(size int, histogram bool) {
	capacity, unit := &m.floatCap, uint64(memoryFloatPoint)
	if histogram {
		capacity, unit = &m.histogramCap, memoryHistogramPoint
	}
	if size > *capacity {
		newCap := int(memoryBucket(max(2, size)))
		m.slice(newCap, unit)
		m.release(uint64(*capacity) * unit)
		*capacity = newCap
	}
}

func (m *memoryWindow) close() {
	m.release(uint64(m.floatCap)*memoryFloatPoint + uint64(m.histogramCap)*memoryHistogramPoint)
}
