package promapi

import (
	"bufio"
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"encoding/binary"
	"fmt"
	"hash/crc32"
	"io"
	"math"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/go-graphite/carbonapi/promapi/internal/promwire"
	"github.com/golang/snappy"
	"github.com/prometheus/prometheus/model/histogram"
	"github.com/prometheus/prometheus/model/value"
	"github.com/prometheus/prometheus/prompb"
	"github.com/prometheus/prometheus/tsdb/chunkenc"
	"google.golang.org/protobuf/encoding/protowire"
)

func readFixture(signedZero bool) []prompb.TimeSeries {
	zero := 0.0
	if signedZero {
		zero = math.Copysign(0, -1)
	}
	floatSamples := []prompb.Sample{
		{Timestamp: 1000, Value: 1.5},
		{Timestamp: 2000, Value: zero},
		{Timestamp: 3000, Value: math.Float64frombits(0x7ff8000000000042)},
		{Timestamp: 4000, Value: math.Float64frombits(value.StaleNaN)},
	}
	integer := &histogram.Histogram{
		CounterResetHint: histogram.GaugeType, Count: 3, Sum: 5, ZeroCount: 1, ZeroThreshold: 0.001,
		PositiveSpans: []histogram.Span{{Length: 1}}, PositiveBuckets: []int64{2},
	}
	floating := &histogram.FloatHistogram{
		CounterResetHint: histogram.GaugeType, Count: 2.5, Sum: 3, ZeroCount: 0.5, ZeroThreshold: 0.001,
		NegativeSpans: []histogram.Span{{Offset: -1, Length: 1}}, NegativeBuckets: []float64{2},
	}
	return []prompb.TimeSeries{
		{Labels: []prompb.Label{{Name: "__name__", Value: "demo_float"}}, Samples: floatSamples},
		{Labels: []prompb.Label{{Name: "__name__", Value: "demo_hist"}}, Histograms: []prompb.Histogram{
			prompb.FromIntHistogram(1000, integer), prompb.FromFloatHistogram(2000, floating),
		}},
	}
}

func fixtureQuery(start, end int64, pattern string) *prompb.Query {
	return &prompb.Query{StartTimestampMs: start, EndTimestampMs: end,
		Matchers: []*prompb.LabelMatcher{{Type: prompb.LabelMatcher_RE, Name: "__name__", Value: pattern}}}
}

// The select fixture is authored from the same data used to seed the stock
// TSDB. It matches the routed request and emits native go-carbon wire frames.
func fixtureReadAPI(t *testing.T, data []prompb.TimeSeries, limits QueryLimits, queries ...*prompb.Query) *http.ServeMux {
	t.Helper()
	fixtures := make(map[string][]byte, len(queries))
	for _, q := range queries {
		ms, err := readMatchers(q.Matchers)
		if err != nil {
			t.Fatal(err)
		}
		start, end := q.StartTimestampMs, q.EndTimestampMs
		if q.Hints != nil {
			start, end = q.Hints.StartMs, q.Hints.EndMs
		}
		req := promwire.EncodeSelectRequest(promwire.SelectRequest{Tenant: "demo", Start: start, End: end, Matchers: wireMatchers(ms)})
		payload := []byte{0x08, 3}
		for i := len(data) - 1; i >= 0; i-- { // Exercise ordering across series.
			series := data[i]
			if !ms[0].Matches(series.Labels[0].Value) {
				continue
			}
			var frame, deltas, values []byte
			hasPoints := false
			for _, l := range series.Labels {
				name := protowire.AppendString([]byte{0x0a}, l.Name)
				label := protowire.AppendString(append(name, 0x12), l.Value)
				frame = protowire.AppendBytes(append(frame, 0x0a), label)
			}
			var previous int64
			for _, s := range series.Samples {
				if s.Timestamp < start || s.Timestamp > end {
					continue
				}
				deltas = protowire.AppendVarint(deltas, protowire.EncodeZigZag(s.Timestamp-previous))
				values = binary.LittleEndian.AppendUint64(values, math.Float64bits(s.Value))
				previous = s.Timestamp
			}
			if len(values) > 0 {
				hasPoints = true
				frame = protowire.AppendBytes(append(frame, 0x1a), deltas)
				frame = protowire.AppendBytes(append(frame, 0x22), values)
			}
			for _, h := range series.Histograms {
				if h.Timestamp >= start && h.Timestamp <= end {
					hasPoints = true
					encoded, err := h.Marshal()
					if err != nil {
						t.Fatal(err)
					}
					frame = protowire.AppendBytes(append(frame, 0x2a), encoded)
				}
			}
			if hasPoints {
				payload = protowire.AppendBytes(append(payload, 0x12), frame)
			}
		}
		fixtures[string(req)] = payload
	}
	return routedReadTestAPI(t, limits, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		if err != nil || r.URL.Path != "/prom/v1/select" || r.Method != http.MethodPost ||
			r.Header.Get(TenantHeader) != "demo" || r.Header.Get("X-Prom-Select-Metadata") != "chunks" {
			t.Errorf("unexpected select request: %s %s (%v)", r.Method, r.URL.Path, err)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		payload, ok := fixtures[string(body)]
		if !ok {
			t.Errorf("unexpected select message: %x", body)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		w.Header().Set("Content-Type", promwire.ContentType)
		_, _ = w.Write(payload)
	}))
}

