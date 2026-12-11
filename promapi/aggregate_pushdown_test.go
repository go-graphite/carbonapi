package promapi

import (
	"bytes"
	"io"
	"math"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/go-graphite/carbonapi/promapi/internal/promwire"
	"github.com/go-graphite/carbonapi/zipper/types"
	"github.com/prometheus/prometheus/model/value"
	"google.golang.org/protobuf/encoding/protowire"
)

func selectDemandMux(t *testing.T, handler http.Handler, fetchedLimit int) *http.ServeMux {
	t.Helper()
	return selectDemandMuxWithLimits(t, handler, QueryLimits{MaxSamples: math.MaxInt, MaxFetchedSeries: fetchedLimit}, "strict", 0)
}

func selectDemandMuxWithLimits(t *testing.T, handler http.Handler, limits QueryLimits, engine string, caps selectCapabilities) *http.ServeMux {
	t.Helper()
	api := selectDemandAPIWithLimits(t, handler, limits, engine, caps)
	mux := http.NewServeMux()
	api.RegisterQueries(mux, "")
	return mux
}

func selectDemandAPIWithLimits(t *testing.T, handler http.Handler, limits QueryLimits, engine string, caps selectCapabilities) *API {
	t.Helper()
	server := httptest.NewServer(handler)
	t.Cleanup(server.Close)
	api, err := NewWithFrontendOptions([]string{server.URL}, []string{"demo"},
		[]types.BackendServer{demandTestBackend{server: server}}, 0, DiscoveryOptions{},
		limits, FrontendOptions{Engine: engine})
	if err != nil {
		t.Fatal(err)
	}
	api.backends[0].capabilities.Store(uint32(caps))
	return api
}

func TestStrictAggregateDemand(t *testing.T) {
	stale := math.Float64frombits(value.StaleNaN)
	input := []engineFixtureSeries{
		{"demo_sparse", []promwire.Label{{Name: "group", Value: "a"}, {Name: "id", Value: "1"}}, []promwire.Sample{
			{Timestamp: 10000, Value: 1}, {Timestamp: 11000, Value: stale}, {Timestamp: 12000, Value: 5},
		}},
		{"demo_sparse", []promwire.Label{{Name: "group", Value: "a"}, {Name: "id", Value: "2"}}, []promwire.Sample{
			{Timestamp: 10000, Value: 2}, {Timestamp: 11000, Value: stale},
		}},
	}
	for _, tc := range []struct {
		query, expression string
		op                promwire.AggregateOp
		first             float64
		last              float64
	}{
		{"sum", "sum by (group) (demo_sparse)", promwire.AggregateSum, 3, 5},
		{"count", "count by (group) (demo_sparse)", promwire.AggregateCount, 2, 1},
		{"nested count", "abs(count by (group) (demo_sparse))", promwire.AggregateCount, 2, 1},
	} {
		t.Run(tc.query, func(t *testing.T) {
			raw := engineFixtureBackend(t, input)
			query := engineRouteRequest{endpoint: "query_range", params: url.Values{
				"query": {tc.expression}, "start": {"10"}, "end": {"12"}, "step": {"1"},
			}}
			want := query.serve(selectDemandMux(t, raw, 10))
			if want.Code != http.StatusOK || strings.Contains(want.Body.String(), "[11,") ||
				!strings.Contains(want.Body.String(), `"metric":{"group":"a"}`) {
				t.Fatalf("unexpected local result %d %s", want.Code, want.Body)
			}
			for _, response := range []string{"decline", "malformed-counts", "acknowledge"} {
				t.Run(response, func(t *testing.T) {
					var offers, ordinary atomic.Int32
					handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
						mode := r.Header.Get(selectAggregateHeader)
						if mode == "" {
							ordinary.Add(1)
							raw.ServeHTTP(w, r)
							return
						}
						offers.Add(1)
						body, err := io.ReadAll(r.Body)
						if err != nil {
							t.Error(err)
							return
						}
						r.Body = io.NopCloser(bytes.NewReader(body))
						wantRequest := promwire.EncodeSelectRequest(promwire.SelectRequest{
							Tenant: "demo", Start: -289999, End: 12000,
							Matchers: []promwire.Matcher{{Name: "__name__", Value: "demo_sparse", Type: "="}},
							Aggregate: promwire.SelectAggregate{
								Op: tc.op, Grouping: []string{"group"}, Start: 10000, End: 12000,
								Step: 1000, Lookback: 300000, MQEOrder: true,
							},
						})
						if mode != "2" || !bytes.Equal(body, wantRequest) {
							t.Errorf("select offer mode=%q body=%x, want mode 2 body=%x", mode, body, wantRequest)
						}
						if response == "decline" {
							raw.ServeHTTP(w, r)
							return
						}
						counts := "2 5"
						if response == "malformed-counts" {
							counts = "2"
						}
						w.Header().Set(selectCapabilitiesHeader, "aggregate")
						w.Header().Set(selectAggregateHeader, "1")
						w.Header().Set(selectAggregateCountsHeader, counts)
						w.Header().Set("Content-Type", promwire.ContentType)
						label := fixtureBytes(fixtureBytes(nil, 1, []byte("group")), 2, []byte("a"))
						series := fixtureBytes(nil, 1, label)
						for i, v := range []float64{tc.first, stale, tc.last} {
							point := protowire.AppendFixed64([]byte{9}, math.Float64bits(v))
							point = protowire.AppendVarint(append(point, 16), uint64(10000+1000*i))
							series = fixtureBytes(series, 2, point)
						}
						_, _ = w.Write(fixtureBytes([]byte{8, 1}, 2, series))
					})
					mux := selectDemandMux(t, handler, 0)
					requests := 1
					if response == "acknowledge" {
						requests = 4
					}
					var active sync.WaitGroup
					for range requests {
						active.Go(func() {
							got := query.serve(mux)
							if got.Code != want.Code || got.Body.String() != want.Body.String() {
								t.Errorf("Select returned %d %s, local result %d %s", got.Code, got.Body, want.Code, want.Body)
							}
						})
					}
					active.Wait()
					ordinaryWant := int32(0)
					if response == "malformed-counts" {
						ordinaryWant = 1
					}
					if offers.Load() != int32(requests) || ordinary.Load() != ordinaryWant {
						t.Fatalf("unexpected request counts: %d enhanced, %d ordinary", offers.Load(), ordinary.Load())
					}
				})
			}
		})
	}
}
