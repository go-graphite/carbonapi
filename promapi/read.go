package promapi

import (
	"context"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"slices"
	"strings"

	"github.com/go-graphite/carbonapi/promapi/internal/remote"
	"github.com/golang/snappy"
	"github.com/prometheus/prometheus/model/labels"
	"github.com/prometheus/prometheus/prompb"
	"github.com/prometheus/prometheus/promql"
	"github.com/prometheus/prometheus/storage"
	"github.com/prometheus/prometheus/tsdb/chunkenc"
	"google.golang.org/protobuf/encoding/protowire"
)

const readRequestLimit = 1 << 20
const readFrameBytes = 1 << 20
const streamedReadContentType = "application/x-streamed-protobuf; proto=prometheus.ChunkedReadResponse"

func decodeReadRequest(r io.Reader, contentLength int64) (*prompb.ReadRequest, error) {
	if contentLength > readRequestLimit {
		return nil, fmt.Errorf("the request has been rejected because its size of %d bytes (compressed) exceeds the limit of %d bytes", contentLength, readRequestLimit)
	}
	compressed, err := io.ReadAll(io.LimitReader(r, readRequestLimit+1))
	if err != nil {
		return nil, fmt.Errorf("read body: %w", err)
	}
	if len(compressed) > readRequestLimit {
		return nil, fmt.Errorf("the request has been rejected because its size exceeds the limit of %d bytes", readRequestLimit)
	}
	n, err := snappy.DecodedLen(compressed)
	if err != nil {
		return nil, fmt.Errorf("getting snappy decoded length: %w", err)
	}
	if n > readRequestLimit {
		return nil, fmt.Errorf("the request has been rejected because its size of %d bytes (uncompressed) exceeds the limit of %d bytes", n, readRequestLimit)
	}
	data, err := snappy.Decode(nil, compressed)
	if err != nil {
		return nil, fmt.Errorf("decompress snappy: %w", err)
	}
	var req prompb.ReadRequest
	if err := req.Unmarshal(data); err != nil {
		return nil, err
	}
	return &req, nil
}

func readResponseType(accepted []prompb.ReadRequest_ResponseType) (prompb.ReadRequest_ResponseType, error) {
	if len(accepted) == 0 {
		return prompb.ReadRequest_SAMPLES, nil
	}
	for _, typ := range accepted {
		if typ == prompb.ReadRequest_SAMPLES || typ == prompb.ReadRequest_STREAMED_XOR_CHUNKS {
			return typ, nil
		}
	}
	return 0, fmt.Errorf("server does not support any of the requested response types: %v; supported: map[SAMPLES:{} STREAMED_XOR_CHUNKS:{}]", accepted)
}

func readMatchers(ms []*prompb.LabelMatcher) ([]*labels.Matcher, error) {
	out := make([]*labels.Matcher, 0, len(ms))
	for _, m := range ms {
		if m == nil || m.Type < prompb.LabelMatcher_EQ || m.Type > prompb.LabelMatcher_NRE {
			return nil, errors.New("invalid label matcher type")
		}
		matcher, err := labels.NewMatcher(labels.MatchType(m.Type), m.Name, m.Value)
		if err != nil {
			return nil, err
		}
		out = append(out, matcher)
	}
	return out, nil
}

