package promapi

import (
	"bytes"
	"encoding/binary"
	"io"
	"math"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-graphite/carbonapi/promapi/internal/promwire"
	"github.com/go-graphite/carbonapi/zipper/types"

	"github.com/prometheus/prometheus/promql"
	"github.com/prometheus/prometheus/promql/parser"
	"github.com/prometheus/prometheus/storage"
	"github.com/prometheus/prometheus/tsdb/chunkenc"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"
	"google.golang.org/protobuf/encoding/protowire"
)

func TestStrictRangePushdownDifferential(t *testing.T) {
	negativeZero := math.Copysign(0, -1)
	input := []engineFixtureSeries{
		{metric: "demo_grid", labels: []promwire.Label{{Name: "group", Value: "dense"}}, points: []promwire.Sample{
			{Timestamp: 10000, Value: negativeZero}, {Timestamp: 11000, Value: negativeZero}, {Timestamp: 12000, Value: negativeZero},
		}},
		{metric: "demo_grid", labels: []promwire.Label{{Name: "group", Value: "nan"}}, points: []promwire.Sample{
			{Timestamp: 10000, Value: math.NaN()}, {Timestamp: 11000, Value: math.NaN()}, {Timestamp: 12000, Value: math.NaN()},
		}},
		{metric: "demo_grid", labels: []promwire.Label{{Name: "group", Value: "sparse"}}, points: []promwire.Sample{
			{Timestamp: 10000, Value: 5}, {Timestamp: 12000, Value: 7},
		}},
	}
	raw := engineFixtureBackend(t, input)
	ordinary := selectDemandMux(t, raw, 10)
	params := url.Values{
		"query": {"max by (group) (last_over_time(demo_grid[1s]))"},
		"start": {"10"}, "end": {"12"}, "step": {"1"},
	}
	request := func(mux *http.ServeMux, encoding string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodGet, "/api/v1/query_range?"+params.Encode(), nil)
		req.Header.Set(TenantHeader, "demo")
		req.Header.Set("Accept-Encoding", encoding)
		w := httptest.NewRecorder()
		mux.ServeHTTP(w, req)
		return w
	}
	baselines := make(map[string]*httptest.ResponseRecorder)
	for _, encoding := range []string{"identity", "gzip", "deflate"} {
		baseline := request(ordinary, encoding)
		wantEncoding := encoding
		if encoding == "identity" {
			wantEncoding = ""
		}
		if got := baseline.Header().Get("Content-Encoding"); got != wantEncoding {
			t.Fatalf("%s baseline used encoding %q", encoding, got)
		}
		baselines[encoding] = baseline
	}
	want := baselines["identity"]
	body := want.Body.String()
	if want.Code != http.StatusOK || !strings.Contains(body, `[10,"-0"]`) ||
		!strings.Contains(body, `[11,"NaN"]`) || !strings.Contains(body, `[[10,"5"],[12,"7"]]`) {
		t.Fatalf("local result %d %s", want.Code, body)
	}
	wantOffer := promwire.EncodeSelectRequest(promwire.SelectRequest{
		Tenant: "demo", Start: 9001, End: 12000,
		Matchers: []promwire.Matcher{{Name: "__name__", Value: "demo_grid", Type: "="}},
		Range:    promwire.SelectRange{Function: "last_over_time", Start: 10000, End: 12000, Step: 1000, Width: 1000},
		Aggregate: promwire.SelectAggregate{
			Op: promwire.AggregateMax, Grouping: []string{"group"}, Start: 10000,
			End: 12000, Step: 1000, Lookback: 300000, MQEOrder: true,
		},
	})
	wantFallback := promwire.EncodeSelectRequest(promwire.SelectRequest{
		Tenant: "demo", Start: 9001, End: 12000,
		Matchers: []promwire.Matcher{{Name: "__name__", Value: "demo_grid", Type: "="}},
	})
	for _, response := range []string{"unsupported-version", "declined", "bad-counts", "bad-order", "off-grid", "acknowledged"} {
		t.Run(response, func(t *testing.T) {
			var offers, fallbacks atomic.Int32
			reply := []byte{8, 5}
			for i, row := range input {
				points := row.points
				if response == "off-grid" && i == 2 {
					points = []promwire.Sample{{Timestamp: 10500, Value: 5}}
				}
				order := uint32(i + 1)
				if response == "bad-order" && i == 2 {
					order = 4
				}
				// Mix XOR and ordinary packed rows in one pushed stream.
				reply = fixtureBytes(reply, 2, testRangeRow(t, row.labels[0].Value, points, order, i < 2))
			}
			reply = append(reply, 32, 1)
			mux := selectDemandMux(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				requestBytes, err := io.ReadAll(r.Body)
				if err != nil {
					t.Error(err)
					return
				}
				r.Body = io.NopCloser(bytes.NewReader(requestBytes))
				switch mode := r.Header.Get(selectAggregateHeader); mode {
				case "":
					fallbacks.Add(1)
					w.Header().Set(selectCapabilitiesHeader, "range-groups")
					if !bytes.Equal(requestBytes, wantFallback) {
						t.Errorf("fallback request %x, want %x", requestBytes, wantFallback)
					}
					raw.ServeHTTP(w, r)
					return
				case selectRangeMode:
					offers.Add(1)
					if !bytes.Equal(requestBytes, wantOffer) {
						t.Errorf("range offer %x, want %x", requestBytes, wantOffer)
					}
				default:
					t.Errorf("unexpected offer mode %s", mode)
				}
				switch response {
				case "unsupported-version":
					http.Error(w, "unsupported select version", http.StatusBadRequest)
					return
				case "declined":
					// Even a successful version 4 response needs an echo.
					w.Header().Set("Content-Type", promwire.ContentType)
					_, _ = w.Write([]byte{8, 1})
					return
				}
				w.Header().Set("Content-Type", promwire.ContentType)
				w.Header().Set(selectAggregateHeader, selectRangeMode)
				counts := "3 8"
				if response == "bad-counts" {
					counts = "3"
				}
				w.Header().Set(selectAggregateCountsHeader, counts)
				_, _ = w.Write(reply)
			}), 0)
			checkResponse := func(encoding string) {
				t.Helper()
				want := baselines[encoding]
				got := request(mux, encoding)
				if got.Code != want.Code ||
					got.Header().Get("Content-Encoding") != want.Header().Get("Content-Encoding") ||
					!bytes.Equal(got.Body.Bytes(), want.Body.Bytes()) {
					t.Errorf("%s range result %d / %x, want %d / %x", encoding, got.Code, got.Body.Bytes(), want.Code, want.Body.Bytes())
				}
			}
			checkCounts := func(wantOffers, wantRaw int32) {
				t.Helper()
				if offers.Load() != wantOffers || fallbacks.Load() != wantRaw {
					t.Fatalf("offers %d, raw reads %d, want %d and %d", offers.Load(), fallbacks.Load(), wantOffers, wantRaw)
				}
			}
			checkResponse("identity")
			checkCounts(0, 1)
			encodings := []string{"identity", "gzip", "deflate"}
			if response == "acknowledged" {
				var active sync.WaitGroup
				for _, encoding := range encodings {
					active.Go(func() { checkResponse(encoding) })
				}
				active.Wait()
				checkCounts(int32(len(encodings)), 1)
				return
			}
			var wantOffers, wantRaw int32 = 0, 1
			for _, encoding := range encodings {
				checkResponse(encoding)
				wantOffers++
				wantRaw++
				checkCounts(wantOffers, wantRaw)
				// The fallback itself still advertised support. The next
				// query must go straight to raw Select and learn afresh.
				checkResponse(encoding)
				wantRaw++
				checkCounts(wantOffers, wantRaw)
			}
		})
	}
}

