// Package promwire encodes go-carbon's sample and discovery select protocol.
package promwire

import (
	"bufio"
	"cmp"
	"encoding/binary"
	"errors"
	"io"
	"math"
	"slices"
	"sync"

	"github.com/prometheus/prometheus/model/labels"
	"github.com/prometheus/prometheus/prompb"
	"github.com/prometheus/prometheus/storage"

	"google.golang.org/protobuf/encoding/protowire"
)

const (
	maxFrameSize     = 256 << 20
	histogramVersion = 3
	xorVersion       = 5
)

var errFieldType = errors.New("invalid select wire type")

type Label struct{ Name, Value string }

type Sample struct {
	Timestamp int64
	Value     float64
	Histogram *prompb.Histogram
}

type Series struct {
	Labels       []Label
	Samples      []Sample
	XORChunks    []byte
	ChunkSamples int
	RangeOrder   []uint32

	// In-process rows can carry the reader's immutable label set and range
	// samples. Wire decoding always fills the fields above.
	LabelSet     labels.Labels
	RangeSamples storage.Samples
}

func appendBytes(b []byte, n protowire.Number, p []byte) []byte {
	return protowire.AppendBytes(protowire.AppendTag(b, n, protowire.BytesType), p)
}

func appendString(b []byte, n protowire.Number, s string) []byte {
	return protowire.AppendString(protowire.AppendTag(b, n, protowire.BytesType), s)
}

func appendInt(b []byte, n protowire.Number, v int64) []byte {
	return protowire.AppendVarint(protowire.AppendTag(b, n, protowire.VarintType), uint64(v))
}

type field struct {
	number protowire.Number
	kind   protowire.Type
	bytes  []byte
	value  uint64
}

func walk(b []byte, visit func(field) error) error {
	for len(b) > 0 {
		n, kind, size := protowire.ConsumeTag(b)
		if size < 0 {
			return protowire.ParseError(size)
		}
		b = b[size:]
		f := field{number: n, kind: kind}
		switch kind {
		case protowire.BytesType:
			f.bytes, size = protowire.ConsumeBytes(b)
		case protowire.VarintType:
			f.value, size = protowire.ConsumeVarint(b)
		case protowire.Fixed64Type:
			f.value, size = protowire.ConsumeFixed64(b)
		default:
			size = protowire.ConsumeFieldValue(n, kind, b)
		}
		if size < 0 {
			return protowire.ParseError(size)
		}
		if err := visit(f); err != nil {
			return err
		}
		b = b[size:]
	}
	return nil
}

// ReadSelectResponse reads a scalar or native histogram response one series at a time.
func ReadSelectResponse(src io.Reader, visit func(Series) error) error {
	return readResponse(src, visit, nil, false)
}

// ReadChunkSelectResponse also accepts negotiated XOR chunks.
func ReadChunkSelectResponse(src io.Reader, visit func(Series) error) error {
	return readResponse(src, visit, nil, true)
}

// ReadRangeSelectResponse accepts run lengths and mixed packed and XOR rows
// after the backend has acknowledged a range offer.
func ReadRangeSelectResponse(src io.Reader, visit func(Series) error) error {
	in := rangeResponseReaders.Get().(*bufio.Reader)
	in.Reset(src)
	defer func() {
		in.Reset(nil)
		rangeResponseReaders.Put(in)
	}()
	return readFrames(in, visit, nil, true, true)
}

var rangeResponseReaders = sync.Pool{New: func() any { return bufio.NewReader(nil) }}

// ReadLabelResponse reads one value per frame from a label discovery response.
func ReadLabelResponse(src io.Reader, visit func(string) error) error {
	return readResponse(src, nil, visit, false)
}

func readResponse(src io.Reader, series func(Series) error, value func(string) error, allowXOR bool) error {
	return readFrames(bufio.NewReader(src), series, value, allowXOR, false)
}

func readFrames(in *bufio.Reader, series func(Series) error, value func(string) error, allowXOR, pushedRange bool) error {
	tag, err := binary.ReadUvarint(in)
	if err != nil {
		return err
	}
	if tag != uint64(protowire.EncodeTag(1, protowire.VarintType)) {
		return errors.New("select response must start with its version")
	}
	v, err := binary.ReadUvarint(in)
	if err != nil {
		return err
	}
	if v != version && !(series != nil && v == histogramVersion) && !(allowXOR && v == xorVersion) {
		return errors.New("unsupported select response version")
	}
	frameField := protowire.Number(2)
	if value != nil {
		frameField = 3
	}
	for {
		tag, err := binary.ReadUvarint(in)
		if err == io.EOF {
			if v == xorVersion {
				return io.ErrUnexpectedEOF
			}
			return nil
		}
		if err != nil {
			return err
		}
		if v == xorVersion && tag == uint64(protowire.EncodeTag(4, protowire.VarintType)) {
			complete, err := binary.ReadUvarint(in)
			if err != nil {
				return err
			}
			if complete != 1 {
				return errors.New("invalid select chunk completion")
			}
			if _, err := in.ReadByte(); err != io.EOF {
				if err != nil {
					return err
				}
				return errors.New("data after select chunk completion")
			}
			return nil
		}
		if tag != uint64(protowire.EncodeTag(frameField, protowire.BytesType)) {
			return errFieldType
		}
		size, err := binary.ReadUvarint(in)
		if err != nil {
			return err
		}
		if size > maxFrameSize {
			return errors.New("select series frame too large")
		}
		frame := &io.LimitedReader{R: in, N: int64(size)}
		b, err := io.ReadAll(frame)
		if err != nil {
			return err
		}
		if frame.N != 0 {
			return io.ErrUnexpectedEOF
		}
		if value != nil {
			if err := value(string(b)); err != nil {
				return err
			}
			continue
		}
		s, err := decodeSeries(b, v, pushedRange)
		if err != nil {
			return err
		}
		if err := series(s); err != nil {
			return err
		}
	}
}

