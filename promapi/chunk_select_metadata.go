package promapi

import (
	"context"
	"errors"

	"github.com/go-graphite/carbonapi/promapi/internal/promwire"
	"github.com/prometheus/prometheus/model/labels"
	"github.com/prometheus/prometheus/promql/parser"
	"github.com/prometheus/prometheus/storage"
)

const maxChunkSelectMetadata = 4096

// A binary operator in MQE can rule out all output series using only
// label metadata. In that case the store-gateway's chunk stream is never
// consumed, and its chunk byte limit does not affect the result.
func (q *querier) ChunkSelectMetadataEnabled() bool {
	return !q.remoteRead && q.limits.MaxFetchedChunkBytes > 0 &&
		q.limits.MaxFetchedSeries == 0 && q.limits.MaxPartialLength == 0
}

func (q *querier) ChunkSelectEmpty(ctx context.Context, expr parser.Expr, hints map[*parser.VectorSelector]*storage.SelectHints) bool {
	// Avoid a metadata read for selectors outside a vector-vector match.
	var hasMatch bool
	parser.Inspect(expr, func(n parser.Node, _ []parser.Node) error {
		if b, ok := n.(*parser.BinaryExpr); ok && chunkSelectJoin(b) {
			hasMatch = true
		}
		return nil
	})
	if !hasMatch {
		return false
	}
	metadata, known := q.chunkSelectMetadata(ctx, expr, hints)
	return known && len(metadata) == 0
}

// Unknown label transformations leave the original evaluation in charge.
// Supported operators return a superset of possible output labels.
func (q *querier) chunkSelectMetadata(ctx context.Context, expr parser.Expr, hints map[*parser.VectorSelector]*storage.SelectHints) ([]labels.Labels, bool) {
	switch n := expr.(type) {
	case *parser.ParenExpr:
		return q.chunkSelectMetadata(ctx, n.Expr, hints)
	case *parser.StepInvariantExpr:
		return q.chunkSelectMetadata(ctx, n.Expr, hints)
	case *parser.VectorSelector:
		return q.chunkSelectLabels(ctx, n, hints[n])
	case *parser.MatrixSelector:
		return q.chunkSelectMetadata(ctx, n.VectorSelector, hints)
	case *parser.AggregateExpr:
		if !joinKeyAggregate(n.Op) && n.Op != parser.COUNT {
			return nil, false
		}
		return q.projectChunkSelectLabels(ctx, n.Expr, hints, !n.Without, n.Grouping)
	case *parser.Call:
		switch n.Func.Name {
		case "rate", "increase", "max_over_time", "min_over_time", "avg_over_time", "sum_over_time":
			return q.projectChunkSelectLabels(ctx, n.Args[0], hints, false, nil)
		case "label_replace", "label_join":
			rows, known := q.chunkSelectMetadata(ctx, n.Args[0], hints)
			return nil, known && len(rows) == 0
		}
	case *parser.BinaryExpr:
		if chunkSelectJoin(n) {
			return q.emptyChunkSelectJoin(ctx, n, hints)
		}
		if n.VectorMatching == nil {
			vector, scalar := n.LHS, n.RHS
			if vector.Type() != parser.ValueTypeVector {
				vector, scalar = scalar, vector
			}
			if _, constant := unwrapDemandParens(scalar).(*parser.NumberLiteral); constant && vector.Type() == parser.ValueTypeVector {
				if n.Op.IsComparisonOperator() && !n.ReturnBool {
					return q.chunkSelectMetadata(ctx, vector, hints)
				}
				return q.projectChunkSelectLabels(ctx, vector, hints, false, nil)
			}
		}
	}
	return nil, false
}

func chunkSelectJoin(n *parser.BinaryExpr) bool {
	m := n.VectorMatching
	return m != nil && !n.Op.IsSetOperator() && m.FillValues.LHS == nil && m.FillValues.RHS == nil
}

func (q *querier) emptyChunkSelectJoin(ctx context.Context, n *parser.BinaryExpr, hints map[*parser.VectorSelector]*storage.SelectHints) ([]labels.Labels, bool) {
	left, right := n.LHS, n.RHS
	if n.VectorMatching.Card == parser.CardManyToOne {
		left, right = right, left
	}
	leftLabels, leftKnown := q.chunkSelectMetadata(ctx, left, hints)
	if leftKnown && len(leftLabels) == 0 {
		return nil, true
	}
	rightLabels, rightKnown := q.chunkSelectMetadata(ctx, right, hints)
	if rightKnown && len(rightLabels) == 0 {
		return nil, true
	}
	if !leftKnown || !rightKnown {
		return nil, false
	}
	m := n.VectorMatching
	keys := make(map[string]struct{}, len(leftLabels))
	for _, ls := range leftLabels {
		keys[string(ls.MatchLabels(m.On, m.MatchingLabels...).Bytes(nil))] = struct{}{}
	}
	for _, ls := range rightLabels {
		if _, ok := keys[string(ls.MatchLabels(m.On, m.MatchingLabels...).Bytes(nil))]; ok {
			return nil, false
		}
	}
	return nil, true
}

func (q *querier) projectChunkSelectLabels(ctx context.Context, expr parser.Expr, hints map[*parser.VectorSelector]*storage.SelectHints, on bool, names []string) ([]labels.Labels, bool) {
	rows, known := q.chunkSelectMetadata(ctx, expr, hints)
	if known {
		for i, ls := range rows {
			rows[i] = ls.MatchLabels(on, names...)
		}
	}
	return rows, known
}

func (q *querier) chunkSelectLabels(ctx context.Context, selector *parser.VectorSelector, hint *storage.SelectHints) ([]labels.Labels, bool) {
	if hint == nil {
		return nil, false
	}
	if hint.Start > hint.End {
		return nil, true
	}
	req := promwire.SelectRequest{Tenant: q.tenant, Start: hint.Start, End: hint.End, Matchers: wireMatchers(selector.LabelMatchers), LabelsOnly: true}
	var rows []labels.Labels
	for _, b := range q.backends {
		err := b.selectSeries(ctx, req, func(in promwire.Series) error {
			if len(rows) == maxChunkSelectMetadata {
				return errors.New("chunk selection metadata exceeded its series budget")
			}
			ls, err := selectRowLabels(in, selectLabels)
			if err == nil {
				rows = append(rows, ls)
			}
			return err
		})
		if err != nil {
			return nil, false
		}
	}
	return rows, true
}
