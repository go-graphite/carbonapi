package promapi

import (
	"context"
	"errors"
	"fmt"
	"math"
	"net/http"
	"strconv"
	"time"

	"github.com/prometheus/prometheus/promql"
	"github.com/prometheus/prometheus/promql/parser"
)

// QueryLimits sets ceilings for Prometheus requests. Zero uses the existing
// engine defaults for timeout and samples and disables the other ceilings.
type QueryLimits struct {
	MaxExpressionBytes                    int           `mapstructure:"max_query_expression_size_bytes"`
	Timeout                               time.Duration `mapstructure:"query_timeout"`
	MaxSamples                            int           `mapstructure:"max_samples_per_query"`
	MaxEstimatedMemoryConsumptionPerQuery int64         `mapstructure:"max_estimated_memory_consumption_per_query"`
	MaxFetchedChunkBytes                  int64         `mapstructure:"max_fetched_chunk_bytes_per_query"`
	MaxFetchedSeries                      int           `mapstructure:"max_fetched_series_per_query"`
	MaxPoints                             int           `mapstructure:"max_points_per_query"`
	MaxLength                             time.Duration `mapstructure:"max_query_length"`
	MaxTotalLength                        time.Duration `mapstructure:"max_total_query_length"`
	MaxPartialLength                      time.Duration `mapstructure:"max_partial_query_length"`
}

func (l QueryLimits) Validate() error {
	if l.MaxExpressionBytes < 0 || l.Timeout < 0 || l.MaxSamples < 0 || l.MaxFetchedSeries < 0 || l.MaxPoints < 0 ||
		l.MaxFetchedChunkBytes < 0 ||
		l.MaxLength < 0 || l.MaxTotalLength < 0 || l.MaxPartialLength < 0 || l.MaxEstimatedMemoryConsumptionPerQuery < 0 {
		return errors.New("Prometheus query limits must be non-negative")
	}
	return nil
}

func (l QueryLimits) defaults() QueryLimits {
	if l.Timeout == 0 {
		l.Timeout = maxQueryTime
	}
	if l.MaxSamples == 0 {
		l.MaxSamples = maxSamples
	}
	return l
}

const backendQueryTimeout = "per-tenant limit exceeded: query_timeout (limit: request deadline)"

type queryLimitError struct {
	code    int
	message string
}

func (e *queryLimitError) Error() string { return e.message }

func (l QueryLimits) validateQuery(stmt *parser.EvalStmt, explicitLookback bool) error {
	if l.MaxTotalLength > 0 {
		span := stmt.End.Sub(stmt.Start)
		if stmt.Interval == 0 {
			mint, maxt := promql.FindMinMaxTime(stmt)
			span = time.UnixMilli(maxt).Sub(time.UnixMilli(mint))
		}
		if span > l.MaxTotalLength {
			return &queryLimitError{http.StatusBadRequest, fmt.Sprintf(
				"the total query time range exceeds the limit (query length: %s, limit: %s) (err-mimir-max-total-query-length). To adjust the related per-tenant limit, configure -query-frontend.max-total-query-length, or contact your service administrator.",
				span, l.MaxTotalLength)}
		}
	}
	if l.MaxLength == 0 {
		return nil
	}
	lengthStmt := *stmt
	if !explicitLookback {
		lengthStmt.LookbackDelta = time.Millisecond
	}
	mint, maxt := promql.FindMinMaxTime(&lengthStmt)
	if stmt.End.Sub(stmt.Start) > l.MaxLength || time.UnixMilli(maxt).Sub(time.UnixMilli(mint)) > l.MaxLength {
		return exceededQueryLimit("max_query_length", "max-query-length", l.MaxLength)
	}
	return nil
}

func (l QueryLimits) validateReadRange(start, end int64) error {
	span := time.UnixMilli(end).Sub(time.UnixMilli(start))
	if l.MaxTotalLength > 0 && span > l.MaxTotalLength {
		return &queryLimitError{http.StatusBadRequest, fmt.Sprintf(
			"the total query time range exceeds the limit (query length: %s, limit: %s) (err-mimir-max-total-query-length). To adjust the related per-tenant limit, configure -query-frontend.max-total-query-length, or contact your service administrator.",
			span, l.MaxTotalLength)}
	}
	if l.MaxLength > 0 && span > l.MaxLength {
		return exceededQueryLimit("max_query_length", "max-query-length", l.MaxLength)
	}
	return nil
}

func exceededQueryLimit(name, id string, limit any) error {
	return &queryLimitError{http.StatusUnprocessableEntity, fmt.Sprintf(
		"the query exceeded the %s limit (limit: %v) (err-mimir-%s)", name, limit, id)}
}

type resultLimitValidation struct {
	direct   func(string) (int, error)
	frontend func(string) (int, error)
}

var (
	// The frontend's PromQL request model omits limit.
	queryResultLimits     = resultLimitValidation{direct: parseResultLimit}
	discoveryResultLimits = resultLimitValidation{direct: parseResultLimit, frontend: parseFrontendDiscoveryLimit}
)

