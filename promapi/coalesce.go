package promapi

import (
	"context"
	"errors"
	"maps"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"sync"
)

// CoalesceOptions bounds the shared evaluations and the response bytes
// retained by each flight. Both limits must be positive to enable it.
type CoalesceOptions struct {
	MaxInflight      int `mapstructure:"max_inflight"`
	MaxResponseBytes int `mapstructure:"max_response_bytes"`
}

func (o CoalesceOptions) Validate() error {
	if o.MaxInflight < 0 || o.MaxResponseBytes < 0 || (o.MaxInflight == 0) != (o.MaxResponseBytes == 0) {
		return errors.New("Prometheus coalescing requires positive max_inflight and max_response_bytes, or both zero")
	}
	return nil
}

type coalesceKey struct {
	tenant, form, accept string
	frontend, ranged     bool
}

// Use the full fingerprint for equality. Delimiters in parameter names or
// values and the order of repeated values must survive encoding.
func queryCoalesceKey(r *http.Request, tenant string, frontend, ranged bool) (coalesceKey, bool) {
	key := coalesceKey{tenant: tenant, frontend: frontend, ranged: ranged}
	if !ranged && r.Form.Get("time") == "" {
		return key, false
	}
	if queryCacheDisabled(r) {
		return key, false
	}
	keys := slices.Sorted(maps.Keys(r.Form))
	form := make([]byte, 0, len(r.Form.Get("query"))+128)
	for _, name := range keys {
		values := r.Form[name]
		form = appendCoalescePart(form, name)
		form = strconv.AppendInt(form, int64(len(values)), 10)
		form = append(form, ':')
		for _, value := range values {
			form = appendCoalescePart(form, value)
		}
	}
	key.form = string(form)
	// Negotiation consumes this same joined value. Encoding and CORS are
	// applied by each caller's HTTP middleware after sharing.
	key.accept = strings.Join(r.Header.Values("Accept"), ",")
	return key, true
}

func queryCacheDisabled(r *http.Request) bool {
	for _, value := range r.Header.Values("Cache-Control") {
		for directive := range strings.SplitSeq(value, ",") {
			if strings.EqualFold(strings.TrimSpace(directive), "no-store") {
				return true
			}
		}
	}
	return false
}

func appendCoalescePart(b []byte, s string) []byte {
	b = strconv.AppendInt(b, int64(len(s)), 10)
	b = append(b, ':')
	return append(b, s...)
}

type coalescedResponse struct {
	header    http.Header
	code      int
	body      []byte
	maxBytes  int
	oversized bool
}

func (r *coalescedResponse) Header() http.Header { return r.header }

func (r *coalescedResponse) WriteHeader(code int) {
	if r.code == 0 {
		r.code = code
	}
}

func (r *coalescedResponse) Write(p []byte) (int, error) {
	r.WriteHeader(http.StatusOK)
	if r.oversized || len(p) > r.maxBytes-len(r.body) {
		r.oversized = true
		r.body = nil
		return len(p), nil
	}
	if needed := len(r.body) + len(p); needed > cap(r.body) {
		body := make([]byte, len(r.body), needed+min(needed, r.maxBytes-needed))
		copy(body, r.body)
		r.body = body
	}
	r.body = append(r.body, p...)
	return len(p), nil
}

func (r *coalescedResponse) writeTo(w http.ResponseWriter) {
	maps.Copy(w.Header(), r.header.Clone())
	code := r.code
	if code == 0 {
		code = http.StatusOK
	}
	w.WriteHeader(code)
	if len(r.body) > 0 {
		_, _ = w.Write(r.body)
	}
}

type queryFlight struct {
	done       chan struct{}
	cancel     context.CancelFunc
	waiters    int
	finished   bool
	response   coalescedResponse
	panicValue any
}

type queryCoalescer struct {
	options CoalesceOptions

	mu      sync.Mutex
	flights map[coalesceKey]*queryFlight
	running int
}

func newQueryCoalescer(opts CoalesceOptions) *queryCoalescer {
	if opts.MaxInflight == 0 {
		return nil
	}
	return &queryCoalescer{options: opts, flights: make(map[coalesceKey]*queryFlight)}
}

func (c *queryCoalescer) serve(w http.ResponseWriter, r *http.Request, key coalesceKey, eval http.HandlerFunc) error {
	c.mu.Lock()
	f := c.flights[key]
	if f == nil {
		if c.running >= c.options.MaxInflight {
			c.mu.Unlock()
			eval(w, r)
			return nil
		}
		ctx, cancel := context.WithCancel(context.WithoutCancel(r.Context()))
		f = &queryFlight{done: make(chan struct{}), cancel: cancel, response: coalescedResponse{
			header: make(http.Header), maxBytes: c.options.MaxResponseBytes,
		}}
		c.flights[key] = f
		c.running++
		// Form parsing has already consumed the body. The caller owns the
		// original request and may return while the evaluation is running.
		shared := r.Clone(ctx)
		shared.Body, shared.GetBody = http.NoBody, nil
		go c.evaluate(key, f, shared, eval)
	}
	f.waiters++
	c.mu.Unlock()
	defer c.leave(key, f)
	select {
	case <-r.Context().Done():
		return r.Context().Err()
	case <-f.done:
		if err := r.Context().Err(); err != nil {
			return err
		}
		if f.panicValue != nil {
			panic(f.panicValue)
		}
		if f.response.oversized {
			// A sharing budget is independent of the endpoint's response limit.
			eval(w, r)
		} else {
			f.response.writeTo(w)
		}
		return nil
	}
}

func (c *queryCoalescer) evaluate(key coalesceKey, f *queryFlight, r *http.Request, eval http.HandlerFunc) {
	defer func() {
		f.panicValue = recover()
		f.cancel()
		c.mu.Lock()
		f.finished = true
		if f.waiters == 0 {
			c.running--
		}
		if c.flights[key] == f {
			delete(c.flights, key)
		}
		close(f.done)
		c.mu.Unlock()
	}()
	eval(&f.response, r)
}

func (c *queryCoalescer) leave(key coalesceKey, f *queryFlight) {
	c.mu.Lock()
	defer c.mu.Unlock()
	f.waiters--
	if f.waiters != 0 {
		return
	}
	if f.finished {
		c.running--
	} else {
		// Stop accepting followers as soon as the last caller leaves, but
		// hold the slot until a canceled evaluation actually returns.
		delete(c.flights, key)
		f.cancel()
	}
}