func decodeSeries(b []byte, v uint64, pushedRange bool) (Series, error) {
	var s Series
	var deltas, values []byte
	var histograms []Sample
	err := walk(b, func(f field) error {
		if f.kind != protowire.BytesType {
			return errFieldType
		}
		switch f.number {
		case 1:
			l, err := decodeLabel(f.bytes)
			if err != nil {
				return err
			}
			s.Labels = append(s.Labels, l)
		case 2:
			p, err := decodeSample(f.bytes)
			if err != nil {
				return err
			}
			if n := len(s.Samples); n > 0 && s.Samples[n-1].Timestamp >= p.Timestamp {
				return errors.New("unordered select sample timestamps")
			}
			s.Samples = append(s.Samples, p)
		case 3:
			if deltas != nil {
				return errors.New("duplicate select timestamp block")
			}
			deltas = f.bytes
		case 4:
			if values != nil {
				return errors.New("duplicate select value block")
			}
			values = f.bytes
		case 5:
			if v != histogramVersion {
				return errors.New("select histogram requires version 3")
			}
			h := new(prompb.Histogram)
			if err := h.Unmarshal(f.bytes); err != nil {
				return err
			}
			if n := len(histograms); n > 0 && histograms[n-1].Timestamp >= h.Timestamp {
				return errors.New("unordered select histogram timestamps")
			}
			histograms = append(histograms, Sample{Timestamp: h.Timestamp, Histogram: h})
		case 6:
			if v != xorVersion || len(f.bytes) == 0 || s.XORChunks != nil {
				return errors.New("invalid select XOR chunk block")
			}
			s.XORChunks = f.bytes
		case 8:
			if !pushedRange || len(f.bytes) == 0 || s.RangeOrder != nil {
				return errors.New("invalid select range order block")
			}
			for data := f.bytes; len(data) > 0; {
				n, size := protowire.ConsumeVarint(data)
				if size <= 0 || n == 0 || n > math.MaxUint32 {
					return errors.New("invalid select range order entry")
				}
				s.RangeOrder = append(s.RangeOrder, uint32(n))
				data = data[size:]
			}
		default:
			return errors.New("unsupported select series field")
		}
		return nil
	})
	if err != nil {
		return s, err
	}
	if v == xorVersion && (s.XORChunks != nil || !pushedRange) {
		if len(s.Samples) > 0 || deltas != nil || values != nil {
			return s, errors.New("mixed select sample encodings")
		}
		s.ChunkSamples, err = XORSampleCount(s.XORChunks)
		return s, err
	}
	if deltas != nil || values != nil {
		if len(s.Samples) > 0 || len(values)%8 != 0 {
			return s, errors.New("invalid packed select samples")
		}
		s.Samples, err = unpackSamples(deltas, values)
		if err != nil {
			return s, err
		}
	}
	if len(histograms) != 0 {
		s.Samples = append(s.Samples, histograms...)
		slices.SortFunc(s.Samples, func(a, b Sample) int { return cmp.Compare(a.Timestamp, b.Timestamp) })
		for i := 1; i < len(s.Samples); i++ {
			if s.Samples[i-1].Timestamp == s.Samples[i].Timestamp {
				return s, errors.New("duplicate select sample timestamp")
			}
		}
	}
	return s, nil
}

func decodeLabel(b []byte) (Label, error) {
	var l Label
	err := walk(b, func(f field) error {
		if (f.number == 1 || f.number == 2) && f.kind != protowire.BytesType {
			return errFieldType
		}
		switch f.number {
		case 1:
			l.Name = string(f.bytes)
		case 2:
			l.Value = string(f.bytes)
		}
		return nil
	})
	if err == nil && l.Name == "" {
		err = errors.New("select label has no name")
	}
	return l, err
}

func decodeSample(b []byte) (Sample, error) {
	var p Sample
	err := walk(b, func(f field) error {
		switch f.number {
		case 1:
			if f.kind != protowire.Fixed64Type {
				return errFieldType
			}
			p.Value = math.Float64frombits(f.value)
		case 2:
			if f.kind != protowire.VarintType {
				return errFieldType
			}
			p.Timestamp = int64(f.value)
		}
		return nil
	})
	return p, err
}

func unpackSamples(deltas, values []byte) ([]Sample, error) {
	samples := make([]Sample, 0, len(values)/8)
	var timestamp int64
	for len(values) > 0 {
		delta, size := protowire.ConsumeVarint(deltas)
		if size < 0 {
			return nil, protowire.ParseError(size)
		}
		at := timestamp + protowire.DecodeZigZag(delta)
		if len(samples) > 0 && at <= timestamp {
			return nil, errors.New("unordered select sample timestamps")
		}
		timestamp = at
		samples = append(samples, Sample{Timestamp: at, Value: math.Float64frombits(binary.LittleEndian.Uint64(values))})
		deltas = deltas[size:]
		values = values[8:]
	}
	if len(deltas) != 0 {
		return nil, errors.New("select timestamp/value count mismatch")
	}
	return samples, nil
}