func (a *API) read(w http.ResponseWriter, r *http.Request, frontend bool) {
	if r.Method != http.MethodPost {
		if frontend {
			w.WriteHeader(http.StatusMethodNotAllowed)
		} else {
			w.Header().Set("Allow", http.MethodPost)
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		}
		return
	}
	if frontend && r.Header.Get(TenantHeader) == "" {
		writeFrontendResponse(w, r, writeMissingTenant)
		return
	}
	tenant, ok := a.authorizedTenant(r)
	if !ok {
		writeUnauthorized(w)
		return
	}
	w.Header().Add("Vary", "Accept-Encoding")
	ctx, cancel := context.WithTimeout(r.Context(), a.limits.defaults().Timeout)
	defer cancel()
	req, err := decodeReadRequest(r.Body, r.ContentLength)
	if err != nil {
		if frontend {
			http.Error(w, err.Error(), http.StatusInternalServerError)
		} else {
			writeError(w, http.StatusBadRequest, "bad_data", err)
		}
		return
	}
	format, err := readResponseType(req.AcceptedResponseTypes)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	matchers := make([][]*labels.Matcher, len(req.Queries))
	for i, query := range req.Queries {
		if query == nil || query.EndTimestampMs < query.StartTimestampMs {
			http.Error(w, "invalid query time range", http.StatusBadRequest)
			return
		}
		matchers[i], err = readMatchers(query.Matchers)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		if err := a.limits.validateReadRange(query.StartTimestampMs, query.EndTimestampMs); err != nil {
			writeReadError(w, err)
			return
		}
	}
	release, err := a.admission.acquire(ctx, tenant)
	if err != nil {
		switch {
		case errors.Is(err, errQueryQueueFull):
			writeAdmissionError(w, err, false)
		case errors.Is(err, context.DeadlineExceeded):
			http.Error(w, queuedQueryTimeout, http.StatusServiceUnavailable)
		default:
			writeReadError(w, err)
		}
		return
	}
	defer release()
	remaining := a.limits.defaults().MaxSamples
	q := queryable{tenant: tenant, backends: a.backends, limits: a.limits,
		remoteRead: true, readSamplesLeft: &remaining}
	if format == prompb.ReadRequest_STREAMED_XOR_CHUNKS {
		q.readXOR = true
		serveReadStream(w, r.WithContext(ctx), q, req, matchers)
		return
	}
	resp := prompb.ReadResponse{Results: make([]*prompb.QueryResult, len(req.Queries))}
	for i, query := range req.Queries {
		result := &prompb.QueryResult{}
		err = selectRead(ctx, q, query, matchers[i], func(s storage.Series, mint, maxt int64) error {
			ts, err := readSampleSeries(ctx, s, mint, maxt)
			if err == nil {
				result.Timeseries = append(result.Timeseries, ts)
			}
			return err
		})
		if err != nil {
			writeReadError(w, err)
			return
		}
		resp.Results[i] = result
	}
	data, err := marshalReadSamples(&resp)
	if err != nil {
		writeReadError(w, err)
		return
	}
	encoded := snappy.Encode(nil, data)
	if err := ctx.Err(); err != nil {
		writeReadError(w, err)
		return
	}
	w.Header().Set("Content-Type", "application/x-protobuf")
	w.Header().Set("Content-Encoding", "snappy")
	_, _ = w.Write(encoded)
}

func selectRead(ctx context.Context, q queryable, query *prompb.Query, matchers []*labels.Matcher, emit func(storage.Series, int64, int64) error) error {
	mint, maxt := query.StartTimestampMs, query.EndTimestampMs
	if hints := query.Hints; hints != nil {
		if hints.StartMs > 0 {
			mint = hints.StartMs
		}
		if hints.EndMs > 0 {
			maxt = hints.EndMs
		}
	}
	if mint > maxt {
		return nil
	}
	if err := q.limits.validateReadRange(mint, maxt); err != nil {
		return err
	}
	qr, err := q.Querier(mint, maxt)
	if err != nil {
		return err
	}
	defer qr.Close()
	ss := qr.Select(ctx, true, nil, matchers...)
	for ss.Next() {
		if err := emit(ss.At(), mint, maxt); err != nil {
			return err
		}
	}
	return ss.Err()
}

