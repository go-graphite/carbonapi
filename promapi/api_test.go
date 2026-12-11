package promapi

import (
	"bytes"
	"crypto/tls"
	"crypto/x509"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"io"
	"math"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-graphite/carbonapi/pkg/tlsconfig"
	"github.com/go-graphite/carbonapi/promapi/internal/promwire"
	"github.com/go-graphite/carbonapi/zipper"
	zipperconfig "github.com/go-graphite/carbonapi/zipper/config"
	"github.com/go-graphite/carbonapi/zipper/types"
	"go.uber.org/zap"
)

// v1 frames generated from the three samples documented in testdata/README.md.
// Series and labels arrive in reverse order to exercise the adapter's ordering.
const scalarResponseHex = "080112430a0c0a04726f6f6d1204776573740a240a085f5f6e616d655f5f121864656d6f5f74656d70657261747572655f63656c736975731a03c88a7a22080000000000002040124d0a0c0a04726f6f6d1204656173740a240a085f5f6e616d655f5f121864656d6f5f74656d70657261747572655f63656c736975731a0594897ab401221000000000000024400000000000002940"
const selectorRequestHex = "0801120464656d6f1a270a085f5f6e616d655f5f121864656d6f5f74656d70657261747572655f63656c736975731a013d"

type instantFixture struct {
	Name   string
	Method string
	Params map[string]string
	Status int
	Body   string
}

func TestInstantQueryMatchesPrometheus(t *testing.T) {
	raw, err := os.ReadFile("testdata/instant.json")
	if err != nil {
		t.Fatal(err)
	}
	var fixtures []instantFixture
	if err := json.Unmarshal(raw, &fixtures); err != nil {
		t.Fatal(err)
	}
	response := mustHex(t, scalarResponseHex)
	vectorRequest := mustHex(t, selectorRequestHex+"20d9dd2a28b8853d") // 700121..1000120 ms.
	matrixRequest := mustHex(t, selectorRequestHex+"20d1fd3c28b8853d") // 999121..1000120 ms.
	var calls atomic.Int32
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		if r.Method != http.MethodPost || r.URL.Path != "/store/prom/v1/select" || r.ProtoMajor != 2 || len(r.TLS.PeerCertificates) != 1 ||
			r.Header.Get("Content-Type") != promwire.ContentType || r.Header.Get(TenantHeader) != "demo" ||
			len(r.Header.Values("Idempotency-Key")) != 0 {
			t.Errorf("unexpected select request: %s %s %s, headers %v", r.Method, r.URL.Path, r.Proto, r.Header)
		}
		body, err := io.ReadAll(r.Body)
		if err != nil {
			t.Error(err)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		w.Header().Set("Content-Type", promwire.ContentType)
		switch {
		case bytes.Equal(body, vectorRequest), bytes.Equal(body, matrixRequest):
			_, _ = w.Write(response)
		case bytes.Contains(body, []byte("nonexistent_metric")):
			_, _ = w.Write([]byte{0x08, 0x01})
		default:
			t.Errorf("unexpected select body %x", body)
			w.WriteHeader(http.StatusBadRequest)
		}
	}))
	srv.EnableHTTP2 = true
	srv.TLS = &tls.Config{ClientAuth: tls.RequireAnyClientCert}
	srv.StartTLS()
	t.Cleanup(srv.Close)
	dir := t.TempDir()
	ca := filepath.Join(dir, "backend-ca.pem")
	key := filepath.Join(dir, "backend-key.pem")
	if err := os.WriteFile(ca, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: srv.Certificate().Raw}), 0600); err != nil {
		t.Fatal(err)
	}

	privateKey, err := x509.MarshalPKCS8PrivateKey(srv.TLS.Certificates[0].PrivateKey)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(key, pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: privateKey}), 0600); err != nil {
		t.Fatal(err)
	}

	for _, protocol := range []string{"carbonapi_v2_pb", "carbonapi_v3_pb"} {
		t.Run(protocol, func(t *testing.T) {
			address := srv.URL + "/store"
			groups := backendGroups(t, types.BackendV2{
				GroupName: protocol, Protocol: protocol, LBMethod: "broadcast",
				Servers:           []string{address + "/", "http://127.0.0.1:1"},
				ForceAttemptHTTP2: true,
				TLSClientConfig: &tlsconfig.TLSConfig{
					CACertFiles:      []string{ca},
					CertificatePairs: []tlsconfig.ClientCertificatePairs{{CertFile: ca, PrivateKeyFile: key}},
				},
			})
			a, err := New([]string{address}, []string{"demo"}, groups)
			if err != nil {
				t.Fatal(err)
			}
			for _, fixture := range fixtures {
				t.Run(fixture.Name, func(t *testing.T) {
					w := request(a, fixture.Method, fixture.Params, "demo")
					if w.Code != fixture.Status || w.Body.String() != fixture.Body || w.Header().Get("Content-Type") != "application/json" {
						t.Fatalf("got %d %s %s\nwant %d application/json %s", w.Code, w.Header().Get("Content-Type"), w.Body, fixture.Status, fixture.Body)
					}
				})
			}
			before := calls.Load()
			for _, tenants := range [][]string{nil, {"other"}, {"demo|other"}, {"Demo"}, {"demo, other"}, {"demo", "demo"}} {
				w := request(a, http.MethodGet, map[string]string{"query": "demo_temperature_celsius"}, tenants...)
				if w.Code != http.StatusUnauthorized || w.Body.String() != `{"status":"error","errorType":"unauthorized","error":"tenant is not authorized"}` {
					t.Errorf("tenants %q got %d %s", tenants, w.Code, w.Body)
				}
			}
			if after := calls.Load(); after != before {
				t.Fatalf("unauthorized query issued %d select requests", after-before)
			}
		})
	}
	if calls.Load() != 8 { // four sample-reading fixtures per transport.
		t.Fatalf("got %d select requests, want 8", calls.Load())
	}
}

