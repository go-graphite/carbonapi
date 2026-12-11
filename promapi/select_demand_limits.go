package promapi

import (
	"errors"
	"math"
	"slices"
	"strconv"
	"strings"

	"github.com/go-graphite/carbonapi/promapi/internal/promwire"
	"github.com/prometheus/prometheus/promql/parser"
	"github.com/prometheus/prometheus/storage"
)

var errSelectDemandLimit = errors.New("Select demand exceeds the provable input budget")

type selectInputCounts struct {
	series, samples int
	proven, changed bool
}

func nonnegativeCount(s string) (int, bool) {
	n, err := strconv.Atoi(s)
	return n, err == nil && n >= 0
}

func parseSelectInputCounts(raw string) (selectInputCounts, bool) {
	fields := strings.Fields(raw)
	if len(fields) != 2 {
		return selectInputCounts{}, false
	}
	series, seriesOK := nonnegativeCount(fields[0])
	samples, samplesOK := nonnegativeCount(fields[1])
	return selectInputCounts{series: series, samples: samples, proven: true, changed: true}, seriesOK && samplesOK
}

func (c selectInputCounts) check(seriesLimit, sampleLimit int) error {
	if seriesLimit > 0 && c.series > seriesLimit || c.samples > sampleLimit {
		return errSelectDemandLimit
	}
	return nil
}

type selectDemandRead struct {
	selector *parser.VectorSelector
	counts   selectInputCounts
	raw      func() storage.SeriesSet
}

type selectDemandBudget struct {
	reads         []selectDemandRead
	selectors     int
	workers       int
	limit         uint64
	pointsPerRow  uint64
	scalarSources uint64
}

// A conservative proof for float expressions on one grid. Every supported
// operator emits at most one sample per input row or scalar at any step.
// Include each node's retained matrix and per-step scratch. For range calls
// also reserve the original raw samples that can occupy the window, once per
// worker. Subqueries, fill, synthesized vectors and unknown operators need
// their own accounting and use the ordinary path.
func newSelectDemandBudget(expr parser.Expr, grid promwire.SelectAggregate, sampleLimit int, strict bool) *selectDemandBudget {
	if sampleLimit <= 0 || grid.Step < 0 {
		return nil
	}
	steps := uint64(1)
	if grid.Step != 0 {
		span := uint64(grid.End) - uint64(grid.Start)
		if span > math.MaxInt64 {
			return nil
		}
		steps += span / uint64(grid.Step)
	}
	b := &selectDemandBudget{workers: 1, limit: uint64(sampleLimit)}
	if !strict {
		// The parallel frontend has at most four evaluator shards, each
		// with its own raw window. Their output grids are disjoint.
		b.workers = 4
	}
	known := true
	var stages uint64
	parser.Inspect(expr, func(n parser.Node, _ []parser.Node) error {
		switch e := n.(type) {
		case nil, *parser.ParenExpr:
			return nil
		case *parser.StepInvariantExpr:
			_, known = e.Expr.(*parser.NumberLiteral)
		case *parser.NumberLiteral:
			b.scalarSources++
		case *parser.VectorSelector:
			b.selectors++
			known = demandSelector(e)
		case *parser.MatrixSelector:
			_, known = e.VectorSelector.(*parser.VectorSelector)
		case *parser.AggregateExpr:
			known = e.Param == nil && (aggregateOperator(e.Op) != promwire.AggregateNone || e.Op == parser.AVG || e.Op == parser.GROUP)
		case *parser.UnaryExpr:
			known = e.Op == parser.ADD || e.Op == parser.SUB
		case *parser.BinaryExpr:
			known = !e.Op.IsSetOperator()
			if m := e.VectorMatching; m != nil {
				known = known && m.Card != parser.CardManyToMany && m.FillValues.LHS == nil && m.FillValues.RHS == nil
			}
		case *parser.Call:
			known = boundedDemandCall(e)
		default:
			known = false
		}
		if !known {
			return errSelectDemandLimit
		}
		stages++
		return nil
	})
	if !known || b.selectors == 0 || stages > b.limit/2 || steps > (b.limit-1)/(2*stages) {
		return nil
	}
	b.pointsPerRow = 2 * stages * steps
	return b
}

func boundedDemandCall(call *parser.Call) bool {
	if len(call.Args) != 1 {
		return false
	}
	switch call.Func.Name {
	case "abs", "ceil", "floor", "sqrt", "exp", "ln", "log2", "log10":
		return call.Args[0].Type() == parser.ValueTypeVector
	default:
		_, matrix := call.Args[0].(*parser.MatrixSelector)
		return matrix && rangeDemandFunction(call.Func.Name)
	}
}

func (b *selectDemandBudget) permits() bool {
	if len(b.reads) != b.selectors {
		return false
	}
	remaining := b.limit - 1
	charge := func(count, perItem uint64) bool {
		if count > remaining/perItem {
			return false
		}
		remaining -= count * perItem
		return true
	}
	if !charge(b.scalarSources, b.pointsPerRow) {
		return false
	}
	for _, read := range b.reads {
		c := read.counts
		if !c.proven || !charge(uint64(c.samples), uint64(b.workers)) || !charge(uint64(c.series), b.pointsPerRow) {
			return false
		}
	}
	return true
}

// FinishSelectDemand runs before expansion and before any parallel worker can
// see the sets. If a sibling or the total is unproven, reload only the Selects
// where an offer replaced input. This also preserves ordinary limit precedence.
func (q *querier) FinishSelectDemand() {
	b := q.demandBudget
	if b == nil || !slices.ContainsFunc(b.reads, func(read selectDemandRead) bool { return read.counts.changed }) ||
		b.permits() {
		return
	}
	for _, read := range b.reads {
		if read.counts.changed {
			read.selector.UnexpandedSeriesSet = read.raw()
		}
	}
}

// A root range aggregation is sorted by labels by both evaluators. Keep
// parallel instant queries and expressions that observe intermediate order
// on their existing evaluator.
func parallelSelectDemand(stmt *parser.EvalStmt) bool {
	if stmt.Interval <= 0 {
		return false
	}
	agg, ok := stmt.Expr.(*parser.AggregateExpr)
	if !ok || agg.Param != nil || aggregateOperator(agg.Op) == promwire.AggregateNone {
		return false
	}
	switch e := agg.Expr.(type) {
	case *parser.VectorSelector:
		return demandSelector(e)
	case *parser.Call:
		return len(e.Args) == 1 && rangeDemandFunction(e.Func.Name)
	}
	return false
}
