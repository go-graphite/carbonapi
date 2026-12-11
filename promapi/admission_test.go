package promapi

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"testing/synctest"
	"time"
)

func TestQueryAdmissionRoundRobin(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		a := newQueryAdmission(AdmissionOptions{MaxConcurrentQueries: 1, MaxQueuedQueries: 4})
		first, err := a.acquire(t.Context(), "alpha")
		if err != nil {
			t.Fatal(err)
		}
		type turn struct {
			key     string
			release func()
		}
		next := make(chan turn, 4)
		for _, q := range []struct{ tenant, key string }{{"alpha", "a1"}, {"alpha", "a2"}, {"beta", "b1"}, {"beta", "b2"}} {
			go func() {
				release, err := a.acquire(t.Context(), q.tenant)
				if err != nil {
					t.Error(err)
				}
				next <- turn{q.key, release}
			}()
			synctest.Wait()
		}
		first()
		for _, want := range []string{"a1", "b1", "a2", "b2"} {
			got := <-next
			if got.key != want {
				t.Errorf("granted %s, want %s", got.key, want)
			}
			if got.release != nil {
				got.release()
			}
		}
		if len(a.tenants) != 0 || a.active != 0 || a.queued != 0 {
			t.Fatal("idle tenant state was retained")
		}
	})
}

func TestQueryAdmissionCaps(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		a := newQueryAdmission(AdmissionOptions{
			MaxConcurrentQueries: 2, MaxConcurrentQueriesPerTenant: 1,
			MaxQueuedQueries: 2, MaxQueuedQueriesPerTenant: 1,
		})
		alpha, err := a.acquire(t.Context(), "alpha")
		if err != nil {
			t.Fatal(err)
		}
		defer alpha()
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		queued := make(chan error, 2)
		wait := func(tenant string) {
			go func() {
				release, err := a.acquire(ctx, tenant)
				if release != nil {
					release()
				}
				queued <- err
			}()
			synctest.Wait()
		}
		wait("alpha")
		if _, err := a.acquire(t.Context(), "alpha"); !errors.Is(err, errQueryQueueFull) {
			t.Fatalf("tenant cap: got %v, want queue-full error", err)
		}
		// Alpha has a waiter but is already at its active cap.
		beta, err := a.acquire(t.Context(), "beta")
		if err != nil {
			t.Fatal(err)
		}
		defer beta()
		wait("gamma")
		if _, err := a.acquire(t.Context(), "delta"); !errors.Is(err, errQueryQueueFull) {
			t.Fatalf("process cap: got %v, want queue-full error", err)
		}
		cancel()
		for range 2 {
			if err := <-queued; !errors.Is(err, context.Canceled) {
				t.Fatalf("queued request: got %v, want cancellation", err)
			}
		}
		if a.queued != 0 || len(a.tenants) != 2 {
			t.Fatalf("active/queued tenants were retained: %+v", a.tenants)
		}
	})
}

func TestQueryAdmissionWire(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		a, mux := schedulingAPI(t, QueryLimits{Timeout: time.Second}, FrontendOptions{
			Admission: AdmissionOptions{MaxConcurrentQueries: 1, MaxQueuedQueries: 1},
			Coalesce:  CoalesceOptions{MaxInflight: 4, MaxResponseBytes: 4096},
		})
		release, err := a.admission.acquire(t.Context(), "alpha")
		if err != nil {
			t.Fatal(err)
		}
		defer release()

		// Let one request fill the queue while the running slot is held.
		waiting := make(chan *httptest.ResponseRecorder, 1)
		go func() {
			waiting <- schedulingRequest(t.Context(), mux, "alpha", "/prometheus/api/v1/query?query=1&time=1000", "", "")
		}()
		synctest.Wait()

		const queueFull = `{"status":"error","errorType":"too_many_requests","error":"too many outstanding requests"}`
		w := schedulingRequest(t.Context(), mux, "beta", "/prometheus/api/v1/query_range?query=1&start=1&end=3&step=1", "", "")
		if w.Code != http.StatusTooManyRequests || w.Body.String() != queueFull || w.Header().Get("Vary") != "Accept-Encoding" {
			t.Fatalf("query queue-full response: %d %v %q", w.Code, w.Header(), w.Body)
		}
		for _, route := range []string{
			"/prometheus/api/v1/metadata",
			"/prometheus/api/v1/query_exemplars?query=demo_temperature_celsius",
			"/prometheus/api/v1/series?match%5B%5D=demo_temperature_celsius",
		} {
			w = schedulingRequest(t.Context(), mux, "beta", route, "", "")
			if w.Code != http.StatusTooManyRequests || w.Body.String() != "too many outstanding requests" ||
				w.Header().Get("Content-Type") != "text/plain; charset=utf-8" {
				t.Fatalf("%s queue-full response: %d %v %q", route, w.Code, w.Header(), w.Body)
			}
		}
		read := httptest.NewRequest(http.MethodPost, "/prometheus/api/v1/read", strings.NewReader("\x00")).WithContext(t.Context())
		read.Header.Set(TenantHeader, "beta")
		w = httptest.NewRecorder()
		mux.ServeHTTP(w, read)
		if w.Code != http.StatusTooManyRequests || w.Body.String() != "too many outstanding requests" {
			t.Fatalf("remote-read queue-full response: %d %q", w.Code, w.Body)
		}
		// Authentication and request validation keep their error order even
		// with a full queue and coalescing enabled.
		for _, tc := range []struct {
			tenant, path, message string
			code                  int
		}{
			{"unknown", "query?query=%28&time=1000", "tenant is not authorized", 401},
			{"beta", "query?query=%28&time=bad", "invalid parameter", 400},
			{"beta", "query?query=%28&time=1000", "parse error", 400},
			{"beta", "query_range?query=%28&start=1&end=3&step=bad", "valid duration", 400},
		} {
			w = schedulingRequest(t.Context(), mux, tc.tenant, "/prometheus/api/v1/"+tc.path, "", "")
			if w.Code != tc.code || !strings.Contains(w.Body.String(), tc.message) {
				t.Fatalf("%s: %d %s", tc.path, w.Code, w.Body)
			}
		}

		// The fake clock advances to the queued request's deadline.
		w = <-waiting
		const timeout = `{"status":"error","errorType":"timeout","error":"query timed out (query_timeout)"}`
		if w.Code != http.StatusServiceUnavailable || w.Body.String() != timeout {
			t.Fatalf("queued deadline response: %d %s", w.Code, w.Body)
		}
		if a.admission.active != 1 || a.admission.queued != 0 || a.admission.waiting.Len() != 0 {
			t.Fatal("deadline stranded a queue entry or an active slot")
		}
	})
}

func TestDiscoveryAdmissionUsesActualTenants(t *testing.T) {
	a, mux := schedulingAPI(t, QueryLimits{}, FrontendOptions{Admission: AdmissionOptions{MaxConcurrentQueriesPerTenant: 1}})
	release, err := a.admission.acquire(t.Context(), "beta")
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	w := httptest.NewRecorder()
	r := httptest.NewRequest(http.MethodGet, "/api/v1/series?match%5B%5D=demo_temperature_celsius", nil)
	r.Header.Set(TenantHeader, "alpha|beta")
	mux.ServeHTTP(w, r)
	if w.Code != http.StatusTooManyRequests || w.Body.String() != "too many outstanding requests" {
		t.Fatalf("federation bypassed beta's cap: %d %s", w.Code, w.Body)
	}
}
