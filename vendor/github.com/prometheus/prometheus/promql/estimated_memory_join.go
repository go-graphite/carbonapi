package promql

import (
	"context"
	"slices"
	"sort"
	"strconv"

	"github.com/prometheus/prometheus/model/histogram"
	"github.com/prometheus/prometheus/model/labels"
	"github.com/prometheus/prometheus/model/value"
	"github.com/prometheus/prometheus/promql/parser"
	"github.com/prometheus/prometheus/schema"
	"github.com/prometheus/prometheus/storage"
	"github.com/prometheus/prometheus/tsdb/chunkenc"
	"github.com/prometheus/prometheus/util/annotations"
	"github.com/prometheus/prometheus/util/stats"
)

// A capped query with a reservation plan uses evaluator samples to replay the
// reservation order of a series-at-a-time plan. The replay holds labels and
// sample counts, without retaining any of the evaluator's pooled slices.
type memoryPlan struct {
	root  *memoryPlanNode
	nodes map[parser.Expr]*memoryPlanNode
}

type memoryPlanNode struct {
	expr            parser.Expr
	children        []*memoryPlanNode
	steps           int
	start, interval int64
	window          *parser.MatrixSelector
	statsBytes      uint64
	hasBoundary     bool
	samples         map[string]memorySamples
	shared          *memorySharedSource
	consumer        int
}

type memorySamples struct {
	floats, histograms memorySampleSet
}

type memorySampleSet struct {
	count, first, last int
	// Non-contiguous sample sets keep their step indices only for operations
	// that need to distinguish contributors with the same output labels.
	indices []int
}

func (s memorySamples) count() int { return s.floats.count + s.histograms.count }

func measureSampleSet[P FPoint | HPoint](points []P, timeOf func(P) int64, start, interval int64) memorySampleSet {
	if len(points) == 0 {
		return memorySampleSet{}
	}
	index := func(p P) int { return int((timeOf(p) - start) / interval) }
	s := memorySampleSet{count: len(points), first: index(points[0]), last: index(points[len(points)-1])}
	if s.last-s.first+1 != s.count {
		s.indices = make([]int, len(points))
		for i, p := range points {
			s.indices[i] = index(p)
		}
	}
	return s
}

func (s memorySampleSet) has(step int) bool {
	if len(s.indices) != 0 {
		_, ok := slices.BinarySearch(s.indices, step)
		return ok
	}
	return s.count != 0 && step >= s.first && step <= s.last
}

func (s memorySampleSet) excluding(mask []bool) memorySampleSet {
	return s.filter(func(step int) bool { return !mask[step] })
}

func (s memorySampleSet) filter(keep func(int) bool) memorySampleSet {
	var out memorySampleSet
	for step := s.first; s.count > 0 && step <= s.last; step++ {
		if s.has(step) && keep(step) {
			if out.count == 0 {
				out.first = step
			}
			if out.indices == nil && out.count > 0 && step != out.last+1 {
				out.indices = make([]int, out.count, s.count)
				for i := range out.indices {
					out.indices[i] = out.first + i
				}
			}
			if out.indices != nil {
				out.indices = append(out.indices, step)
			}
			out.count++
			out.last = step
		}
	}
	return out
}

func (s memorySampleSet) withoutBoundary() memorySampleSet {
	if s.count == 0 || s.first != 0 {
		return s
	}
	if s.count == 1 {
		return memorySampleSet{}
	}
	s.count--
	s.first++
	if len(s.indices) != 0 {
		s.indices = s.indices[1:]
		s.first = s.indices[0]
	}
	return s
}

func (s memorySampleSet) mark(mask []bool) {
	if len(s.indices) != 0 {
		for _, step := range s.indices {
			mask[step] = true
		}
	} else if s.count > 0 {
		for step := s.first; step <= s.last; step++ {
			mask[step] = true
		}
	}
}

func buildMemoryPlan(expr parser.Expr) *memoryPlan {
	p := &memoryPlan{nodes: make(map[parser.Expr]*memoryPlanNode)}
	root, compound := p.build(expr)
	if root == nil || !compound {
		return nil
	}
	p.root = root
	p.share(root, make(map[string]*memoryPlanNode), "")
	return p
}

func (p *memoryPlan) build(expr parser.Expr) (*memoryPlanNode, bool) {
	expr = unwrapMemoryExpr(expr)
	n := &memoryPlanNode{expr: expr}
	var children []parser.Expr
	var compound bool
	switch e := expr.(type) {
	case *parser.VectorSelector:
		if e.Smoothed || e.Anchored {
			return nil, false
		}
	case *parser.BinaryExpr:
		leftVector := e.LHS.Type() == parser.ValueTypeVector
		rightVector := e.RHS.Type() == parser.ValueTypeVector
		if leftVector && rightVector {
			if e.VectorMatching == nil || e.VectorMatching.FillValues.LHS != nil || e.VectorMatching.FillValues.RHS != nil {
				return nil, false
			}
			compound = true
			children = []parser.Expr{e.LHS, e.RHS}
		} else {
			vector, scalar := e.LHS, e.RHS
			if rightVector {
				vector, scalar = scalar, vector
			}
			if (!leftVector && !rightVector) || !constantMemoryScalar(scalar) {
				return nil, false
			}
			children = []parser.Expr{vector}
			_, directSelector := unwrapMemoryExpr(vector).(*parser.VectorSelector)
			compound = !directSelector
		}
	case *parser.AggregateExpr:
		if e.Op != parser.SUM && e.Op != parser.COUNT && e.Op != parser.GROUP {
			return nil, false
		}
		children = []parser.Expr{e.Expr}
		_, compound = unwrapMemoryExpr(e.Expr).(*parser.AggregateExpr)
	case *parser.SubqueryExpr:
		children = []parser.Expr{e.Expr}
		compound = true
	case *parser.StepInvariantExpr:
		if e.Type() != parser.ValueTypeVector && e.Type() != parser.ValueTypeMatrix {
			return nil, false
		}
		children = []parser.Expr{e.Expr}
		compound = true
	case *parser.Call:
		if e.Func.Name == "label_replace" {
			children = []parser.Expr{e.Args[0]}
			compound = true
			break
		}
		if len(e.Args) != 1 || !memoryRangeFunction(e.Func.Name) {
			return nil, false
		}
		switch arg := unwrapMemoryExpr(e.Args[0]).(type) {
		case *parser.SubqueryExpr:
			children = []parser.Expr{arg}
		case *parser.MatrixSelector:
			if !meterRangeSelector(arg) {
				return nil, false
			}
			n.window = arg
			compound = true
		default:
			return nil, false
		}
	default:
		return nil, false
	}
	for _, child := range children {
		node, isCompound := p.build(child)
		if node == nil {
			return nil, false
		}
		n.children = append(n.children, node)
		compound = compound || isCompound
	}
	p.nodes[expr] = n
	return n, compound
}

