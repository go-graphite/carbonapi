package promapi

import (
	"fmt"
	"math"
	"net/url"

	"github.com/go-graphite/carbonapi/promapi/internal/promwire"
	"github.com/prometheus/prometheus/model/histogram"
	"github.com/prometheus/prometheus/model/value"
	"github.com/prometheus/prometheus/prompb"
)

func strictEngineData() []engineFixtureSeries {
	data := engineCompatData()
	for i, v := range []float64{1, 2, 1e16} {
		data = append(data, engineFixtureSeries{
			metric: "demo_precise",
			labels: []promwire.Label{{Name: "id", Value: fmt.Sprint(i + 1)}},
			points: []promwire.Sample{{Timestamp: 11000, Value: v}},
		})
	}
	data = append(data, engineFixtureSeries{metric: "demo_mean_window", points: []promwire.Sample{
		{Timestamp: 10001, Value: 1}, {Timestamp: 10500, Value: 2}, {Timestamp: 11000, Value: 1e16},
	}})
	for i, v := range []float64{2, 1, 1, 2, 3, 0, 3, 1, 1, 3, 2, 3, 3, 0, 2, 0} {
		latest := v
		switch i + 1 {
		case 1, 6, 9, 13:
			latest = math.Float64frombits(value.StaleNaN)
		}
		data = append(data, engineFixtureSeries{
			metric: "demo_order",
			labels: []promwire.Label{{Name: "id", Value: fmt.Sprintf("%02d", i+1)}},
			points: []promwire.Sample{{Timestamp: 10500, Value: v}, {Timestamp: 11000, Value: latest}},
		})
	}
	for i, bounds := range [][]float64{{1, 2}, {1, 3}} {
		h := &histogram.FloatHistogram{
			Schema: histogram.CustomBucketsSchema, CustomValues: bounds,
			CounterResetHint: histogram.GaugeType, Count: 3, Sum: 6,
			PositiveSpans: []histogram.Span{{Length: 3}}, PositiveBuckets: []float64{1, 1, 1},
		}
		sample := prompb.FromFloatHistogram(11000, h)
		data = append(data, engineFixtureSeries{
			metric: "demo_histogram",
			labels: []promwire.Label{{Name: "id", Value: fmt.Sprint(i + 1)}},
			points: []promwire.Sample{{Timestamp: 11000, Histogram: &sample}},
		})
	}
	return data
}

func strictFixtureRequest(prefix, endpoint, expr string) engineRouteRequest {
	params := url.Values{"query": {expr}}
	switch endpoint {
	case "query":
		params.Set("time", "11")
	case "query_range":
		params.Set("start", "11")
		params.Set("end", "12.61")
		params.Set("step", "0.7")
	}
	return engineRouteRequest{prefix: prefix, endpoint: endpoint, params: params}
}
