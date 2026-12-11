package promapi

import (
	"encoding/json"
	"errors"
	"math"
	"net/http"
	"strconv"

	jsoniter "github.com/json-iterator/go"
	"github.com/prometheus/prometheus/model/histogram"
	"github.com/prometheus/prometheus/model/labels"
	"github.com/prometheus/prometheus/promql"
	"github.com/prometheus/prometheus/promql/parser"
)

var unescapedQueryLabels = jsoniter.Config{EscapeHTML: false}.Froze()

func vectorJSON(v promql.Vector, frontend bool) json.RawMessage {
	b := []byte{'['}
	var stream *jsoniter.Stream
	if !frontend {
		stream = jsoniter.NewStream(unescapedQueryLabels, nil, 0)
	}
	for i, s := range v {
		if i > 0 {
			b = append(b, ',')
		}
		b = appendMetric(b, s.Metric, stream)
		if s.H == nil {
			b = append(b, `,"value":`...)
			b = appendPoint(b, s.T, s.F, frontend, frontend)
		} else {
			b = append(b, `,"histogram":`...)
			b = appendHistogramPoint(b, s.T, s.H, frontend)
		}
		b = append(b, '}')
	}
	return append(b, ']')
}

func matrixJSON(m promql.Matrix, frontend bool) json.RawMessage {
	b := []byte{'['}
	stream := jsoniter.NewStream(unescapedQueryLabels, nil, 0)
	for i, s := range m {
		if i > 0 {
			b = append(b, ',')
		}
		b = appendMetric(b, s.Metric, stream)
		if len(s.Floats) > 0 {
			b = append(b, `,"values":[`...)
			for j, p := range s.Floats {
				if j > 0 {
					b = append(b, ',')
				}
				b = appendPoint(b, p.T, p.F, false, frontend)
			}
			b = append(b, ']')
		}
		if len(s.Histograms) > 0 {
			b = append(b, `,"histograms":[`...)
			for j, p := range s.Histograms {
				if j > 0 {
					b = append(b, ',')
				}
				b = appendHistogramPoint(b, p.T, p.H, frontend)
			}
			b = append(b, ']')
		}
		b = append(b, '}')
	}
	return append(b, ']')
}

func appendHistogramPoint(b []byte, at int64, h *histogram.FloatHistogram, frontend bool) []byte {
	b = append(b, '[')
	if frontend {
		b = strconv.AppendFloat(b, float64(at)/1000, 'f', -1, 64)
	} else {
		b = appendMillis(b, at)
	}
	b = append(b, `,{"count":`...)
	count, sum := h.Count, h.Sum
	if frontend {
		if count == 0 {
			count = 0
		}
		if sum == 0 {
			sum = 0
		}
		if h.ZeroThreshold == 0 && math.Signbit(h.ZeroThreshold) {
			normalized := *h
			normalized.ZeroThreshold = 0
			h = &normalized
		}
	}
	b = appendQuotedFloat(b, count, frontend)
	b = appendQuotedFloat(append(b, `,"sum":`...), sum, frontend)
	found := false
	it := h.AllBucketIterator()
	for it.Next() {
		bucket := it.At()
		if bucket.Count == 0 {
			continue
		}
		if found {
			b = append(b, ',')
		} else {
			b = append(b, `,"buckets":[`...)
			found = true
		}
		boundary := byte('2')
		if bucket.LowerInclusive {
			boundary = '1'
			if bucket.UpperInclusive {
				boundary = '3'
			}
		} else if bucket.UpperInclusive {
			boundary = '0'
		}
		b = appendQuotedFloat(append(b, '[', boundary, ','), bucket.Lower, frontend)
		b = appendQuotedFloat(append(b, ','), bucket.Upper, frontend)
		b = appendQuotedFloat(append(b, ','), bucket.Count, frontend)
		b = append(b, ']')
	}
	if found {
		b = append(b, ']')
	} else if frontend {
		b = append(b, `,"buckets":[]`...)
	}
	return append(b, '}', ']')
}