func (v resultLimitValidation) read(w http.ResponseWriter, r *http.Request, frontend bool) (int, bool) {
	parse := v.direct
	if frontend {
		parse = v.frontend
	}
	if parse == nil {
		return 0, true
	}
	limit, err := parse(r.Form.Get("limit"))
	if err != nil {
		writeError(w, http.StatusBadRequest, "bad_data", err)
		return 0, false
	}
	return limit, true
}

func parseResultLimit(s string) (int, error) {
	if s == "" {
		return 0, nil
	}
	n, err := strconv.Atoi(s)
	if err != nil {
		return 0, invalidParam("limit", err)
	}
	if n < 0 {
		return 0, invalidParam("limit", errors.New("limit must be non-negative"))
	}
	return n, nil
}

func parseFrontendDiscoveryLimit(s string) (int, error) {
	// Mimir validates the frontend request as uint64 before forwarding it
	// to the querier, whose result limit is a signed int.
	if s == "" {
		return 0, nil
	}
	n, err := strconv.ParseUint(s, 10, 64)
	if err != nil {
		return 0, fmt.Errorf("limit parameter must be greater than or equal to 0, got %s", s)
	}
	if n > math.MaxInt {
		return parseResultLimit(strconv.FormatUint(n, 10))
	}
	return int(n), nil
}

func (a *API) queryOptions(w http.ResponseWriter, r *http.Request, frontend bool) (context.Context, context.CancelFunc, promql.QueryOpts) {
	timeout := a.limits.Timeout
	var lookback time.Duration
	if !frontend {
		if value := r.Form.Get("timeout"); value != "" {
			requested, err := parseDuration(value)
			if err != nil {
				writeInvalidParam(w, "timeout", err)
				return nil, nil, nil
			}
			timeout = min(timeout, requested)
		}
		if value := r.Form.Get("lookback_delta"); value != "" {
			var err error
			lookback, err = parseDuration(value)
			if err != nil {
				writeError(w, http.StatusBadRequest, "bad_data", fmt.Errorf("error parsing lookback delta duration: %w", err))
				return nil, nil, nil
			}
		}
	}
	if err := r.Context().Err(); err != nil {
		writeQueryError(w, err)
		return nil, nil, nil
	}
	if timeout <= 0 {
		writeInvalidParam(w, "query", context.DeadlineExceeded)
		return nil, nil, nil
	}
	ctx, cancel := context.WithTimeout(r.Context(), timeout)
	var opts promql.QueryOpts = promql.NewPrometheusQueryOpts(false, lookback)
	if a.limits.MaxEstimatedMemoryConsumptionPerQuery > 0 {
		opts = promql.WithEstimatedMemoryLimit(opts, uint64(a.limits.MaxEstimatedMemoryConsumptionPerQuery))
	}
	return ctx, cancel, opts
}

func (a *API) writeEvaluationError(w http.ResponseWriter, err error) {
	var size *responseSizeError
	var limit *queryLimitError
	var timeout promql.ErrQueryTimeout
	var chunkBytes fetchedChunkBytesLimitError
	var memory promql.ErrEstimatedMemoryLimit
	var fetched fetchedSeriesLimitError
	var storeStatus *selectHTTPError
	switch {
	case errors.As(err, &size):
		writeError(w, http.StatusRequestEntityTooLarge, "too_large_entry", size)
	case errors.As(err, &chunkBytes):
		writeQueryError(w, chunkBytes)
	case errors.As(err, &fetched):
		writeQueryError(w, fetched)
	case errors.As(err, &limit):
		kind := "execution"
		if limit.code == http.StatusBadRequest {
			kind = "bad_data"
		}
		writeError(w, limit.code, kind, limit)
	case errors.As(err, &storeStatus) && storeStatus.code == http.StatusGatewayTimeout &&
		storeStatus.message == backendQueryTimeout:
		writeError(w, http.StatusServiceUnavailable, "timeout", errors.New("query timed out (query_timeout)"))
	case errors.Is(err, context.DeadlineExceeded), errors.As(err, &timeout):
		writeError(w, http.StatusServiceUnavailable, "timeout", promql.ErrQueryTimeout("query execution"))
	case errors.As(err, &memory):
		writeQueryError(w, estimatedMemoryLimitError(memory.Limit))
	default:
		writeQueryError(w, err)
	}
}

func estimatedMemoryLimitError(limit uint64) error {
	return fmt.Errorf("the query exceeded the maximum allowed estimated amount of memory consumed by a single query (limit: %d bytes)"+
		" (err-mimir-max-estimated-memory-consumption-per-query). Consider reducing the time range and/or number of series selected by the query."+
		" One way to reduce the number of selected series is to add more label matchers to the query."+
		" Otherwise, to adjust the related per-tenant limit, configure -querier.max-estimated-memory-consumption-per-query, or contact your service administrator.", limit)
}

type fetchedChunkBytesLimitError int64

func (e fetchedChunkBytesLimitError) Error() string {
	return fmt.Sprintf("the query exceeded the aggregated chunks size limit (limit: %d bytes) (err-mimir-max-chunks-bytes-per-query)."+
		" Consider reducing the time range and/or number of series selected by the query. One way to reduce the number of selected series is to add more label matchers to the query."+
		" Otherwise, to adjust the related per-tenant limit, configure -querier.max-fetched-chunk-bytes-per-query, or contact your service administrator.", int64(e))
}