func TestConstantRangeGridPreservesFloatBits(t *testing.T) {
	for _, bits := range []uint64{1 << 63, 0x7ff8000000000032} {
		points := []promwire.Sample{
			{Timestamp: -1000, Value: math.Float64frombits(bits)},
			{Timestamp: 0, Value: math.Float64frombits(bits)},
			{Timestamp: 1000, Value: math.Float64frombits(bits)},
		}
		reply := append(fixtureBytes([]byte{8, 5}, 2, testRangeRow(t, "dense", points, 1, true)), 32, 1)
		err := promwire.ReadRangeSelectResponse(bytes.NewReader(reply), func(row promwire.Series) error {
			series := rangeResultSeries{series: series{xorChunks: row.XORChunks}, points: row.ChunkSamples}
			start, step, value, ok := series.RangeGroupConstantGrid()
			if !ok || start != -1000 || step != 1000 || math.Float64bits(value) != bits {
				t.Fatalf("constant grid start=%d step=%d value=%016x ok=%t, want value=%016x", start, step, math.Float64bits(value), ok, bits)
			}
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
	}
}

func testRangeRow(t *testing.T, group string, points []promwire.Sample, rank uint32, xor bool) []byte {
	t.Helper()
	label := fixtureBytes(fixtureBytes(nil, 1, []byte("group")), 2, []byte(group))
	row := fixtureBytes(nil, 1, label)
	if xor {
		chunk := chunkenc.NewXORChunk()
		appender, err := chunk.Appender()
		if err != nil {
			t.Fatal(err)
		}
		for _, point := range points {
			appender.Append(0, point.Timestamp, point.Value)
		}
		data := binary.AppendUvarint(nil, uint64(len(chunk.Bytes())))
		row = fixtureBytes(row, 6, append(data, chunk.Bytes()...))
	} else {
		var deltas, values []byte
		var previous int64
		for _, point := range points {
			deltas = protowire.AppendVarint(deltas, protowire.EncodeZigZag(point.Timestamp-previous))
			values = protowire.AppendFixed64(values, math.Float64bits(point.Value))
			previous = point.Timestamp
		}
		row = fixtureBytes(fixtureBytes(row, 3, deltas), 4, values)
	}
	order := protowire.AppendVarint(nil, uint64(rank))
	return fixtureBytes(row, 8, protowire.AppendVarint(order, uint64(len(points))))
}

func TestPushedRangeRequestBounds(t *testing.T) {
	demand := selectDemand{rangeFunc: "rate"}
	bounds := promwire.SelectRequest{Start: -100, End: 10000}
	hints := storage.SelectHints{
		Func: "rate", Range: 500, SelectWindows: true, EvalStart: 100, EvalEnd: 10000, EvalStep: 100,
	}
	if req, ok := demand.rangeRequest(bounds, &hints); !ok || req.Start != bounds.Start ||
		req.End != bounds.End || req.Range != (promwire.SelectRange{Function: "rate", Start: 100, End: 10000, Step: 100, Width: 500}) {
		t.Fatalf("valid bounded range: %+v, %v", req, ok)
	}
	for name, h := range map[string]storage.SelectHints{
		"unproven":        {Func: "rate", Range: 500, EvalStart: 100, EvalEnd: 10000, EvalStep: 100},
		"outside request": {Func: "rate", Range: 500, SelectWindows: true, EvalStart: 100, EvalEnd: 10100, EvalStep: 100},
		"off-grid end":    {Func: "rate", Range: 500, SelectWindows: true, EvalStart: 100, EvalEnd: 9999, EvalStep: 100},
		"zero-step range": {Func: "rate", Range: 500, SelectWindows: true, EvalStart: 100, EvalEnd: 200},
		"too many steps":  {Func: "rate", Range: 500, SelectWindows: true, EvalStart: -100, EvalEnd: 12000, EvalStep: 1},
	} {
		t.Run(name, func(t *testing.T) {
			wide := bounds
			if name == "too many steps" {
				wide.End = 12000
			}
			if _, ok := demand.rangeRequest(wide, &h); ok {
				t.Fatal("invalid grid was offered")
			}
		})
	}
}

type queryTraceSpan struct {
	trace.Span
	recording bool
	queries   []string
}

func (s *queryTraceSpan) IsRecording() bool { return s.recording }

func (s *queryTraceSpan) SetAttributes(attrs ...attribute.KeyValue) {
	for _, attr := range attrs {
		if attr.Key == "query" {
			s.queries = append(s.queries, attr.Value.AsString())
		}
	}
}

func TestRangeQueryTraceRecording(t *testing.T) {
	engine := promql.NewEngine(promql.EngineOpts{
		Parser: parser.NewParser(parser.Options{}), MaxSamples: 1000, Timeout: time.Second, StrictCompatibility: true,
	})
	for _, recording := range []bool{false, true} {
		ctx := t.Context()
		span := &queryTraceSpan{Span: trace.SpanFromContext(ctx), recording: recording}
		ctx = trace.ContextWithSpan(ctx, span)
		query, err := engine.NewRangeQuery(ctx, queryable{}, nil, "sum (last_over_time(demo_grid[1s]))",
			time.Unix(1, 0), time.Unix(2, 0), time.Second)
		if err != nil {
			t.Fatal(err)
		}
		result := query.Exec(ctx)
		query.Close()
		if result.Err != nil {
			t.Fatal(result.Err)
		}
		if recording && (len(span.queries) != 1 || span.queries[0] != "EVAL sum(last_over_time(demo_grid[1s]))") {
			t.Fatalf("recorded statement %q", span.queries)
		}
		if !recording && len(span.queries) != 0 {
			t.Fatalf("non-recording span received statement %q", span.queries)
		}
	}
}

func TestStrictRangeCapabilitiesByBackend(t *testing.T) {
	var offers [3]atomic.Int32
	var groups []types.BackendServer
	var urls []string
	for i, token := range []string{"range-pushdown", "range-groups", ""} {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", promwire.ContentType)
			if r.Header.Get(selectAggregateHeader) == selectRangeMode {
				offers[i].Add(1)
				w.Header().Set(selectAggregateHeader, selectRangeMode)
				w.Header().Set(selectAggregateCountsHeader, "0 0")
				_, _ = w.Write([]byte{8, 5, 32, 1})
				return
			}
			w.Header().Add(selectCapabilitiesHeader, "unknown-token")
			w.Header().Add(selectCapabilitiesHeader, " "+token+" , ")
			_, _ = w.Write([]byte{8, 1})
		}))
		t.Cleanup(server.Close)
		groups = append(groups, demandTestBackend{server: server})
		urls = append(urls, server.URL)
	}
	api, err := NewWithFrontendOptions(urls, []string{"demo"}, groups, 0, DiscoveryOptions{},
		QueryLimits{MaxSamples: math.MaxInt}, FrontendOptions{Engine: "strict"})
	if err != nil {
		t.Fatal(err)
	}
	// Learn each backend independently through the plain Select path.
	for _, b := range api.backends {
		err := b.selectSeries(t.Context(), promwire.SelectRequest{Tenant: "demo"}, func(promwire.Series) error { return nil })
		if err != nil {
			t.Fatal(err)
		}
	}
	all := api.backends
	for _, tc := range []struct {
		name, expression string
		backend          []backend
		wantOffers       [3]int32
	}{
		{"ungrouped", "last_over_time(demo_left[1s]) + last_over_time(demo_right[1s])", all[:1], [3]int32{2, 0, 0}},
		{"ungrouped with grouped token", "last_over_time(demo_left[1s]) + last_over_time(demo_right[1s])", all[1:2], [3]int32{}},
		{"grouped with ungrouped token", "max by (group) (last_over_time(demo_left[1s]))", all[:1], [3]int32{}},
		{"grouped", "max by (group) (last_over_time(demo_left[1s]))", all[1:2], [3]int32{0, 1, 0}},
		{"unadvertised backend", "max by (group) (last_over_time(demo_left[1s]))", all[2:], [3]int32{}},
		{"mixed backends", "max by (group) (last_over_time(demo_left[1s]))", all, [3]int32{}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			for i := range offers {
				offers[i].Store(0)
			}
			api.backends = tc.backend
			mux := http.NewServeMux()
			api.RegisterQueries(mux, "")
			query := engineRouteRequest{endpoint: "query_range", params: url.Values{
				"query": {tc.expression}, "start": {"10"}, "end": {"12"}, "step": {"1"},
			}}
			if got := query.serve(mux); got.Code != http.StatusOK {
				t.Fatalf("query returned %d: %s", got.Code, got.Body)
			}
			for i, want := range tc.wantOffers {
				if got := offers[i].Load(); got != want {
					t.Errorf("backend %d got %d offers, want %d", i, got, want)
				}
			}
		})
	}
}
