package promapi

import (
	"bytes"
	"io"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/go-graphite/carbonapi/promapi/internal/promwire"
)

func TestStrictJoinKeyDemand(t *testing.T) {
	data := engineCompatData()
	for _, key := range []string{"clean", "unmatched"} {
		data = append(data, engineFixtureSeries{
			metric: "demo_join_total", labels: []promwire.Label{{Name: "key", Value: key}},
			points: []promwire.Sample{
				{Timestamp: 9500, Value: 8},
				{Timestamp: 10000, Value: 0},
				{Timestamp: 11000, Value: 2},
			},
		})
	}
	for _, tc := range []struct {
		name, expression, key, rightMetric string
		copyReplica                        bool
		status                             int
	}{
		{"match with unused duplicate", "demo_many * on (key) group_left (replica) demo_one", "clean", "demo_one", true, http.StatusOK},
		{"matched duplicate", "demo_conflict * on (key) group_left (replica) demo_one", "used", "demo_one", false, http.StatusUnprocessableEntity},
		{"enclosing and operand aggregation", "sum(demo_many * on (key) sum by (key) (demo_one))", "clean", "demo_one", false, http.StatusOK},
		{"ordered counter reset", "demo_many * on (key) rate(demo_join_total[2s])", "clean", "demo_join_total", false, http.StatusOK},
	} {
		t.Run(tc.name, func(t *testing.T) {
			request := strictFixtureRequest("", "query", tc.expression)
			raw := engineFixtureBackend(t, data)
			want := request.serve(selectDemandMux(t, raw, 10))
			if want.Code != tc.status || tc.status == http.StatusOK && strings.Contains(want.Body.String(), `"result":[]`) {
				t.Fatalf("local result %d %s", want.Code, want.Body)
			}
			for _, advertise := range []bool{false, true} {
				var peers, filtered atomic.Int32
				handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					body, err := io.ReadAll(r.Body)
					if err != nil {
						t.Error(err)
						return
					}
					r.Body = io.NopCloser(bytes.NewReader(body))
					peerBit := promwire.EncodeSelectRequest(promwire.SelectRequest{JoinPeer: true})
					legacy := promwire.EncodeSelectRequest(promwire.SelectRequest{})
					if bytes.HasSuffix(body, peerBit[len(legacy):]) {
						peers.Add(1)
						if advertise {
							w.Header().Set(selectCapabilitiesHeader, "join-keys")
							w.Header().Set(selectJoinPeerHeader, "1")
						}
					}
					// Validate the full field encoding, including the tuple length.
					tuple := string([]byte{byte(len(tc.key))}) + tc.key
					joinKey := promwire.EncodeSelectRequest(promwire.SelectRequest{JoinLabels: []string{"key"}, JoinKeys: []string{tuple}})
					if bytes.Contains(body, joinKey[len(legacy):]) {
						filtered.Add(1)
						var kept []engineFixtureSeries
						for _, row := range data {
							if row.metric != tc.rightMetric {
								continue
							}
							for _, label := range row.labels {
								if label.Name == "key" && label.Value == tc.key {
									kept = append(kept, row)
								}
							}
						}
						engineFixtureBackend(t, kept).ServeHTTP(w, r)
						return
					}
					raw.ServeHTTP(w, r)
				})
				got := request.serve(selectDemandMux(t, handler, 0))
				if got.Code != want.Code || got.Body.String() != want.Body.String() {
					t.Fatalf("negotiated=%t returned %d %s, local result %d %s", advertise, got.Code, got.Body, want.Code, want.Body)
				}
				if tc.copyReplica && !strings.Contains(got.Body.String(), `"replica":"a"`) {
					t.Fatalf("missing included label in %s", got.Body)
				}
				if peers.Load() != 1 || (filtered.Load() == 1) != advertise {
					t.Fatalf("unexpected request counts with capability %t: %d peer reads, %d filtered", advertise, peers.Load(), filtered.Load())
				}
			}
		})
	}
}