func appendMetric(b []byte, ls labels.Labels, stream *jsoniter.Stream) []byte {
	b = append(b, `{"metric":`...)
	if stream == nil {
		// Frontend instant vectors use the labels' JSON marshaler.
		metric, _ := ls.MarshalJSON()
		return append(b, metric...)
	}
	stream.SetBuffer(b)
	writeLabelSet(stream, ls)
	return stream.Buffer()
}

func appendPoint(b []byte, at int64, value float64, shortest, frontend bool) []byte {
	b = append(b, '[')
	if shortest {
		b = strconv.AppendFloat(b, float64(at)/1000, 'f', -1, 64)
	} else {
		b = appendMillis(b, at)
	}
	if frontend && value == 0 {
		value = 0 // The frontend's worker message omits both signs of zero.
	}
	b = appendQuotedFloat(append(b, ','), value, shortest)
	return append(b, ']')
}

func appendQuotedFloat(b []byte, value float64, fixed bool) []byte {
	format := byte('f')
	if !fixed {
		if abs := math.Abs(value); abs != 0 && (abs < 1e-6 || abs >= 1e21) {
			format = 'e'
		}
	}
	b = strconv.AppendFloat(append(b, '"'), value, format, -1, 64)
	return append(b, '"')
}

func appendMillis(b []byte, at int64) []byte {
	// Prometheus preserves all three millisecond digits in float sample pairs.
	magnitude := uint64(at)
	if at < 0 {
		b = append(b, '-')
		magnitude = -magnitude
	}
	b = strconv.AppendUint(b, magnitude/1000, 10)
	if fraction := magnitude % 1000; fraction != 0 {
		b = append(b, '.', byte('0'+fraction/100), byte('0'+fraction/10%10), byte('0'+fraction%10))
	}
	return b
}

func (a *API) writeQueryResult(w http.ResponseWriter, result *promql.Result, expression string, limit int, format queryFormat, frontend, checkSize bool, annotationExpr parser.Expr) {
	if result.Err != nil {
		a.writeEvaluationError(w, result.Err, frontend)
		return
	}
	if format == queryUnsupported {
		writeError(w, http.StatusNotAcceptable, "not_acceptable", errors.New("none of the content types in the Accept header are supported"))
		return
	}
	var positions map[string]string
	if annotationExpr != nil && len(result.Warnings) != 0 {
		positions = commonExpressionPositions(annotationExpr, expression)
	}
	// The cap applies before a frontend merges splits or truncates output.
	var warnings, infos []string
	if checkSize {
		warnings, infos = responseAnnotations(result.Warnings, expression, frontend, false, positions)
		if size := queryResponseSize(result.Value, warnings, infos); size >= maxResponseSize {
			a.writeEvaluationError(w, &responseSizeError{size}, frontend)
			return
		}
	}
	value, truncated := limitQueryResult(result.Value, limit)
	if !checkSize || truncated {
		warnings, infos = responseAnnotations(result.Warnings, expression, frontend, truncated, positions)
	}
	if format == queryProtobuf {
		w.Header().Set("Content-Type", mimirQueryProtobuf)
		_, _ = w.Write(marshalQueryProtobuf(value, warnings, infos))
		return
	}
	d := queryData{ResultType: value.Type(), Result: value}
	switch v := value.(type) {
	case promql.Vector:
		d.Result = vectorJSON(v, frontend)
	case promql.Matrix:
		d.Result = matrixJSON(v, frontend)
	case promql.Scalar:
		if frontend && v.V == 0 {
			v.V = 0
		}
		d.Result = v
	}
	writeJSON(w, response{Status: "success", Data: d, Warnings: warnings, Infos: infos}, false)
}

func limitQueryResult(value parser.Value, limit int) (parser.Value, bool) {
	switch v := value.(type) {
	case promql.Vector:
		out, truncated := limitDiscovery(v, limit)
		return promql.Vector(out), truncated
	case promql.Matrix:
		out, truncated := limitDiscovery(v, limit)
		return promql.Matrix(out), truncated
	default:
		return value, false
	}
}
