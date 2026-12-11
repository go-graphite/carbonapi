package promapi

import (
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"

	"github.com/prometheus/prometheus/promql"
	"github.com/prometheus/prometheus/promql/parser"
	"github.com/prometheus/prometheus/util/annotations"
)

func responseAnnotations(a annotations.Annotations, expression string, frontend, truncated bool, positions map[string]string) ([]string, []string) {
	if frontend {
		// The frontend protocol predates the engine's sort-in-range warning.
		filtered := make(annotations.Annotations, len(a))
		for key, annotation := range a {
			if !errors.Is(annotation, annotations.SortInRangeQueryWarning) {
				filtered[key] = annotation
			}
		}
		a = filtered
	}
	if truncated {
		if !frontend {
			a = maps.Clone(a)
		}
		a.Add(errors.New(truncationWarning))
	}
	warnings, infos := a.AsStrings(expression, 10, 10)
	for _, messages := range [][]string{warnings, infos} {
		for i, message := range messages {
			if at := strings.LastIndex(message, " ("); at >= 0 && strings.HasSuffix(message, ")") {
				if position, ok := positions[message[at+2:len(message)-1]]; ok {
					messages[i] = message[:at+2] + position + ")"
				}
			}
		}
	}
	// Keep any omission notice at the end of its annotation list.
	slices.Sort(warnings[:min(len(warnings), 10)])
	slices.Sort(infos[:min(len(infos), 10)])
	return warnings, infos
}

func strictAnnotationExpr(query promql.Query) parser.Expr {
	if q, ok := query.(interface{ UsesStrictCompatibility() bool }); ok && q.UsesStrictCompatibility() {
		return query.Statement().(*parser.EvalStmt).Expr
	}
	return nil
}

// MQE keeps the first equivalent vector expression's source positions. Map
// later occurrences to it using the execution AST and its subquery context.
func commonExpressionPositions(expr parser.Expr, query string) map[string]string {
	seen := make(map[string]*parser.Call)
	var positions map[string]string
	var record func(parser.Node, parser.Node)
	record = func(node, first parser.Node) {
		from := node.PositionRange().StartPosInput(query, 0)
		to := first.PositionRange().StartPosInput(query, 0)
		if from != to {
			if positions == nil {
				positions = make(map[string]string)
			}
			positions[from] = to
		}
		a, b := parser.Children(node), parser.Children(first)
		if len(a) == len(b) {
			for i := range a {
				record(a[i], b[i])
			}
		}
	}
	parser.Inspect(expr, func(node parser.Node, path []parser.Node) error {
		call, ok := node.(*parser.Call)
		if !ok || call.Func.ReturnType != parser.ValueTypeVector || len(parser.ExtractSelectors(call)) == 0 {
			return nil
		}
		var key strings.Builder
		key.WriteString(call.String())
		for _, parent := range path {
			if subquery, ok := parent.(*parser.SubqueryExpr); ok {
				fmt.Fprintf(&key, "\x00%d/%d/%d/%d", subquery.Range, subquery.Step, subquery.OriginalOffset, subquery.StartOrEnd)
				if subquery.Timestamp != nil {
					fmt.Fprintf(&key, "/%d", *subquery.Timestamp)
				}
			}
		}
		if first, ok := seen[key.String()]; ok {
			record(call, first)
		} else {
			seen[key.String()] = call
		}
		return nil
	})
	return positions
}
