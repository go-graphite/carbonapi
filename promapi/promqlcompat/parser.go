// Package promqlcompat preserves legacy function names in Mimir query traffic
// while using the upstream Prometheus implementations and default feature gates.
package promqlcompat

import (
	"maps"
	"strings"

	"github.com/prometheus/prometheus/promql/parser"
)

const legacySmoothing = "holt_winters"
const smoothing = "double_exponential_smoothing"

// NewParser registers the legacy spelling with the caller's other feature gates.
// The function still uses the upstream smoothing implementation.
func NewParser(opts parser.Options) parser.Parser {
	functions := maps.Clone(parser.Functions)
	alias := *functions[smoothing]
	alias.Experimental = false
	functions[legacySmoothing] = &alias
	opts.Functions = functions
	return parser.NewParser(opts)
}

// Reprint normalizes an expression for reparsing by the execution parser. The
// legacy function must keep its spelling when the canonical name is gated off.
// The caller owns expr. Function definitions shared by parsers are immutable.
func Reprint(input string, expr parser.Expr) string {
	if strings.Contains(input, legacySmoothing) {
		parser.Inspect(expr, func(n parser.Node, _ []parser.Node) error {
			if call, ok := n.(*parser.Call); ok && call.Func.Name == smoothing && !call.Func.Experimental {
				legacy := *call.Func
				legacy.Name = legacySmoothing
				call.Func = &legacy
			}
			return nil
		})
	}
	return expr.String()
}
