package promapi

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/http"
	"strconv"
	"strings"
	"sync/atomic"

	"github.com/go-graphite/carbonapi/promapi/internal/promwire"
	"github.com/go-graphite/carbonapi/zipper/types"
)

type backend struct {
	url          string
	client       *http.Client
	capabilities *atomic.Uint32
	rangeKey     *atomic.Pointer[[ed25519.PublicKeySize]byte]
	cacheIndex   int
}

func selectBackends(urls []string, groups []types.BackendServer) ([]backend, error) {
	clients := make(map[string]*http.Client)
	for _, group := range groups {
		provider, ok := group.(interface{ PrometheusHTTPClient() *http.Client })
		if !ok {
			continue
		}
		client := *provider.PrometheusHTTPClient()
		// Tenant headers and request bodies belong to the configured endpoint.
		client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
		for _, address := range group.Backends() {
			key := strings.TrimRight(address, "/")
			if _, ok := clients[key]; ok {
				clients[key] = nil // Ambiguous transport settings for this URL.
			} else {
				clients[key] = &client
			}
		}
	}
	backends := make([]backend, 0, len(urls))
	for _, address := range urls {
		base := strings.TrimRight(address, "/")
		client, ok := clients[base]
		if !ok {
			return nil, fmt.Errorf("prometheus backend %q is not a configured v2 or v3 upstream", base)
		}
		if client == nil {
			return nil, fmt.Errorf("prometheus backend %q matches multiple upstreams", base)
		}
		backends = append(backends, backend{
			url: base, client: client, capabilities: new(atomic.Uint32),
			rangeKey: new(atomic.Pointer[[ed25519.PublicKeySize]byte]), cacheIndex: len(backends),
		})
	}
	return backends, nil
}

func (b backend) selectSeries(ctx context.Context, req promwire.SelectRequest, visit func(promwire.Series) error) error {
	return b.readSelectWithCapabilities(ctx, selectPath, req, selectDecoder(req, visit), selectRangeCapabilities, 0, nil)
}

func selectDecoder(req promwire.SelectRequest, visit func(promwire.Series) error) func(io.Reader) error {
	return func(body io.Reader) error {
		if req.AcceptXOR {
			return promwire.ReadChunkSelectResponse(body, visit)
		}
		return promwire.ReadSelectResponse(body, visit)
	}
}

const selectChunkBytesHeader = "X-Prom-Select-Chunk-Bytes"

func (b backend) selectWithChunkBytes(ctx context.Context, req promwire.SelectRequest, remaining *int64, visit func(promwire.Series) error) error {
	return b.readSelectWithCapabilities(ctx, selectPath, req, selectDecoder(req, visit), 0, 0, func(header http.Header) error {
		values := header.Values(selectChunkBytesHeader)
		if len(values) != 1 {
			return errors.New("select backend did not confirm source chunk byte accounting")
		}
		n, err := strconv.ParseInt(values[0], 10, 64)
		if err != nil || n < 0 {
			return errors.New("invalid select source chunk byte count")
		}
		if n > *remaining {
			return fetchedChunkBytesLimitError(req.MaxChunkBytes)
		}
		*remaining -= n
		return nil
	})
}

const selectCapabilitiesHeader = "X-Prom-Select-Capabilities"

type selectCapabilities uint32

const (
	selectAlignedBounds selectCapabilities = 1 << iota
	selectSourceSeries
	selectRangePushdown
	selectRangeGroups
	selectRangeRateInfo

	selectRangeCapabilities = selectRangePushdown | selectRangeGroups | selectRangeRateInfo
	selectAllCapabilities   = selectAlignedBounds | selectSourceSeries | selectRangeCapabilities
)

var errSelectCapabilityDeclined = errors.New("select backend did not confirm the requested capabilities")

func advertisedSelectCapabilities(header http.Header) selectCapabilities {
	var caps selectCapabilities
	for _, field := range header.Values(selectCapabilitiesHeader) {
		for token := range strings.SplitSeq(field, ",") {
			switch strings.TrimSpace(token) {
			case "aligned-bounds":
				caps |= selectAlignedBounds
			case "source-series":
				caps |= selectSourceSeries
			case "range-pushdown":
				caps |= selectRangePushdown
			case "range-groups":
				caps |= selectRangeGroups
			case "range-rate-info":
				caps |= selectRangeRateInfo
			}
		}
	}
	return caps
}

func (b backend) selectCapabilities() selectCapabilities {
	if b.capabilities == nil {
		return 0
	}
	return selectCapabilities(b.capabilities.Load())
}

func (b backend) learnSelectCapabilities(advertised, mask selectCapabilities) {
	if mask == selectAllCapabilities {
		b.capabilities.Store(uint32(advertised))
		return
	}
	for old := b.capabilities.Load(); ; old = b.capabilities.Load() {
		next := old&^uint32(mask) | uint32(advertised&mask)
		if old == next || b.capabilities.CompareAndSwap(old, next) {
			return
		}
	}
}

// Learn capabilities from ordinary select responses. A rolling downgrade or a
// mixed upstream can decline the enhanced request before any series is consumed.
func (b backend) applySelectCapabilities(legacy promwire.SelectRequest, alignedStart int64) (promwire.SelectRequest, selectCapabilities) {
	req := legacy
	caps := b.selectCapabilities()
	var required selectCapabilities
	if caps&selectAlignedBounds != 0 && alignedStart > legacy.Start {
		req.Start = alignedStart
		required |= selectAlignedBounds
	}
	if caps&selectSourceSeries != 0 {
		req.KeepSourceSeries = true
		required |= selectSourceSeries
	}
	return req, required
}

