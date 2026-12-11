package promapi

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"math"
	"net/http"
	"net/http/httptest"
	"net/url"
	"reflect"
	"strconv"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/go-graphite/carbonapi/promapi/internal/promwire"
	"github.com/prometheus/prometheus/model/histogram"
	"github.com/prometheus/prometheus/model/labels"
	"github.com/prometheus/prometheus/promql"
)

const cacheRangePath = "/api/v1/query_range?query=demo_requests_total&start=8&end=13&step=1"

type cacheTestStore struct {
	t              *testing.T
	version        string
	metric         string
	validateErr    error
	validateStatus int
	selectStatus   int
	block          bool
	selects        []cacheTestSelect
	validations    [][]cacheRead
}

type cacheTestSelect struct {
	mode, tenant string
	window       rangeSplit
	body         []byte
}

func (s *cacheTestStore) transport(r *http.Request) (*http.Response, error) {
	s.t.Helper()
	tenant := r.Header.Get(TenantHeader)
	if r.Method != http.MethodPost || tenant == "" {
		s.t.Errorf("bad backend request %s %s tenant %q", r.Method, r.URL.Path, tenant)
	}
	switch r.URL.Path {
	case cacheValidatePath:
		var reads []cacheRead
		if err := json.NewDecoder(r.Body).Decode(&reads); err != nil {
			s.t.Error(err)
			return nil, err
		}
		if r.Header.Get("Content-Type") != "application/json" || len(reads) == 0 || len(reads) > cacheReadLimit {
			s.t.Errorf("bad validation request: %s %v", r.Header, reads)
		}
		s.validations = append(s.validations, reads)
		if s.block {
			<-r.Context().Done()
			return nil, r.Context().Err()
		}
		if s.validateErr != nil {
			return nil, s.validateErr
		}
		status := s.validateStatus
		if status == 0 {
			status = http.StatusNoContent
			for _, read := range reads {
				if read.Version != s.version {
					status = http.StatusConflict
				}
			}
		}
		return &http.Response{StatusCode: status, Body: http.NoBody}, nil
	case selectPathWithPrefix:
		raw, err := io.ReadAll(r.Body)
		if err != nil {
			return nil, err
		}
		window, err := decodeFixtureWindow(raw)
		if err != nil {
			return nil, err
		}
		mode := r.Header.Get(cacheReadHeader)
		s.selects = append(s.selects, cacheTestSelect{mode: mode, tenant: tenant, window: window, body: raw})
		if s.selectStatus != 0 {
			return &http.Response{StatusCode: s.selectStatus, Body: http.NoBody}, nil
		}
		metric := s.metric
		if metric == "" {
			metric = "demo_requests_total"
		}
		resp := schedulingSelectResponse(fixtureRangeResponse(metric, window))
		if s.version != "" && mode != "" {
			resp.Header.Set(cacheVersionHeader, s.version)
		}
		return resp, nil
	default:
		s.t.Errorf("unexpected backend path %q", r.URL.Path)
		return nil, errors.New("unexpected backend path")
	}
}

const selectPathWithPrefix = "/prom/v1/" + selectPath

func testResultsCacheAPI(t *testing.T, split time.Duration, limits QueryLimits, options FrontendOptions, transports ...schedulingTransport) (*API, http.Handler) {
	t.Helper()
	a, err := NewWithFrontendOptions(nil, []string{"alpha", "beta"}, nil, split, DiscoveryOptions{}, limits, options)
	if err != nil {
		t.Fatal(err)
	}
	for i, transport := range transports {
		a.backends = append(a.backends, backend{url: "http://store.example.org", client: &http.Client{Transport: transport}, cacheIndex: i})
	}
	if a.resultsCache != nil {
		a.resultsCache.now = func() time.Time { return time.Unix(1500, 0) }
	}
	mux := http.NewServeMux()
	a.RegisterQueries(mux, "")
	return a, mux
}

func cacheTestOptions() FrontendOptions {
	return FrontendOptions{Engine: "strict", ResultsCache: ResultsCacheOptions{MaxSizeBytes: 1 << 20, MinPoints: 2}}
}