func constantMemoryScalar(expr parser.Expr) bool {
	switch e := unwrapMemoryExpr(expr).(type) {
	case *parser.NumberLiteral:
		return true
	case *parser.StepInvariantExpr:
		return constantMemoryScalar(e.Expr)
	case *parser.UnaryExpr:
		return constantMemoryScalar(e.Expr)
	case *parser.BinaryExpr:
		return constantMemoryScalar(e.LHS) && constantMemoryScalar(e.RHS)
	}
	return false
}

func memoryRangeFunction(name string) bool {
	switch name {
	case "rate", "increase", "irate", "delta", "idelta", "sum_over_time", "avg_over_time",
		"count_over_time", "present_over_time", "min_over_time", "max_over_time", "last_over_time", "resets":
		return true
	}
	return false
}

func (p *memoryPlan) share(n *memoryPlanNode, seen map[string]*memoryPlanNode, grid string) {
	switch expr := n.expr.(type) {
	case *parser.SubqueryExpr:
		grid += "/" + expr.Range.String() + ":" + expr.Step.String() + ":" + expr.OriginalOffset.String()
		if expr.Timestamp != nil {
			grid += "@" + strconv.FormatInt(*expr.Timestamp, 10)
		}
	case *parser.StepInvariantExpr:
		if n.share(seen, grid+"|fixed:"+expr.String()) {
			return
		}
		grid += "/fixed"
	default:
		// The parser's string representation canonicalizes matcher order.
		if n.share(seen, grid+"|"+expr.String()) {
			return
		}
	}
	for _, child := range n.children {
		p.share(child, seen, grid)
	}
}

// share returns true when an earlier node already owns this source.
func (n *memoryPlanNode) share(seen map[string]*memoryPlanNode, key string) bool {
	first := seen[key]
	if first == nil {
		seen[key] = n
		return false
	}
	if first.shared == nil {
		first.shared = &memorySharedSource{node: first, positions: []int{0}}
	}
	n.shared = first.shared
	n.consumer = len(n.shared.positions)
	n.shared.positions = append(n.shared.positions, 0)
	return true
}

type memoryGrid struct {
	start, end, interval int64
}

func (g memoryGrid) steps() int {
	if g.end < g.start {
		return 0
	}
	return int((g.end-g.start)/g.interval) + 1
}

func (g memoryGrid) subquery(expr *parser.SubqueryExpr, defaultStep func(int64) int64) (memoryGrid, bool) {
	if expr.Timestamp != nil {
		g.start, g.end = *expr.Timestamp, *expr.Timestamp
	}
	width := durationMilliseconds(expr.Range)
	offset := durationMilliseconds(expr.OriginalOffset)
	lower := g.start - offset - width
	step := durationMilliseconds(expr.Step)
	if step == 0 {
		step = defaultStep(width)
	}
	start := step * (lower / step)
	if start < lower {
		start += step
	}
	return memoryGrid{start: start, end: g.end - offset, interval: step}, start == lower
}

func (n *memoryPlanNode) setGrid(g memoryGrid, defaultStep func(int64) int64) {
	if expr, subquery := n.expr.(*parser.SubqueryExpr); subquery {
		g, n.hasBoundary = g.subquery(expr, defaultStep)
	}
	n.start, n.interval, n.steps = g.start, g.interval, g.steps()
	if _, fixed := n.expr.(*parser.StepInvariantExpr); fixed {
		g.end, g.interval = g.start, 1
	}
	for _, child := range n.children {
		child.setGrid(g, defaultStep)
	}
}

// Observe only the extra steps used by the meter. The returned samples,
// stats and warnings come from the original evaluator window.
func (ev *evaluator) meterSubquerySteps(ctx context.Context, expr parser.Expr, start, end int64) {
	empty := ev.endTimestamp < ev.startTimestamp
	ready := true
	parser.Inspect(expr, func(node parser.Node, _ []parser.Node) error {
		switch n := node.(type) {
		case *parser.SubqueryExpr, *parser.StepInvariantExpr:
			ready = false
		case *parser.Call:
			node := ev.memoryPlan.nodes[n]
			ready = ready && node != nil && (node.window != nil || n.Func.Name == "label_replace")
		case *parser.VectorSelector:
			ready = ready && (empty || n.Series != nil)
		}
		return nil
	})
	if !ready {
		return
	}
	probe := *ev
	probe.startTimestamp, probe.endTimestamp = start, end
	probe.currentSamples = 0
	probe.samplesStats = stats.NewQuerySamples(false)
	probe.mqeMetadata = nil
	probe.memory = nil
	probe.meterSamples = make(map[*memoryPlanNode]map[string]memorySamples)
	if !probe.observeBoundary(ctx, expr) {
		return
	}
	for node, series := range probe.meterSamples {
		if node.samples == nil {
			node.samples = make(map[string]memorySamples, len(series))
		}
		for key, extra := range series {
			points := node.samples[key]
			points.floats = points.floats.union(extra.floats)
			points.histograms = points.histograms.union(extra.histograms)
			node.samples[key] = points
		}
	}
}

func (ev *evaluator) observeBoundary(ctx context.Context, expr parser.Expr) (ok bool) {
	var err error
	var warnings annotations.Annotations
	defer ev.recover(expr, &warnings, &err)
	value, _ := ev.eval(ctx, expr)
	for _, series := range value.(Matrix) {
		putFPointSlice(series.Floats, ev.strictCompatibility)
		putHPointSlice(series.Histograms)
	}
	return true
}

