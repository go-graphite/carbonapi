package promapi

import (
	"encoding/binary"
	"math"
	"net/http"
	"strings"
	"testing"

	"github.com/go-graphite/carbonapi/promapi/internal/promwire"
	"github.com/prometheus/prometheus/prompb"
	"github.com/prometheus/prometheus/tsdb/chunkenc"
	"google.golang.org/protobuf/encoding/protowire"
)

func TestRemoteReadNegotiatedSelectChunks(t *testing.T) {
	fixture := readFixture(true)
	samples := fixture[0].Samples
	var chunks []byte
	for offset := 0; offset < len(samples); offset += 2 {
		chunk := chunkenc.NewXORChunk()
		app, err := chunk.Appender()
		if err != nil {
			t.Fatal(err)
		}
		for _, s := range samples[offset : offset+2] {
			app.Append(0, s.Timestamp, s.Value)
		}
		chunks = binary.AppendUvarint(chunks, uint64(len(chunk.Bytes())))
		chunks = append(chunks, chunk.Bytes()...)
	}
	label := protowire.AppendString([]byte{0x0a}, "__name__")
	label = protowire.AppendString(append(label, 0x12), "demo_float")
	frame := protowire.AppendBytes([]byte{0x0a}, label)
	frame = protowire.AppendBytes(append(frame, 0x32), chunks)
	body := protowire.AppendBytes([]byte{0x08, 5, 0x12}, frame)
	query := fixtureQuery(1000, 4000, "demo_float")
	request := encodeReadFixture(t, &prompb.ReadRequest{Queries: []*prompb.Query{query},
		AcceptedResponseTypes: []prompb.ReadRequest_ResponseType{prompb.ReadRequest_STREAMED_XOR_CHUNKS}})
	for _, tc := range []struct {
		name   string
		finish []byte
		limit  int
		status int
	}{
		{"complete", []byte{0x20, 1}, 4, 200},
		{"sample budget", []byte{0x20, 1}, 3, 422},
		{"truncated", nil, 4, 500},
		{"trailing data", []byte{0x20, 1, 0x20, 1}, 4, 500},
	} {
		t.Run(tc.name, func(t *testing.T) {
			mux := routedReadTestAPI(t, QueryLimits{MaxSamples: tc.limit}, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path != "/prom/v1/select" || r.Header.Get("X-Prom-Select-Chunks") != "xor" {
					t.Errorf("unexpected select negotiation: %s %v", r.URL.Path, r.Header)
				}
				w.Header().Set("Content-Type", promwire.ContentType)
				_, _ = w.Write(body)
				_, _ = w.Write(tc.finish)
			}))
			w := invokeRead(mux, "/api/v1/read", request, "")
			if w.Code != tc.status {
				t.Fatalf("got %d %q, want %d", w.Code, w.Body, tc.status)
			}
			if w.Code == http.StatusOK {
				want := &prompb.ReadResponse{Results: []*prompb.QueryResult{{Timeseries: []*prompb.TimeSeries{&fixture[0]}}}}
				equalRemoteRead(t, decodeRemoteResponse(t, w.Header(), w.Body.Bytes(), 1), want)
			} else if w.Code == 422 && !strings.Contains(w.Body.String(), "too many samples") {
				t.Fatal(w.Body.String())
			}
		})
	}
	it := &xorIterator{}
	it.reset(chunks)
	if typ := it.Seek(2000); typ != chunkenc.ValFloat {
		t.Fatal(typ, it.Err())
	}
	if ts, v := it.At(); ts != 2000 || math.Float64bits(v) != 1<<63 {
		t.Fatalf("seek got timestamp %d, value bits %016x", ts, math.Float64bits(v))
	}
}