func requireSameRange(t *testing.T, got, want *httptest.ResponseRecorder) {
	t.Helper()
	if got.Code != want.Code || !bytes.Equal(got.Body.Bytes(), want.Body.Bytes()) {
		t.Fatalf("got %d %s, want %d %s", got.Code, got.Body, want.Code, want.Body)
	}
}

func TestResultsCacheWireOptIn(t *testing.T) {
	plain := &cacheTestStore{t: t, version: "epoch/0~0/0"}
	_, off := testResultsCacheAPI(t, 0, QueryLimits{MaxSamples: math.MaxInt}, FrontendOptions{Engine: "strict"}, plain.transport)
	baseline := schedulingRequest(t.Context(), off, "alpha", cacheRangePath, "", "")
	if baseline.Code != http.StatusOK || len(plain.selects) != 1 || plain.selects[0].mode != "" || len(plain.validations) != 0 {
		t.Fatalf("default query: %d %s, selects %v, validations %v", baseline.Code, baseline.Body, plain.selects, plain.validations)
	}
	legacy := &cacheTestStore{t: t}
	_, on := testResultsCacheAPI(t, 0, QueryLimits{MaxSamples: math.MaxInt}, cacheTestOptions(), legacy.transport)
	for range 2 {
		requireSameRange(t, schedulingRequest(t.Context(), on, "alpha", cacheRangePath, "", ""), baseline)
	}
	if len(legacy.selects) != 2 || len(legacy.validations) != 0 {
		t.Fatalf("backend without versions: %d Selects, %d validates", len(legacy.selects), len(legacy.validations))
	}
	for _, sel := range legacy.selects {
		if sel.mode != "1" || !bytes.Equal(sel.body, plain.selects[0].body) || sel.window != plain.selects[0].window {
			t.Fatalf("changed Select body, window or read mode: %+v", sel)
		}
	}
}

func TestResultsCacheValidation(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		store := &cacheTestStore{t: t, version: "first/0/layout~0/0"}
		_, h := testResultsCacheAPI(t, 0, QueryLimits{MaxFetchedSeries: 8}, cacheTestOptions(), store.transport)
		request := func() *httptest.ResponseRecorder {
			return schedulingRequest(t.Context(), h, "alpha", cacheRangePath, "", "")
		}
		want := request()
		requireSameRange(t, request(), want)
		if len(store.selects) != 1 || len(store.validations) != 1 || store.selects[0].mode != "2" {
			t.Fatalf("first hit: %d reads, %d validations, mode %q", len(store.selects), len(store.validations), store.selects[0].mode)
		}
		reads := store.validations[0]
		bounds := store.selects[0].window
		if len(reads) != 1 || reads[0].Start != bounds.start || reads[0].End != bounds.end ||
			reads[0].Version != store.version || !reflect.DeepEqual(reads[0].Matchers, []promwire.Matcher{{Type: "=", Name: "__name__", Value: "demo_requests_total"}}) {
			t.Fatalf("validation did not describe the Select: %+v, want bounds %+v", reads, bounds)
		}
		for _, change := range []struct {
			name   string
			update func()
		}{
			{"epoch conflict", func() { store.version = "second/0/layout~0/0" }},
			{"backend limit conflict", func() { store.version = "second/0/layout~4/0" }},
			{"unexpected 200", func() { store.validateStatus = http.StatusOK }},
			{"unsupported validator", func() { store.validateStatus = http.StatusNotFound }},
			{"transport failure", func() { store.validateStatus = 0; store.validateErr = errors.New("connection failed") }},
			{"validation deadline", func() { store.validateErr = nil; store.block = true }},
		} {
			change.update()
			selects, validations := len(store.selects), len(store.validations)
			start := time.Now()
			requireSameRange(t, request(), want)
			if len(store.selects) != selects+1 || len(store.validations) != validations+1 {
				t.Fatalf("%s did not re-evaluate: %d Selects, %d validates", change.name, len(store.selects)-selects, len(store.validations)-validations)
			}
			if store.block && time.Since(start) != cacheCheckTimeout {
				t.Fatalf("validation deadline was %s", time.Since(start))
			}
		}
	})
}

