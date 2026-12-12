package promapi

import (
	"crypto/sha256"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"
)

const daySeriesLimitSHA256 = "00f56f531730ed3fb602cbdaad4358378027f8fe893778cf748ba3015e375f12"

func TestHistoricalSeriesLimitEnvelope(t *testing.T) {
	for _, status := range []int{http.StatusBadRequest, http.StatusUnprocessableEntity} {
		t.Run(http.StatusText(status), func(t *testing.T) {
			api := demandTestAPI(t, "strict", 0, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				http.Error(w, "per-tenant limit exceeded: max_fetched_series_per_query (limit: 200000)", status)
			}))
			mux := http.NewServeMux()
			api.RegisterQueries(mux, "")
			got := strictFixtureRequest("/prometheus", "query", "sum(demo_metric)").serve(mux)
			if sum := fmt.Sprintf("%x", sha256.Sum256(got.Body.Bytes())); got.Code != 422 || got.Body.Len() != 557 || sum != daySeriesLimitSHA256 {
				t.Fatalf("got %d %d bytes sha256 %s: %s", got.Code, got.Body.Len(), sum, got.Body)
			}
		})
	}
}

type selectLimitFixture struct{ io.ReadCloser }

func (selectLimitFixture) SelectLimit() (string, int64) {
	return "max_fetched_series_per_query", 200000
}

type selectLimitTransport struct{}

func (selectLimitTransport) RoundTrip(*http.Request) (*http.Response, error) {
	return &http.Response{
		StatusCode: http.StatusBadRequest,
		// The typed limiter is authoritative even when the response has no
		// usable diagnostic to parse.
		Body: selectLimitFixture{io.NopCloser(strings.NewReader("unrelated response body"))},
	}, nil
}

func TestTypedHistoricalSeriesLimitEnvelope(t *testing.T) {
	api, err := NewWithBackendTransport("http://sealed.example", selectLimitTransport{}, []string{"demo"}, 0,
		DiscoveryOptions{}, QueryLimits{MaxFetchedSeries: 200000}, FrontendOptions{Engine: "strict"})
	if err != nil {
		t.Fatal(err)
	}
	mux := http.NewServeMux()
	api.RegisterQueries(mux, "")
	got := strictFixtureRequest("/prometheus", "query", "sum(demo_metric)").serve(mux)
	if sum := fmt.Sprintf("%x", sha256.Sum256(got.Body.Bytes())); got.Code != 422 || got.Body.Len() != 557 || sum != daySeriesLimitSHA256 {
		t.Fatalf("got %d %d bytes sha256 %s: %s", got.Code, got.Body.Len(), sum, got.Body)
	}
}

func TestHistoricalFetchLimitEnvelopes(t *testing.T) {
	const rpc = "rpc error: code = Code(422) desc = "
	const chunks = "the query exceeded the maximum number of chunks (limit: 7 chunks) (err-mimir-max-chunks-per-query). Consider reducing the time range and/or number of series selected by the query. One way to reduce the number of selected series is to add more label matchers to the query. Otherwise, to adjust the related per-tenant limit, configure -querier.max-fetched-chunks-per-query, or contact your service administrator."
	const samples = "query processing would load too many samples into memory in query execution"
	const generic = "expanding series: select backend returned HTTP 400"
	for _, tc := range []struct {
		name, diagnostic, phase, index, message string
		code                                    int
	}{
		{"sealed source chunks", "max_fetched_chunks_per_query (limit: 7)", "", "", rpc + "expand series set: " + rpc + chunks, 422},
		{"explicit labels phase", "max_fetched_chunks_per_query (limit: 7)", "labels", "13", rpc + "expand series set: " + rpc + chunks, 422},
		{"chunks stream", "max_fetched_chunks_per_query (limit: 7)", "", "13", "attempted to read series at index 13 from store-gateway chunks stream, but the stream has failed: " + rpc + rpc + chunks, 422},
		{"sample cap", "max_samples_per_query (limit: 9)", "", "", samples, 422},
		{"unrecognized limit", "unexpected_cap (limit: 7)", "labels", "", generic, 500},
		{"noncanonical diagnostic", "max_fetched_series_per_query (limit: 7) extra", "", "", generic, 500},
	} {
		t.Run(tc.name, func(t *testing.T) {
			api := demandTestAPI(t, "strict", 0, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("X-Prom-Chunk-Limit-Phase", tc.phase)
				w.Header().Set("X-History-Rejected-Chunk-Series-Index", tc.index)
				http.Error(w, "per-tenant limit exceeded: "+tc.diagnostic, http.StatusBadRequest)
			}))
			mux := http.NewServeMux()
			api.RegisterQueries(mux, "")
			got := strictFixtureRequest("", "query", "demo_metric").serve(mux)
			kind := "execution"
			if tc.code == http.StatusInternalServerError {
				kind = "internal"
			}
			want := fmt.Sprintf(`{"status":"error","errorType":%q,"error":%q}`, kind, tc.message)
			if got.Code != tc.code || got.Body.String() != want {
				t.Fatalf("got %d %s, want %d %s", got.Code, got.Body, tc.code, want)
			}
		})
	}
}
