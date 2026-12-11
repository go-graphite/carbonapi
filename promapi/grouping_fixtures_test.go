package promapi

import (
	"encoding/json"
	"math"
	"os"
	"slices"
	"strings"
	"testing"

	"github.com/go-graphite/carbonapi/promapi/internal/promwire"
	"github.com/prometheus/prometheus/model/value"
)

func groupingFixture(t *testing.T, path string) []engineFixtureSeries {
	t.Helper()
	var rows []struct {
		Metric string
		Labels map[string]string
		Points [][2]*float64
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(data, &rows); err != nil {
		t.Fatal(err)
	}
	out := make([]engineFixtureSeries, 0, len(rows))
	for _, row := range rows {
		s := engineFixtureSeries{metric: row.Metric}
		for k, v := range row.Labels {
			s.labels = append(s.labels, promwire.Label{Name: k, Value: v})
		}
		slices.SortFunc(s.labels, func(a, b promwire.Label) int { return strings.Compare(a.Name, b.Name) })
		for _, point := range row.Points {
			if point[0] == nil {
				t.Fatalf("missing timestamp for %s", row.Metric)
			}
			v := math.Float64frombits(value.StaleNaN)
			if point[1] != nil {
				v = *point[1]
			}
			s.points = append(s.points, promwire.Sample{Timestamp: int64(*point[0]), Value: v})
		}
		out = append(out, s)
	}
	return out
}
