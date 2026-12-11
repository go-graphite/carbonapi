package promapi

import (
	"fmt"
	"net/http"

	"github.com/prometheus/prometheus/promql"
	"github.com/prometheus/prometheus/promql/parser"
)

// Register the legacy name before any API can parse or evaluate queries. The
// stock parser and evaluator share these read-only registries at request time.
func init() {
	const legacy, current = "holt_winters", "double_exponential_smoothing"
	alias := *parser.Functions[current]
	alias.Name = legacy
	alias.Experimental = false
	parser.Functions[legacy] = &alias
	promql.FunctionCalls[legacy] = promql.FunctionCalls[current]
}

var queryParser = parser.NewParser(parser.Options{})

var formatParser = parser.NewParser(parser.Options{
	EnableExperimentalFunctions: true,
	ExperimentalDurationExpr:    true,
})

// queryExpression validates the original input so syntax errors use the
// caller's positions. Frontend execution and its annotations use the printed
// expression, as they do when a frontend forwards the parsed query.
func queryExpression(expression string, frontend bool) (string, error) {
	if !frontend {
		return expression, nil
	}
	expr, err := queryParser.ParseExpr(expression)
	if err != nil {
		return "", err
	}
	return expr.String(), nil
}

func (a *API) formatQuery(w http.ResponseWriter, r *http.Request) {
	if _, ok := a.parseQueryForm(w, r); !ok {
		return
	}
	expr, err := formatParser.ParseExpr(r.Form.Get("query"))
	if err != nil {
		writeInvalidParam(w, "query", err)
		return
	}
	writeJSON(w, response{Status: "success", Data: parser.Prettify(expr)}, false)
}

func rangeExpressionError(expression string, err error) error {
	if expr, parseErr := queryParser.ParseExpr(expression); parseErr == nil {
		switch typ := expr.Type(); typ {
		case parser.ValueTypeMatrix, parser.ValueTypeString:
			return fmt.Errorf("query expression produces a %s, but expression for range queries must produce an instant vector or scalar", parser.DocumentedType(typ))
		}
	}
	return err
}