func (p *memoryPlan) record(ev *evaluator, expr parser.Expr, mat Matrix) {
	n := p.nodes[expr]
	if n == nil || ev.endTimestamp < ev.startTimestamp {
		return
	}
	if _, subquery := expr.(*parser.SubqueryExpr); subquery {
		return
	}
	seriesSamples := make(map[string]memorySamples, len(mat))
	for _, series := range mat {
		seriesSamples[memoryLabelKey(series.Metric)] = memorySamples{
			floats:     measureSampleSet(series.Floats, func(s FPoint) int64 { return s.T }, n.start, n.interval),
			histograms: measureSampleSet(series.Histograms, func(s HPoint) int64 { return s.T }, n.start, n.interval),
		}
	}
	if ev.meterSamples != nil {
		ev.meterSamples[n] = seriesSamples
	} else {
		n.samples = seriesSamples
	}
}

// Stream metadata belongs to the parent. close returns only the stream's
// internal reservations, so buffers can close their source as soon as its last
// required series has been read.
type memoryStream struct {
	metadata  []labels.Labels
	metaBytes uint64
	next      func() memoryData
	close     func()
}

type memoryData struct {
	samples memorySamples
	bytes   memorySeriesPoints
}

func (d memoryData) size() uint64 { return d.bytes.floats + d.bytes.histograms }

func (m *estimatedMemory) metadata(ls []labels.Labels) uint64 {
	bytes := m.slice(len(ls), memoryMetadata)
	for _, l := range ls {
		bytes += m.add(memoryLabels(l))
	}
	return bytes
}

func (m *estimatedMemory) data(s memorySamples, size func(memorySampleSet) int) memoryData {
	d := memoryData{samples: s}
	if s.floats.count != 0 {
		d.bytes.floats = m.slice(size(s.floats), memoryFloatPoint)
	}
	if s.histograms.count != 0 {
		d.bytes.histograms = m.slice(size(s.histograms), memoryHistogramPoint)
	}
	return d
}

func sampleCount(s memorySampleSet) int { return s.count }

func (m *estimatedMemory) consumePlan(ctx context.Context, ev *evaluator) {
	root := m.plan.root
	root.prepare(m)
	stream := root.open(m)
	matrixRoot := root
	if _, fixed := root.expr.(*parser.StepInvariantExpr); fixed {
		matrixRoot = root.children[0]
	}
	var resultAllocated bool
	for i := range stream.metadata {
		if i%128 == 0 {
			if err := contextDone(ctx, "estimated query memory"); err != nil {
				ev.error(err)
			}
		}
		d := stream.next()
		if root.expr.Type() == parser.ValueTypeMatrix {
			// A matrix result copies each window, while the subquery still
			// holds the child operator's current points.
			if matrixRoot.hasBoundary {
				d.samples = memorySamples{floats: d.samples.floats.withoutBoundary(), histograms: d.samples.histograms.withoutBoundary()}
			}
			m.data(d.samples, sampleCount)
		} else if m.instant && d.samples.count() != 0 && !resultAllocated {
			m.slice(len(stream.metadata), memoryVectorSample)
			resultAllocated = true
		}
		if m.instant || d.samples.count() == 0 {
			m.release(d.size())
		}
	}
	stream.close()
}

func (n *memoryPlanNode) open(m *estimatedMemory) memoryStream {
	if n.shared != nil {
		return n.shared.open(m, n.consumer)
	}
	return n.openSource(m)
}

func (n *memoryPlanNode) openSource(m *estimatedMemory) memoryStream {
	switch e := n.expr.(type) {
	case *parser.VectorSelector:
		ls := make([]labels.Labels, len(e.Series))
		for i, s := range e.Series {
			ls[i] = s.Labels()
		}
		i := 0
		return memoryStream{metadata: ls, metaBytes: m.metadata(ls), close: func() {}, next: func() memoryData {
			samples := n.samples[memoryLabelKey(ls[i])]
			i++
			return m.data(samples, func(s memorySampleSet) int { return n.steps - s.first })
		}}
	case *parser.BinaryExpr:
		if len(n.children) == 1 {
			return n.scalar(m, e)
		}
		switch e.Op {
		case parser.LAND, parser.LUNLESS:
			return n.intersection(m, e)
		case parser.LOR:
			return n.union(m, e)
		default:
			return n.arithmetic(m, e)
		}
	case *parser.AggregateExpr:
		return n.group(m, e)
	case *parser.SubqueryExpr:
		return n.subquery(m)
	case *parser.StepInvariantExpr:
		return n.repeat(m)
	case *parser.Call:
		if e.Func.Name == "label_replace" {
			return n.replaceLabels(m, e)
		}
		return n.windowCall(m, e)
	}
	panic("unsupported estimated memory plan node")
}

type memorySharedSource struct {
	node      *memoryPlanNode
	stream    memoryStream
	opened    int
	positions []int
	read      int
	pending   map[int]memoryData
}

func (s *memorySharedSource) open(m *estimatedMemory, consumer int) memoryStream {
	if s.opened == 0 {
		s.stream = s.node.openSource(m)
		s.pending = make(map[int]memoryData)
	}
	s.opened++
	bytes := s.stream.metaBytes
	if s.opened < len(s.positions) {
		bytes = m.metadata(s.stream.metadata)
	}
	return memoryStream{metadata: s.stream.metadata, metaBytes: bytes, next: func() memoryData {
		i := s.positions[consumer]
		d := s.pending[i]
		if i == s.read {
			d = s.stream.next()
			s.read++
		}
		s.positions[consumer]++
		if s.oldest() > i {
			delete(s.pending, i)
			return d
		}
		s.pending[i] = d
		return m.data(d.samples, sampleCount)
	}, close: func() {
		if s.positions[consumer] < 0 {
			return
		}
		s.positions[consumer] = -1
		oldest := s.oldest()
		for i, d := range s.pending {
			if i < oldest {
				m.release(d.size())
				delete(s.pending, i)
			}
		}
		if oldest > s.read {
			if s.opened < len(s.positions) {
				m.release(s.stream.metaBytes)
			}
			s.stream.close()
		}
	}}
}

