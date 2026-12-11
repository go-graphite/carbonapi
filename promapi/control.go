package promapi

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"

	"github.com/go-graphite/carbonapi/promapi/promqlcompat"
	"github.com/prometheus/prometheus/promql/parser"
	"github.com/prometheus/prometheus/promql/parser/posrange"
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
	a.formatQueryRoute(w, r, false)
}

func (a *API) formatQueryRoute(w http.ResponseWriter, r *http.Request, frontend bool) {
	tenant, ok := a.controlTenant(w, r)
	if !ok {
		return
	}
	err := parseBoundedForm(w, r)
	var tooLarge *http.MaxBytesError
	if err != nil && (frontend || errors.As(err, &tooLarge)) {
		writeError(w, http.StatusBadRequest, "bad_data", err)
		return
	}
	// The native formatting handler uses the parsed values even if an
	// unrelated argument is malformed. The frontend rejects the whole form.
	expression := r.Form.Get("query")
	if err := a.limits.validateExpressionSize(expression); err != nil {
		writeInvalidParam(w, "query", err)
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), a.limits.Timeout)
	defer cancel()
	release, ok := a.admit(w, ctx, tenant, true)
	if !ok {
		return
	}
	defer release()
	expr, err := formatParser.ParseExpr(expression)
	if err != nil {
		writeInvalidParam(w, "query", formatParseError(expression, err))
		return
	}
	writeJSON(w, response{Status: "success", Data: parser.Prettify(expr)}, true)
}

// Mimir 3.0 parses fill modifiers as unknown function calls. Keep the error
// position at the original token when the newer parser recognizes a modifier.
func formatParseError(query string, err error) error {
	if !strings.Contains(err.Error(), "fill") {
		return err
	}
	lexer := parser.Lex(query)
	for {
		var token parser.Item
		lexer.NextItem(&token)
		switch token.Typ {
		case parser.EOF, parser.ERROR:
			return err
		case parser.FILL, parser.FILL_LEFT, parser.FILL_RIGHT:
			return &parser.ParseErr{
				PositionRange: posrange.PositionRange{Start: token.Pos, End: token.Pos + posrange.Pos(len(token.Val))},
				Err:           fmt.Errorf("unknown function with name %q", token.Val),
				Query:         query,
			}
		}
	}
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