func readSampleSeries(ctx context.Context, s storage.Series, mint, maxt int64) (*prompb.TimeSeries, error) {
	ts := &prompb.TimeSeries{Labels: prompb.FromLabels(s.Labels(), nil)}
	it := s.Iterator(nil)
	for typ := it.Seek(mint); typ != chunkenc.ValNone; typ = it.Next() {
		t := it.AtT()
		if t > maxt {
			break
		}
		if (len(ts.Samples)+len(ts.Histograms))%1024 == 0 {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
		}
		switch typ {
		case chunkenc.ValFloat:
			_, v := it.At()
			ts.Samples = append(ts.Samples, prompb.Sample{Timestamp: t, Value: v})
		case chunkenc.ValHistogram:
			_, h := it.AtHistogram(nil)
			ts.Histograms = append(ts.Histograms, prompb.FromIntHistogram(t, h))
		case chunkenc.ValFloatHistogram:
			_, h := it.AtFloatHistogram(nil)
			ts.Histograms = append(ts.Histograms, prompb.FromFloatHistogram(t, h))
		}
	}
	return ts, it.Err()
}

// Generated proto3 encoders treat both signs of zero as the default. Write
// the fixed64 explicitly when a series contains a negative zero.
func marshalReadSamples(resp *prompb.ReadResponse) ([]byte, error) {
	for _, result := range resp.Results {
		for _, series := range result.Timeseries {
			for _, s := range series.Samples {
				if math.Float64bits(s.Value) == 1<<63 {
					return marshalReadSamplesWithSignedZero(resp)
				}
			}
		}
	}
	return resp.Marshal()
}

func marshalReadSamplesWithSignedZero(resp *prompb.ReadResponse) ([]byte, error) {
	var out, rows, series, sample, tail []byte
	for _, result := range resp.Results {
		rows = rows[:0]
		for _, ts := range result.Timeseries {
			var err error
			series, err = marshalReadField(series, &prompb.TimeSeries{Labels: ts.Labels})
			if err != nil {
				return nil, err
			}
			for _, s := range ts.Samples {
				sample = sample[:0]
				if bits := math.Float64bits(s.Value); bits != 0 {
					sample = protowire.AppendFixed64(protowire.AppendTag(sample, 1, protowire.Fixed64Type), bits)
				}
				sample = appendProtoInt(sample, 2, s.Timestamp)
				series = appendProtoMessage(series, 2, sample)
			}
			for i := range ts.Histograms {
				tail, err = marshalReadField(tail, &ts.Histograms[i])
				if err != nil {
					return nil, err
				}
				series = appendProtoMessage(series, 4, tail)
			}
			rows = appendProtoMessage(rows, 1, series)
		}
		out = appendProtoMessage(out, 1, rows)
	}
	return out, nil
}

func marshalReadField(dst []byte, message interface {
	Size() int
	MarshalToSizedBuffer([]byte) (int, error)
}) ([]byte, error) {
	size := message.Size()
	dst = slices.Grow(dst[:0], size)[:size]
	_, err := message.MarshalToSizedBuffer(dst)
	return dst, err
}

func writeReadError(w http.ResponseWriter, err error) {
	code := http.StatusInternalServerError
	var limit *queryLimitError
	var samples promql.ErrTooManySamples
	var fetched fetchedSeriesLimitError
	var status *selectHTTPError
	switch {
	case errors.As(err, &limit):
		code = limit.code
	case errors.As(err, &samples), errors.As(err, &fetched):
		code = http.StatusUnprocessableEntity
	case errors.Is(err, context.DeadlineExceeded), errors.As(err, &status) &&
		status.code == http.StatusGatewayTimeout && status.message == backendQueryTimeout:
		code, err = http.StatusServiceUnavailable, promql.ErrQueryTimeout("query execution")
	case errors.Is(err, context.Canceled):
		code = 499
	}
	http.Error(w, err.Error(), code)
}

