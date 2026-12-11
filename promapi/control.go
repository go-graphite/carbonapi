package promapi

import (
	"fmt"
	"net/http"

	"github.com/go-graphite/carbonapi/promapi/promqlcompat"
	"github.com/prometheus/prometheus/promql/parser"
)

var queryParser = promqlcompat.NewParser(parser.Options{})

var formatParser = promqlcompat.NewParser(parser.Options{
	EnableExperimentalFunctions: true,
	ExperimentalDurationExpr:    true,
})

// queryExpression validates the original input so syntax errors use the
// caller's positions. Frontend execution and its annotations use the printed
// expression, as they do when a frontend forwards the parsed query.
func (a *API) queryExpression(expression string, frontend bool) (string, error) {
	if err := a.limits.validateExpressionSize(expression); err != nil {
		return "", err
	}
	if !frontend {
		return expression, nil
	}
	expr, err := a.parser.ParseExpr(expression)
	if err != nil {
		return "", err
	}
	return promqlcompat.Reprint(expression, expr), nil
}

func (a *API) formatQuery(w http.ResponseWriter, r *http.Request) {
	if _, ok := a.parseQueryForm(w, r); !ok {
		return
	}
	expression := r.Form.Get("query")
	if err := a.limits.validateExpressionSize(expression); err != nil {
		writeInvalidParam(w, "query", err)
		return
	}
	expr, err := formatParser.ParseExpr(expression)
	if err != nil {
		writeInvalidParam(w, "query", err)
		return
	}
	writeJSON(w, response{Status: "success", Data: parser.Prettify(expr)}, false)
}

func (l QueryLimits) validateExpressionSize(expression string) error {
	if l.MaxExpressionBytes > 0 && len(expression) > l.MaxExpressionBytes {
		return fmt.Errorf("query expression exceeds the limit of %d bytes", l.MaxExpressionBytes)
	}
	return nil
}

func (a *API) rangeExpressionError(expression string, err error) error {
	if expr, parseErr := a.parser.ParseExpr(expression); parseErr == nil {
		switch typ := expr.Type(); typ {
		case parser.ValueTypeMatrix, parser.ValueTypeString:
			return fmt.Errorf("query expression produces a %s, but expression for range queries must produce an instant vector or scalar", parser.DocumentedType(typ))
		}
	}
	return err
}
