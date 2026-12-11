package promapi

import (
	"encoding/json"
	"math"
	"net/http"
	"strconv"

	jsoniter "github.com/json-iterator/go"
	"github.com/prometheus/prometheus/model/labels"
	"github.com/prometheus/prometheus/promql"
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
		b = append(b, `,"value":`...)
		b = appendPoint(b, s.T, s.F, frontend, frontend)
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
		b = append(b, '}')
	}
	return append(b, ']')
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
	format := byte('f')
	if !shortest {
		if abs := math.Abs(value); abs != 0 && (abs < 1e-6 || abs >= 1e21) {
			format = 'e'
		}
	}
	b = strconv.AppendFloat(append(b, ',', '"'), value, format, -1, 64)
	return append(b, '"', ']')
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

func (a *API) writeQueryResult(w http.ResponseWriter, result *promql.Result, expression string, limit int, frontend, checkSize bool) {
	if result.Err != nil {
		a.writeEvaluationError(w, result.Err, frontend)
		return
	}
	// The cap applies before a frontend merges splits or truncates output.
	var warnings, infos []string
	if checkSize {
		warnings, infos = responseAnnotations(result.Warnings, expression, frontend, false)
		if size := queryResponseSize(result.Value, warnings, infos); size >= maxResponseSize {
			a.writeEvaluationError(w, &responseSizeError{size}, frontend)
			return
		}
	}
	d := queryData{ResultType: result.Value.Type(), Result: result.Value}
	var truncated bool
	switch value := result.Value.(type) {
	case promql.Vector:
		value, truncated = limitDiscovery(value, limit)
		d.Result = vectorJSON(value, frontend)
	case promql.Matrix:
		value, truncated = limitDiscovery(value, limit)
		d.Result = matrixJSON(value, frontend)
	case promql.Scalar:
		if frontend && value.V == 0 {
			value.V = 0
		}
		d.Result = value
	}
	if !checkSize || truncated {
		warnings, infos = responseAnnotations(result.Warnings, expression, frontend, truncated)
	}
	writeJSON(w, response{Status: "success", Data: d, Warnings: warnings, Infos: infos}, false)
}