func (b backend) selectWithDemand(ctx context.Context, legacy promwire.SelectRequest, alignedStart int64, declinedRange selectCapabilities, visit func(promwire.Series, bool) error) error {
	read := func(req promwire.SelectRequest, required selectCapabilities) error {
		decode := selectDecoder(req, func(series promwire.Series) error {
			return visit(series, required&selectSourceSeries != 0)
		})
		return b.readSelectWithCapabilities(ctx, selectPath, req, decode, selectAllCapabilities&^declinedRange, required, nil)
	}
	if declinedRange != 0 {
		// Use raw bounds and leave the range capability unchanged by
		// this fallback response.
		return read(legacy, 0)
	}
	req, required := b.applySelectCapabilities(legacy, alignedStart)
	if err := read(req, required); !errors.Is(err, errSelectCapabilityDeclined) {
		return err
	}
	return read(legacy, 0)
}

type selectHTTPError struct {
	code    int
	path    string
	message string
}

func (e *selectHTTPError) Error() string {
	return fmt.Sprintf("select backend returned HTTP %d", e.code)
}

func (b backend) readSelect(ctx context.Context, path string, req promwire.SelectRequest, read func(io.Reader) error) error {
	return b.readSelectWithCapabilities(ctx, path, req, read, 0, 0, nil)
}

func (b backend) readSelectWithCapabilities(ctx context.Context, path string, req promwire.SelectRequest, read func(io.Reader) error, learn, required selectCapabilities, inspect func(http.Header) error) (readErr error) {
	body := promwire.EncodeSelectRequest(req)
	r, err := http.NewRequestWithContext(ctx, http.MethodPost, b.url+"/prom/v1/"+path, bytes.NewReader(body))
	if err != nil {
		return err
	}
	r.Header.Set("Content-Type", promwire.ContentType)
	r.Header.Set(TenantHeader, req.Tenant)
	if req.MaxChunkBytes > 0 {
		r.Header.Set(selectChunkBytesHeader, strconv.FormatInt(req.MaxChunkBytes, 10))
	}
	if req.KeepSourceSeries {
		r.Header.Set("X-Prom-Select-Metadata", "chunks")
	}
	if req.AcceptXOR {
		r.Header.Set("X-Prom-Select-Chunks", "xor")
	}
	if req.Range.Function != "" {
		r.Header.Set(selectAggregateHeader, selectRangeMode)
	} else if req.Aggregate.Op != promwire.AggregateNone {
		r.Header.Set(selectAggregateHeader, "2")
	}
	// Let the transport retry a stale reused connection before it receives a
	// response. A nil header value marks the read as idempotent on this side.
	r.Header["Idempotency-Key"] = nil
	reads, _ := ctx.Value(cacheReadContextKey{}).(*cacheReadCollector)
	var version string
	if reads != nil && path == selectPath {
		versioned := req.End <= reads.through
		if versioned {
			r.Header.Set(cacheReadHeader, reads.mode)
		}
		defer func() {
			if readErr != nil {
				version = ""
			}
			reads.record(b.cacheIndex, req, version)
		}()
	}
	resp, err := b.client.Do(r)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	var advertised selectCapabilities
	if learn != 0 && b.capabilities != nil {
		advertised = advertisedSelectCapabilities(resp.Header)
		if advertised&required != required {
			b.learnSelectCapabilities(advertised, learn)
			return errSelectCapabilityDeclined
		}
	}
	if resp.StatusCode != http.StatusOK {
		// Keep the diagnostic bounded and accept only recognized query-limit
		// responses from sample reads. Backend error pages stay private.
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 4097))
		var message string
		if len(body) <= 4096 {
			message = strings.TrimSuffix(string(body), "\n")
		}
		if req.MaxChunkBytes > 0 && resp.StatusCode == http.StatusBadRequest &&
			message == fmt.Sprintf("per-tenant limit exceeded: max_fetched_chunk_bytes_per_query (limit: %d)", req.MaxChunkBytes) {
			return fetchedChunkBytesLimitError(req.MaxChunkBytes)
		}
		if path == selectPath && !req.LabelsOnly &&
			backendSeriesLimit(message) == 0 && message != backendQueryTimeout {
			message = ""
		}
		return &selectHTTPError{code: resp.StatusCode, path: path, message: message}
	}
	contentType, _, err := mime.ParseMediaType(resp.Header.Get("Content-Type"))
	if err != nil || contentType != promwire.ContentType {
		return errors.New("unexpected select response content type")
	}
	if learn != 0 && b.capabilities != nil {
		if learn&selectRangeRateInfo != 0 && advertised&selectRangeRateInfo != 0 {
			keys := resp.Header.Values(selectRangePublicKeyHeader)
			var key [ed25519.PublicKeySize]byte
			if b.rangeKey == nil || len(keys) != 1 || len(keys[0]) != hex.EncodedLen(len(key)) {
				advertised &^= selectRangeRateInfo
			} else if _, err := hex.Decode(key[:], []byte(keys[0])); err != nil {
				advertised &^= selectRangeRateInfo
			} else {
				b.rangeKey.Store(&key)
			}
		}
		b.learnSelectCapabilities(advertised, learn)
	}
	if inspect != nil {
		if err := inspect(resp.Header); err != nil {
			return err
		}
	}
	if r.Header.Get(cacheReadHeader) != "" {
		if versions := resp.Header.Values(cacheVersionHeader); len(versions) == 1 {
			version = versions[0]
		}
	}
	return read(resp.Body)
}