func TestResultsCacheRequiresAllVersions(t *testing.T) {
	first := &cacheTestStore{t: t, version: "first/0~0/0"}
	second := &cacheTestStore{t: t}
	_, h := testResultsCacheAPI(t, 0, QueryLimits{MaxSamples: math.MaxInt}, cacheTestOptions(), first.transport, second.transport)
	request := func() *httptest.ResponseRecorder {
		return schedulingRequest(t.Context(), h, "alpha", cacheRangePath, "", "")
	}
	want := request()
	requireSameRange(t, request(), want)
	if len(first.selects) != 2 || len(second.selects) != 2 || len(first.validations)+len(second.validations) != 0 {
		t.Fatal("cached an extent with only one versioned backend")
	}
	second.version = "other/0~0/0"
	requireSameRange(t, request(), want)
	requireSameRange(t, request(), want)
	if len(first.selects) != 3 || len(second.selects) != 3 || len(first.validations) != 1 || len(second.validations) != 1 {
		t.Fatal("validated hit did not check both backends")
	}
}

func TestResultsCacheKeysAndBypass(t *testing.T) {
	store := &cacheTestStore{t: t, version: "epoch/0/layout~0/0"}
	a, h := testResultsCacheAPI(t, 0, QueryLimits{}, cacheTestOptions(), store.transport)
	request := func(tenant, path, control string) *httptest.ResponseRecorder {
		r := httptest.NewRequest(http.MethodGet, path, nil)
		r.Header.Set(TenantHeader, tenant)
		r.Header.Set("Cache-Control", control)
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		return w
	}
	baseline := request("alpha", cacheRangePath, "")
	requireSameRange(t, request("alpha", cacheRangePath, ""), baseline)
	for _, change := range []struct {
		tenant, path string
	}{
		{"beta", cacheRangePath},
		{"alpha", cacheRangePath + "&lookback_delta=3s"},
		{"alpha", strings.Replace(cacheRangePath, "step=1", "step=2", 1)},
		{"alpha", strings.Replace(cacheRangePath, "start=8", "start=8.5", 1)},
		{"alpha", strings.Replace(cacheRangePath, "end=13", "end=13.5", 1)},
		{"alpha", strings.Replace(cacheRangePath, "query=demo_requests_total", "query=abs(demo_requests_total)", 1)},
	} {
		selects, validations := len(store.selects), len(store.validations)
		if w := request(change.tenant, change.path, ""); w.Code != http.StatusOK {
			t.Fatalf("%s: %d %s", change.path, w.Code, w.Body)
		}
		if len(store.selects) != selects+1 || len(store.validations) != validations {
			t.Fatalf("different scope reused a cache entry: %+v", change)
		}
	}
	a.limits.MaxFetchedSeries = 1
	validations := len(store.validations)
	for range 2 {
		if w := request("alpha", cacheRangePath, ""); w.Code != http.StatusUnprocessableEntity {
			t.Fatalf("fetch limit response: %d %s", w.Code, w.Body)
		}
	}
	if len(store.validations) != validations {
		t.Fatal("changed limit reused an entry")
	}
	a.limits.MaxFetchedSeries = 0
	store.selectStatus = http.StatusBadGateway
	for range 2 {
		w := request("alpha", cacheRangePath+"&lookback_delta=2s", "")
		if w.Code == http.StatusOK {
			t.Fatalf("error became a success: %s", w.Body)
		}
	}
	store.selectStatus = 0
	if w := request("alpha", cacheRangePath+"&lookback_delta=2s", ""); w.Code != http.StatusOK {
		t.Fatalf("cached a backend failure: %d %s", w.Code, w.Body)
	}
	requireSameRange(t, request("alpha", cacheRangePath, " public, No-Store "), baseline)
	if store.selects[len(store.selects)-1].mode != "" || len(store.validations) != validations {
		t.Fatal("no-store did not bypass the cache")
	}
	now := time.Unix(614, 0) // The 10-minute cutoff is 14 seconds.
	a.resultsCache.now = func() time.Time { return now }
	for _, path := range []string{
		strings.Replace(cacheRangePath, "end=13", "end=15", 1),
		strings.Replace(cacheRangePath, "query=demo_requests_total", "query="+url.QueryEscape("demo_requests_total offset -10s"), 1),
	} {
		for range 2 {
			w := request("alpha", path, "")
			if w.Code != http.StatusOK || store.selects[len(store.selects)-1].mode != "" {
				t.Fatalf("a fresh extent or read asked for a version: %d %s", w.Code, w.Body)
			}
		}
	}
	if len(store.validations) != validations {
		t.Fatal("a fresh extent was cached")
	}
}

