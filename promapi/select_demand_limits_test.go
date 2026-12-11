package promapi

import (
	"bytes"
	"io"
	"math"
	"net/http"
	"net/http/httptest"
	"net/url"
	"reflect"
	"runtime"
	"strconv"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-graphite/carbonapi/promapi/internal/promwire"
	"github.com/prometheus/prometheus/promql"
	"github.com/prometheus/prometheus/promql/parser"
	"google.golang.org/protobuf/encoding/protowire"
)

func TestBoundedSelectDemand(t *testing.T) {
	points := []promwire.Sample{{Timestamp: 10000, Value: 1}, {Timestamp: 11000, Value: 2}, {Timestamp: 12000, Value: 3}}
	data := []engineFixtureSeries{
		{"demo_limit", []promwire.Label{{Name: "group", Value: "a"}, {Name: "id", Value: "1"}}, points},
		{"demo_limit", []promwire.Label{{Name: "group", Value: "a"}, {Name: "id", Value: "2"}}, points},
	}
	raw := engineFixtureBackend(t, data)
	grid := []promwire.Sample{{Timestamp: 10000, Value: 2}, {Timestamp: 11000, Value: 2}, {Timestamp: 12000, Value: 2}}
	packed := append(fixtureBytes([]byte{8, 5}, 2, testRangeRow(t, "a", grid, 2, false)), 32, 1)
	for _, query := range []struct {
		name, expression, mode string
	}{
		{"aggregate", "count by (group) (demo_limit)", "2"},
		{"range", "count by (group) (last_over_time(demo_limit[1s]))", selectRangeMode},
	} {
		for _, engine := range []string{"strict", "parallel"} {
			t.Run(query.name+"/"+engine, func(t *testing.T) {
				request := engineRouteRequest{endpoint: "query_range", params: url.Values{
					"query": {query.expression}, "start": {"10"}, "end": {"12"}, "step": {"1"},
				}}
				for _, limit := range []struct {
					name                  string
					series, samples       int
					offers, ordinaryReads int32
				}{
					{"series below", 1, 128, 1, 1},
					{"series equal", 2, 128, 1, 0},
					{"series above", 3, 128, 1, 0},
					{"samples below fetch", 3, 5, 0, 1},
					{"samples equal fetch", 3, 6, 0, 1},
					{"samples above fetch", 3, 7, 0, 1},
					{"original peak unproven", 3, 30, 1, 1},
					{"samples proven", 3, 128, 1, 0},
				} {
					t.Run(limit.name, func(t *testing.T) {
						var offers, ordinary atomic.Int32
						handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
							w.Header().Set(selectCapabilitiesHeader, "range-groups")
							if r.Header.Get(selectAggregateHeader) == "" {
								ordinary.Add(1)
								raw.ServeHTTP(w, r)
								return
							}
							offers.Add(1)
							if mode := r.Header.Get(selectAggregateHeader); mode != query.mode {
								t.Errorf("offer mode %q, want %q", mode, query.mode)
							}
							w.Header().Set("Content-Type", promwire.ContentType)
							w.Header().Set(selectAggregateCountsHeader, "2 6")
							if query.mode == selectRangeMode {
								w.Header().Set(selectAggregateHeader, selectRangeMode)
								_, _ = w.Write(packed)
								return
							}
							w.Header().Set(selectAggregateHeader, "1")
							_, _ = w.Write(encodeAggregateDemandFixture(grid))
						})
						limits := QueryLimits{MaxFetchedSeries: limit.series, MaxSamples: limit.samples}
						want := request.serve(selectDemandMuxWithLimits(t, raw, limits, engine, 0))
						api := selectDemandAPIWithLimits(t, handler, limits, engine, selectRangeGroups)
						sharded := engine == "parallel" && query.name == "aggregate" && limit.name == "samples proven" && runtime.GOMAXPROCS(0) > 1
						if sharded {
							api.engine = promql.NewEngine(promql.EngineOpts{
								Parser: api.parser, MaxSamples: limit.samples, Timeout: api.limits.Timeout,
								LookbackDelta: defaultLookback, RangeParallelism: 4,
								RangeParallelMinSteps: 2, RangeParallelMinSamples: 1,
							})
						}
						mux := http.NewServeMux()
						api.RegisterQueries(mux, "")
						compareDemandHTTP(t, request.serve(mux), want)
						if offers.Load() != limit.offers || ordinary.Load() != limit.ordinaryReads {
							t.Fatalf("got %d offers and %d ordinary reads", offers.Load(), ordinary.Load())
						}
						if sharded {
							store := queryable{tenant: "demo", backends: api.backends, limits: api.limits}
							q, err := api.engine.NewRangeQuery(t.Context(), store, nil, query.expression,
								time.Unix(10, 0), time.Unix(12, 0), time.Second)
							if err != nil {
								t.Fatal(err)
							}
							defer q.Close()
							if result := q.Exec(t.Context()); result.Err != nil {
								t.Fatal(result.Err)
							}
							if shards := q.(interface{ RangeShards() int }).RangeShards(); shards <= 1 {
								t.Fatalf("pushed aggregate used only %d shards", shards)
							}
						}
					})
				}
			})
		}
	}
}

