package promapi

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"reflect"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/go-graphite/carbonapi/promapi/internal/promwire"
)

type schedulingTransport func(*http.Request) (*http.Response, error)

func (f schedulingTransport) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func schedulingAPI(t *testing.T, limits QueryLimits, options FrontendOptions) (*API, *http.ServeMux) {
	t.Helper()
	a, err := NewWithFrontendOptions(nil, []string{"alpha", "beta"}, nil, 2*time.Second,
		DiscoveryOptions{TenantFederationMaxTenants: 2}, limits, options)
	if err != nil {
		t.Fatal(err)
	}
	mux := http.NewServeMux()
	a.RegisterQueries(mux, "")
	a.RegisterDiscovery(mux, "")
	return a, mux
}

func schedulingRequest(ctx context.Context, h http.Handler, tenant, path, accept, encoding string) *httptest.ResponseRecorder {
	r := httptest.NewRequest(http.MethodGet, path, nil).WithContext(ctx)
	r.Header.Set(TenantHeader, tenant)
	r.Header.Set("Accept", accept)
	r.Header.Set("Accept-Encoding", encoding)
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	return w
}

func schedulingSelectResponse(raw []byte) *http.Response {
	return &http.Response{
		StatusCode: http.StatusOK,
		Header:     http.Header{"Content-Type": []string{promwire.ContentType}},
		Body:       io.NopCloser(bytes.NewReader(raw)),
	}
}

func TestQueryCoalescingKeepsFollowers(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		a, mux := schedulingAPI(t, QueryLimits{}, FrontendOptions{
			Admission: AdmissionOptions{MaxConcurrentQueries: 1},
			Coalesce:  CoalesceOptions{MaxInflight: 4, MaxResponseBytes: 4096},
		})
		payload := mustHex(t, scalarResponseHex)
		gate := make(chan struct{})
		defer close(gate)
		starts := make(chan struct{}, 2)
		a.backends = []backend{{url: "http://store.example.org", client: &http.Client{Transport: schedulingTransport(func(r *http.Request) (*http.Response, error) {
			starts <- struct{}{}
			select {
			case <-gate:
				return schedulingSelectResponse(payload), nil
			case <-r.Context().Done():
				return nil, r.Context().Err()
			}
		})}}}

		leaderCtx, cancel := context.WithCancel(t.Context())
		defer cancel()
		const path = "/api/v1/query?query=demo_temperature_celsius&time=1000.12"
		leader := make(chan *httptest.ResponseRecorder, 1)
		follower := make(chan *httptest.ResponseRecorder, 1)
		go func() { leader <- schedulingRequest(leaderCtx, mux, "alpha", path, "", "") }()
		<-starts
		go func() { follower <- schedulingRequest(t.Context(), mux, "alpha", path, "", "") }()
		synctest.Wait()
		cancel()
		if w := <-leader; w.Code != 499 || !strings.Contains(w.Body.String(), "context canceled") {
			t.Fatalf("leader response: %d %s", w.Code, w.Body)
		}
		synctest.Wait()
		if len(starts) != 0 || len(follower) != 0 {
			t.Fatal("leader cancellation interrupted the shared evaluation")
		}
		// Exactly one evaluation is waiting on this channel.
		gate <- struct{}{}
		if w := <-follower; w.Code != 200 || !strings.Contains(w.Body.String(), "demo_temperature_celsius") {
			t.Fatalf("follower response: %d %s", w.Code, w.Body)
		}
	})
}

func TestQueryCoalescingSeparatesTenants(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		a, mux := schedulingAPI(t, QueryLimits{}, FrontendOptions{
			Admission: AdmissionOptions{MaxConcurrentQueries: 2, MaxConcurrentQueriesPerTenant: 1},
			Coalesce:  CoalesceOptions{MaxInflight: 2, MaxResponseBytes: 4096},
		})
		payload := mustHex(t, scalarResponseHex)
		gate := make(chan struct{}, 2)
		defer close(gate)
		started := make(chan string, 2)
		a.backends = []backend{{url: "http://store.example.org", client: &http.Client{Transport: schedulingTransport(func(r *http.Request) (*http.Response, error) {
			tenant := r.Header.Get(TenantHeader)
			started <- tenant
			<-gate
			if tenant == "alpha" {
				return schedulingSelectResponse(payload), nil
			}
			return schedulingSelectResponse([]byte{0x08, 0x01}), nil
		})}}}
		const path = "/api/v1/query?query=demo_temperature_celsius&time=1000.12"
		responses := make(map[string]chan *httptest.ResponseRecorder)
		for _, tenant := range []string{"alpha", "beta"} {
			response := make(chan *httptest.ResponseRecorder, 1)
			responses[tenant] = response
			go func() { response <- schedulingRequest(t.Context(), mux, tenant, path, "", "") }()
		}
		synctest.Wait()
		if len(started) != 2 {
			t.Fatal("tenants did not receive independent backend evaluations")
		}
		first, second := <-started, <-started
		if first == second {
			t.Fatalf("both requests reached the same tenant %q", first)
		}
		gate <- struct{}{}
		gate <- struct{}{}
		for tenant, responses := range responses {
			w := <-responses
			if w.Code != 200 || strings.Contains(w.Body.String(), "demo_temperature_celsius") != (tenant == "alpha") {
				t.Fatalf("%s response: %d %s", tenant, w.Code, w.Body)
			}
		}
	})
}

