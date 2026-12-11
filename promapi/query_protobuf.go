package promapi

import (
	"math"

	"github.com/munnerz/goautoneg"
	"github.com/prometheus/prometheus/model/histogram"
	"github.com/prometheus/prometheus/model/labels"
	"github.com/prometheus/prometheus/promql"
	"github.com/prometheus/prometheus/promql/parser"
	"google.golang.org/protobuf/encoding/protowire"
)

const mimirQueryProtobuf = "application/vnd.mimir.queryresponse+protobuf"

type queryFormat uint8

const (
	queryJSON queryFormat = iota
	queryProtobuf
	queryUnsupported
)

func negotiateQueryFormat(accept string) queryFormat {
	if accept == "" {
		return queryJSON
	}
	for _, clause := range goautoneg.ParseAccept(accept) {
		if !(clause.Q > 0 && clause.Q <= 1) {
			continue
		}
		if clause.Type == "*" && clause.SubType == "*" {
			return queryJSON
		}
		if clause.Type != "application" {
			continue
		}
		switch clause.SubType {
		case "*", "json":
			return queryJSON
		case "vnd.mimir.queryresponse+protobuf":
			return queryProtobuf
		}
	}
	return queryUnsupported
}

// The field numbers follow Mimir's mimirpb.QueryResponse wire schema. The
// PromQL result retains the raw native histograms needed by remote rulers.
func marshalQueryProtobuf(value parser.Value, warnings, infos []string) []byte {
	var result []byte
	var field protowire.Number
	switch v := value.(type) {
	case promql.String:
		field = 4
		if v.V != "" {
			result = appendProtoString(result, 1, v.V)
		}
		result = appendProtoInt(result, 2, v.T)
	case promql.Vector:
		field = 5
		var sample []byte
		for _, s := range v {
			if s.H == nil {
				sample = appendProtoMetric(sample[:0], s.Metric)
				sample = appendProtoFloat(sample, 2, s.F)
				sample = appendProtoInt(sample, 3, s.T)
				result = appendProtoMessage(result, 1, sample)
			}
		}
		var hist []byte
		for _, s := range v {
			if s.H != nil {
				sample = appendProtoMetric(sample[:0], s.Metric)
				hist = appendProtoHistogram(hist[:0], s.H)
				sample = appendProtoMessage(sample, 2, hist)
				sample = appendProtoInt(sample, 3, s.T)
				result = appendProtoMessage(result, 2, sample)
			}
		}
	case promql.Scalar:
		field = 6
		result = appendProtoPoint(result, v.T, v.V)
	case promql.Matrix:
		field = 7
		var series, point, hist []byte
		for _, s := range v {
			series = appendProtoMetric(series[:0], s.Metric)
			for _, p := range s.Floats {
				point = appendProtoPoint(point[:0], p.T, p.F)
				series = appendProtoMessage(series, 2, point)
			}
			for _, p := range s.Histograms {
				point = point[:0]
				if p.H != nil {
					hist = appendProtoHistogram(hist[:0], p.H)
					point = appendProtoMessage(point, 1, hist)
				}
				point = appendProtoInt(point, 2, p.T)
				series = appendProtoMessage(series, 3, point)
			}
			result = appendProtoMessage(result, 1, series)
		}
	}
	out := make([]byte, 0, len(result)+8)
	out = appendProtoInt(out, 1, 1)
	if field != 0 {
		out = appendProtoMessage(out, field, result)
	}
	for _, s := range warnings {
		out = appendProtoString(out, 8, s)
	}
	for _, s := range infos {
		out = appendProtoString(out, 9, s)
	}
	return out
}

func appendProtoPoint(b []byte, t int64, f float64) []byte {
	return appendProtoInt(appendProtoFloat(b, 1, f), 2, t)
}

func appendProtoMetric(b []byte, metric labels.Labels) []byte {
	metric.Range(func(l labels.Label) {
		b = appendProtoString(b, 1, l.Name)
		b = appendProtoString(b, 1, l.Value)
	})
	return b
}

func appendProtoHistogram(b []byte, h *histogram.FloatHistogram) []byte {
	b = appendProtoFloat(b, 2, h.Count)
	b = appendProtoFloat(b, 3, h.Sum)
	b = appendProtoInt(b, 4, int64(protowire.EncodeZigZag(int64(h.Schema))))
	b = appendProtoFloat(b, 5, h.ZeroThreshold)
	b = appendProtoFloat(b, 7, h.ZeroCount)
	b = appendProtoSpans(b, 8, h.NegativeSpans)
	b = appendProtoFloats(b, 10, h.NegativeBuckets)
	b = appendProtoSpans(b, 11, h.PositiveSpans)
	b = appendProtoFloats(b, 13, h.PositiveBuckets)
	b = appendProtoInt(b, 14, int64(h.CounterResetHint))
	return appendProtoFloats(b, 16, h.CustomValues)
}

func appendProtoSpans(b []byte, n protowire.Number, spans []histogram.Span) []byte {
	var scratch [12]byte
	for _, s := range spans {
		span := appendProtoInt(scratch[:0], 1, int64(protowire.EncodeZigZag(int64(s.Offset))))
		span = appendProtoInt(span, 2, int64(s.Length))
		b = appendProtoMessage(b, n, span)
	}
	return b
}

func appendProtoFloats(b []byte, n protowire.Number, values []float64) []byte {
	if len(values) != 0 {
		b = protowire.AppendTag(b, n, protowire.BytesType)
		b = protowire.AppendVarint(b, uint64(8*len(values)))
		for _, v := range values {
			b = protowire.AppendFixed64(b, math.Float64bits(v))
		}
	}
	return b
}

func appendProtoInt(b []byte, n protowire.Number, v int64) []byte {
	if v != 0 {
		b = protowire.AppendVarint(protowire.AppendTag(b, n, protowire.VarintType), uint64(v))
	}
	return b
}

func appendProtoFloat(b []byte, n protowire.Number, v float64) []byte {
	if v != 0 {
		b = protowire.AppendFixed64(protowire.AppendTag(b, n, protowire.Fixed64Type), math.Float64bits(v))
	}
	return b
}

func appendProtoString(b []byte, n protowire.Number, s string) []byte {
	return protowire.AppendString(protowire.AppendTag(b, n, protowire.BytesType), s)
}

func appendProtoMessage(b []byte, n protowire.Number, data []byte) []byte {
	return protowire.AppendBytes(protowire.AppendTag(b, n, protowire.BytesType), data)
}
