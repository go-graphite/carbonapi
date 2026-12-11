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

	"github.com/go-graphite/carbonapi/promapi/internal/promwire"
	"github.com/go-graphite/carbonapi/zipper/types"
)

type backend struct {
	url    string
	client *http.Client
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
		backends = append(backends, backend{url: base + "/prom/v1/select", client: client})
	}
	return backends, nil
}

func (b backend) selectSeries(ctx context.Context, req promwire.SelectRequest, visit func(promwire.Series) error) error {
	body := promwire.EncodeSelectRequest(req)
	r, err := http.NewRequestWithContext(ctx, http.MethodPost, b.url, bytes.NewReader(body))
	if err != nil {
		return err
	}
	r.Header.Set("Content-Type", promwire.ContentType)
	r.Header.Set(TenantHeader, req.Tenant)
	// Let the transport retry a stale reused connection before it receives a
	// response. A nil header value marks the read as idempotent on this side.
	r.Header["Idempotency-Key"] = nil
	resp, err := b.client.Do(r)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
		return fmt.Errorf("select backend returned HTTP %d", resp.StatusCode)
	}
	contentType, _, err := mime.ParseMediaType(resp.Header.Get("Content-Type"))
	if err != nil || contentType != promwire.ContentType {
		return errors.New("unexpected select response content type")
	}
	return promwire.ReadSelectResponse(resp.Body, visit)
}