func (s *memorySharedSource) oldest() int {
	oldest := s.read + 1
	for _, pos := range s.positions {
		if pos >= 0 {
			oldest = min(oldest, pos)
		}
	}
	return oldest
}

func (n *memoryPlanNode) scalar(m *estimatedMemory, e *parser.BinaryExpr) memoryStream {
	bytes := m.slice(n.steps, memoryFloatPoint)
	child := n.children[0].open(m)
	ls := child.metadata
	if !e.Op.IsComparisonOperator() || e.ReturnBool {
		ls = make([]labels.Labels, len(child.metadata))
		for i, l := range child.metadata {
			ls[i] = l.DropReserved(schema.IsMetadataLabel)
			dropped := memoryLabels(l) - memoryLabels(ls[i])
			m.release(dropped)
			child.metaBytes -= dropped
		}
	}
	i := 0
	return m.deduplicate(memoryStream{metadata: ls, metaBytes: child.metaBytes, close: func() {
		m.release(bytes)
		child.close()
	}, next: func() memoryData {
		d := child.next()
		out := n.samples[memoryLabelKey(ls[i])]
		i++
		return m.binaryPoints(out, d, memoryData{}, true, false, d.samples.count())
	}})
}

// Reuse a homogeneous operand's point bucket when its last consumer can
// transfer ownership. Mixed samples can overwrite unread points on either side.
func (m *estimatedMemory) binaryPoints(out memorySamples, left, right memoryData, takeLeft, takeRight bool, maxPoints int) memoryData {
	result := memoryData{samples: out}
	mixed := left.samples.floats.count > 0 && left.samples.histograms.count > 0 ||
		right.samples.floats.count > 0 && right.samples.histograms.count > 0
	reserve := func(count int, a, b *uint64, unit uint64) uint64 {
		if count == 0 {
			return 0
		}
		canTakeLeft := !mixed && takeLeft && *a/unit >= uint64(maxPoints)
		canTakeRight := !mixed && takeRight && *b/unit >= uint64(maxPoints)
		if canTakeLeft && (!canTakeRight || *a < *b) {
			bytes := *a
			*a = 0
			return bytes
		}
		if canTakeRight {
			bytes := *b
			*b = 0
			return bytes
		}
		return m.slice(maxPoints, unit)
	}
	result.bytes.floats = reserve(out.floats.count, &left.bytes.floats, &right.bytes.floats, memoryFloatPoint)
	result.bytes.histograms = reserve(out.histograms.count, &left.bytes.histograms, &right.bytes.histograms, memoryHistogramPoint)
	if takeLeft {
		m.release(left.size())
	}
	if takeRight {
		m.release(right.size())
	}
	return result
}

// A buffer discards input with no future consumer while advancing in input
// order. Needed series stay reserved until their consumer takes ownership.
type memoryInputBuffer struct {
	stream memoryStream
	used   []bool
	last   int
	index  int
	saved  map[int]memoryData
	closed bool
}

func (b *memoryInputBuffer) take(m *estimatedMemory, index int) memoryData {
	for b.index <= index {
		d := b.stream.next()
		b.index++
		switch {
		case b.index-1 == index:
			if b.index > b.last {
				b.finish()
			}
			return d
		case b.used == nil || b.used[b.index-1]:
			if b.saved == nil {
				b.saved = make(map[int]memoryData)
			}
			b.saved[b.index-1] = d
		default:
			m.release(d.size())
		}
	}
	d := b.saved[index]
	delete(b.saved, index)
	return d
}

func (b *memoryInputBuffer) finish() {
	if !b.closed {
		b.stream.close()
		b.closed = true
	}
}

func (b *memoryInputBuffer) close(m *estimatedMemory) {
	b.finish()
	for _, d := range b.saved {
		m.release(d.size())
	}
	b.saved = nil
}

func noMemoryStream() memoryStream { return memoryStream{close: func() {}} }

type memoryJoinSide struct {
	indices  []int
	uses     int
	data     memoryData
	presence uint64
	group    *memoryJoinGroup
}

type memoryJoinGroup struct {
	remaining int
	presence  uint64
}

type memoryJoinOutput struct {
	labels    labels.Labels
	many, one *memoryJoinSide
}

func memoryLast(indices []int) int { return indices[len(indices)-1] }

func memoryLabelKey(ls labels.Labels) string { return string(ls.Bytes(nil)) }