func encodeAggregateDemandFixture(points []promwire.Sample) []byte {
	label := fixtureBytes(fixtureBytes(nil, 1, []byte("group")), 2, []byte("a"))
	row := fixtureBytes(nil, 1, label)
	for _, sample := range points {
		point := protowire.AppendFixed64([]byte{9}, math.Float64bits(sample.Value))
		point = protowire.AppendVarint(append(point, 16), uint64(sample.Timestamp))
		row = fixtureBytes(row, 2, point)
	}
	return fixtureBytes([]byte{8, 1}, 2, row)
}

func compareDemandHTTP(t *testing.T, got, want *httptest.ResponseRecorder) {
	t.Helper()
	if got.Code != want.Code || !bytes.Equal(got.Body.Bytes(), want.Body.Bytes()) || !reflect.DeepEqual(got.Header(), want.Header()) {
		t.Fatalf("got %d %v %s, want %d %v %s", got.Code, got.Header(), got.Body, want.Code, want.Header(), want.Body)
	}
}

func TestBoundedSelectDemandJoin(t *testing.T) {
	p := []promwire.Sample{{Timestamp: 10000, Value: 1}, {Timestamp: 11000, Value: 2}}
	data := []engineFixtureSeries{
		{"demo_left", []promwire.Label{{Name: "key", Value: "kept"}}, p},
		{"demo_right", []promwire.Label{{Name: "key", Value: "kept"}}, p},
		{"demo_right", []promwire.Label{{Name: "key", Value: "other"}}, p},
	}
	raw := engineFixtureBackend(t, data)
	request := strictFixtureRequest("", "query", "demo_left * on (key) demo_right")
	legacy := promwire.EncodeSelectRequest(promwire.SelectRequest{})
	peer := promwire.EncodeSelectRequest(promwire.SelectRequest{JoinPeer: true})[len(legacy):]
	keys := promwire.EncodeSelectRequest(promwire.SelectRequest{JoinLabels: []string{"key"}, JoinKeys: []string{"\x04kept"}})[len(legacy):]
	for _, tc := range []struct {
		name, samples     string
		series            int
		ordinaryRightRead int32
	}{
		{"counted", "4", 2, 0},
		{"older backend", "", 2, 1},
		{"over original sample cap", "257", 2, 1},
		{"over series cap", "4", 1, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var ordinaryRight, keyOffers atomic.Int32
			handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				request, err := io.ReadAll(r.Body)
				if err != nil {
					t.Error(err)
					return
				}
				r.Body = io.NopCloser(bytes.NewReader(request))
				w.Header().Set(selectCapabilitiesHeader, "source-series")
				switch {
				case bytes.Contains(request, peer):
					w.Header().Set(selectJoinPeerHeader, "1")
				case bytes.Contains(request, keys):
					keyOffers.Add(1)
					w.Header().Set(selectJoinSkippedHeader, "1")
					w.Header().Set(selectJoinSamplesHeader, tc.samples)
					body := encodeEngineFixture(data[:2], request, rangeSplit{start: 0, end: 11000})
					row := []byte{}
					for _, label := range []promwire.Label{{Name: "__name__", Value: "demo_right"}, {Name: "key", Value: "other"}} {
						row = fixtureBytes(row, 1, fixtureBytes(fixtureBytes(nil, 1, []byte(label.Name)), 2, []byte(label.Value)))
					}
					w.Header().Set("Content-Type", promwire.ContentType)
					_, _ = w.Write(fixtureBytes(body, 2, row))
					return
				case bytes.Contains(request, []byte("demo_right")):
					ordinaryRight.Add(1)
				}
				raw.ServeHTTP(w, r)
			})
			limits := QueryLimits{MaxFetchedSeries: tc.series, MaxSamples: 256}
			want := request.serve(selectDemandMuxWithLimits(t, raw, limits, "strict", 0))
			got := request.serve(selectDemandMuxWithLimits(t, handler, limits, "strict", selectSourceSeries))
			compareDemandHTTP(t, got, want)
			if keyOffers.Load() != 1 || ordinaryRight.Load() != tc.ordinaryRightRead {
				t.Fatalf("got %d filtered offers and %d raw right reads", keyOffers.Load(), ordinaryRight.Load())
			}
		})
	}
}

func TestSelectDemandSampleProof(t *testing.T) {
	expr, err := parser.NewParser(parser.Options{}).ParseExpr("count(demo_limit)")
	if err != nil {
		t.Fatal(err)
	}
	for i, limit := range []int{15, 16, 17} {
		t.Run(strconv.Itoa(limit), func(t *testing.T) {
			b := newSelectDemandBudget(expr, promwire.SelectAggregate{}, limit, true)
			b.reads = []selectDemandRead{{counts: selectInputCounts{series: 3, samples: 4, proven: true, changed: true}}}
			if got, want := b.permits(), i == 2; got != want {
				t.Fatalf("proof at %d: %t, want %t", limit, got, want)
			}
			b.reads[0].counts.samples = math.MaxInt
			if b.permits() {
				t.Fatal("proof overflow admitted")
			}
		})
	}
	for _, query := range []string{"sum_over_time(sum(demo_limit)[5m:1m])", "sort(sum(demo_limit))"} {
		expr, err := parser.NewParser(parser.Options{}).ParseExpr(query)
		if err != nil {
			t.Fatal(err)
		}
		if b := newSelectDemandBudget(expr, promwire.SelectAggregate{}, 256, true); b != nil {
			t.Fatalf("unproven expression %q got a proof", query)
		}
	}
}
