// Package promwire encodes go-carbon's scalar and discovery select protocol.
package promwire

import (
	"bufio"
	"encoding/binary"
	"errors"
	"io"
	"math"

	"google.golang.org/protobuf/encoding/protowire"
)

const maxFrameSize = 256 << 20

var errFieldType = errors.New("invalid select wire type")

type Label struct{ Name, Value string }

type Sample struct {
	Timestamp int64
	Value     float64
}

type Series struct {
	Labels  []Label
	Samples []Sample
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

// ReadSelectResponse reads a v1 response one series at a time.
func ReadSelectResponse(src io.Reader, visit func(Series) error) error {
	return readResponse(src, visit, nil)
}

// ReadLabelResponse reads one value per frame from a label discovery response.
func ReadLabelResponse(src io.Reader, visit func(string) error) error {
	return readResponse(src, nil, visit)
}

func readResponse(src io.Reader, series func(Series) error, value func(string) error) error {
	in := bufio.NewReader(src)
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
	if v != version {
		return errors.New("unsupported select response version")
	}
	frameField := protowire.Number(2)
	if value != nil {
		frameField = 3
	}
	for {
		tag, err := binary.ReadUvarint(in)
		if err == io.EOF {
			return nil
		}
		if err != nil {
			return err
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
		s, err := decodeSeries(b)
		if err != nil {
			return err
		}
		if err := series(s); err != nil {
			return err
		}
	}
}

func decodeSeries(b []byte) (Series, error) {
	var s Series
	var deltas, values []byte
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
		default:
			return errors.New("unsupported select series field")
		}
		return nil
	})
	if err != nil || (deltas == nil && values == nil) {
		return s, err
	}
	if len(s.Samples) > 0 || len(values)%8 != 0 {
		return s, errors.New("invalid packed select samples")
	}
	s.Samples, err = unpackSamples(deltas, values)
	return s, err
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