func (n *memoryPlanNode) arithmetic(m *estimatedMemory, e *parser.BinaryExpr) memoryStream {
	matching := e.VectorMatching
	manyNode, oneNode := n.children[0], n.children[1]
	swapped := matching.Card == parser.CardOneToMany
	oneToOne := matching.Card == parser.CardOneToOne
	if swapped {
		manyNode, oneNode = oneNode, manyNode
	}
	var one, many memoryStream
	if oneToOne {
		many = manyNode.open(m)
		if len(many.metadata) == 0 {
			many.close()
			return noMemoryStream()
		}
		one = oneNode.open(m)
	} else {
		one = oneNode.open(m)
		if len(one.metadata) == 0 {
			one.close()
			return noMemoryStream()
		}
		many = manyNode.open(m)
	}
	closeInputs := func() {
		m.release(one.metaBytes + many.metaBytes)
		one.close()
		many.close()
	}
	if len(one.metadata) == 0 || len(many.metadata) == 0 {
		closeInputs()
		return noMemoryStream()
	}
	masks := m.slice(len(one.metadata), 1) + m.slice(len(many.metadata), 1)
	outputs := memoryJoinOutputs(e, many.metadata, one.metadata)
	if len(outputs) == 0 {
		m.release(masks)
		closeInputs()
		return noMemoryStream()
	}
	oneFirst := oneToOne && len(many.metadata) < len(one.metadata)
	slices.SortFunc(outputs, func(a, b memoryJoinOutput) int {
		manyOrder := memoryLast(a.many.indices) - memoryLast(b.many.indices)
		oneOrder := memoryLast(a.one.indices) - memoryLast(b.one.indices)
		if oneFirst && oneOrder != 0 || manyOrder == 0 {
			return oneOrder
		}
		return manyOrder
	})
	ls := make([]labels.Labels, len(outputs))
	manyBuffer := memoryInputBuffer{stream: many, used: make([]bool, len(many.metadata)), last: -1}
	oneBuffer := memoryInputBuffer{stream: one, used: make([]bool, len(one.metadata)), last: -1}
	for i, out := range outputs {
		ls[i] = out.labels
		for _, j := range out.many.indices {
			manyBuffer.used[j] = true
			manyBuffer.last = max(manyBuffer.last, j)
		}
		for _, j := range out.one.indices {
			oneBuffer.used[j] = true
			oneBuffer.last = max(oneBuffer.last, j)
		}
	}
	outputBytes := m.metadata(ls)
	i := 0
	return memoryStream{metadata: ls, metaBytes: outputBytes, close: func() {
		m.release(masks + one.metaBytes + many.metaBytes)
		oneBuffer.close(m)
		manyBuffer.close(m)
		// A parent can stop before all output series have been consumed.
		for _, out := range outputs {
			for _, side := range []*memoryJoinSide{out.one, out.many} {
				m.release(side.data.size() + side.presence)
				side.data = memoryData{}
				side.presence = 0
				if side.group != nil {
					m.release(side.group.presence)
					side.group.presence = 0
				}
			}
		}
	}, next: func() memoryData {
		out := outputs[i]
		i++
		if out.one.indices != nil {
			out.one.data = m.loadOneSide(&oneBuffer, out.one, n.steps)
			out.one.indices = nil
			if oneToOne && out.one.uses > 1 {
				out.one.presence = m.slice(n.steps, 8)
			}
		}
		out.one.uses--
		out.many.uses--
		oneDone, manyDone := out.one.uses == 0, out.many.uses == 0
		samples := n.samples[memoryLabelKey(out.labels)]
		var result memoryData
		if oneToOne && len(out.many.indices) > 1 {
			result = m.joinLeftContributors(&manyBuffer, out.many.indices, out.one.data, samples, oneDone)
			out.many.indices = nil
		} else {
			if out.many.indices != nil {
				out.many.data = m.mergeInput(&manyBuffer, out.many.indices)
				out.many.indices = nil
			}
			left, right := out.many.data, out.one.data
			takeLeft, takeRight := manyDone, oneDone
			if swapped {
				left, right = right, left
				takeLeft, takeRight = takeRight, takeLeft
			}
			result = m.binaryPoints(samples, left, right, takeLeft, takeRight,
				min(left.samples.count(), right.samples.count()))
		}
		if oneDone {
			m.release(out.one.presence)
			out.one.presence = 0
			out.one.data = memoryData{}
		}
		if manyDone {
			out.many.data = memoryData{}
		}
		return result
	}}
}

// A one-to-one output can have several disjoint left contributors. Each
// computes against the same right input before the partial results are merged.
func (m *estimatedMemory) joinLeftContributors(b *memoryInputBuffer, indices []int, right memoryData, samples memorySamples, lastUse bool) memoryData {
	parts := make([]memoryData, len(indices))
	for i, index := range indices {
		parts[i] = b.take(m, index)
	}
	for i, left := range parts {
		present := func(step int) bool {
			return left.samples.floats.has(step) || left.samples.histograms.has(step)
		}
		out := memorySamples{floats: samples.floats.filter(present), histograms: samples.histograms.filter(present)}
		parts[i] = m.binaryPoints(out, left, right, true, lastUse && i == len(parts)-1,
			min(left.samples.count(), right.samples.count()))
	}
	return m.mergeData(parts)
}

func memoryJoinOutputs(e *parser.BinaryExpr, many, one []labels.Labels) []memoryJoinOutput {
	matching := e.VectorMatching
	key := vectorMatchKey(matching, nil)
	include := slices.Clone(matching.Include)
	slices.Sort(include)
	oneGroups := make(map[string]map[string]*memoryJoinSide)
	for i, l := range one {
		k := key(l)
		included := string(l.BytesWithLabels(nil, include...))
		group := oneGroups[k]
		if group == nil {
			group = make(map[string]*memoryJoinSide)
			oneGroups[k] = group
		}
		side := group[included]
		if side == nil {
			side = &memoryJoinSide{}
			group[included] = side
		}
		side.indices = append(side.indices, i)
	}
	var outputs []memoryJoinOutput
	seen := make(map[string]*memoryJoinSide)
	manyGroups := make(map[string]*memoryJoinSide)
	remove := slices.Clone(include)
	if changesMetricSchema(e.Op) || e.ReturnBool {
		remove = append(remove, labels.MetricName)
		slices.Sort(remove)
	}
	enh := &EvalNodeHelper{}
	for i, l := range many {
		group := oneGroups[key(l)]
		if len(group) == 0 {
			continue
		}
		manyKey := key(l) + "\xff" + string(l.BytesWithoutLabels(nil, remove...))
		if matching.Card == parser.CardOneToOne {
			manyKey = memoryLabelKey(computeResultMetric(l, one[0], e.Op, matching, e.ReturnBool, enh))
		}
		if side := manyGroups[manyKey]; side != nil {
			side.indices = append(side.indices, i)
			continue
		}
		manySide := &memoryJoinSide{indices: []int{i}}
		manyGroups[manyKey] = manySide
		for _, oneSide := range group {
			metric := computeResultMetric(l, one[oneSide.indices[0]], e.Op, matching, e.ReturnBool, enh)
			k := memoryLabelKey(metric)
			if seen[k] != nil {
				continue
			}
			seen[k] = manySide
			manySide.uses++
			oneSide.uses++
			outputs = append(outputs, memoryJoinOutput{labels: metric, many: manySide, one: oneSide})
		}
	}
	for _, group := range oneGroups {
		state := &memoryJoinGroup{}
		for _, side := range group {
			if side.uses > 0 {
				state.remaining++
			}
		}
		if state.remaining > 1 {
			for _, side := range group {
				side.group = state
			}
		}
	}
	return outputs
}

func (m *estimatedMemory) loadOneSide(b *memoryInputBuffer, side *memoryJoinSide, steps int) memoryData {
	if side.group == nil {
		return m.mergeInput(b, side.indices)
	}
	inputs := make([]memoryData, len(side.indices))
	for i, index := range side.indices {
		inputs[i] = b.take(m, index)
	}
	group := side.group
	if group.presence == 0 {
		group.presence = m.slice(steps, 8)
	}
	group.remaining--
	if group.remaining == 0 {
		m.release(group.presence)
		group.presence = 0
	}
	return m.mergeData(inputs)
}

