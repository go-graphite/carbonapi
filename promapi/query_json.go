package promapi

import (
	"encoding/json"
	"math"
	"strconv"

	"github.com/prometheus/prometheus/model/labels"
	"github.com/prometheus/prometheus/promql"
)

func vectorJSON(v promql.Vector) json.RawMessage {
	b := []byte{'['}
	for i, s := range v {
		if i > 0 {
			b = append(b, ',')
		}
		b = appendMetric(b, s.Metric)
		b = append(b, `,"value":`...)
		b = appendPoint(b, s.T, s.F)
		b = append(b, '}')
	}
	return append(b, ']')
}

func matrixJSON(m promql.Matrix) json.RawMessage {
	b := []byte{'['}
	for i, s := range m {
		if i > 0 {
			b = append(b, ',')
		}
		b = appendMetric(b, s.Metric)
		if len(s.Floats) > 0 {
			b = append(b, `,"values":[`...)
			for j, p := range s.Floats {
				if j > 0 {
					b = append(b, ',')
				}
				b = appendPoint(b, p.T, p.F)
			}
			b = append(b, ']')
		}
		b = append(b, '}')
	}
	return append(b, ']')
}

func appendMetric(b []byte, ls labels.Labels) []byte {
	// Labels have a standard JSON representation as a name-to-value object.
	metric, _ := ls.MarshalJSON()
	return append(append(b, `{"metric":`...), metric...)
}

func appendPoint(b []byte, at int64, value float64) []byte {
	b = append(b, '[')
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
	format := byte('f')
	if abs := math.Abs(value); abs != 0 && (abs < 1e-6 || abs >= 1e21) {
		format = 'e'
	}
	b = strconv.AppendFloat(append(b, ',', '"'), value, format, -1, 64)
	return append(b, '"', ']')
}
