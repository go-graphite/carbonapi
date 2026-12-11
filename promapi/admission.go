package promapi

import (
	"container/list"
	"context"
	"errors"
	"io"
	"net/http"
	"sync"
)

// AdmissionOptions limits evaluations across the process and by tenant.
// Zero active limits are unlimited. A zero process queue limit rejects
// requests that would need to wait.
type AdmissionOptions struct {
	MaxConcurrentQueries          int `mapstructure:"max_concurrent_queries"`
	MaxConcurrentQueriesPerTenant int `mapstructure:"max_concurrent_queries_per_tenant"`
	MaxQueuedQueries              int `mapstructure:"max_queued_queries"`
	MaxQueuedQueriesPerTenant     int `mapstructure:"max_queued_queries_per_tenant"`
}

func (o AdmissionOptions) enabled() bool {
	return o.MaxConcurrentQueries > 0 || o.MaxConcurrentQueriesPerTenant > 0
}

func (o AdmissionOptions) Validate() error {
	if o.MaxConcurrentQueries < 0 || o.MaxConcurrentQueriesPerTenant < 0 ||
		o.MaxQueuedQueries < 0 || o.MaxQueuedQueriesPerTenant < 0 {
		return errors.New("Prometheus admission limits must be non-negative")
	}
	if !o.enabled() && (o.MaxQueuedQueries > 0 || o.MaxQueuedQueriesPerTenant > 0) {
		return errors.New("Prometheus admission queue requires a concurrent query limit")
	}
	if o.MaxQueuedQueriesPerTenant > o.MaxQueuedQueries {
		return errors.New("Prometheus per-tenant query queue cannot exceed the process query queue")
	}
	return nil
}

const queuedQueryTimeout = "query timed out (query_timeout)"

var errQueryQueueFull = errors.New("too many outstanding requests")

// Only tenants with waiting requests are on the round-robin list.
type queryAdmission struct {
	options AdmissionOptions

	mu      sync.Mutex
	active  int
	queued  int
	tenants map[string]*queryTenant
	waiting list.List
}

type queryTenant struct {
	id     string
	active int
	queue  list.List
	turn   *list.Element
}

type queryWaiter struct {
	ready chan struct{}
	elem  *list.Element
}

func newQueryAdmission(opts AdmissionOptions) *queryAdmission {
	if !opts.enabled() {
		return nil
	}
	return &queryAdmission{options: opts, tenants: make(map[string]*queryTenant)}
}

func (a *queryAdmission) acquire(ctx context.Context, id string) (func(), error) {
	if a == nil {
		return func() {}, nil
	}
	a.mu.Lock()
	if err := ctx.Err(); err != nil {
		a.mu.Unlock()
		return nil, err
	}
	tenant := a.tenants[id]
	if tenant == nil {
		tenant = &queryTenant{id: id}
		a.tenants[id] = tenant
	}
	// A new tenant can take an idle slot when existing waiters are
	// blocked on their own active caps.
	if tenant.turn == nil && a.canRun(tenant) {
		a.active++
		tenant.active++
		a.mu.Unlock()
		return func() { a.release(tenant) }, nil
	}
	if a.queued >= a.options.MaxQueuedQueries ||
		(a.options.MaxQueuedQueriesPerTenant > 0 && tenant.queue.Len() >= a.options.MaxQueuedQueriesPerTenant) {
		a.forgetIdle(tenant)
		a.mu.Unlock()
		return nil, errQueryQueueFull
	}

	w := &queryWaiter{ready: make(chan struct{})}
	w.elem = tenant.queue.PushBack(w)
	if tenant.turn == nil {
		tenant.turn = a.waiting.PushBack(tenant)
	}
	a.queued++
	a.mu.Unlock()

	select {
	case <-w.ready:
	case <-ctx.Done():
	}
	if err := ctx.Err(); err != nil {
		a.mu.Lock()
		if w.elem != nil {
			a.dequeue(tenant, w)
		} else {
			// Cancellation raced with dispatch after the slot was granted.
			tenant.active--
			a.active--
		}
		a.forgetIdle(tenant)
		a.dispatch()
		a.mu.Unlock()
		return nil, err
	}
	return func() { a.release(tenant) }, nil
}

func (a *queryAdmission) canRun(t *queryTenant) bool {
	global, tenant := a.options.MaxConcurrentQueries, a.options.MaxConcurrentQueriesPerTenant
	return (global == 0 || a.active < global) && (tenant == 0 || t.active < tenant)
}

func (a *queryAdmission) release(t *queryTenant) {
	a.mu.Lock()
	defer a.mu.Unlock()
	t.active--
	a.active--
	a.forgetIdle(t)
	a.dispatch()
}

func (a *queryAdmission) forgetIdle(t *queryTenant) {
	if t.active == 0 && t.turn == nil {
		delete(a.tenants, t.id)
	}
}

func (a *queryAdmission) dequeue(t *queryTenant, w *queryWaiter) {
	t.queue.Remove(w.elem)
	w.elem = nil
	a.queued--
	if t.queue.Len() == 0 {
		a.waiting.Remove(t.turn)
		t.turn = nil
	}
}

// dispatch is called with the mutex held. Skip tenants at their active cap
// and rotate a served tenant behind the others if it still has waiters.
func (a *queryAdmission) dispatch() {
	turn := a.waiting.Front()
	for turn != nil && (a.options.MaxConcurrentQueries == 0 || a.active < a.options.MaxConcurrentQueries) {
		t := turn.Value.(*queryTenant)
		if !a.canRun(t) {
			turn = turn.Next()
			continue
		}
		w := t.queue.Front().Value.(*queryWaiter)
		a.dequeue(t, w)
		if t.turn != nil {
			a.waiting.MoveToBack(t.turn)
		}
		t.active++
		a.active++
		close(w.ready)
		turn = a.waiting.Front()
	}
}

func (a *API) admit(w http.ResponseWriter, ctx context.Context, tenant string, query bool) (func(), bool) {
	release, err := a.admission.acquire(ctx, tenant)
	if err == nil {
		return release, true
	}
	writeAdmissionError(w, err, query)
	return nil, false
}

func writeAdmissionError(w http.ResponseWriter, err error, query bool) {
	switch {
	case errors.Is(err, errQueryQueueFull):
		if query {
			writeError(w, http.StatusTooManyRequests, "too_many_requests", err)
		} else {
			w.Header().Set("Content-Type", "text/plain; charset=utf-8")
			w.WriteHeader(http.StatusTooManyRequests)
			_, _ = io.WriteString(w, err.Error())
		}
	case errors.Is(err, context.DeadlineExceeded):
		writeError(w, http.StatusServiceUnavailable, "timeout", errors.New(queuedQueryTimeout))
	default:
		writeQueryError(w, err)
	}
}
