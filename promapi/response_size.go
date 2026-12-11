package promapi

import (
	"fmt"
	"math/bits"

	"github.com/prometheus/prometheus/model/labels"
	"github.com/prometheus/prometheus/promql"
	"github.com/prometheus/prometheus/promql/parser"
)

const maxResponseSize = 100 << 20

type responseSizeError struct{ size int64 }

func (e *responseSizeError) Error() string {
	return fmt.Sprintf("response larger than the max message size (%d vs %d)", e.size, maxResponseSize)
}

// Check the observed frontend worker limit before encoding JSON. The worker's
// message uses length-delimited result fields and omits zero-valued scalars.
// Count the wire fields so enforcing the limit needs no second copy of a result.
func queryResponseSize(value parser.Value, warnings, infos []string) int64 {
	var data int64
	var hist []byte
	switch v := value.(type) {
	case promql.Matrix:
		for _, series := range v {
			n := responseLabelsSize(series.Metric)
			for _, point := range series.Floats {
				n += responseFieldSize(responseIntSize(point.T) + responseFloatSize(point.F))
			}
			for _, point := range series.Histograms {
				size := responseIntSize(point.T)
				if point.H != nil {
					hist = appendProtoHistogram(hist[:0], point.H)
					size += responseFieldSize(int64(len(hist)))
				}
				n += responseFieldSize(size)
			}
			data += responseFieldSize(n)
		}
	case promql.Vector:
		for _, sample := range v {
			n := responseLabelsSize(sample.Metric) + responseIntSize(sample.T)
			if sample.H == nil {
				n += responseFloatSize(sample.F)
			} else {
				hist = appendProtoHistogram(hist[:0], sample.H)
				n += responseFieldSize(int64(len(hist)))
			}
			data += responseFieldSize(n)
		}
	case promql.Scalar:
		data = responseIntSize(v.T) + responseFloatSize(v.V)
	case promql.String:
		data = responseIntSize(v.T)
		if len(v.V) > 0 {
			data += responseFieldSize(int64(len(v.V)))
		}
	}
	body := 2 + responseFieldSize(data) // Success status and the result field.
	for _, annotations := range [][]string{warnings, infos} {
		for _, message := range annotations {
			body += responseFieldSize(int64(len(message)))
		}
	}
	// The worker message also includes HTTP 200 and two response headers.
	contentType := responseFieldSize(int64(len("Content-Type"))) + responseFieldSize(int64(len(mimirQueryProtobuf)))
	vary := responseFieldSize(int64(len("Vary"))) + responseFieldSize(int64(len("Origin")))
	return 3 + responseFieldSize(contentType) + responseFieldSize(vary) + responseFieldSize(body)
}

func responseFieldSize(n int64) int64 {
	return 1 + responseVarintSize(uint64(n)) + n
}

func responseVarintSize(n uint64) int64 {
	return int64((bits.Len64(n|1) + 6) / 7)
}

func responseIntSize(n int64) int64 {
	if n == 0 {
		return 0
	}
	return 1 + responseVarintSize(uint64(n))
}

func responseFloatSize(v float64) int64 {
	if v == 0 {
		return 0
	}
	return 9
}

func responseLabelsSize(ls labels.Labels) int64 {
	var n int64
	ls.Range(func(l labels.Label) {
		n += responseFieldSize(int64(len(l.Name))) + responseFieldSize(int64(len(l.Value)))
	})
	return n
}