func serveReadStream(w http.ResponseWriter, r *http.Request, q queryable, req *prompb.ReadRequest, matchers [][]*labels.Matcher) {
	flusher, ok := w.(http.Flusher)
	if !ok {
		http.Error(w, "internal http.ResponseWriter does not implement http.Flusher interface", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", streamedReadContentType)
	var out io.Writer = w
	var compressed *encodingWriter
	if minimum := gzipMinimum(strings.Join(r.Header.Values("Accept-Encoding"), ",")); minimum != 0 {
		compressed = &encodingWriter{ResponseWriter: w, encoding: "gzip", minimum: minimum}
		out = compressed
	}
	started := false
	writeFrame := func(data []byte) error {
		started = true
		if err := remote.WriteFrame(out, data); err != nil {
			return err
		}
		if compressed == nil {
			flusher.Flush()
		}
		return nil
	}
	for i, query := range req.Queries {
		err := selectRead(r.Context(), q, query, matchers[i], func(s storage.Series, mint, maxt int64) error {
			return streamReadSeries(r.Context(), writeFrame, int64(i), s, mint, maxt)
		})
		if err != nil {
			if started {
				// A clean EOF would let a client accept an incomplete read.
				panic(http.ErrAbortHandler)
			}
			w.Header().Del("Content-Type")
			writeReadError(w, err)
			return
		}
	}
	if compressed != nil {
		if err := compressed.finish(); err != nil {
			panic(http.ErrAbortHandler)
		}
	}
	flusher.Flush()
}

type readBoundedSeries struct {
	storage.Series
	ctx        context.Context
	mint, maxt int64
}

func (s readBoundedSeries) Iterator(chunkenc.Iterator) chunkenc.Iterator {
	return &readBoundedIterator{Iterator: s.Series.Iterator(nil), ctx: s.ctx, mint: s.mint, maxt: s.maxt}
}

type readBoundedIterator struct {
	chunkenc.Iterator
	ctx        context.Context
	mint, maxt int64
	count      int
}

func (it *readBoundedIterator) Next() chunkenc.ValueType {
	if it.count%1024 == 0 && it.ctx.Err() != nil {
		return chunkenc.ValNone
	}
	var typ chunkenc.ValueType
	if it.count == 0 && it.mint != math.MinInt64 {
		typ = it.Iterator.Seek(it.mint)
	} else {
		typ = it.Iterator.Next()
	}
	it.count++
	if typ != chunkenc.ValNone && it.Iterator.AtT() > it.maxt {
		return chunkenc.ValNone
	}
	return typ
}

func (it *readBoundedIterator) Err() error {
	if it.ctx.Err() != nil {
		return it.ctx.Err()
	}
	return it.Iterator.Err()
}

func streamReadSeries(ctx context.Context, writeFrame func([]byte) error, index int64, s storage.Series, mint, maxt int64) error {
	series := &prompb.ChunkedSeries{Labels: prompb.FromLabels(s.Labels(), nil)}
	response := prompb.ChunkedReadResponse{QueryIndex: index, ChunkedSeries: []*prompb.ChunkedSeries{series}}
	budget := readFrameBytes
	for _, l := range series.Labels {
		budget -= l.Size()
	}
	remaining := budget
	iter := storage.NewSeriesToChunkEncoder(readBoundedSeries{Series: s, ctx: ctx, mint: mint, maxt: maxt}).Iterator(nil)
	var data []byte
	for next := iter.Next(); next; {
		if err := ctx.Err(); err != nil {
			return err
		}
		chunk := iter.At()
		p := prompb.Chunk{MinTimeMs: chunk.MinTime, MaxTimeMs: chunk.MaxTime,
			Type: prompb.Chunk_Encoding(chunk.Chunk.Encoding()), Data: chunk.Chunk.Bytes()}
		series.Chunks = append(series.Chunks, p)
		remaining -= p.Size()
		next = iter.Next()
		if remaining > 0 && next {
			continue
		}
		size := response.Size()
		if cap(data) < size {
			data = make([]byte, size)
		} else {
			data = data[:size]
		}
		if _, err := response.MarshalToSizedBuffer(data); err != nil {
			return err
		}
		if err := writeFrame(data); err != nil {
			return err
		}
		series.Chunks = series.Chunks[:0]
		remaining = budget
	}
	return iter.Err()
}