func TestResultsCacheSkipsAnnotations(t *testing.T) {
	store := &cacheTestStore{t: t, version: "epoch/0~0/0", metric: "demo_temperature"}
	a, h := testResultsCacheAPI(t, 0, QueryLimits{MaxSamples: math.MaxInt}, cacheTestOptions(), store.transport)
	path := strings.Replace(cacheRangePath, "demo_requests_total", url.QueryEscape("rate(demo_temperature[2s])"), 1)
	get := func() *httptest.ResponseRecorder {
		return schedulingRequest(t.Context(), h, "alpha", path, "", "")
	}
	want := get()
	if want.Code != http.StatusOK || !strings.Contains(want.Body.String(), "might not be a counter") {
		t.Fatalf("expected a non-counter annotation: %d %s", want.Code, want.Body)
	}
	requireSameRange(t, get(), want)
	if len(store.selects) != 2 || len(store.validations) != 0 || len(a.resultsCache.entries) != 0 {
		t.Fatal("an annotated response entered the cache")
	}
}

func TestResultsCacheSplitAndWholeBytes(t *testing.T) {
	store := &cacheTestStore{t: t, version: "epoch/0~0/0"}
	_, whole := testResultsCacheAPI(t, 0, QueryLimits{}, FrontendOptions{Engine: "strict"}, store.transport)
	_, split := testResultsCacheAPI(t, 4*time.Second, QueryLimits{}, cacheTestOptions(), store.transport)
	path := "/prometheus" + cacheRangePath
	want := schedulingRequest(t.Context(), whole, "alpha", path, "", "gzip, identity;q=0")
	if want.Code != http.StatusOK {
		t.Fatalf("whole response: %d %s", want.Code, want.Body)
	}
	for range 2 {
		got := schedulingRequest(t.Context(), split, "alpha", path, "", "gzip, identity;q=0")
		requireSameRange(t, got, want)
	}
	if len(store.selects) != 3 || len(store.validations) != 2 {
		t.Fatalf("whole plus two split misses and two hits: %d Selects and %d validates", len(store.selects), len(store.validations))
	}
	// The longer request shares one exact partition, then evaluates its tail.
	extended := strings.Replace(path, "end=13", "end=14", 1)
	want = schedulingRequest(t.Context(), whole, "alpha", extended, mimirQueryProtobuf, "")
	got := schedulingRequest(t.Context(), split, "alpha", extended, mimirQueryProtobuf, "")
	requireSameRange(t, got, want)
	if len(store.selects) != 5 || len(store.validations) != 3 {
		t.Fatalf("extended query did not reuse just its common extent")
	}
}

func TestResultsCacheHitDebitsSplitBudget(t *testing.T) {
	store := &cacheTestStore{t: t, version: "epoch/0/layout~0/0"}
	// The first split consumes most of this budget in raw samples. The
	// next split must force the same fallback to a whole evaluation on a hit.
	_, h := testResultsCacheAPI(t, 4*time.Second, QueryLimits{MaxSamples: 100}, cacheTestOptions(), store.transport)
	get := func() *httptest.ResponseRecorder {
		return schedulingRequest(t.Context(), h, "alpha", cacheRangePath, "", "")
	}
	want := get()
	if want.Code != http.StatusOK || len(store.selects) != 3 || len(store.validations) != 0 {
		t.Fatalf("first query: %d %s, %d Selects and %d validations", want.Code, want.Body, len(store.selects), len(store.validations))
	}
	requireSameRange(t, get(), want)
	if len(store.selects) != 4 || len(store.validations) != 2 {
		t.Fatalf("cache hit changed the budget fallback: %d Selects and %d validations", len(store.selects), len(store.validations))
	}
	for _, sel := range store.selects {
		if sel.mode != "2" {
			t.Fatalf("sample ceiling requested read mode %q", sel.mode)
		}
	}
}