func backendGroups(t *testing.T, groups ...types.BackendV2) []types.BackendServer {
	t.Helper()
	z, err := zipper.NewZipper(nil, &zipperconfig.Config{
		TLDCacheDisabled:    true,
		MaxIdleConnsPerHost: 5,
		BackendsV2:          types.BackendsV2{Backends: groups},
	}, zap.NewNop())
	if err != nil {
		t.Fatal(err)
	}
	return z.PrometheusBackends()
}

func request(a *API, method string, params map[string]string, tenants ...string) *httptest.ResponseRecorder {
	return queryRequest(a.Query, "/api/v1/query", method, params, tenants...)
}

func queryRequest(handler http.HandlerFunc, path, method string, params map[string]string, tenants ...string) *httptest.ResponseRecorder {
	form := url.Values{}
	for k, v := range params {
		form.Set(k, v)
	}
	var body io.Reader
	if method == http.MethodPost {
		body = strings.NewReader(form.Encode())
	} else {
		path += "?" + form.Encode()
	}
	r := httptest.NewRequest(method, path, body)
	if method == http.MethodPost {
		r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	}
	for _, tenant := range tenants {
		r.Header.Add(TenantHeader, tenant)
	}
	w := httptest.NewRecorder()
	handler(w, r)
	return w
}

func mustHex(t *testing.T, s string) []byte {
	t.Helper()
	b, err := hex.DecodeString(s)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func TestInstantRejectsFailedBackend(t *testing.T) {
	var redirected atomic.Bool
	destination := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { redirected.Store(true) }))
	t.Cleanup(destination.Close)
	response := mustHex(t, scalarResponseHex)
	valid := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", promwire.ContentType)
		_, _ = w.Write(response)
	}))
	t.Cleanup(valid.Close)
	redirect := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, destination.URL, http.StatusTemporaryRedirect)
	}))
	t.Cleanup(redirect.Close)
	groups := backendGroups(t, types.BackendV2{
		GroupName: "replicas", Protocol: "carbonapi_v3_pb", LBMethod: "roundrobin",
		Servers: []string{valid.URL, redirect.URL},
	})
	a, err := New([]string{valid.URL, redirect.URL}, []string{"demo"}, groups)
	if err != nil {
		t.Fatal(err)
	}
	w := request(a, http.MethodGet, map[string]string{"query": "demo_temperature_celsius", "time": "1000.12"}, "demo")
	if w.Code != http.StatusInternalServerError || !strings.Contains(w.Body.String(), `"errorType":"internal"`) || redirected.Load() {
		t.Fatalf("response %d %s, redirect followed %t", w.Code, w.Body, redirected.Load())
	}
}

func TestInstantParamParsing(t *testing.T) {
	fallback := time.UnixMilli(789).In(time.Local)
	for _, tc := range []struct {
		input string
		at    int64
	}{
		{"", 789}, {"-1.1204", -1120}, {"1.1209", 1121},
		{"1970-01-01T01:00:01.120+01:00", 1120},
		{"1969-12-31T23:59:58.880Z", -1120},
	} {
		got, err := parseTime(tc.input, fallback)
		if err != nil || got.UnixMilli() != tc.at {
			t.Errorf("parseTime(%q) = %s, %v; want %d ms", tc.input, got, err, tc.at)
		}
	}
	for _, input := range []string{"NaN", "+Inf", "-Inf", "1e80", "yesterday"} {
		if _, err := parseTime(input, fallback); err == nil {
			t.Errorf("parseTime(%q) accepted invalid time", input)
		}
	}
	for _, tc := range []struct {
		input string
		want  time.Duration
	}{
		{"0.25", 250 * time.Millisecond}, {"1m500ms", time.Minute + 500*time.Millisecond}, {"0s", 0},
	} {
		got, err := parseDuration(tc.input)
		if err != nil || got != tc.want {
			t.Errorf("parseDuration(%q) = %s, %v; want %s", tc.input, got, err, tc.want)
		}
	}
	for _, input := range []string{"NaN", "+Inf", "-Inf", "1e80", "soon"} {
		if _, err := parseDuration(input); err == nil {
			t.Errorf("parseDuration(%q) accepted invalid duration", input)
		}
	}
}

func TestMergeSamplesPreservesStalenessAndBackendOrder(t *testing.T) {
	stale := math.Float64frombits(0x7ff0000000000002)
	a := []promwire.Sample{{Timestamp: 10, Value: 1}, {Timestamp: 30, Value: stale}}
	b := []promwire.Sample{{Timestamp: 10, Value: 8}, {Timestamp: 20, Value: 2}, {Timestamp: 40, Value: 4}}
	got := mergeSamples(a, b)
	want := []promwire.Sample{{Timestamp: 10, Value: 1}, {Timestamp: 20, Value: 2}, {Timestamp: 30, Value: stale}, {Timestamp: 40, Value: 4}}
	if len(got) != len(want) {
		t.Fatalf("got %+v, want %+v", got, want)
	}
	for i, p := range want {
		if got[i].Timestamp != p.Timestamp || math.Float64bits(got[i].Value) != math.Float64bits(p.Value) {
			t.Errorf("sample %d got %+v, want %+v", i, got[i], p)
		}
	}
}
