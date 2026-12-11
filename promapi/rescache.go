package promapi

import (
	"container/list"
	"context"
	"errors"
	"expvar"
	"sync"
	"time"

	"github.com/prometheus/prometheus/model/labels"
	"github.com/prometheus/prometheus/promql"
)

// ResultsCacheOptions configures the Prometheus range results cache.
// A positive byte budget enables it.
type ResultsCacheOptions struct {
	MaxSizeBytes int64         `mapstructure:"max_size_bytes"`
	Freshness    time.Duration `mapstructure:"freshness"`
	TTL          time.Duration `mapstructure:"ttl"`
	MinPoints    int           `mapstructure:"min_points"`
}

func (o ResultsCacheOptions) Validate() error {
	if o.MaxSizeBytes < 0 || o.Freshness < 0 || o.TTL < 0 || o.MinPoints < 0 {
		return errors.New("Prometheus results cache options must be non-negative")
	}
	return nil
}

type rangeCacheKey struct {
	tenant, expression, engine string
	start, end, step           int64
	lookback, splitInterval    time.Duration
	limits                     QueryLimits
	partition                  bool
}

type rangeCacheEntry struct {
	key      rangeCacheKey
	elem     *list.Element
	lastUsed time.Time
	bytes    int64
	spent    int
	matrix   promql.Matrix
	deps     []cacheDependency
}

type resultsCache struct {
	opts ResultsCacheOptions
	now  func() time.Time

	mu      sync.Mutex
	entries map[rangeCacheKey]*rangeCacheEntry
	lru     list.List
	bytes   int64
}

// The counters are process-wide, like the other expvar instrumentation.
var resultsCacheStats = sync.OnceValue(func() *expvar.Map {
	return expvar.NewMap("prometheus_results_cache")
})

func newResultsCache(opts ResultsCacheOptions) *resultsCache {
	if opts.MaxSizeBytes == 0 {
		return nil
	}
	if opts.Freshness == 0 {
		opts.Freshness = 10 * time.Minute
	}
	if opts.TTL == 0 {
		opts.TTL = time.Hour
	}
	if opts.MinPoints == 0 {
		opts.MinPoints = 30
	}
	resultsCacheStats()
	return &resultsCache{opts: opts, now: time.Now, entries: make(map[rangeCacheKey]*rangeCacheEntry)}
}

func (c *resultsCache) lookup(key rangeCacheKey) *rangeCacheEntry {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.evictLocked(c.now())
	return c.entries[key]
}

func (c *resultsCache) touch(e *rangeCacheEntry) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.entries[e.key] == e {
		e.lastUsed = c.now()
		c.lru.MoveToFront(e.elem)
	}
}

func (c *resultsCache) invalidate(e *rangeCacheEntry) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.entries[e.key] == e {
		c.removeLocked(e)
	}
}

func (c *resultsCache) store(ctx context.Context, key rangeCacheKey, matrix promql.Matrix, deps []cacheDependency, spent int) {
	e := &rangeCacheEntry{key: key, deps: deps, spent: spent, bytes: 384}
	e.bytes += int64(len(key.tenant) + len(key.expression) + len(key.engine))
	for _, dep := range deps {
		e.bytes += int64(cap(dep.body)) + 32
	}
	for _, s := range matrix {
		e.bytes += int64(len(s.Floats))*16 + int64(len(s.Histograms))*16 + 96
		s.Metric.Range(func(l labels.Label) {
			e.bytes += int64(len(l.Name) + len(l.Value) + 32)
		})
		for _, p := range s.Histograms {
			e.bytes += int64(p.H.Size())
		}
		if e.bytes > c.opts.MaxSizeBytes/4 {
			return
		}
	}
	// A single extent can use at most a quarter of the cache budget.
	if e.bytes > c.opts.MaxSizeBytes/4 {
		return
	}
	e.matrix = copyCachedMatrix(matrix)
	c.mu.Lock()
	defer c.mu.Unlock()
	if ctx.Err() != nil || c.entries[key] != nil {
		return
	}
	e.lastUsed = c.now()
	e.elem = c.lru.PushFront(e)
	c.entries[key] = e
	c.bytes += e.bytes
	c.evictLocked(e.lastUsed)
}

func copyCachedMatrix(matrix promql.Matrix) promql.Matrix {
	out := make(promql.Matrix, len(matrix))
	for i, s := range matrix {
		out[i] = promql.Series{Metric: s.Metric.Copy(), DropName: s.DropName,
			Floats: append([]promql.FPoint(nil), s.Floats...)}
		if len(s.Histograms) != 0 {
			out[i].Histograms = make([]promql.HPoint, len(s.Histograms))
			for j, p := range s.Histograms {
				out[i].Histograms[j] = promql.HPoint{T: p.T, H: p.H.Copy()}
			}
		}
	}
	return out
}

func (c *resultsCache) evictLocked(now time.Time) {
	for back := c.lru.Back(); back != nil; back = c.lru.Back() {
		e := back.Value.(*rangeCacheEntry)
		if c.bytes <= c.opts.MaxSizeBytes && now.Sub(e.lastUsed) <= c.opts.TTL {
			break
		}
		c.removeLocked(e)
		resultsCacheStats().Add("evictions", 1)
	}
}

func (c *resultsCache) removeLocked(e *rangeCacheEntry) {
	c.lru.Remove(e.elem)
	delete(c.entries, e.key)
	c.bytes -= e.bytes
}