func routedReadTestAPI(t *testing.T, limits QueryLimits, h http.Handler) *http.ServeMux {
	t.Helper()
	srv := httptest.NewServer(h)
	t.Cleanup(srv.Close)
	a, err := NewWithQueryLimits(nil, []string{"demo"}, nil, 0, DiscoveryOptions{}, limits)
	if err != nil {
		t.Fatal(err)
	}
	a.backends = []backend{{url: srv.URL, client: srv.Client()}}
	mux := http.NewServeMux()
	a.RegisterQueries(mux, "")
	return mux
}

func encodeReadFixture(t *testing.T, req *prompb.ReadRequest) []byte {
	t.Helper()
	body, err := req.Marshal()
	if err != nil {
		t.Fatal(err)
	}
	return snappy.Encode(nil, body)
}

func invokeRead(mux http.Handler, path string, body []byte, encoding string) *httptest.ResponseRecorder {
	r := httptest.NewRequest(http.MethodPost, path, bytes.NewReader(body))
	r.Header.Set(TenantHeader, "demo")
	r.Header.Set("Content-Type", "application/x-protobuf")
	r.Header.Set("Content-Encoding", "snappy")
	r.Header.Set("X-Prometheus-Remote-Read-Version", "0.1.0")
	r.Header.Set("Accept-Encoding", encoding)
	w := httptest.NewRecorder()
	mux.ServeHTTP(w, r)
	return w
}

// Decode the frame with the protocol primitives and vendored Prometheus
// protobuf and chunk codecs, independently of the server's framing writer.
func decodeRemoteResponse(t *testing.T, h http.Header, body []byte, queries int) *prompb.ReadResponse {
	t.Helper()
	if h.Get("Content-Type") == "application/x-protobuf" && h.Get("Content-Encoding") == "snappy" {
		data, err := snappy.Decode(nil, body)
		if err != nil {
			t.Fatal(err)
		}
		var decoded prompb.ReadResponse
		if err := decoded.Unmarshal(data); err != nil {
			t.Fatal(err)
		}
		return &decoded
	}
	if h.Get("Content-Type") != streamedReadContentType {
		t.Fatalf("unexpected response headers: %v", h)
	}
	var input io.Reader = bytes.NewReader(body)
	if h.Get("Content-Encoding") == "gzip" {
		compressed, err := gzip.NewReader(input)
		if err != nil {
			t.Fatal(err)
		}
		defer compressed.Close()
		input = compressed
	}
	buffer := bufio.NewReader(input)
	crc := crc32.MakeTable(crc32.Castagnoli)
	resp := &prompb.ReadResponse{Results: make([]*prompb.QueryResult, queries)}
	for i := range resp.Results {
		resp.Results[i] = &prompb.QueryResult{}
	}
	for {
		size, err := binary.ReadUvarint(buffer)
		if err == io.EOF {
			return resp
		}
		if err != nil || size > 2*readFrameBytes {
			t.Fatalf("frame length %d: %v", size, err)
		}
		var checksum uint32
		if err := binary.Read(buffer, binary.BigEndian, &checksum); err != nil {
			t.Fatal(err)
		}
		msg := make([]byte, size)
		if _, err := io.ReadFull(buffer, msg); err != nil || crc32.Checksum(msg, crc) != checksum {
			t.Fatalf("invalid streamed frame, read error %v", err)
		}
		var frame prompb.ChunkedReadResponse
		if err := frame.Unmarshal(msg); err != nil || frame.QueryIndex < 0 || frame.QueryIndex >= int64(queries) {
			t.Fatalf("frame query index %d: %v", frame.QueryIndex, err)
		}
		result := resp.Results[frame.QueryIndex]
		for _, series := range frame.ChunkedSeries {
			var ts *prompb.TimeSeries
			if n := len(result.Timeseries); n > 0 && slices.EqualFunc(result.Timeseries[n-1].Labels, series.Labels, equalReadLabel) {
				ts = result.Timeseries[n-1]
			} else {
				ts = &prompb.TimeSeries{Labels: series.Labels}
				result.Timeseries = append(result.Timeseries, ts)
			}
			for _, c := range series.Chunks {
				chunk, err := chunkenc.FromData(chunkenc.Encoding(c.Type), c.Data)
				if err != nil {
					t.Fatal(err)
				}
				it := chunk.Iterator(nil)
				var first, last int64
				for n, typ := 0, it.Next(); typ != chunkenc.ValNone; n, typ = n+1, it.Next() {
					last = it.AtT()
					if n == 0 {
						first = last
					}
					switch typ {
					case chunkenc.ValFloat:
						t, v := it.At()
						ts.Samples = append(ts.Samples, prompb.Sample{Timestamp: t, Value: v})
					case chunkenc.ValHistogram:
						t, h := it.AtHistogram(nil)
						ts.Histograms = append(ts.Histograms, prompb.FromIntHistogram(t, h))
					case chunkenc.ValFloatHistogram:
						t, h := it.AtFloatHistogram(nil)
						ts.Histograms = append(ts.Histograms, prompb.FromFloatHistogram(t, h))
					}
				}
				if err := it.Err(); err != nil || first != c.MinTimeMs || last != c.MaxTimeMs {
					t.Fatalf("chunk bounds [%d,%d], header [%d,%d], decode error %v", first, last, c.MinTimeMs, c.MaxTimeMs, err)
				}
			}
		}
	}
}