func (m *estimatedMemory) mergeInput(b *memoryInputBuffer, indices []int) memoryData {
	if len(indices) == 1 {
		return b.take(m, indices[0])
	}
	inputs := make([]memoryData, len(indices))
	for i, idx := range indices {
		inputs[i] = b.take(m, idx)
	}
	return m.mergeData(inputs)
}

func (m *estimatedMemory) mergeData(inputs []memoryData) memoryData {
	merge := func(unit uint64, selectType func(memoryData) (memorySampleSet, uint64)) (memorySampleSet, uint64) {
		var samples memorySampleSet
		var bytes uint64
		nonempty := 0
		for _, input := range inputs {
			s, b := selectType(input)
			if s.count == 0 {
				m.release(b)
				continue
			}
			if nonempty == 0 {
				samples = s
			} else {
				samples = samples.union(s)
			}
			nonempty++
			bytes += b
		}
		if nonempty <= 1 {
			return samples, bytes
		}
		out := m.slice(samples.count, unit)
		m.release(bytes)
		return samples, out
	}
	var d memoryData
	d.samples.floats, d.bytes.floats = merge(memoryFloatPoint, func(d memoryData) (memorySampleSet, uint64) { return d.samples.floats, d.bytes.floats })
	d.samples.histograms, d.bytes.histograms = merge(memoryHistogramPoint, func(d memoryData) (memorySampleSet, uint64) { return d.samples.histograms, d.bytes.histograms })
	return d
}

func (s memorySampleSet) union(other memorySampleSet) memorySampleSet {
	if s.count == 0 {
		return other
	}
	if other.count == 0 {
		return s
	}
	out := memorySampleSet{first: min(s.first, other.first), last: max(s.last, other.last)}
	if s.count+other.count == out.last-out.first+1 && (s.last < other.first || other.last < s.first) {
		out.count = s.count + other.count
		return out
	}
	out.indices = make([]int, 0, s.count+other.count)
	for i := out.first; i <= out.last; i++ {
		if s.has(i) || other.has(i) {
			out.indices = append(out.indices, i)
		}
	}
	out.count = len(out.indices)
	return out
}

func (m *estimatedMemory) deduplicate(stream memoryStream) memoryStream {
	groups := make(map[string][]int)
	for i, l := range stream.metadata {
		k := memoryLabelKey(l)
		groups[k] = append(groups[k], i)
	}
	if len(groups) == len(stream.metadata) {
		return stream
	}
	ordered := make([][]int, 0, len(groups))
	for _, group := range groups {
		ordered = append(ordered, group)
	}
	slices.SortFunc(ordered, func(a, b []int) int { return memoryLast(a) - memoryLast(b) })
	ls := make([]labels.Labels, len(ordered))
	for i, group := range ordered {
		ls[i] = stream.metadata[group[0]]
	}
	bytes := m.metadata(ls)
	m.release(stream.metaBytes)
	buffer := memoryInputBuffer{stream: stream, last: len(stream.metadata)}
	i := 0
	return memoryStream{metadata: ls, metaBytes: bytes, close: func() { buffer.close(m) }, next: func() memoryData {
		group := ordered[i]
		i++
		return m.mergeInput(&buffer, group)
	}}
}

type memorySetGroup struct {
	last, remaining int
	presence        uint64
	mask            []bool
}

func (n *memoryPlanNode) intersection(m *estimatedMemory, e *parser.BinaryExpr) memoryStream {
	left := n.children[0].open(m)
	if len(left.metadata) == 0 {
		m.release(left.metaBytes)
		left.close()
		return noMemoryStream()
	}
	right := n.children[1].open(m)
	m.release(right.metaBytes)
	key := vectorMatchKey(e.VectorMatching, nil)
	groups := make(map[string]*memorySetGroup)
	leftGroups := make([]*memorySetGroup, len(left.metadata))
	rightGroups := make([]*memorySetGroup, len(right.metadata))
	for i, l := range left.metadata {
		k := key(l)
		g := groups[k]
		if g == nil {
			g = &memorySetGroup{last: -1}
			groups[k] = g
		}
		g.remaining++
		leftGroups[i] = g
	}
	lastRight := -1
	for i, l := range right.metadata {
		if g := groups[key(l)]; g != nil {
			g.last = i
			rightGroups[i] = g
			lastRight = i
		}
	}
	unless := e.Op == parser.LUNLESS
	var ls []labels.Labels
	var indices []int
	for i, l := range left.metadata {
		if unless || leftGroups[i].last != -1 {
			ls = append(ls, l)
			indices = append(indices, i)
		} else {
			bytes := memoryLabels(l)
			m.release(bytes)
			left.metaBytes -= bytes
		}
	}
	if len(ls) == 0 && len(right.metadata) == 0 {
		m.release(left.metaBytes)
		left.close()
		right.close()
		return noMemoryStream()
	}
	leftBuffer := memoryInputBuffer{stream: left, last: -1, used: make([]bool, len(left.metadata))}
	for _, i := range indices {
		leftBuffer.used[i] = true
		leftBuffer.last = i
	}
	if len(ls) == 0 {
		leftBuffer.finish()
	}
	rightIndex := 0
	rightClosed := false
	closeRight := func() {
		if !rightClosed {
			right.close()
			rightClosed = true
		}
	}
	if lastRight == -1 {
		closeRight()
	}
	i := 0
	return memoryStream{metadata: ls, metaBytes: left.metaBytes, close: func() {
		leftBuffer.close(m)
		closeRight()
		for _, g := range groups {
			m.release(g.presence)
		}
	}, next: func() memoryData {
		idx := indices[i]
		i++
		g := leftGroups[idx]
		// The skipped LHS series before idx are read and released before
		// the RHS is advanced to this matching group.
		for leftBuffer.index < idx {
			m.release(leftBuffer.take(m, leftBuffer.index).size())
		}
		for rightIndex <= g.last {
			r := right.next()
			if rGroup := rightGroups[rightIndex]; rGroup != nil && rGroup.presence == 0 {
				rGroup.presence = m.slice(n.steps, 1)
			}
			m.release(r.size())
			rightIndex++
		}
		if rightIndex > lastRight {
			closeRight()
		}
		l := leftBuffer.take(m, idx)
		g.remaining--
		if g.remaining == 0 {
			m.release(g.presence)
			g.presence = 0
		}
		return m.filtered(l, n.samples[memoryLabelKey(ls[i-1])])
	}}
}

