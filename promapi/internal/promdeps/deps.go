//go:build promdeps

// Package promdeps retains the dependencies for the upcoming remote-read API.
// Remove this package when the API imports these packages directly.
package promdeps

import (
	_ "github.com/golang/snappy"
	_ "github.com/prometheus/prometheus/prompb"
)
