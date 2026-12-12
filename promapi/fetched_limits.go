package promapi

import (
	"fmt"
	"net/http"
	"strconv"
	"strings"

	"github.com/prometheus/prometheus/promql"
)

const (
	storeSeriesLimit     = "max_fetched_series_per_query"
	storeChunksLimit     = "max_fetched_chunks_per_query"
	storeChunkBytesLimit = "max_fetched_chunk_bytes_per_query"
	storeSamplesLimit    = "max_samples_per_query"
)

// selectLimitResponse is an optional error body from the sealed in-process
// transport. The wire transport supplies the same fields via the v1 diagnostic.
type selectLimitResponse interface {
	SelectLimit() (reason string, limit int64)
}

func parseStoreFetchLimit(message string) (string, int64) {
	raw, ok := strings.CutPrefix(message, "per-tenant limit exceeded: ")
	if !ok {
		return "", 0
	}
	reason, raw, ok := strings.Cut(raw, " (limit: ")
	if !ok {
		return "", 0
	}
	raw, ok = strings.CutSuffix(raw, ")")
	if !ok {
		return "", 0
	}
	limit, err := strconv.ParseInt(raw, 10, 64)
	if err != nil || limit <= 0 || raw != strconv.FormatInt(limit, 10) {
		return "", 0
	}
	return reason, limit
}

func backendSeriesLimit(message string) int {
	reason, limit := parseStoreFetchLimit(message)
	if reason == storeSeriesLimit && int64(int(limit)) == limit {
		return int(limit)
	}
	return 0
}

func storeFetchLimit(reason string, limit, requestedChunkBytes int64, headers http.Header) error {
	if limit <= 0 {
		return nil
	}
	switch reason {
	case storeSeriesLimit:
		if int64(int(limit)) == limit {
			return fetchedSeriesError(int(limit))
		}
	case storeChunksLimit:
		// Sealed v1 Select charges source chunks during series expansion.
		// A gateway that streams chunks can report the failed series index.
		index := int64(-1)
		if headers.Get("X-Prom-Chunk-Limit-Phase") != "labels" {
			if reported, err := strconv.ParseInt(headers.Get("X-History-Rejected-Chunk-Series-Index"), 10, 64); err == nil && reported >= 0 {
				index = reported
			}
		}
		return storeGatewayLimitError{fetchedChunksLimitError(limit), index}
	case storeChunkBytesLimit:
		if limit == requestedChunkBytes {
			return fetchedChunkBytesLimitError(limit)
		}
	case storeSamplesLimit:
		return &queryLimitError{http.StatusUnprocessableEntity, promql.ErrTooManySamples("query execution").Error()}
	}
	return nil
}

// Mimir 3.0.1 wraps a store-gateway limiter rejection in the RPC error from
// series expansion or chunk streaming. Its querier-side series and chunk-byte
// counters and its evaluator sample cap issue their own bare errors.
type storeGatewayLimitError struct {
	cause       error
	seriesIndex int64 // -1 during series expansion
}

func (e storeGatewayLimitError) Error() string {
	const rpc = "rpc error: code = Code(422) desc = "
	if e.seriesIndex >= 0 {
		return fmt.Sprintf("attempted to read series at index %d from store-gateway chunks stream, but the stream has failed: ", e.seriesIndex) + rpc + rpc + e.cause.Error()
	}
	return rpc + "expand series set: " + rpc + e.cause.Error()
}

func fetchedSeriesError(limit int) storeGatewayLimitError {
	return storeGatewayLimitError{fetchedSeriesLimitError(limit), -1}
}

type fetchedSeriesLimitError int

func (e fetchedSeriesLimitError) Error() string {
	return fmt.Sprintf("the query exceeded the maximum number of series (limit: %d series) (err-mimir-max-series-per-query)."+
		" Consider reducing the time range and/or number of series selected by the query. One way to reduce the number of selected series is to add more label matchers to the query."+
		" Otherwise, to adjust the related per-tenant limit, configure -querier.max-fetched-series-per-query, or contact your service administrator.", int(e))
}

type fetchedChunksLimitError int64

func (e fetchedChunksLimitError) Error() string {
	return fmt.Sprintf("the query exceeded the maximum number of chunks (limit: %d chunks) (err-mimir-max-chunks-per-query)."+
		" Consider reducing the time range and/or number of series selected by the query. One way to reduce the number of selected series is to add more label matchers to the query."+
		" Otherwise, to adjust the related per-tenant limit, configure -querier.max-fetched-chunks-per-query, or contact your service administrator.", int64(e))
}

type fetchedChunkBytesLimitError int64

func (e fetchedChunkBytesLimitError) Error() string {
	return fmt.Sprintf("the query exceeded the aggregated chunks size limit (limit: %d bytes) (err-mimir-max-chunks-bytes-per-query)."+
		" Consider reducing the time range and/or number of series selected by the query. One way to reduce the number of selected series is to add more label matchers to the query."+
		" Otherwise, to adjust the related per-tenant limit, configure -querier.max-fetched-chunk-bytes-per-query, or contact your service administrator.", int64(e))
}
