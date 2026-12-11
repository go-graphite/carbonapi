package promapi

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/http"
	"strings"
	"sync/atomic"

	"github.com/go-graphite/carbonapi/promapi/internal/promwire"
	"github.com/go-graphite/carbonapi/zipper/types"
)

type backend struct {
	url          string
	client       *http.Client
	capabilities *atomic.Uint32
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
		backends = append(backends, backend{url: base, client: client, capabilities: new(atomic.Uint32)})
	}
	return backends, nil
}

func (b backend) selectSeries(ctx context.Context, req promwire.SelectRequest, visit func(promwire.Series) error) error {
	return b.readSelect(ctx, selectPath, req, selectDecoder(req, visit))
}

func selectDecoder(req promwire.SelectRequest, visit func(promwire.Series) error) func(io.Reader) error {
	return func(body io.Reader) error {
		if req.AcceptXOR {
			return promwire.ReadChunkSelectResponse(body, visit)
		}
		return promwire.ReadSelectResponse(body, visit)
	}
}

const selectCapabilitiesHeader = "X-Prom-Select-Capabilities"

type selectCapabilities uint32

const (
	selectAlignedBounds selectCapabilities = 1 << iota
	selectSourceSeries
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
			}
		}
	}
	return caps
}

// Learn capabilities from ordinary select responses. A rolling downgrade or a
// mixed upstream can decline the enhanced request before any series is consumed.
func (b backend) applySelectCapabilities(legacy promwire.SelectRequest, alignedStart int64) (promwire.SelectRequest, selectCapabilities) {
	req := legacy
	var caps, required selectCapabilities
	if b.capabilities != nil {
		caps = selectCapabilities(b.capabilities.Load())
	}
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

func (b backend) selectWithDemand(ctx context.Context, legacy promwire.SelectRequest, alignedStart int64, visit func(promwire.Series, bool) error) error {
	req, required := b.applySelectCapabilities(legacy, alignedStart)
	read := func(req promwire.SelectRequest, required selectCapabilities) error {
		decode := selectDecoder(req, func(series promwire.Series) error {
			return visit(series, required&selectSourceSeries != 0)
		})
		return b.readSelectWithCapabilities(ctx, selectPath, req, decode, true, required, nil)
	}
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
	return b.readSelectWithCapabilities(ctx, path, req, read, false, 0, nil)
}

func (b backend) readSelectWithCapabilities(ctx context.Context, path string, req promwire.SelectRequest, read func(io.Reader) error, learn bool, required selectCapabilities, inspect func(http.Header) error) error {
	body := promwire.EncodeSelectRequest(req)
	r, err := http.NewRequestWithContext(ctx, http.MethodPost, b.url+"/prom/v1/"+path, bytes.NewReader(body))
	if err != nil {
		return err
	}
	r.Header.Set("Content-Type", promwire.ContentType)
	r.Header.Set(TenantHeader, req.Tenant)
	if req.KeepSourceSeries {
		r.Header.Set("X-Prom-Select-Metadata", "chunks")
	}
	if req.AcceptXOR {
		r.Header.Set("X-Prom-Select-Chunks", "xor")
	}
	if req.Aggregate.Op != promwire.AggregateNone {
		r.Header.Set(selectAggregateHeader, "2")
	}
	// Let the transport retry a stale reused connection before it receives a
	// response. A nil header value marks the read as idempotent on this side.
	r.Header["Idempotency-Key"] = nil
	resp, err := b.client.Do(r)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	var advertised selectCapabilities
	if learn && b.capabilities != nil {
		advertised = advertisedSelectCapabilities(resp.Header)
		if advertised&required != required {
			b.capabilities.Store(uint32(advertised))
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
	if learn && b.capabilities != nil {
		b.capabilities.Store(uint32(advertised))
	}
	if inspect != nil {
		if err := inspect(resp.Header); err != nil {
			return err
		}
	}
	return read(resp.Body)
}