func (m *estimatedMemory) filtered(d memoryData, s memorySamples) memoryData {
	d.samples = s
	if s.floats.count == 0 {
		m.release(d.bytes.floats)
		d.bytes.floats = 0
	}
	if s.histograms.count == 0 {
		m.release(d.bytes.histograms)
		d.bytes.histograms = 0
	}
	return d
}

func (n *memoryPlanNode) union(m *estimatedMemory, e *parser.BinaryExpr) memoryStream {
	left, right := n.children[0].open(m), n.children[1].open(m)
	passThrough := func(source, empty memoryStream) memoryStream {
		m.release(empty.metaBytes)
		empty.close()
		return source
	}
	if len(left.metadata) == 0 {
		return m.deduplicate(passThrough(right, left))
	}
	if len(right.metadata) == 0 {
		return m.deduplicate(passThrough(left, right))
	}
	key := vectorMatchKey(e.VectorMatching, nil)
	groups := make(map[string]*memorySetGroup)
	for i, l := range left.metadata {
		k := key(l)
		g := groups[k]
		if g == nil {
			g = &memorySetGroup{}
			groups[k] = g
		}
		g.last = i
	}
	for _, l := range right.metadata {
		if g := groups[key(l)]; g != nil {
			g.remaining++
		}
	}
	type source struct {
		group *memorySetGroup
		left  bool
	}
	ls := make([]labels.Labels, 0, len(left.metadata)+len(right.metadata))
	order := make([]source, 0, cap(ls))
	appendLeft := func(start, end int) {
		for _, l := range left.metadata[start:end] {
			ls = append(ls, l)
			g := groups[key(l)]
			if g.remaining == 0 {
				g = nil
			}
			order = append(order, source{group: g, left: true})
		}
	}
	nextLeft := 0
	for _, l := range right.metadata {
		g := groups[key(l)]
		if g != nil && g.last >= nextLeft {
			appendLeft(nextLeft, g.last+1)
			nextLeft = g.last + 1
		}
		ls = append(ls, l)
		order = append(order, source{group: g})
	}
	appendLeft(nextLeft, len(left.metadata))
	bytes := m.metadata(ls)
	m.release(left.metaBytes + right.metaBytes)
	leftBuffer := memoryInputBuffer{stream: left, last: len(left.metadata) - 1}
	rightBuffer := memoryInputBuffer{stream: right, last: len(right.metadata) - 1}
	i := 0
	return m.deduplicate(memoryStream{metadata: ls, metaBytes: bytes, close: func() {
		leftBuffer.close(m)
		rightBuffer.close(m)
		for _, g := range groups {
			m.release(g.presence)
		}
	}, next: func() memoryData {
		s := order[i]
		i++
		g := s.group
		if s.left {
			d := leftBuffer.stream.next()
			if g != nil {
				if g.presence == 0 {
					g.presence = m.slice(n.steps, 1)
					g.mask = make([]bool, n.steps)
				}
				d.samples.floats.mark(g.mask)
				d.samples.histograms.mark(g.mask)
			}
			leftBuffer.index++
			if leftBuffer.index > leftBuffer.last {
				leftBuffer.finish()
			}
			return d
		}
		d := rightBuffer.stream.next()
		if g != nil {
			d = m.filtered(d, memorySamples{floats: d.samples.floats.excluding(g.mask), histograms: d.samples.histograms.excluding(g.mask)})
			g.remaining--
			if g.remaining == 0 {
				m.release(g.presence)
				g.presence, g.mask = 0, nil
			}
		}
		rightBuffer.index++
		if rightBuffer.index > rightBuffer.last {
			rightBuffer.finish()
		}
		return d
	}})
}

type memoryAggregationGroup struct {
	labels             labels.Labels
	last               int
	floats, histograms bool
	state              uint64
}

func (n *memoryPlanNode) group(m *estimatedMemory, e *parser.AggregateExpr) memoryStream {
	child := n.children[0].open(m)
	groups := make(map[string]*memoryAggregationGroup)
	perSeries := make([]*memoryAggregationGroup, len(child.metadata))
	enh := &EvalNodeHelper{}
	for i, l := range child.metadata {
		l := generateGroupingLabels(enh, l, e.Without, e.Grouping)
		key := memoryLabelKey(l)
		g := groups[key]
		if g == nil {
			g = &memoryAggregationGroup{labels: l}
			groups[key] = g
		}
		g.last = i
		perSeries[i] = g
	}
	var ls []labels.Labels
	for i, g := range perSeries {
		if g.last == i {
			ls = append(ls, g.labels)
		}
	}
	bytes := m.metadata(ls)
	m.release(child.metaBytes)
	i := 0
	return memoryStream{metadata: ls, metaBytes: bytes, close: func() {
		for _, g := range groups {
			m.release(g.state)
		}
		child.close()
	}, next: func() memoryData {
		for {
			g := perSeries[i]
			d := child.next()
			if e.Op == parser.SUM {
				if !g.floats && d.samples.floats.count != 0 {
					g.state += m.slice(n.steps, 17)
					g.floats = true
				}
				if !g.histograms && d.samples.histograms.count != 0 {
					g.state += m.slice(n.steps, 8)
					g.histograms = true
				}
			} else if !g.floats && d.samples.count() != 0 {
				g.state += m.slice(n.steps, 8)
				g.floats = true
			}
			m.release(d.size())
			i++
			if g.last == i-1 {
				out := m.data(n.samples[memoryLabelKey(g.labels)], sampleCount)
				m.release(g.state)
				g.state = 0
				return out
			}
		}
	}}
}

