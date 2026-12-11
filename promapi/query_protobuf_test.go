package promapi

import (
	"encoding/hex"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/prometheus/prometheus/model/histogram"
	"github.com/prometheus/prometheus/model/labels"
	"github.com/prometheus/prometheus/promql"
)

func TestMimirQueryProtobuf(t *testing.T) {
	mux := routedReadTestAPI(t, QueryLimits{}, http.NotFoundHandler())
	offer := mimirQueryProtobuf
	for _, tc := range []struct {
		name, path, query, time, accept, mime, body string
		code                                        int
	}{
		{"ruler form", "query", "vector(1)", "1", offer, mimirQueryProtobuf, "08012a0e0a0c11000000000000f03f18e807", 200},
		{"quality", "query", "vector(1)", "1", "application/json;q=0.1," + mimirQueryProtobuf + ";q=0.8", mimirQueryProtobuf, "08012a0e0a0c11000000000000f03f18e807", 200},
		{"labels", "query", `label_replace(vector(-2), "route", "é<&", "__name__", ".*")`, "-0.030", offer, mimirQueryProtobuf, "08012a230a210a05726f7574650a04c3a93c261100000000000000c018e2ffffffffffffffff01", 200},
		{"scalar", "query", "1/3", "1", offer, mimirQueryProtobuf, "0801320c09555555555555d53f10e807", 200},
		{"string", "query", `"route é<&"`, "2", offer, mimirQueryProtobuf, "0801220f0a0a726f75746520c3a93c2610d00f", 200},
		{"empty string", "query", `""`, "0", offer, mimirQueryProtobuf, "08012200", 200},
		{"empty vector", "query", "vector(0) > 1", "1", offer, mimirQueryProtobuf, "08012a00", 200},
		{"matrix", "query_range", `label_replace(vector(2), "job", "sample", "__name__", ".*")`, "", offer, mimirQueryProtobuf, "08013a390a370a036a6f620a0673616d706c65120c09000000000000004010e807120c09000000000000004010d00f120c09000000000000004010b817", 200},
		{"empty matrix", "query_range", "vector(0) > 1", "", offer, mimirQueryProtobuf, "08013a00", 200},
		{"fallback", "query", "vector(1)", "1", "text/csv,application/json;q=0.5", "application/json", `{"status":"success","data":{"resultType":"vector","result":[{"metric":{},"value":[1,"1"]}]}}`, 200},
		{"unsupported", "query", "vector(1)", "1", "text/csv", "application/json", `{"status":"error","errorType":"not_acceptable","error":"none of the content types in the Accept header are supported"}`, 406},
	} {
		t.Run(tc.name, func(t *testing.T) {
			form := url.Values{"query": {tc.query}}
			if tc.path == "query_range" {
				form.Set("start", "1")
				form.Set("end", "3")
				form.Set("step", "1s")
			} else {
				form.Set("time", tc.time)
			}
			req := httptest.NewRequest(http.MethodPost, "/prometheus/api/v1/"+tc.path, strings.NewReader(form.Encode()))
			req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
			req.Header.Set("Accept", tc.accept)
			req.Header.Set(TenantHeader, "demo")
			got := httptest.NewRecorder()
			mux.ServeHTTP(got, req)
			body := got.Body.String()
			if tc.mime == mimirQueryProtobuf {
				body = hex.EncodeToString(got.Body.Bytes())
			}
			if got.Code != tc.code || got.Header().Get("Content-Type") != tc.mime || body != tc.body {
				t.Fatalf("got %d %v %q, want %d %s %q", got.Code, got.Header(), body, tc.code, tc.mime, tc.body)
			}
		})
	}
}

func TestMimirQueryHistogramProtobuf(t *testing.T) {
	h := &histogram.FloatHistogram{
		CounterResetHint: histogram.GaugeType,
		ZeroThreshold:    0.001, ZeroCount: 1, Count: 6, Sum: 5,
		NegativeSpans: []histogram.Span{{Offset: -1, Length: 1}}, NegativeBuckets: []float64{2},
		PositiveSpans: []histogram.Span{{Length: 1}}, PositiveBuckets: []float64{3},
	}
	// QueryResponse vector with one gauge histogram and independent wire field expectations.
	const want = "08012a60125e0a085f5f6e616d655f5f0a0964656d6f5f68697374124411000000000000184019000000000000144029fca9f1d24d62503f39000000000000f03f420408011001520800000000000000405a0210016a080000000000000840700318e807"
	value := promql.Vector{{Metric: labels.FromStrings("__name__", "demo_hist"), H: h, T: 1000}}
	got := marshalQueryProtobuf(value, nil, nil)
	if hex.EncodeToString(got) != want {
		t.Fatalf("got %x, want %s", got, want)
	}
}
