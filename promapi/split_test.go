package promapi

import (
	"reflect"
	"testing"

	"github.com/prometheus/prometheus/model/labels"
	"github.com/prometheus/prometheus/promql"
)

func TestRangeSplitStepGrid(t *testing.T) {
	for _, tc := range []struct {
		name                    string
		start, end, step, width int64
		want                    []rangeSplit
	}{
		{"one point", 3, 3, 1, 10, []rangeSplit{{3, 3}}},
		{"aligned", 0, 20, 2, 10, []rangeSplit{{0, 8}, {10, 18}, {20, 20}}},
		{"unaligned", 1, 21, 4, 10, []rangeSplit{{1, 9}, {13, 17}, {21, 21}}},
		{"tail stays in last part", 1, 20, 4, 10, []rangeSplit{{1, 9}, {13, 20}}},
		{"step skips intervals", 8, 41, 12, 10, []rangeSplit{{8, 8}, {20, 20}, {32, 41}}},
		{"negative epoch", -11, 5, 3, 10, []rangeSplit{{-11, -11}, {-8, -2}, {1, 5}}},
		{"round trip cap", 0, maxRangeSplits, 1, 1, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := splitQueryByInterval(tc.start, tc.end, tc.step, tc.width)
			if !reflect.DeepEqual(got, tc.want) {
				t.Fatalf("parts %v, want %v", got, tc.want)
			}
		})
	}
}

func TestSpliceRangeCopiesAndKeepsEarlierBoundary(t *testing.T) {
	east, west := labels.FromStrings("room", "east"), labels.FromStrings("room", "west")
	first := []promql.FPoint{{T: 1000, F: 1}, {T: 2000, F: 2}}
	second := []promql.FPoint{{T: 2000, F: 200}, {T: 3000, F: 3}}
	merged := make(map[string]promql.Series)
	spliceRange(merged, promql.Matrix{{Metric: west, Floats: first}, {Metric: east, Floats: first}})
	spliceRange(merged, promql.Matrix{{Metric: east, Floats: second}, {Metric: west, Floats: second}})
	first[0].F, second[1].F = 100, 300 // Engine Close may immediately reuse both slices.
	want := []promql.FPoint{{T: 1000, F: 1}, {T: 2000, F: 2}, {T: 3000, F: 3}}
	for _, metric := range []labels.Labels{east, west} {
		if series := merged[string(metric.Bytes(nil))]; !reflect.DeepEqual(series.Floats, want) {
			t.Errorf("%s: %v, want %v", metric, series.Floats, want)
		}
	}
}