func (n *memoryPlanNode) subquery(m *estimatedMemory) memoryStream {
	if n.steps == 0 {
		return noMemoryStream()
	}
	child := n.children[0].open(m)
	return memoryStream{metadata: child.metadata, metaBytes: child.metaBytes, next: child.next, close: func() {
		m.release(n.statsBytes)
		child.close()
	}}
}

func (n *memoryPlanNode) prepare(m *estimatedMemory) {
	if n.shared != nil && n.consumer != 0 {
		return
	}
	if _, subquery := n.expr.(*parser.SubqueryExpr); subquery {
		n.statsBytes = m.slice(n.steps, 8)
	}
	for _, child := range n.children {
		child.prepare(m)
	}
}

func (n *memoryPlanNode) repeat(m *estimatedMemory) memoryStream {
	child := n.children[0].open(m)
	if n.steps <= 1 || n.expr.Type() == parser.ValueTypeMatrix {
		return child
	}
	next := child.next
	i := 0
	child.next = func() memoryData {
		in := next()
		out := m.data(n.samples[memoryLabelKey(child.metadata[i])], func(memorySampleSet) int { return n.steps })
		i++
		m.release(in.size())
		return out
	}
	return child
}

func (n *memoryPlanNode) replaceLabels(m *estimatedMemory, e *parser.Call) memoryStream {
	child := n.children[0].open(m)
	replacement := parseLabelReplacement(e)
	lb := labels.NewBuilder(labels.EmptyLabels())
	ls := make([]labels.Labels, len(child.metadata))
	for i, old := range child.metadata {
		var replaced bool
		ls[i], replaced = replacement.apply(lb, old)
		if replaced {
			bytes := memoryLabels(old)
			m.release(bytes)
			child.metaBytes -= bytes
			child.metaBytes += m.add(memoryLabels(ls[i]))
		}
	}
	child.metadata = ls
	return m.deduplicate(child)
}

func (n *memoryPlanNode) windowCall(m *estimatedMemory, e *parser.Call) memoryStream {
	if n.window != nil {
		return n.selectorWindowCall(m, e.Func.Name)
	}
	child := n.children[0].open(m)
	ls, bytes := m.rangeMetadata(child.metadata, child.metaBytes, e.Func.Name)
	i := 0
	var retained uint64
	return m.deduplicate(memoryStream{metadata: ls, metaBytes: bytes, close: func() {
		m.release(retained)
		child.close()
	}, next: func() memoryData {
		m.release(retained)
		retained = child.next().size()
		samples := n.samples[memoryLabelKey(ls[i])]
		i++
		return m.data(samples, func(s memorySampleSet) int { return n.steps - s.first })
	}})
}

func (m *estimatedMemory) rangeMetadata(ls []labels.Labels, bytes uint64, name string) ([]labels.Labels, uint64) {
	if name == "last_over_time" {
		return ls, bytes
	}
	out := make([]labels.Labels, len(ls))
	for i, l := range ls {
		out[i] = l.DropReserved(schema.IsMetadataLabel)
		dropped := memoryLabels(l) - memoryLabels(out[i])
		m.release(dropped)
		bytes -= dropped
	}
	return out, bytes
}

func (n *memoryPlanNode) selectorWindowCall(m *estimatedMemory, name string) memoryStream {
	sel := n.window.VectorSelector.(*parser.VectorSelector)
	series := sel.Series
	ls := make([]labels.Labels, len(series))
	for i, row := range series {
		ls[i] = row.Labels()
	}
	ls, bytes := m.rangeMetadata(ls, m.metadata(ls), name)
	window := memoryWindow{estimatedMemory: m}
	cursor := memoryRangeCursor{window: &window}
	i := 0
	return m.deduplicate(memoryStream{metadata: ls, metaBytes: bytes, close: window.close, next: func() memoryData {
		samples := n.samples[memoryLabelKey(ls[i])]
		cursor.reset(series[i])
		i++
		out := memoryData{samples: samples}
		end := n.start
		if sel.Timestamp != nil {
			end = *sel.Timestamp
		}
		end -= durationMilliseconds(sel.OriginalOffset)
		width := durationMilliseconds(n.window.Range)
		for step := 0; step < n.steps; step++ {
			cursor.advance(end-width, end)
			if samples.floats.count != 0 && step == samples.floats.first {
				out.bytes.floats = m.slice(n.steps-step, memoryFloatPoint)
			}
			if samples.histograms.count != 0 && step == samples.histograms.first {
				out.bytes.histograms = m.slice(n.steps-step, memoryHistogramPoint)
			}
			end += n.interval
		}
		return out
	}})
}

// Track window occupancy (including the reader's one-point lookahead) without
// copying values or performing the range function again.
type memoryRangeCursor struct {
	iterator           chunkenc.Iterator
	window             *memoryWindow
	floats, histograms []int64
	hist               *histogram.FloatHistogram
	exhausted          bool
}

func (c *memoryRangeCursor) reset(series storage.Series) {
	c.iterator = series.Iterator(c.iterator)
	c.floats, c.histograms = c.floats[:0], c.histograms[:0]
	c.exhausted = false
}

func (c *memoryRangeCursor) advance(start, end int64) {
	discard := func(points []int64) []int64 {
		before := sort.Search(len(points), func(i int) bool { return points[i] > start })
		copy(points, points[before:])
		return points[:len(points)-before]
	}
	c.floats, c.histograms = discard(c.floats), discard(c.histograms)
	for !c.exhausted {
		switch c.iterator.Next() {
		case chunkenc.ValNone:
			c.exhausted = true
			return
		case chunkenc.ValFloat:
			t, v := c.iterator.At()
			if t <= start || value.IsStaleNaN(v) {
				continue
			}
			c.window.grow(len(c.floats)+1, false)
			c.floats = append(c.floats, t)
			if t >= end {
				return
			}
		case chunkenc.ValHistogram, chunkenc.ValFloatHistogram:
			if c.iterator.AtT() <= start {
				continue
			}
			c.window.grow(len(c.histograms)+1, true)
			t, h := c.iterator.AtFloatHistogram(c.hist)
			c.hist = h
			if value.IsStaleNaN(h.Sum) {
				continue
			}
			c.histograms = append(c.histograms, t)
			if t >= end {
				return
			}
		}
	}
}