func equalReadLabel(a, b prompb.Label) bool {
	return a.Name == b.Name && a.Value == b.Value
}

func equalRemoteRead(t *testing.T, got, want *prompb.ReadResponse) {
	t.Helper()
	if len(got.Results) != len(want.Results) {
		t.Fatalf("result count: got %d, want %d", len(got.Results), len(want.Results))
	}
	for i, result := range want.Results {
		actual := got.Results[i]
		if len(actual.Timeseries) != len(result.Timeseries) {
			t.Fatalf("query %d: got %d series, want %d", i, len(actual.Timeseries), len(result.Timeseries))
		}
		for j, expected := range result.Timeseries {
			seen := actual.Timeseries[j]
			if !slices.EqualFunc(seen.Labels, expected.Labels, equalReadLabel) || !slices.EqualFunc(seen.Samples, expected.Samples, func(a, b prompb.Sample) bool {
				return a.Timestamp == b.Timestamp && math.Float64bits(a.Value) == math.Float64bits(b.Value)
			}) || !slices.EqualFunc(seen.Histograms, expected.Histograms, func(a, b prompb.Histogram) bool {
				ab, aerr := a.Marshal()
				bb, berr := b.Marshal()
				return aerr == nil && berr == nil && bytes.Equal(ab, bb)
			}) {
				t.Fatalf("query %d series %d: got %v, want %v", i, j, seen, expected)
			}
		}
	}
}