func TestQueryCoalesceFingerprint(t *testing.T) {
	type input struct {
		params string
		tenant string
		accept string
		front  bool
		ranged bool
	}
	base := input{params: "time=1&query=1&x=a%3Ab&x=c", tenant: "alpha"}
	key := func(in input) coalesceKey {
		r := httptest.NewRequest(http.MethodGet, "/api/v1/query?"+in.params, nil)
		r.Header.Set("Accept", in.accept)
		if err := r.ParseForm(); err != nil {
			t.Fatal(err)
		}
		k, ok := queryCoalesceKey(r, in.tenant, in.front, in.ranged)
		if !ok {
			t.Fatal("unexpected bypass")
		}
		return k
	}
	want := key(base)
	equivalent := base
	equivalent.params = "x=a:b&x=c&query=1&time=1"
	if got := key(equivalent); got != want {
		t.Fatalf("equivalent form encoding did not share the fingerprint: %+v", got)
	}
	for name, modify := range map[string]func(*input){
		"delimiter collision":  func(i *input) { i.params = "time=1&query=1&x=a&x=b%3Ac" },
		"repeated value order": func(i *input) { i.params = "time=1&query=1&x=c&x=a%3Ab" },
		"unknown parameter":    func(i *input) { i.params += "&unknown=1" },
		"parameter spelling":   func(i *input) { i.params = strings.Replace(i.params, "time=1", "time=01", 1) },
		"accept negotiation":   func(i *input) { i.accept = mimirQueryProtobuf },
		"frontend route":       func(i *input) { i.front = true },
		"range route":          func(i *input) { i.ranged = true },
		"tenant":               func(i *input) { i.tenant = "beta" },
	} {
		t.Run(name, func(t *testing.T) {
			variant := base
			modify(&variant)
			if key(variant) == want {
				t.Fatal("distinct requests had the same fingerprint")
			}
		})
	}
	for _, params := range []string{"query=1", "query=1&time=1"} {
		r := httptest.NewRequest(http.MethodGet, "/api/v1/query?"+params, nil)
		if err := r.ParseForm(); err != nil {
			t.Fatal(err)
		}
		if r.Form.Get("time") != "" {
			r.Header.Set("Cache-Control", "max-age=0, No-Store")
		}
		if _, ok := queryCoalesceKey(r, "alpha", false, false); ok {
			t.Fatalf("shared a request with implicit time or no-store: %v", r)
		}
	}
}

func TestQueryCoalescingResponseBudget(t *testing.T) {
	a, mux := schedulingAPI(t, QueryLimits{}, FrontendOptions{Coalesce: CoalesceOptions{MaxInflight: 1, MaxResponseBytes: 4}})
	w := schedulingRequest(t.Context(), mux, "alpha", "/api/v1/query?query=1&time=1", "", "")
	const body = `{"status":"success","data":{"resultType":"scalar","result":[1,"1"]}}`
	if w.Code != http.StatusOK || w.Body.String() != body || a.coalescer.running != 0 {
		t.Fatalf("budget fallback: %d %s, %d flights", w.Code, w.Body, a.coalescer.running)
	}
}

