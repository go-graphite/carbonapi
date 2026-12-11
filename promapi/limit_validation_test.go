package promapi

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"testing"
)

func TestDiscoveryLimitEnvelopes(t *testing.T) {
	const (
		success  = `{"status":"success","data":[]}`
		badLimit = `{"status":"error","errorType":"bad_data","error":"invalid parameter \"limit\": limit must be non-negative"}`
		atoi     = `{"status":"error","errorType":"bad_data","error":"invalid parameter \"limit\": strconv.Atoi: parsing \"%s\": %s"}`
		unsigned = `{"status":"error","errorType":"bad_data","error":"limit parameter must be greater than or equal to 0, got %s"}`
	)
	type limitCase struct{ value, direct, frontend string }
	cases := []limitCase{
		{"-1", badLimit, fmt.Sprintf(unsigned, "-1")},
		{"-2", badLimit, fmt.Sprintf(unsigned, "-2")},
		{"1.5", fmt.Sprintf(atoi, "1.5", "invalid syntax"), fmt.Sprintf(unsigned, "1.5")},
		{"abc", fmt.Sprintf(atoi, "abc", "invalid syntax"), fmt.Sprintf(unsigned, "abc")},
		{"", success, success},
		{"1", success, success},
		{"+1", success, fmt.Sprintf(unsigned, "+1")},
		{"-0", success, fmt.Sprintf(unsigned, "-0")},
		{"18446744073709551616", fmt.Sprintf(atoi, "18446744073709551616", "value out of range"), fmt.Sprintf(unsigned, "18446744073709551616")},
	}
	if strconv.IntSize == 64 {
		const (
			minInt64  = "-9223372036854775808"
			overInt64 = "9223372036854775808"
			maxUint64 = "18446744073709551615"
		)
		overflow := func(value string) string { return fmt.Sprintf(atoi, value, "value out of range") }
		cases = append(cases,
			limitCase{minInt64, badLimit, fmt.Sprintf(unsigned, minInt64)},
			limitCase{overInt64, overflow(overInt64), overflow(overInt64)},
			limitCase{maxUint64, overflow(maxUint64), overflow(maxUint64)},
			limitCase{"0" + overInt64, overflow("0" + overInt64), overflow(overInt64)},
		)
	}
	calls := make(chan discoveryCall, 24)
	mux := discoveryAPI(t, DiscoveryOptions{}, []string{"demo"}, discoveryStore(t, nil, calls))
	for _, route := range []struct {
		name, prefix string
		frontend     bool
	}{
		{"direct", "", false},
		{"frontend", "/prometheus", true},
	} {
		for _, path := range []string{"labels", "label/key/values", "series"} {
			for _, method := range []string{http.MethodGet, http.MethodPost} {
				for _, tc := range cases {
					t.Run(fmt.Sprintf("%s/%s/%s/limit=%q", route.name, path, method, tc.value), func(t *testing.T) {
						body := tc.direct
						if route.frontend {
							body = tc.frontend
						}
						status, contentType := http.StatusBadRequest, "application/json"
						switch {
						case path == "label/key/values" && method == http.MethodPost:
							status, contentType, body = http.StatusMethodNotAllowed, "", ""
						case body == success:
							status = http.StatusOK
						}
						params := url.Values{
							"start": {"10"}, "end": {"12"}, "match[]": {"demo_missing"}, "limit": {tc.value},
						}
						res := discoveryRequest(mux, method, route.prefix+"/api/v1/"+path, params, "demo")
						if got := res.Result().Header.Get("Content-Type"); got != contentType {
							t.Errorf("Content-Type = %q, want %q", got, contentType)
						}
						expectDiscovery(t, res, status, body)
						select {
						case <-calls:
							if status != http.StatusOK {
								t.Error("rejected limit reached the backend")
							}
						default:
							if status == http.StatusOK {
								t.Error("valid limit did not reach the backend")
							}
						}
					})
				}
			}
		}
	}
}

func TestMetadataLimitEnvelopes(t *testing.T) {
	mux := routedReadTestAPI(t, QueryLimits{}, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Errorf("rejected limit reached %s", r.URL.Path)
	}))
	const body = `{"status":"error","error":"limit must be a number"}`
	for _, route := range []struct {
		name, prefix, contentType string
	}{
		{"direct", "", "text/plain; charset=utf-8"},
		{"frontend", "/prometheus", "application/json"},
	} {
		for _, value := range []string{"-9223372036854775808", "1.5", "abc", "9223372036854775808", "18446744073709551615", "18446744073709551616"} {
			t.Run(route.name+"/"+value, func(t *testing.T) {
				params := url.Values{"limit": {value}}
				req := httptest.NewRequest(http.MethodGet, route.prefix+"/api/v1/metadata?"+params.Encode(), nil)
				req.Header.Set(TenantHeader, "demo")
				req.Header.Set("Accept-Encoding", "identity")
				res := httptest.NewRecorder()
				mux.ServeHTTP(res, req)
				if got := res.Result().Header.Get("Content-Type"); got != route.contentType {
					t.Errorf("Content-Type = %q, want %q", got, route.contentType)
				}
				if res.Code != http.StatusBadRequest || res.Body.String() != body {
					t.Errorf("got (%d, %s), want (%d, %s)", res.Code, res.Body, http.StatusBadRequest, body)
				}
			})
		}
	}
}