func TestRemoteReadRoundTrip(t *testing.T) {
	fixture := readFixture(true)
	all := fixtureQuery(1000, 4000, "demo_.*")
	absent := fixtureQuery(1000, 4000, "absent")
	mux := fixtureReadAPI(t, fixture, QueryLimits{}, all, absent)
	want := &prompb.ReadResponse{Results: []*prompb.QueryResult{{Timeseries: []*prompb.TimeSeries{&fixture[0], &fixture[1]}}, {}, {Timeseries: []*prompb.TimeSeries{&fixture[0], &fixture[1]}}}}
	for _, offer := range []struct {
		name, encoding, content string
		types                   []prompb.ReadRequest_ResponseType
	}{
		{"default", "", "application/x-protobuf", nil},
		{"first-supported", "", "application/x-protobuf", []prompb.ReadRequest_ResponseType{99, prompb.ReadRequest_SAMPLES, prompb.ReadRequest_STREAMED_XOR_CHUNKS}},
		{"streamed", "", streamedReadContentType, []prompb.ReadRequest_ResponseType{prompb.ReadRequest_STREAMED_XOR_CHUNKS, prompb.ReadRequest_SAMPLES}},
		{"streamed gzip", "gzip, identity;q=0", streamedReadContentType, []prompb.ReadRequest_ResponseType{prompb.ReadRequest_STREAMED_XOR_CHUNKS}},
	} {
		t.Run(offer.name, func(t *testing.T) {
			body := encodeReadFixture(t, &prompb.ReadRequest{Queries: []*prompb.Query{all, absent, all}, AcceptedResponseTypes: offer.types})
			w := invokeRead(mux, "/prometheus/api/v1/read", body, offer.encoding)
			if w.Code != http.StatusOK || w.Header().Get("Content-Type") != offer.content {
				t.Fatalf("status %d headers %v body %x", w.Code, w.Header(), w.Body.Bytes())
			}
			if offer.encoding != "" && w.Header().Get("Content-Encoding") != "gzip" {
				t.Fatalf("gzip response headers %v", w.Header())
			}
			equalRemoteRead(t, decodeRemoteResponse(t, w.Header(), w.Body.Bytes(), len(want.Results)), want)
			t.Logf("remote read wire HTTP %d %v SHA-256 %x", w.Code, w.Header(), sha256.Sum256(w.Body.Bytes()))
		})
	}
}

func TestRemoteReadLimits(t *testing.T) {
	fixture := readFixture(false)
	all := fixtureQuery(1000, 4000, "demo_.*")
	bad := fixtureQuery(4000, 1000, "demo_.*")
	honor := fixtureQuery(1000, 4000, "demo_.*")
	honor.Hints = &prompb.ReadHints{StartMs: 2000, EndMs: 3000}
	for _, c := range []struct {
		name   string
		limits QueryLimits
		query  []*prompb.Query
		format []prompb.ReadRequest_ResponseType
		status int
		marker string
	}{
		{"samples", QueryLimits{MaxSamples: 5}, []*prompb.Query{all}, nil, 422, "too many samples"},
		{"stream samples", QueryLimits{MaxSamples: 5}, []*prompb.Query{all}, []prompb.ReadRequest_ResponseType{prompb.ReadRequest_STREAMED_XOR_CHUNKS}, 422, "too many samples"},
		{"batched samples", QueryLimits{MaxSamples: 8}, []*prompb.Query{all, all}, nil, 422, "too many samples"},
		{"series", QueryLimits{MaxFetchedSeries: 1}, []*prompb.Query{all}, nil, 422, "maximum number of series"},
		{"total length", QueryLimits{MaxTotalLength: time.Second}, []*prompb.Query{all}, nil, 400, "total query time range"},
		{"query length", QueryLimits{MaxLength: time.Second}, []*prompb.Query{all}, nil, 422, "max_query_length"},
		{"partial length", QueryLimits{MaxPartialLength: time.Second}, []*prompb.Query{all}, nil, 422, "max-partial-query-length"},
		{"hint bounds", QueryLimits{MaxSamples: 3}, []*prompb.Query{honor}, nil, 200, ""},
		{"invalid interval", QueryLimits{}, []*prompb.Query{all, bad}, nil, 400, "invalid query time range"},
		{"unsupported", QueryLimits{}, []*prompb.Query{all}, []prompb.ReadRequest_ResponseType{99}, 400, "requested response types"},
	} {
		t.Run(c.name, func(t *testing.T) {
			mux := fixtureReadAPI(t, fixture, c.limits, all, honor)
			body := encodeReadFixture(t, &prompb.ReadRequest{Queries: c.query, AcceptedResponseTypes: c.format})
			w := invokeRead(mux, "/api/v1/read", body, "")
			if w.Code != c.status || !strings.Contains(w.Body.String(), c.marker) {
				t.Fatalf("got %d %q, want %d containing %q", w.Code, w.Body, c.status, c.marker)
			}
		})
	}
	for _, data := range [][]byte{
		make([]byte, readRequestLimit+1),
		snappy.Encode(nil, make([]byte, readRequestLimit+1)),
	} {
		mux := routedReadTestAPI(t, QueryLimits{}, http.NotFoundHandler())
		for _, route := range []struct {
			path string
			code int
		}{{"/api/v1/read", 400}, {"/prometheus/api/v1/read", 500}} {
			w := invokeRead(mux, route.path, data, "")
			if w.Code != route.code || !strings.Contains(w.Body.String(), fmt.Sprint(readRequestLimit)) {
				t.Fatalf("size limit: got %d %s", w.Code, w.Body.String())
			}
		}
	}
}