func TestQuerySchedulingDifferential(t *testing.T) {
	payload := mustHex(t, scalarResponseHex)
	for _, tc := range []struct {
		name, path, params, accept, encoding string
		wantSelect                           bool
		code                                 int
	}{
		{"vector", "/api/v1/query", "query=demo_temperature_celsius&time=1000.12", "", "", true, 200},
		{"gzip", "/prometheus/api/v1/query", "query=demo_temperature_celsius&time=1000.12", "", "gzip, identity;q=0", true, 200},
		{"protobuf", "/prometheus/api/v1/query", "query=demo_temperature_celsius&time=1000.12", mimirQueryProtobuf, "", true, 200},
		{"unsupported accept", "/api/v1/query", "query=demo_temperature_celsius&time=1000.12", "text/plain", "", true, 406},
		{"range splits", "/prometheus/api/v1/query_range", "query=demo_requests_total&start=8&end=13&step=1", "", "", true, 200},
		{"direct limit", "/api/v1/query", "query=demo_temperature_celsius&time=1000.12&limit=1", "", "", true, 200},
		{"parse error", "/prometheus/api/v1/query", "query=sum%28&time=1000.12", "", "", false, 400},
		{"error precedence", "/api/v1/query", "query=sum%28&time=bad&timeout=bad&limit=-1", "", "", false, 400},
		{"wrong range type", "/api/v1/query_range", "query=demo_temperature_celsius%5B1m%5D&start=999&end=1003&step=1", "", "", false, 400},
		{"scalar", "/api/v1/query", "query=scalar%28vector%282%29%29&time=1000.12", "", "", false, 200},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				selectResponse := func(r *http.Request) (*http.Response, error) {
					if tc.name != "range splits" {
						return schedulingSelectResponse(payload), nil
					}
					body, err := io.ReadAll(r.Body)
					if err != nil {
						return nil, err
					}
					window, err := decodeFixtureWindow(body)
					if err != nil {
						return nil, err
					}
					return schedulingSelectResponse(fixtureRangeResponse("demo_requests_total", window)), nil
				}
				plain, mux := schedulingAPI(t, QueryLimits{}, FrontendOptions{})
				calls := 0
				plain.backends = []backend{{url: "http://store.example.org", client: &http.Client{Transport: schedulingTransport(func(r *http.Request) (*http.Response, error) {
					calls++
					return selectResponse(r)
				})}}}
				want := schedulingRequest(t.Context(), mux, "alpha", tc.path+"?"+tc.params, tc.accept, tc.encoding)
				if want.Code != tc.code {
					t.Fatalf("baseline fixture got %d %q, want %d", want.Code, want.Body, tc.code)
				}
				if tc.name == "range splits" && (calls != 3 || !bytes.Contains(want.Body.Bytes(), []byte(`"metric":{"__name__":"demo_requests_total"`))) {
					t.Fatalf("range split fixture issued %d select requests and returned %s", calls, want.Body)
				}
				if (calls > 0) != tc.wantSelect {
					t.Fatalf("fixture issued %d selects, expected backend work: %t", calls, tc.wantSelect)
				}

				enabled, mux := schedulingAPI(t, QueryLimits{}, FrontendOptions{
					Admission:  AdmissionOptions{MaxConcurrentQueries: 1},
					Coalesce:   CoalesceOptions{MaxInflight: 2, MaxResponseBytes: 16 << 10},
					ParseCache: ParseCacheOptions{MaxEntries: 8, MaxBytes: 1 << 20},
				})
				gate := make(chan struct{})
				var enabledCalls int
				enabled.backends = []backend{{url: "http://store.example.org", client: &http.Client{Transport: schedulingTransport(func(r *http.Request) (*http.Response, error) {
					<-gate
					enabledCalls++ // Only an admitted evaluation can reach the store.
					return selectResponse(r)
				})}}}
				got := make(chan *httptest.ResponseRecorder, 2)
				go func() {
					got <- schedulingRequest(t.Context(), mux, "alpha", tc.path+"?"+tc.params, tc.accept, tc.encoding)
				}()
				go func() {
					// The POST keeps the same form values, including their order.
					params, err := url.ParseQuery(tc.params)
					if err != nil {
						t.Error(err)
					}
					r := httptest.NewRequest(http.MethodPost, tc.path, strings.NewReader(params.Encode())).WithContext(t.Context())
					r.Header.Set(TenantHeader, "alpha")
					r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
					r.Header.Set("Accept", tc.accept)
					r.Header.Set("Accept-Encoding", tc.encoding)
					w := httptest.NewRecorder()
					mux.ServeHTTP(w, r)
					got <- w
				}()
				synctest.Wait()
				close(gate)
				for range 2 {
					w := <-got
					if w.Code != want.Code || !bytes.Equal(w.Body.Bytes(), want.Body.Bytes()) || !reflect.DeepEqual(w.Header(), want.Header()) {
						t.Fatalf("scheduling changed response:\n got %d %v %q\nwant %d %v %q",
							w.Code, w.Header(), w.Body, want.Code, want.Header(), want.Body)
					}
				}
				if enabledCalls != calls {
					t.Fatalf("shared evaluation issued %d selects, one baseline request issued %d", enabledCalls, calls)
				}
			})
		})
	}
}

func TestQueryCoalescingRetainsAbandonedSlot(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c := newQueryCoalescer(CoalesceOptions{MaxInflight: 1, MaxResponseBytes: 32})
		gate := make(chan struct{})
		defer close(gate)
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		first := httptest.NewRequest(http.MethodGet, "/?time=1", nil).WithContext(ctx)
		done := make(chan error, 1)
		key := coalesceKey{tenant: "alpha", form: "first"}
		go func() {
			done <- c.serve(httptest.NewRecorder(), first, key, func(w http.ResponseWriter, r *http.Request) {
				<-r.Context().Done()
				// Simulate an evaluator finishing cleanup before it returns.
				<-gate
			})
		}()
		synctest.Wait()
		cancel()
		if err := <-done; err != context.Canceled {
			t.Fatalf("abandoned caller got %v", err)
		}
		synctest.Wait()
		if len(c.flights) != 0 || c.running != 1 {
			t.Fatal("abandoned evaluation retained its key or released its slot early")
		}
		fallback := httptest.NewRecorder()
		retry := first.WithContext(t.Context())
		if err := c.serve(fallback, retry, key, func(w http.ResponseWriter, r *http.Request) {
			if w != fallback {
				t.Error("new request joined abandoned work or started another flight")
			}
			_, _ = io.WriteString(w, "retry")
		}); err != nil || fallback.Body.String() != "retry" {
			t.Fatalf("retry returned %v %q", err, fallback.Body)
		}
		gate <- struct{}{}
		synctest.Wait()
		if c.running != 0 {
			t.Fatal("completed evaluation leaked its slot")
		}
	})
}
