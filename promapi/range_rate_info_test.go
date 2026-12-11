package promapi

import (
	"bytes"
	"crypto/ed25519"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/go-graphite/carbonapi/promapi/internal/promwire"
	"github.com/prometheus/prometheus/model/labels"
	"google.golang.org/protobuf/encoding/protowire"
)

func TestStrictRangeRateInfoDifferential(t *testing.T) {
	key := ed25519.NewKeyFromSeed(make([]byte, ed25519.SeedSize))
	pub := hex.EncodeToString(key.Public().(ed25519.PublicKey))
	var points []promwire.Sample
	for ts := int64(6500); ts <= 12000; ts += 500 {
		points = append(points, promwire.Sample{Timestamp: ts, Value: 7})
	}
	data := []engineFixtureSeries{
		{metric: "demo_alpha", labels: []promwire.Label{{Name: "group", Value: "a"}}, points: points},
		{metric: "demo_beta", labels: []promwire.Label{{Name: "group", Value: "b"}}, points: points},
	}
	raw := func(w http.ResponseWriter, body []byte, names []string) {
		window, err := decodeFixtureWindow(body)
		if err != nil {
			t.Error(err)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		// Pass the selected metrics to the existing fixture encoder in its
		// equality form, including both names for the regexp case.
		var projected []promwire.Matcher
		for _, name := range names {
			projected = append(projected, promwire.Matcher{Name: labels.MetricName, Value: name, Type: "="})
		}
		_, _ = w.Write(encodeEngineFixture(data, promwire.EncodeSelectRequest(promwire.SelectRequest{Matchers: projected}), window))
	}
	var offers, hinted, reads atomic.Int32
	fixture := func(token, tamper bool) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			body, err := io.ReadAll(r.Body)
			if err != nil {
				t.Error(err)
				return
			}
			var names []string
			for _, row := range data {
				if bytes.Contains(body, []byte(row.metric)) {
					names = append(names, row.metric)
				}
			}
			w.Header().Set("Content-Type", promwire.ContentType)
			w.Header().Set(selectCapabilitiesHeader, "range-groups")
			if token {
				w.Header().Add(selectCapabilitiesHeader, "range-rate-info")
				w.Header().Set(selectRangePublicKeyHeader, pub)
			}
			if r.Header.Get(selectAggregateHeader) != selectRangeMode {
				reads.Add(1)
				raw(w, body, names)
				return
			}
			offers.Add(1)
			fields := rangeRateFixtureFields(t, body)
			if fields[29] == 0 {
				raw(w, body, names)
				return
			}
			hinted.Add(1)
			if fields[21] == 0 || len(names) == 0 {
				t.Error("expected a grouped offer with source names")
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			var result []promwire.Sample
			for ts := fields[14]; ts <= fields[15]; ts += max(1, fields[9]) {
				result = append(result, promwire.Sample{Timestamp: ts, Value: 0})
			}
			window, err := decodeFixtureWindow(body)
			if err != nil {
				t.Error(err)
				return
			}
			numSamples := 0
			for _, point := range points {
				if point.Timestamp >= window.start && point.Timestamp <= window.end {
					numSamples++
				}
			}
			samples := len(names) * numSamples
			digest := newRangeRateInfoDigest(body, true, len(names), samples, len(names))
			for _, name := range names {
				digest.writeString(name)
			}
			reply := []byte{8, 5}
			for i, name := range names {
				group := "a"
				if name == "demo_beta" {
					group = "b"
				}
				rank := uint32(i + 1)
				row := &rangeResultSeries{
					series: series{labels: labels.FromStrings("group", group), samples: result},
					order:  []uint32{rank, uint32(len(result))}, points: len(result),
				}
				if _, err := digest.addRow(t.Context(), row, nil); err != nil {
					t.Error(err)
					return
				}
				reply = fixtureBytes(reply, 2, testRangeRow(t, group, result, rank, true))
			}
			if tamper {
				names[0] = "demo_tampered"
			}
			for _, name := range names {
				w.Header().Add(selectRangeRateInfoHeader, base64.RawURLEncoding.EncodeToString([]byte(name)))
			}
			w.Header().Set(selectAggregateHeader, selectRangeMode)
			w.Header().Set(selectAggregateCountsHeader, fmt.Sprintf("%d %d", len(names), samples))
			w.Header().Set(selectRangeSignatureHeader, hex.EncodeToString(ed25519.Sign(key, digest.hash.Sum(nil))))
			_, _ = w.Write(append(reply, 32, 1))
		}
	}
	ordinary := selectDemandMux(t, fixture(false, false), 10)
	enhanced := selectDemandMux(t, fixture(true, false), 0)
	server := httptest.NewServer(fixture(true, false))
	t.Cleanup(server.Close)
	localAPI, err := NewWithBackendTransport(server.URL, server.Client().Transport, []string{"demo"}, 0,
		DiscoveryOptions{}, QueryLimits{MaxSamples: math.MaxInt}, FrontendOptions{Engine: "strict"})
	if err != nil {
		t.Fatal(err)
	}
	local := http.NewServeMux()
	localAPI.RegisterQueries(local, "")
	oldBackend := selectDemandMux(t, fixture(false, false), 0)
	tampered := selectDemandMux(t, fixture(true, true), 0)
	stock := demandTestAPI(t, "prometheus", 0, fixture(false, false))
	stockMux := http.NewServeMux()
	stock.RegisterQueries(stockMux, "")

	query := func(expression string) engineRouteRequest {
		return engineRouteRequest{endpoint: "query_range", params: url.Values{
			"query": {expression}, "start": {"10"}, "end": {"12"}, "step": {"1"},
		}}
	}
	for _, mux := range []*http.ServeMux{enhanced, local, oldBackend, tampered} {
		if got := query("demo_alpha").serve(mux); got.Code != http.StatusOK {
			t.Fatalf("warmup: %d %s", got.Code, got.Body)
		}
	}
	for _, tc := range []struct {
		name, expression string
		wantOffers       int32
		wantNames        []string
	}{
		{"equality", "sum by (group) (rate(demo_alpha[2s]))", 1, []string{"demo_alpha"}},
		{"regex", `sum by (group) (increase({__name__=~"demo_alpha|demo_beta"}[2s]))`, 1, []string{"demo_alpha", "demo_beta"}},
		{"nested and deduplicated", "abs(sum by (group) (rate(demo_alpha[2s]))) +\n sum by (group) (increase(demo_alpha[2s]))", 2, []string{"demo_alpha"}},
		{"multiple selectors", "sum by (group) (rate(demo_beta[2s])) + ignoring(group)\n sum by (group) (increase(demo_alpha[2s]))", 2, []string{"demo_alpha", "demo_beta"}},
		{"subquery", "max_over_time((sum by (group) (rate(demo_alpha[2s])))[2s:1s])", 1, []string{"demo_alpha"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req := query(tc.expression)
			want := req.serve(ordinary)
			stockResult := req.serve(stockMux)
			readInfos := func(resultBody []byte) []string {
				t.Helper()
				var response struct{ Infos []string }
				if err := json.Unmarshal(resultBody, &response); err != nil {
					t.Fatal(err)
				}
				return response.Infos
			}
			wantInfos := readInfos(want.Body.Bytes())
			if stockResult.Code != http.StatusOK || want.Code != http.StatusOK ||
				!slices.Equal(wantInfos, readInfos(stockResult.Body.Bytes())) || len(wantInfos) != len(tc.wantNames) {
				t.Fatalf("ordinary %d %s, stock %d %s", want.Code, want.Body, stockResult.Code, stockResult.Body)
			}
			for i, name := range tc.wantNames {
				if !strings.Contains(wantInfos[i], "metric might not be a counter") || !strings.Contains(wantInfos[i], fmt.Sprintf("%q (", name)) {
					t.Fatalf("missing positioned info for %s: %v", name, wantInfos)
				}
			}
			for _, item := range []struct {
				name string
				mux  *http.ServeMux
				hint bool
			}{{"enhanced", enhanced, true}, {"explicit transport", local, true}, {"without token", oldBackend, false}} {
				startOffers, startHints, startReads := offers.Load(), hinted.Load(), reads.Load()
				got := req.serve(item.mux)
				if got.Code != want.Code || !bytes.Equal(got.Body.Bytes(), want.Body.Bytes()) {
					t.Fatalf("%s: %d %s, want %d %s", item.name, got.Code, got.Body, want.Code, want.Body)
				}
				if offers.Load()-startOffers != tc.wantOffers || (hinted.Load()-startHints == tc.wantOffers) != item.hint ||
					reads.Load() != startReads {
					t.Fatalf("%s: offers %d, hints %d, ordinary reads %d", item.name,
						offers.Load()-startOffers, hinted.Load()-startHints, reads.Load()-startReads)
				}
			}
		})
	}
	req := query("sum by (group) (rate(demo_alpha[2s]))")
	want := req.serve(ordinary)
	startHints, startReads := hinted.Load(), reads.Load()
	got := req.serve(tampered)
	if got.Code != want.Code || !bytes.Equal(got.Body.Bytes(), want.Body.Bytes()) ||
		hinted.Load() != startHints+1 || reads.Load() != startReads+1 {
		t.Fatalf("tampered name was not replaced by ordinary evaluation: %d %s, want %d %s", got.Code, got.Body, want.Code, want.Body)
	}
}

func rangeRateFixtureFields(t *testing.T, data []byte) map[protowire.Number]int64 {
	t.Helper()
	fields := make(map[protowire.Number]int64)
	for len(data) > 0 {
		num, typ, size := protowire.ConsumeTag(data)
		if size < 0 {
			t.Error("invalid offer tag")
			return nil
		}
		data = data[size:]
		if typ == protowire.VarintType {
			value, _ := protowire.ConsumeVarint(data)
			fields[num] = int64(value)
		}
		size = protowire.ConsumeFieldValue(num, typ, data)
		if size < 0 {
			t.Error("invalid offer field")
			return nil
		}
		data = data[size:]
	}
	return fields
}