func TestResultsCacheCancellationAndCoalescedSplits(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		store := &cacheTestStore{t: t, version: "epoch/0~0/0"}
		options := cacheTestOptions()
		options.Coalesce = CoalesceOptions{MaxInflight: 2, MaxResponseBytes: 1 << 16}
		started, ready := make(chan struct{}, 4), make(chan struct{})
		paused := true
		a, h := testResultsCacheAPI(t, 4*time.Second, QueryLimits{}, options, func(r *http.Request) (*http.Response, error) {
			if paused && r.URL.Path == selectPathWithPrefix {
				started <- struct{}{}
				select {
				case <-r.Context().Done():
					return nil, r.Context().Err()
				case <-ready:
				}
			}
			return store.transport(r)
		})
		request := func(ctx context.Context) *httptest.ResponseRecorder {
			return schedulingRequest(ctx, h, "alpha", cacheRangePath, "", "")
		}
		ctx, cancel := context.WithCancel(t.Context())
		canceled := make(chan *httptest.ResponseRecorder, 1)
		go func() { canceled <- request(ctx) }()
		<-started
		cancel()
		if w := <-canceled; w.Code != 499 {
			t.Fatalf("cancel returned %d %s", w.Code, w.Body)
		}
		synctest.Wait()
		if len(a.resultsCache.entries) != 0 || a.coalescer.running != 0 {
			t.Fatal("canceled evaluation published a result or held its flight")
		}

		ctx, cancel = context.WithCancel(t.Context())
		defer cancel()
		leader, follower := make(chan *httptest.ResponseRecorder, 1), make(chan *httptest.ResponseRecorder, 1)
		go func() { leader <- request(ctx) }()
		<-started
		go func() { follower <- request(t.Context()) }()
		synctest.Wait()
		cancel()
		if w := <-leader; w.Code != 499 {
			t.Fatalf("leader cancellation returned %d %s", w.Code, w.Body)
		}
		close(ready)
		want := <-follower
		if want.Code != http.StatusOK || len(store.selects) != 2 {
			t.Fatalf("follower lost its split evaluation: %d %s, %d Selects", want.Code, want.Body, len(store.selects))
		}
		synctest.Wait()
		paused = false
		requireSameRange(t, request(t.Context()), want)
		if len(store.selects) != 2 || len(store.validations) != 2 {
			t.Fatal("shared evaluation did not publish both validated splits")
		}
	})
}

func TestResultsCacheOwnsAndBoundsEntries(t *testing.T) {
	c := newResultsCache(ResultsCacheOptions{MaxSizeBytes: 8192, TTL: time.Minute})
	now := time.Unix(100, 0)
	c.now = func() time.Time { return now }
	h := &histogram.FloatHistogram{Count: 2, PositiveBuckets: []float64{2}}
	in := promql.Matrix{{Metric: labels.FromStrings("region", "west"), Floats: []promql.FPoint{{T: 1, F: 2}},
		Histograms: []promql.HPoint{{T: 2, H: h}}}}
	deps := []cacheDependency{{body: []byte("[]")}}
	key := rangeCacheKey{expression: "demo_temperature"}
	c.store(t.Context(), key, in, deps, 0)
	in[0].Floats[0].F = 9
	h.PositiveBuckets[0] = 9
	entry := c.lookup(key)
	if entry == nil {
		t.Fatal("entry unexpectedly absent")
	}
	got := copyCachedMatrix(entry.matrix)
	got[0].Floats[0].F = 8
	got[0].Histograms[0].H.PositiveBuckets[0] = 8
	if entry.matrix[0].Floats[0].F != 2 || entry.matrix[0].Histograms[0].H.PositiveBuckets[0] != 2 {
		t.Fatal("query or cache-hit memory aliased the entry")
	}
	for i := range 100 {
		c.store(t.Context(), rangeCacheKey{expression: strconv.Itoa(i)}, in, deps, 0)
	}
	if c.bytes > c.opts.MaxSizeBytes || len(c.entries) == 0 || c.lookup(key) != nil {
		t.Fatalf("LRU did not enforce the budget: %d bytes in %d entries", c.bytes, len(c.entries))
	}
	c.store(t.Context(), key, in, []cacheDependency{{body: make([]byte, 4096)}}, 0)
	if c.lookup(key) != nil {
		t.Fatal("large dependency exceeded the entry budget")
	}
	now = now.Add(2 * time.Minute)
	if c.lookup(rangeCacheKey{expression: "99"}) != nil || c.bytes != 0 || len(c.entries) != 0 {
		t.Fatal("idle entries did not expire")
	}
}
