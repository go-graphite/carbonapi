package promapi

import (
	"errors"
	"io"
	"net/http"
	"time"

	"github.com/go-graphite/carbonapi/promapi/internal/promwire"
)

// SelectLabel, SelectSample and SelectRow are the inputs the frontend consumes
// after decoding a Select response. A local transport can supply them directly.
// It can pass an immutable, sorted LabelSet in place of Labels. Typed range
// results can also supply immutable RangeSamples in place of Samples or XORChunks.
// The frontend retains both until evaluation completes.
type (
	SelectLabel  = promwire.Label
	SelectSample = promwire.Sample
	SelectRow    = promwire.Series
)

// SelectRows is an optional response body for typed Select rows. The transport
// still supplies the status and headers of the corresponding wire response.
type SelectRows interface {
	io.ReadCloser
	ReadSelectRows(func(SelectRow) error) error
}

// SelectRangeMetadata reports the original input to a locally evaluated grid.
type SelectRangeMetadata struct {
	SourceSeries, SourceSamples int64
	RateInfoNames               []string
}

// SelectRangeRows is a typed range result supplied by an in-process transport.
// The caller trusts this transport to evaluate the requested grid and report
// its source counts. An HTTP response body cannot use this interface.
type SelectRangeRows interface {
	SelectRows
	SelectRangeMetadata() SelectRangeMetadata
}

// SelectChunkSamples counts samples in the Select representation of XOR chunks.
func SelectChunkSamples(chunks []byte) (int, error) {
	return promwire.XORSampleCount(chunks)
}

// NewWithBackendTransport connects the frontend to one explicit backend using
// the supplied transport. The same API policies apply to wire and typed reads.
func NewWithBackendTransport(address string, transport http.RoundTripper, tenants []string, splitInterval time.Duration, discovery DiscoveryOptions, limits QueryLimits, frontend FrontendOptions) (*API, error) {
	return newWithBackends(tenants, splitInterval, discovery, limits, frontend, func() ([]backend, error) {
		if transport == nil {
			return nil, errors.New("Prometheus backend transport is required")
		}
		client := &http.Client{
			Transport:     transport,
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		}
		return []backend{newBackend(address, client, 0)}, nil
	})
}
