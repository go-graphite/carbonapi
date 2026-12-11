package promapi

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"sync"
	"time"

	"github.com/go-graphite/carbonapi/promapi/internal/promwire"
)

const (
	cacheReadHeader    = "X-Prom-Cache-Read"
	cacheVersionHeader = "X-Prom-Cache-Version"
	cacheValidatePath  = "/prom/v1/cache-validate"
	cacheReadLimit     = 128
	cacheReadBodyLimit = 128 << 10
	cacheCheckTimeout  = 250 * time.Millisecond
)

type cacheReadContextKey struct{}

type cacheRead struct {
	Start, End int64
	Matchers   []promwire.Matcher
	Version    string
}

type cacheReadCollector struct {
	through int64
	mode    string

	mu    sync.Mutex
	reads map[int][]cacheRead
	count int
	bytes int
	bad   bool
}

type cacheDependency struct {
	backend int
	body    []byte
}

// A failed or unversioned read makes the complete evaluation ineligible,
// including when the Select caller can recover with a raw retry.
func (c *cacheReadCollector) record(i int, req promwire.SelectRequest, version string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.bad || version == "" || c.count >= cacheReadLimit {
		c.bad = true
		return
	}
	n := len(version) + 32
	for _, m := range req.Matchers {
		n += len(m.Name) + len(m.Type) + len(m.Value) + 32
	}
	if c.bytes+n > cacheReadBodyLimit {
		c.bad = true
		return
	}
	c.count++
	c.bytes += n
	if c.reads == nil {
		c.reads = make(map[int][]cacheRead)
	}
	c.reads[i] = append(c.reads[i], cacheRead{req.Start, req.End, req.Matchers, version})
}

func (c *cacheReadCollector) dependencies() []cacheDependency {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.bad || c.count == 0 {
		return nil
	}
	deps := make([]cacheDependency, 0, len(c.reads))
	for i, reads := range c.reads {
		body, err := json.Marshal(reads)
		if err != nil || len(body) > cacheReadBodyLimit {
			return nil
		}
		deps = append(deps, cacheDependency{backend: i, body: body})
	}
	return deps
}

func validateCacheReads(ctx context.Context, q queryable, deps []cacheDependency) bool {
	ctx, cancel := context.WithTimeout(ctx, cacheCheckTimeout)
	defer cancel()
	if len(deps) == 1 {
		return q.backends[deps[0].backend].validateCacheReads(ctx, q.tenant, deps[0].body)
	}
	var wg sync.WaitGroup
	for _, dep := range deps {
		wg.Go(func() {
			if !q.backends[dep.backend].validateCacheReads(ctx, q.tenant, dep.body) {
				cancel()
			}
		})
	}
	wg.Wait()
	return ctx.Err() == nil
}

func (b backend) validateCacheReads(ctx context.Context, tenant string, body []byte) bool {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, b.url+cacheValidatePath, bytes.NewReader(body))
	if err != nil {
		return false
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set(TenantHeader, tenant)
	resp, err := b.client.Do(req)
	if err != nil {
		return false
	}
	defer resp.Body.Close()
	_, err = io.Copy(io.Discard, io.LimitReader(resp.Body, 4<<10))
	return err == nil && resp.StatusCode == http.StatusNoContent && ctx.Err() == nil
}
