// Copyright The Prometheus Authors
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
// http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package promql

import (
	"errors"

	"github.com/prometheus/prometheus/model/histogram"
	"github.com/prometheus/prometheus/promql/parser"
)

var errOutsideStrictProfile = errors.New("expression is outside the strict compatibility profile")

// Choose the profile before preprocessing or fetching data. Prometheus parser
// and validation errors still go through their normal paths, as do execution
// and storage errors after the profile has been selected.
func supportsStrictCompatibility(expr parser.Expr) bool {
	supported := true
	parser.Inspect(expr, func(node parser.Node, _ []parser.Node) error {
		switch n := node.(type) {
		case *parser.Call:
			// These two functions have strict arithmetic or the legacy smoothing
			// spelling. Other experimental functions use the stock profile.
			supported = !n.Func.Experimental || n.Func.Name == "mad_over_time" || n.Func.Name == "double_exponential_smoothing"
		case *parser.AggregateExpr:
			supported = !n.Op.IsExperimentalAggregator()
		case *parser.BinaryExpr:
			supported = n.Op != parser.TRIM_LOWER && n.Op != parser.TRIM_UPPER &&
				(n.VectorMatching == nil || n.VectorMatching.FillValues.LHS == nil && n.VectorMatching.FillValues.RHS == nil)
		case *parser.VectorSelector:
			supported = !n.Anchored && !n.Smoothed && n.OriginalOffsetExpr == nil
		case *parser.MatrixSelector:
			supported = n.RangeExpr == nil
		case *parser.SubqueryExpr:
			supported = n.RangeExpr == nil && n.StepExpr == nil && n.OriginalOffsetExpr == nil
		}
		if !supported {
			return errOutsideStrictProfile
		}
		return nil
	})
	return supported
}

func incompatibleCustomBounds(left, right *histogram.FloatHistogram) bool {
	return left.UsesCustomBuckets() && right.UsesCustomBuckets() && !histogram.CustomBucketBoundsMatch(left.CustomValues, right.CustomValues)
}

func histogramAdd(left, right *histogram.FloatHistogram, strict bool) (*histogram.FloatHistogram, bool, bool, error) {
	if strict && incompatibleCustomBounds(left, right) {
		return nil, false, false, histogram.ErrHistogramsIncompatibleBounds
	}
	return left.Add(right)
}

func histogramSub(left, right *histogram.FloatHistogram, strict bool) (*histogram.FloatHistogram, bool, bool, error) {
	if strict && incompatibleCustomBounds(left, right) {
		return nil, false, false, histogram.ErrHistogramsIncompatibleBounds
	}
	return left.Sub(right)
}

func histogramReset(current, previous *histogram.FloatHistogram, strict bool) bool {
	if strict && current.CounterResetHint != histogram.NotCounterReset &&
		(current.UsesCustomBuckets() != previous.UsesCustomBuckets() || incompatibleCustomBounds(current, previous)) {
		return true
	}
	return current.DetectReset(previous)
}
