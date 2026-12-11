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
	"bytes"
	"container/heap"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"math"
	"math/bits"
	"reflect"
	"runtime"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/common/model"
	"github.com/prometheus/common/promslog"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"

	"github.com/prometheus/prometheus/model/histogram"
	"github.com/prometheus/prometheus/model/labels"
	"github.com/prometheus/prometheus/model/timestamp"
	"github.com/prometheus/prometheus/model/value"
	"github.com/prometheus/prometheus/promql/parser"
	"github.com/prometheus/prometheus/promql/parser/posrange"
	"github.com/prometheus/prometheus/schema"
	"github.com/prometheus/prometheus/storage"
	"github.com/prometheus/prometheus/tsdb/chunkenc"
	"github.com/prometheus/prometheus/util/annotations"
	"github.com/prometheus/prometheus/util/features"
	"github.com/prometheus/prometheus/util/kahansum"
	"github.com/prometheus/prometheus/util/logging"
	"github.com/prometheus/prometheus/util/stats"
	"github.com/prometheus/prometheus/util/zeropool"
)

const (
	namespace            = "prometheus"
	subsystem            = "engine"
	queryTag             = "query"
	env                  = "query execution"
	defaultLookbackDelta = 5 * time.Minute

	// The largest SampleValue that can be converted to an int64 without overflow.
	maxInt64 = 9223372036854774784
	// The smallest SampleValue that can be converted to an int64 without underflow.
	minInt64 = -9223372036854775808

	// Max initial size for the pooled points slices.
	// The getHPointSlice and getFPointSlice functions are called with an estimated size which often can be
	// over-estimated.
	maxPointsSliceSize = 5000

	// The default buffer size for points used by the matrix selector.
	matrixSelectorSliceSize = 16
)

type engineMetrics struct {
	currentQueries            prometheus.Gauge
	maxConcurrentQueries      prometheus.Gauge
	queryLogEnabled           prometheus.Gauge
	queryLogFailures          prometheus.Counter
	queryQueueTime            prometheus.Observer
	queryQueueTimeHistogram   prometheus.Observer
	queryPrepareTime          prometheus.Observer
	queryPrepareTimeHistogram prometheus.Observer
	queryInnerEval            prometheus.Observer
	queryInnerEvalHistogram   prometheus.Observer
	queryResultSort           prometheus.Observer
	queryResultSortHistogram  prometheus.Observer
	querySamples              prometheus.Counter
	querySamplesRead          prometheus.Counter
}

type (
	// ErrQueryTimeout is returned if a query timed out during processing.
	ErrQueryTimeout string
	// ErrQueryCanceled is returned if a query was canceled during processing.
	ErrQueryCanceled string
	// ErrTooManySamples is returned if a query would load more than the maximum allowed samples into memory.
	ErrTooManySamples string
	// ErrStorage is returned if an error was encountered in the storage layer
	// during query handling.
	ErrStorage struct{ Err error }
)

func (e ErrQueryTimeout) Error() string {
	return fmt.Sprintf("query timed out in %s", string(e))
}

func (e ErrQueryCanceled) Error() string {
	return fmt.Sprintf("query was canceled in %s", string(e))
}

func (e ErrTooManySamples) Error() string {
	return fmt.Sprintf("query processing would load too many samples into memory in %s", string(e))
}

func (e ErrStorage) Error() string {
	return e.Err.Error()
}

// QueryEngine defines the interface for the *promql.Engine, so it can be replaced, wrapped or mocked.
type QueryEngine interface {
	NewInstantQuery(ctx context.Context, q storage.Queryable, opts QueryOpts, qs string, ts time.Time) (Query, error)
	NewRangeQuery(ctx context.Context, q storage.Queryable, opts QueryOpts, qs string, start, end time.Time, interval time.Duration) (Query, error)
}

var _ QueryLogger = (*logging.JSONFileLogger)(nil)

// QueryLogger is an interface that can be used to log all the queries logged
// by the engine.
// logging.JSONFileLogger implements this interface, downstream users may use
// different implementations.
type QueryLogger interface {
	slog.Handler
	io.Closer
}

// A Query is derived from a raw query string and can be run against an engine
// it is associated with.
type Query interface {
	// Exec processes the query. Can only be called once.
	Exec(ctx context.Context) *Result
	// Close recovers memory used by the query result.
	Close()
	// Statement returns the parsed statement of the query.
	Statement() parser.Statement
	// Stats returns statistics about the lifetime of the query.
	Stats() *stats.Statistics
	// Cancel signals that a running query execution should be aborted.
	Cancel()
	// String returns the original query string.
	String() string
}

type PrometheusQueryOpts struct {
	// Enables recording per-step statistics if the engine has it enabled as well. Disabled by default.
	enablePerStepStats bool
	// Lookback delta duration for this query.
	lookbackDelta time.Duration
}

var _ QueryOpts = &PrometheusQueryOpts{}

func NewPrometheusQueryOpts(enablePerStepStats bool, lookbackDelta time.Duration) QueryOpts {
	return &PrometheusQueryOpts{
		enablePerStepStats: enablePerStepStats,
		lookbackDelta:      lookbackDelta,
	}
}

func (p *PrometheusQueryOpts) EnablePerStepStats() bool {
	return p.enablePerStepStats
}

func (p *PrometheusQueryOpts) LookbackDelta() time.Duration {
	return p.lookbackDelta
}

type QueryOpts interface {
	// Enables recording per-step statistics if the engine has it enabled as well. Disabled by default.
	EnablePerStepStats() bool
	// Lookback delta duration for this query.
	LookbackDelta() time.Duration
}

// query implements the Query interface.
type query struct {
	rangeShards          int
	strictCompatibility  bool
	estimatedMemoryLimit uint64

	// Underlying data provider.
	queryable storage.Queryable
	// The original query string.
	q string
	// Statement of the parsed query.
	stmt parser.Statement
	// Timer stats for the query execution.
	stats *stats.QueryTimers
	// Sample stats for the query execution.
	sampleStats *stats.QuerySamples
	// Result matrix for reuse.
	matrix Matrix
	// Cancellation function for the query.
	cancel func()

	// The engine against which the query is executed.
	ng *Engine
}

type QueryOrigin struct{}

// RangeShards reports time slices used by an opt-in parallel evaluation.
func (q *query) RangeShards() int { return q.rangeShards }

// UsesStrictCompatibility reports the evaluator selected for this query.
func (q *query) UsesStrictCompatibility() bool { return q.strictCompatibility }

// Statement implements the Query interface.
// Calling this after Exec may result in panic,
// see https://github.com/prometheus/prometheus/issues/8949.
func (q *query) Statement() parser.Statement {
	return q.stmt
}

// String implements the Query interface.
func (q *query) String() string {
	return q.q
}

// Stats implements the Query interface.
func (q *query) Stats() *stats.Statistics {
	return &stats.Statistics{
		Timers:  q.stats,
		Samples: q.sampleStats,
	}
}

// Cancel implements the Query interface.
func (q *query) Cancel() {
	if q.cancel != nil {
		q.cancel()
	}
}

// Close implements the Query interface.
func (q *query) Close() {
	for _, s := range q.matrix {
		putFPointSlice(s.Floats, q.strictCompatibility)
		putHPointSlice(s.Histograms)
	}
}

// Exec implements the Query interface.
func (q *query) Exec(ctx context.Context) *Result {
	if span := trace.SpanFromContext(ctx); span.IsRecording() {
		span.SetAttributes(attribute.String(queryTag, q.stmt.String()))
	}

	// Exec query.
	res, warnings, err := q.ng.exec(ctx, q)
	return &Result{Err: err, Value: res, Warnings: warnings}
}

// contextDone returns an error if the context was canceled or timed out.
func contextDone(ctx context.Context, env string) error {
	if err := ctx.Err(); err != nil {
		return contextErr(err, env)
	}
	return nil
}

func contextErr(err error, env string) error {
	switch {
	case errors.Is(err, context.Canceled):
		return ErrQueryCanceled(env)
	case errors.Is(err, context.DeadlineExceeded):
		return ErrQueryTimeout(env)
	default:
		return err
	}
}

// QueryTracker provides access to two features:
//
// 1) Tracking of active query. If PromQL engine crashes while executing any query, such query should be present
// in the tracker on restart, hence logged. After the logging on restart, the tracker gets emptied.
//
// 2) Enforcement of the maximum number of concurrent queries.
type QueryTracker interface {
	io.Closer

	// GetMaxConcurrent returns maximum number of concurrent queries that are allowed by this tracker.
	GetMaxConcurrent() int

	// Insert inserts query into query tracker. This call must block if maximum number of queries is already running.
	// If Insert doesn't return error then returned integer value should be used in subsequent Delete call.
	// Insert should return error if context is finished before query can proceed, and integer value returned in this case should be ignored by caller.
	Insert(ctx context.Context, query string) (int, error)

	// Delete removes query from activity tracker. InsertIndex is value returned by Insert call.
	Delete(insertIndex int)
}

// EngineOpts contains configuration options used when creating a new Engine.
type EngineOpts struct {
	// StrictCompatibility selects Mimir 3.0.1 semantics for supported queries.
	// Unsupported expressions use the ordinary Prometheus evaluation path.
	StrictCompatibility bool

	// RangeParallelism enables bounded parallel evaluation of independent time slices.
	// Zero preserves the upstream evaluator.
	RangeParallelism int
	// Minimum estimated selected-series × steps; zero uses 1,000,000.
	RangeParallelMinSamples int
	// Minimum evaluation steps; zero uses 64.
	RangeParallelMinSteps int

	// DisableRangeFastPaths uses the original evaluator for
	// bit-for-bit comparisons without changing the execution mode.
	DisableRangeFastPaths bool

	Logger             *slog.Logger
	Reg                prometheus.Registerer
	MaxSamples         int
	Timeout            time.Duration
	ActiveQueryTracker QueryTracker
	// LookbackDelta determines the time since the last sample after which a time
	// series is considered stale.
	LookbackDelta time.Duration

	// NoStepSubqueryIntervalFn is the default evaluation interval of
	// a subquery in milliseconds if no step in range vector was specified `[30m:<step>]`.
	NoStepSubqueryIntervalFn func(rangeMillis int64) int64

	// EnableAtModifier if true enables @ modifier. Disabled otherwise. This
	// is supposed to be enabled for regular PromQL (as of Prometheus v2.33)
	// but the option to disable it is still provided here for those using
	// the Engine outside of Prometheus.
	EnableAtModifier bool

	// EnableNegativeOffset if true enables negative (-) offset
	// values. Disabled otherwise. This is supposed to be enabled for
	// regular PromQL (as of Prometheus v2.33) but the option to disable it
	// is still provided here for those using the Engine outside of
	// Prometheus.
	EnableNegativeOffset bool

	// EnablePerStepStats if true allows for per-step stats to be computed on request. Disabled otherwise.
	EnablePerStepStats bool

	// EnableDelayedNameRemoval delays the removal of the __name__ label to the last step of the query evaluation.
	// This is useful in certain scenarios where the __name__ label must be preserved or where applying a
	// regex-matcher to the __name__ label may otherwise lead to duplicate labelset errors.
	EnableDelayedNameRemoval bool
	// EnableTypeAndUnitLabels will allow PromQL Engine to make decisions based on the type and unit labels.
	EnableTypeAndUnitLabels bool

	// UseStartTimestamps enables start timestamp usage in functions such as rate().
	UseStartTimestamps bool

	// FeatureRegistry is the registry for tracking enabled/disabled features.
	FeatureRegistry features.Collector

	// Parser is the PromQL parser instance used for parsing expressions.
	Parser parser.Parser
}

// Engine handles the lifetime of queries from beginning to end.
// It is connected to a querier.
type Engine struct {
	strictCompatibility     bool
	rangeParallelism        int
	rangeParallelMinSamples int
	rangeParallelMinSteps   int
	disableRangeFastPaths   bool

	logger                   *slog.Logger
	metrics                  *engineMetrics
	timeout                  time.Duration
	maxSamplesPerQuery       int
	activeQueryTracker       QueryTracker
	queryLogger              QueryLogger
	queryLoggerLock          sync.RWMutex
	lookbackDelta            time.Duration
	noStepSubqueryIntervalFn func(rangeMillis int64) int64
	enableAtModifier         bool
	enableNegativeOffset     bool
	enablePerStepStats       bool
	enableDelayedNameRemoval bool
	enableTypeAndUnitLabels  bool
	useStartTimestamps       bool
	parser                   parser.Parser
}

// NewEngine returns a new engine.
func NewEngine(opts EngineOpts) *Engine {
	if opts.Logger == nil {
		opts.Logger = promslog.NewNopLogger()
	}

	queryResultSummary := prometheus.NewSummaryVec(prometheus.SummaryOpts{
		Namespace:  namespace,
		Subsystem:  subsystem,
		Name:       "query_duration_seconds",
		Help:       "Query timings",
		Objectives: map[float64]float64{0.5: 0.05, 0.9: 0.01, 0.99: 0.001},
	},
		[]string{"slice"},
	)

	queryResultHistogram := prometheus.NewHistogramVec(prometheus.HistogramOpts{
		Namespace:                       namespace,
		Subsystem:                       subsystem,
		Name:                            "query_duration_histogram_seconds",
		Help:                            "The duration of various parts of PromQL query execution.",
		Buckets:                         []float64{.01, .1, 1, 10},
		NativeHistogramBucketFactor:     1.1,
		NativeHistogramMaxBucketNumber:  100,
		NativeHistogramMinResetDuration: 1 * time.Hour,
	},
		[]string{"slice"},
	)

	metrics := &engineMetrics{
		currentQueries: prometheus.NewGauge(prometheus.GaugeOpts{
			Namespace: namespace,
			Subsystem: subsystem,
			Name:      "queries",
			Help:      "The current number of queries being executed or waiting.",
		}),
		queryLogEnabled: prometheus.NewGauge(prometheus.GaugeOpts{
			Namespace: namespace,
			Subsystem: subsystem,
			Name:      "query_log_enabled",
			Help:      "State of the query log.",
		}),
		queryLogFailures: prometheus.NewCounter(prometheus.CounterOpts{
			Namespace: namespace,
			Subsystem: subsystem,
			Name:      "query_log_failures_total",
			Help:      "The number of query log failures.",
		}),
		maxConcurrentQueries: prometheus.NewGauge(prometheus.GaugeOpts{
			Namespace: namespace,
			Subsystem: subsystem,
			Name:      "queries_concurrent_max",
			Help:      "The max number of concurrent queries.",
		}),
		querySamples: prometheus.NewCounter(prometheus.CounterOpts{
			Namespace: namespace,
			Subsystem: subsystem,
			Name:      "query_samples_total",
			Help:      "The total number of samples loaded by all queries (full window per step for range-vector).",
		}),
		querySamplesRead: prometheus.NewCounter(prometheus.CounterOpts{
			Namespace: namespace,
			Subsystem: subsystem,
			Name:      "query_samples_read_total",
			Help:      "The total number of samples read by all queries (only new points per step for range-vector).",
		}),
		queryQueueTime:            queryResultSummary.WithLabelValues("queue_time"),
		queryQueueTimeHistogram:   queryResultHistogram.WithLabelValues("queue_time"),
		queryPrepareTime:          queryResultSummary.WithLabelValues("prepare_time"),
		queryPrepareTimeHistogram: queryResultHistogram.WithLabelValues("prepare_time"),
		queryInnerEval:            queryResultSummary.WithLabelValues("inner_eval"),
		queryInnerEvalHistogram:   queryResultHistogram.WithLabelValues("inner_eval"),
		queryResultSort:           queryResultSummary.WithLabelValues("result_sort"),
		queryResultSortHistogram:  queryResultHistogram.WithLabelValues("result_sort"),
	}

	if t := opts.ActiveQueryTracker; t != nil {
		metrics.maxConcurrentQueries.Set(float64(t.GetMaxConcurrent()))
	} else {
		metrics.maxConcurrentQueries.Set(-1)
	}

	if opts.Parser == nil {
		opts.Parser = parser.NewParser(parser.Options{})
	}

	if opts.LookbackDelta == 0 {
		opts.LookbackDelta = defaultLookbackDelta
		if l := opts.Logger; l != nil {
			l.Debug("Lookback delta is zero, setting to default value", "value", defaultLookbackDelta)
		}
	}

	if opts.Reg != nil {
		opts.Reg.MustRegister(
			metrics.currentQueries,
			metrics.maxConcurrentQueries,
			metrics.queryLogEnabled,
			metrics.queryLogFailures,
			metrics.querySamples,
			metrics.querySamplesRead,
			queryResultSummary,
			queryResultHistogram,
		)
	}

	if r := opts.FeatureRegistry; r != nil {
		r.Set(features.PromQL, "at_modifier", opts.EnableAtModifier)
		r.Set(features.PromQL, "negative_offset", opts.EnableNegativeOffset)
		r.Set(features.PromQL, "per_step_stats", opts.EnablePerStepStats)
		r.Set(features.PromQL, "delayed_name_removal", opts.EnableDelayedNameRemoval)
		r.Set(features.PromQL, "type_and_unit_labels", opts.EnableTypeAndUnitLabels)
		r.Enable(features.PromQL, "per_query_lookback_delta")
		r.Enable(features.PromQL, "subqueries")

		if opts.Parser != nil {
			opts.Parser.RegisterFeatures(r)
		}
	}

	return &Engine{
		timeout:                  opts.Timeout,
		logger:                   opts.Logger,
		metrics:                  metrics,
		maxSamplesPerQuery:       opts.MaxSamples,
		activeQueryTracker:       opts.ActiveQueryTracker,
		lookbackDelta:            opts.LookbackDelta,
		noStepSubqueryIntervalFn: opts.NoStepSubqueryIntervalFn,
		enableAtModifier:         opts.EnableAtModifier,
		enableNegativeOffset:     opts.EnableNegativeOffset,
		enablePerStepStats:       opts.EnablePerStepStats,
		enableDelayedNameRemoval: opts.EnableDelayedNameRemoval,
		enableTypeAndUnitLabels:  opts.EnableTypeAndUnitLabels,
		useStartTimestamps:       opts.UseStartTimestamps,
		parser:                   opts.Parser,
		rangeParallelism:         opts.RangeParallelism,
		strictCompatibility:      opts.StrictCompatibility,
		disableRangeFastPaths:    opts.DisableRangeFastPaths,
		rangeParallelMinSamples:  opts.RangeParallelMinSamples,
		rangeParallelMinSteps:    opts.RangeParallelMinSteps,
	}
}

// Close closes ng.
// Callers must ensure the engine is really no longer in use before calling this to avoid
// issues failures like in https://github.com/prometheus/prometheus/issues/15232
func (ng *Engine) Close() error {
	if ng == nil {
		return nil
	}

	if ng.activeQueryTracker != nil {
		return ng.activeQueryTracker.Close()
	}
	return nil
}

// SetQueryLogger sets the query logger.
func (ng *Engine) SetQueryLogger(l QueryLogger) {
	ng.queryLoggerLock.Lock()
	defer ng.queryLoggerLock.Unlock()

	if ng.queryLogger != nil {
		// An error closing the old file descriptor should
		// not make reload fail; only log a warning.
		err := ng.queryLogger.Close()
		if err != nil {
			ng.logger.Warn("Error while closing the previous query log file", "err", err)
		}
	}

	ng.queryLogger = l

	if l != nil {
		ng.metrics.queryLogEnabled.Set(1)
	} else {
		ng.metrics.queryLogEnabled.Set(0)
	}
}

// NewInstantQuery returns an evaluation query for the given expression at the given time.
func (ng *Engine) NewInstantQuery(ctx context.Context, q storage.Queryable, opts QueryOpts, qs string, ts time.Time) (Query, error) {
	pExpr, qry := ng.newQuery(q, qs, opts, ts, ts, 0*time.Second)
	finishQueue, err := ng.queueActive(ctx, qry)
	if err != nil {
		return nil, err
	}
	defer finishQueue()
	expr, err := ng.parser.ParseExpr(qs)
	if err != nil {
		return nil, err
	}
	if err := ng.validateOpts(expr); err != nil {
		return nil, err
	}
	qry.strictCompatibility = ng.strictCompatibility && supportsStrictCompatibility(expr)
	*pExpr, err = PreprocessExpr(expr, ts, ts, 0)

	return qry, err
}

// NewRangeQuery returns an evaluation query for the given time range and with
// the resolution set by the interval.
func (ng *Engine) NewRangeQuery(ctx context.Context, q storage.Queryable, opts QueryOpts, qs string, start, end time.Time, interval time.Duration) (Query, error) {
	pExpr, qry := ng.newQuery(q, qs, opts, start, end, interval)
	finishQueue, err := ng.queueActive(ctx, qry)
	if err != nil {
		return nil, err
	}
	defer finishQueue()
	expr, err := ng.parser.ParseExpr(qs)
	if err != nil {
		return nil, err
	}
	if err := ng.validateOpts(expr); err != nil {
		return nil, err
	}
	if expr.Type() != parser.ValueTypeVector && expr.Type() != parser.ValueTypeScalar {
		return nil, fmt.Errorf("invalid expression type %q for range query, must be Scalar or instant Vector", parser.DocumentedType(expr.Type()))
	}
	qry.strictCompatibility = ng.strictCompatibility && supportsStrictCompatibility(expr)
	*pExpr, err = PreprocessExpr(expr, start, end, interval)

	return qry, err
}

func (ng *Engine) newQuery(q storage.Queryable, qs string, opts QueryOpts, start, end time.Time, interval time.Duration) (*parser.Expr, *query) {
	if opts == nil {
		opts = NewPrometheusQueryOpts(false, 0)
	}

	lookbackDelta := opts.LookbackDelta()
	if lookbackDelta <= 0 {
		lookbackDelta = ng.lookbackDelta
	}

	es := &parser.EvalStmt{
		Start:         start,
		End:           end,
		Interval:      interval,
		LookbackDelta: lookbackDelta,
	}
	qry := &query{
		q:                    qs,
		stmt:                 es,
		ng:                   ng,
		stats:                stats.NewQueryTimers(),
		sampleStats:          stats.NewQuerySamples(ng.enablePerStepStats && opts.EnablePerStepStats()),
		queryable:            q,
		estimatedMemoryLimit: estimatedMemoryLimit(opts),
	}
	return &es.Expr, qry
}

var (
	ErrValidationAtModifierDisabled     = errors.New("@ modifier is disabled")
	ErrValidationNegativeOffsetDisabled = errors.New("negative offset is disabled")
)

func (ng *Engine) validateOpts(expr parser.Expr) error {
	if ng.enableAtModifier && ng.enableNegativeOffset {
		return nil
	}

	var atModifierUsed, negativeOffsetUsed bool

	var validationErr error
	parser.Inspect(expr, func(node parser.Node, _ []parser.Node) error {
		switch n := node.(type) {
		case *parser.VectorSelector:
			if n.Timestamp != nil || n.StartOrEnd == parser.START || n.StartOrEnd == parser.END {
				atModifierUsed = true
			}
			if n.OriginalOffset < 0 {
				negativeOffsetUsed = true
			}

		case *parser.MatrixSelector:
			vs := n.VectorSelector.(*parser.VectorSelector)
			if vs.Timestamp != nil || vs.StartOrEnd == parser.START || vs.StartOrEnd == parser.END {
				atModifierUsed = true
			}
			if vs.OriginalOffset < 0 {
				negativeOffsetUsed = true
			}

		case *parser.SubqueryExpr:
			if n.Timestamp != nil || n.StartOrEnd == parser.START || n.StartOrEnd == parser.END {
				atModifierUsed = true
			}
			if n.OriginalOffset < 0 {
				negativeOffsetUsed = true
			}
		}

		if atModifierUsed && !ng.enableAtModifier {
			validationErr = ErrValidationAtModifierDisabled
			return validationErr
		}
		if negativeOffsetUsed && !ng.enableNegativeOffset {
			validationErr = ErrValidationNegativeOffsetDisabled
			return validationErr
		}

		return nil
	})

	return validationErr
}

// NewTestQuery injects special behaviour into Query for testing.
func (ng *Engine) NewTestQuery(f func(context.Context) error) Query {
	qry := &query{
		q:           "test statement",
		stmt:        parser.TestStmt(f),
		ng:          ng,
		stats:       stats.NewQueryTimers(),
		sampleStats: stats.NewQuerySamples(ng.enablePerStepStats),
	}
	return qry
}

// exec executes the query.
//
// At this point per query only one EvalStmt is evaluated. Alert and record
// statements are not handled by the Engine.
func (ng *Engine) exec(ctx context.Context, q *query) (v parser.Value, ws annotations.Annotations, err error) {
	ng.metrics.currentQueries.Inc()
	defer func() {
		ng.metrics.currentQueries.Dec()
		ng.metrics.querySamples.Add(float64(q.sampleStats.TotalSamples))
		ng.metrics.querySamplesRead.Add(float64(q.sampleStats.SamplesRead))
	}()

	ctx, cancel := context.WithTimeout(ctx, ng.timeout)
	q.cancel = cancel

	defer func() {
		ng.queryLoggerLock.RLock()
		if l := ng.queryLogger; l != nil {
			logger := slog.New(l)
			f := make([]slog.Attr, 0, 16) // Probably enough up front to not need to reallocate on append.

			params := make(map[string]any, 4)
			params["query"] = q.q
			if eq, ok := q.Statement().(*parser.EvalStmt); ok {
				params["start"] = formatDate(eq.Start)
				params["end"] = formatDate(eq.End)
				// The step provided by the user is in seconds.
				params["step"] = int64(eq.Interval / (time.Second / time.Nanosecond))
			}
			f = append(f, slog.Any("params", params))
			if err != nil {
				f = append(f, slog.Any("error", err))
			}
			f = append(f, slog.Any("stats", stats.NewQueryStats(q.Stats())))
			if span := trace.SpanFromContext(ctx); span != nil {
				spanCtx := span.SpanContext()
				f = append(f,
					slog.Any("spanID", spanCtx.SpanID()),
					slog.Any("traceID", spanCtx.TraceID()),
				)
			}
			if origin := ctx.Value(QueryOrigin{}); origin != nil {
				for k, v := range origin.(map[string]any) {
					f = append(f, slog.Any(k, v))
				}
			}
			logger.LogAttrs(context.Background(), slog.LevelInfo, "promql query logged", f...)
			// TODO: @tjhop -- do we still need this metric/error log if logger doesn't return errors?
			// ng.metrics.queryLogFailures.Inc()
			// ng.logger.Error("can't log query", "err", err)
		}
		ng.queryLoggerLock.RUnlock()
	}()

	execSpanTimer, ctx := q.stats.GetSpanTimer(ctx, stats.ExecTotalTime)
	defer execSpanTimer.Finish()

	finishQueue, err := ng.queueActive(ctx, q)
	if err != nil {
		return nil, nil, err
	}
	defer finishQueue()

	// Cancel when execution is done or an error was raised.
	defer q.cancel()

	evalSpanTimer, ctx := q.stats.GetSpanTimer(ctx, stats.EvalTotalTime)
	defer evalSpanTimer.Finish()

	// The base context might already be canceled on the first iteration (e.g. during shutdown).
	if err := contextDone(ctx, env); err != nil {
		return nil, nil, err
	}

	switch s := q.Statement().(type) {
	case *parser.EvalStmt:
		return ng.execEvalStmt(ctx, q, s)
	case parser.TestStmt:
		return nil, nil, s(ctx)
	}

	panic(fmt.Errorf("promql.Engine.exec: unhandled statement of type %T", q.Statement()))
}

// Log query in active log. The active log guarantees that we don't run over
// MaxConcurrent queries.
func (ng *Engine) queueActive(ctx context.Context, q *query) (func(), error) {
	if ng.activeQueryTracker == nil {
		return func() {}, nil
	}
	queueSpanTimer, _ := q.stats.GetSpanTimer(ctx, stats.ExecQueueTime, ng.metrics.queryQueueTime, ng.metrics.queryQueueTimeHistogram)
	queryIndex, err := ng.activeQueryTracker.Insert(ctx, q.q)
	queueSpanTimer.Finish()
	return func() { ng.activeQueryTracker.Delete(queryIndex) }, err
}

func timeMilliseconds(t time.Time) int64 {
	return t.UnixNano() / int64(time.Millisecond/time.Nanosecond)
}

func durationMilliseconds(d time.Duration) int64 {
	return int64(d / (time.Millisecond / time.Nanosecond))
}

// execEvalStmt evaluates the expression of an evaluation statement for the given time range.
func (ng *Engine) execEvalStmt(ctx context.Context, query *query, s *parser.EvalStmt) (parser.Value, annotations.Annotations, error) {
	prepareSpanTimer, ctxPrepare := query.stats.GetSpanTimer(ctx, stats.QueryPreparationTime, ng.metrics.queryPrepareTime, ng.metrics.queryPrepareTimeHistogram)
	mint, maxt := FindMinMaxTime(s)
	querier, err := query.queryable.Querier(mint, maxt)
	if err != nil {
		prepareSpanTimer.Finish()
		return nil, nil, err
	}
	defer querier.Close()

	maxSamples := ng.maxSamplesPerQuery
	var memory *estimatedMemory
	if query.strictCompatibility {
		// MQE bounds allocations through estimated memory. The sample cap
		// belongs to Prometheus evaluation, including fallback queries.
		maxSamples = math.MaxInt
		memory = newEstimatedMemory(query.estimatedMemoryLimit, s.Expr, s.Interval == 0)
	}
	planner, canPlan := querier.(interface {
		PrepareSelectDemand(*parser.EvalStmt, int, bool) bool
		FinishSelectDemand()
		SelectDemandParsed(context.Context, *storage.SelectHints, *parser.VectorSelector) storage.SeriesSet
	})
	planned := canPlan && (query.strictCompatibility || ng.rangeParallelism > 1) &&
		memory == nil && !query.sampleStats.EnablePerStepStats &&
		!ng.enableTypeAndUnitLabels && !ng.enableDelayedNameRemoval &&
		planner.PrepareSelectDemand(s, ng.maxSamplesPerQuery, query.strictCompatibility)
	var selectDemand func(context.Context, *storage.SelectHints, *parser.VectorSelector) storage.SeriesSet
	if planned && !query.strictCompatibility {
		selectDemand = planner.SelectDemandParsed
	}
	ng.populateSeries(ctxPrepare, querier, s, query.strictCompatibility, memory != nil && memory.plan != nil, selectDemand)
	if planned {
		planner.FinishSelectDemand()
	}
	prepareSpanTimer.Finish()

	// Modify the offset of vector and matrix selectors for the @ modifier
	// w.r.t. the start time since only 1 evaluation will be done on them.
	setOffsetForAtModifier(timeMilliseconds(s.Start), s.Expr)
	evalSpanTimer, ctxInnerEval := query.stats.GetSpanTimer(ctx, stats.InnerEvalTime, ng.metrics.queryInnerEval, ng.metrics.queryInnerEvalHistogram)
	// Instant evaluation. This is executed as a range evaluation with one step.
	if s.Start.Equal(s.End) && s.Interval == 0 {
		start := timeMilliseconds(s.Start)
		evaluator := &evaluator{
			startTimestamp:           start,
			endTimestamp:             start,
			interval:                 1,
			maxSamples:               maxSamples,
			memory:                   memory,
			logger:                   ng.logger,
			lookbackDelta:            s.LookbackDelta,
			samplesStats:             query.sampleStats,
			noStepSubqueryIntervalFn: ng.noStepSubqueryIntervalFn,
			enableDelayedNameRemoval: ng.enableDelayedNameRemoval,
			enableTypeAndUnitLabels:  ng.enableTypeAndUnitLabels,
			useStartTimestamps:       ng.useStartTimestamps,
			querier:                  querier,
			strictCompatibility:      query.strictCompatibility,
			disableRangeFastPaths:    ng.disableRangeFastPaths,
		}
		query.sampleStats.InitStepTracking(start, start, 1)

		val, warnings, err := evaluator.Eval(ctxInnerEval, s.Expr)

		evalSpanTimer.Finish()

		if err != nil {
			return nil, warnings, err
		}

		var mat Matrix

		switch result := val.(type) {
		case Matrix:
			mat = result
		case String:
			return result, warnings, nil
		default:
			panic(fmt.Errorf("promql.Engine.exec: invalid expression type %q", val.Type()))
		}

		query.matrix = mat
		switch s.Expr.Type() {
		case parser.ValueTypeVector:
			// Convert matrix with one value per series into vector.
			vector := make(Vector, len(mat))
			for i, s := range mat {
				// Point might have a different timestamp, force it to the evaluation
				// timestamp as that is when we ran the evaluation.
				if len(s.Histograms) > 0 {
					vector[i] = Sample{Metric: s.Metric, H: s.Histograms[0].H, T: start, DropName: s.DropName}
				} else {
					vector[i] = Sample{Metric: s.Metric, F: s.Floats[0].F, T: start, DropName: s.DropName}
				}
			}
			return vector, warnings, nil
		case parser.ValueTypeScalar:
			return Scalar{V: mat[0].Floats[0].F, T: start}, warnings, nil
		case parser.ValueTypeMatrix:
			ng.sortMatrixResult(ctx, query, mat)
			return mat, warnings, nil
		default:
			panic(fmt.Errorf("promql.Engine.exec: unexpected expression type %q", s.Expr.Type()))
		}
	}

	// Range evaluation.
	var preparedWarnings annotations.Annotations
	if !query.strictCompatibility && ng.rangeParallelism > 1 && durationMilliseconds(s.Interval) > 0 && (timeMilliseconds(s.End)-timeMilliseconds(s.Start))/durationMilliseconds(s.Interval)+1 >= int64(ng.parallelMinSteps()) {
		val, ws, used := ng.evalParallel(ctxInnerEval, query, s, querier)
		preparedWarnings = ws
		if used {
			evalSpanTimer.Finish()
			mat := val.(Matrix)
			query.matrix = mat
			ng.sortMatrixResult(ctx, query, mat)
			return mat, ws, nil
		}
	}
	evaluator := &evaluator{
		startTimestamp:           timeMilliseconds(s.Start),
		endTimestamp:             timeMilliseconds(s.End),
		interval:                 durationMilliseconds(s.Interval),
		maxSamples:               maxSamples,
		memory:                   memory,
		logger:                   ng.logger,
		lookbackDelta:            s.LookbackDelta,
		samplesStats:             query.sampleStats,
		noStepSubqueryIntervalFn: ng.noStepSubqueryIntervalFn,
		enableDelayedNameRemoval: ng.enableDelayedNameRemoval,
		enableTypeAndUnitLabels:  ng.enableTypeAndUnitLabels,
		useStartTimestamps:       ng.useStartTimestamps,
		querier:                  querier,
		strictCompatibility:      query.strictCompatibility,
		disableRangeFastPaths:    ng.disableRangeFastPaths,
	}
	query.sampleStats.InitStepTracking(evaluator.startTimestamp, evaluator.endTimestamp, evaluator.interval)
	val, warnings, err := evaluator.Eval(ctxInnerEval, s.Expr)
	warnings.Merge(preparedWarnings)

	evalSpanTimer.Finish()

	if err != nil {
		return nil, warnings, err
	}

	mat, ok := val.(Matrix)
	if !ok {
		panic(fmt.Errorf("promql.Engine.exec: invalid expression type %q", val.Type()))
	}
	query.matrix = mat

	if err := contextDone(ctx, "expression evaluation"); err != nil {
		return nil, warnings, err
	}

	// TODO(fabxc): where to ensure metric labels are a copy from the storage internals.
	ng.sortMatrixResult(ctx, query, mat)

	return mat, warnings, nil
}

func (ng *Engine) sortMatrixResult(ctx context.Context, query *query, mat Matrix) {
	sortSpanTimer, _ := query.stats.GetSpanTimer(ctx, stats.ResultSortTime, ng.metrics.queryResultSort, ng.metrics.queryResultSortHistogram)
	sort.Sort(mat)
	sortSpanTimer.Finish()
}

// subqueryTimes returns the sum of offsets and ranges of all subqueries in the path.
// If the @ modifier is used, then the offset and range is w.r.t. that timestamp
// (i.e. the sum is reset when we have @ modifier).
// The returned *int64 is the closest timestamp that was seen. nil for no @ modifier.
func subqueryTimes(path []parser.Node) (time.Duration, time.Duration, *int64) {
	var (
		subqOffset, subqRange time.Duration
		ts                    int64 = math.MaxInt64
	)
	for _, node := range path {
		if n, ok := node.(*parser.SubqueryExpr); ok {
			subqOffset += n.OriginalOffset
			subqRange += n.Range
			if n.Timestamp != nil {
				// The @ modifier on subquery invalidates all the offset and
				// range till now. Hence resetting it here.
				subqOffset = n.OriginalOffset
				subqRange = n.Range
				ts = *n.Timestamp
			}
		}
	}
	var tsp *int64
	if ts != math.MaxInt64 {
		tsp = &ts
	}
	return subqOffset, subqRange, tsp
}

// FindMinMaxTime returns the time in milliseconds of the earliest and latest point in time the statement will try to process.
// This takes into account offsets, @ modifiers, and range selectors.
// If the statement does not select series, then FindMinMaxTime returns (0, 0).
func FindMinMaxTime(s *parser.EvalStmt) (int64, int64) {
	var minTimestamp, maxTimestamp int64 = math.MaxInt64, math.MinInt64
	// Whenever a MatrixSelector is evaluated, evalRange is set to the corresponding range.
	// The evaluation of the VectorSelector inside then evaluates the given range and unsets
	// the variable.
	var evalRange time.Duration
	parser.Inspect(s.Expr, func(node parser.Node, path []parser.Node) error {
		switch n := node.(type) {
		case *parser.VectorSelector:
			start, end := getTimeRangesForSelector(s, n, path, evalRange)
			if start < minTimestamp {
				minTimestamp = start
			}
			if end > maxTimestamp {
				maxTimestamp = end
			}
			evalRange = 0
		case *parser.MatrixSelector:
			evalRange = n.Range
		}
		return nil
	})

	if maxTimestamp == math.MinInt64 {
		// This happens when there was no selector. Hence no time range to select.
		minTimestamp = 0
		maxTimestamp = 0
	}

	return minTimestamp, maxTimestamp
}

func getTimeRangesForSelector(s *parser.EvalStmt, n *parser.VectorSelector, path []parser.Node, evalRange time.Duration) (int64, int64) {
	start, end := timestamp.FromTime(s.Start), timestamp.FromTime(s.End)
	subqOffset, subqRange, subqTs := subqueryTimes(path)

	if subqTs != nil {
		// The timestamp on the subquery overrides the eval statement time ranges.
		start = *subqTs
		end = *subqTs
	}

	if n.Timestamp != nil {
		// The timestamp on the selector overrides everything.
		start = *n.Timestamp
		end = *n.Timestamp
	} else {
		offsetMilliseconds := durationMilliseconds(subqOffset)
		start = start - offsetMilliseconds - durationMilliseconds(subqRange)
		end -= offsetMilliseconds
	}

	if evalRange == 0 {
		// Reduce the start by one fewer ms than the lookback delta
		// because wo want to exclude samples that are precisely the
		// lookback delta before the eval time.
		start -= durationMilliseconds(s.LookbackDelta) - 1
		if n.Smoothed {
			end += durationMilliseconds(s.LookbackDelta)
		}
	} else {
		// For matrix queries, adjust the start and end times to ensure the
		// correct range of data is selected. For "anchored" selectors, extend
		// the start time backwards by the lookback delta plus the evaluation
		// range.  For "smoothed" selectors, extend both the start and end times
		// by the lookback delta, and also extend the start time by the
		// evaluation range to cover the smoothing window. For standard range
		// queries, extend the start time backwards by the range (minus one
		// millisecond) to exclude samples exactly at the lower boundary.
		switch {
		case n.Anchored:
			start -= durationMilliseconds(s.LookbackDelta+evalRange) - 1
		case n.Smoothed:
			start -= durationMilliseconds(s.LookbackDelta+evalRange) - 1
			end += durationMilliseconds(s.LookbackDelta)
		default:
			start -= durationMilliseconds(evalRange) - 1
		}
	}

	offsetMilliseconds := durationMilliseconds(n.OriginalOffset)
	start -= offsetMilliseconds
	end -= offsetMilliseconds

	return start, end
}

// MQE aligns each subquery fetch start upwards, retaining the parent end.
// The query-wide querier bounds remain conservative in FindMinMaxTime.
func (ng *Engine) selectorFetchRange(s *parser.EvalStmt, n *parser.VectorSelector, path []parser.Node, evalRange time.Duration) (int64, int64) {
	aligned := *s
	start, end := timestamp.FromTime(s.Start), timestamp.FromTime(s.End)
	for _, node := range path {
		subq, ok := node.(*parser.SubqueryExpr)
		if !ok {
			continue
		}
		if subq.Timestamp != nil {
			start, end = *subq.Timestamp, *subq.Timestamp
		}
		offset := durationMilliseconds(subq.OriginalOffset)
		lower := start - offset - durationMilliseconds(subq.Range)
		step := durationMilliseconds(subq.Step)
		if step == 0 {
			step = ng.noStepSubqueryIntervalFn(durationMilliseconds(subq.Range))
		}
		if step <= 0 {
			return getTimeRangesForSelector(s, n, path, evalRange)
		}
		start = step * (lower / step)
		if start < lower {
			start += step
		}
		end -= offset
	}
	aligned.Start, aligned.End = timestamp.Time(start), timestamp.Time(end)
	return getTimeRangesForSelector(&aligned, n, nil, evalRange)
}

// Only an unconditional, literal label assignment proves disjoint match keys.
func disjointConstantLabels(e *parser.BinaryExpr) bool {
	constant := func(expr parser.Expr) (string, string) {
		for {
			paren, ok := expr.(*parser.ParenExpr)
			if !ok {
				break
			}
			expr = paren.Expr
		}
		call, ok := expr.(*parser.Call)
		if !ok || call.Func.Name != "label_replace" || len(call.Args) != 5 {
			return "", ""
		}
		values := make([]string, 4)
		for i := range values {
			arg, ok := call.Args[i+1].(*parser.StringLiteral)
			if !ok {
				return "", ""
			}
			values[i] = arg.Val
		}
		if values[0] == "" || values[0] == labels.MetricName || values[1] == "" || strings.Contains(values[1], "$") || values[2] != "" || values[3] != "" {
			return "", ""
		}
		return values[0], values[1]
	}
	name, left := constant(e.LHS)
	rightName, right := constant(e.RHS)
	if name == "" || name != rightName || left == right {
		return false
	}
	included := slices.Contains(e.VectorMatching.MatchingLabels, name)
	return included == e.VectorMatching.On
}

func (ng *Engine) getLastSubqueryInterval(path []parser.Node) time.Duration {
	var interval time.Duration
	for _, node := range path {
		if n, ok := node.(*parser.SubqueryExpr); ok {
			interval = n.Step
			if n.Step == 0 {
				interval = time.Duration(ng.noStepSubqueryIntervalFn(durationMilliseconds(n.Range))) * time.Millisecond
			}
		}
	}
	return interval
}

func (ng *Engine) populateSeries(ctx context.Context, querier storage.Querier, s *parser.EvalStmt, strictCompatibility, meterSteps bool,
	selectDemand func(context.Context, *storage.SelectHints, *parser.VectorSelector) storage.SeriesSet,
) {
	// Whenever a MatrixSelector is evaluated, evalRange is set to the corresponding range.
	// The evaluation of the VectorSelector inside then evaluates the given range and unsets
	// the variable.
	var evalRange time.Duration
	type chunkSelectMetadata interface {
		ChunkSelectMetadataEnabled() bool
		ChunkSelectEmpty(context.Context, parser.Expr, map[*parser.VectorSelector]*storage.SelectHints) bool
	}
	var selectorHints map[*parser.VectorSelector]*storage.SelectHints
	var selectSeriesFor []func(bool)
	metadata, checkMetadata := querier.(chunkSelectMetadata)
	if strictCompatibility && checkMetadata && metadata.ChunkSelectMetadataEnabled() && !meterSteps && !ng.enableTypeAndUnitLabels && !ng.enableDelayedNameRemoval {
		selectorHints = make(map[*parser.VectorSelector]*storage.SelectHints)
	}

	parser.Inspect(s.Expr, func(node parser.Node, path []parser.Node) error {
		switch n := node.(type) {
		case *parser.VectorSelector:
			start, end := getTimeRangesForSelector(s, n, path, evalRange)
			interval := ng.getLastSubqueryInterval(path)
			if interval == 0 {
				interval = s.Interval
			}
			hints := &storage.SelectHints{
				Start: start,
				End:   end,
				Step:  durationMilliseconds(interval),
				Range: durationMilliseconds(evalRange),
				Func:  extractFuncFromPath(path),
			}
			if !n.Smoothed && !n.Anchored {
				hints.EvalStart, hints.EvalEnd, hints.EvalStep = ng.selectorEvaluationGrid(s, n, path, meterSteps)
				hints.LookbackDelta = durationMilliseconds(s.LookbackDelta)
				hints.SelectWindows = hints.EvalStart <= hints.EvalEnd && hints.EvalStart >= start && hints.EvalEnd <= end
				// The range reader can retain a point beyond its current window.
				// Keep points in gaps and at the tail available to the meter.
				if meterSteps && evalRange != 0 && (hints.EvalStep > hints.Range || hints.EvalEnd < end) {
					hints.SelectWindows = false
				}
				hints.SelectLatest = evalRange == 0 && hints.SelectWindows
			}
			hints.By, hints.Grouping = extractGroupsFromPath(path)
			selectSeries := func() storage.SeriesSet {
				return querier.Select(ctx, true, hints, n.LabelMatchers...)
			}
			if strictCompatibility {
				if q, ok := querier.(interface {
					SelectParsed(context.Context, *storage.SelectHints, int64, *parser.VectorSelector) storage.SeriesSet
				}); ok {
					alignedStart := start
					if hints.SelectWindows && len(path) != 0 {
						lower, upper := ng.selectorFetchRange(s, n, path, evalRange)
						if lower > start && lower <= hints.EvalStart && upper == end {
							alignedStart = lower
						}
					}
					selectSeries = func() storage.SeriesSet { return q.SelectParsed(ctx, hints, alignedStart, n) }
				}
			} else if selectDemand != nil {
				selectSeries = func() storage.SeriesSet { return selectDemand(ctx, hints, n) }
			}
			evalRange = 0
			deferSelect := strictCompatibility && mqeDefersSelector(n, path)
			open := func(empty bool) {
				switch {
				case empty:
					n.UnexpandedSeriesSet = storage.EmptySeriesSet()
				case deferSelect:
					n.UnexpandedSeriesSet = &deferredSeriesSet{selectSeries: selectSeries}
				default:
					n.UnexpandedSeriesSet = selectSeries()
				}
			}
			if selectorHints == nil {
				open(false)
			} else {
				selectorHints[n] = hints
				selectSeriesFor = append(selectSeriesFor, open)
			}
		case *parser.MatrixSelector:
			evalRange = n.Range
		}
		return nil
	})
	if selectorHints != nil {
		empty := metadata.ChunkSelectEmpty(ctx, s.Expr, selectorHints)
		for _, open := range selectSeriesFor {
			open(empty)
		}
	}
}

// mqeDefersSelector leaves demand-sensitive operands for the evaluator to open.
func mqeDefersSelector(selector *parser.VectorSelector, path []parser.Node) bool {
	for i, ancestor := range path {
		binary, ok := ancestor.(*parser.BinaryExpr)
		if !ok {
			continue
		}
		if binary.Op == parser.LOR && disjointConstantLabels(binary) {
			return true
		}
		if binary.Op != parser.LAND && binary.Op != parser.LUNLESS {
			continue
		}
		var child parser.Node = selector
		if i+1 < len(path) {
			child = path[i+1]
		}
		if child == binary.RHS {
			return true
		}
	}
	return false
}

// An empty AND/UNLESS left side never requests right-side metadata in MQE.
type deferredSeriesSet struct {
	selectSeries func() storage.SeriesSet
	set          storage.SeriesSet
}

func (s *deferredSeriesSet) load() storage.SeriesSet {
	if s.set == nil {
		s.set = s.selectSeries()
		s.selectSeries = nil
	}
	return s.set
}

func (s *deferredSeriesSet) Next() bool                        { return s.load().Next() }
func (s *deferredSeriesSet) At() storage.Series                { return s.load().At() }
func (s *deferredSeriesSet) Err() error                        { return s.load().Err() }
func (s *deferredSeriesSet) Warnings() annotations.Annotations { return s.load().Warnings() }
func (s *deferredSeriesSet) ExpandSeriesSet(ctx context.Context) ([]storage.Series, annotations.Annotations, error) {
	return expandSeriesSet(ctx, s.load())
}

// selectorEvaluationGrid exposes the actual selector times rather than inferring
// them from the fetch bounds. Subqueries align independently to their own step;
// @ fixes evaluation time and each original offset shifts that time once.
// go-graphite extension: patches/prometheus-select-grid.patch.
func (ng *Engine) selectorEvaluationGrid(s *parser.EvalStmt, n *parser.VectorSelector, path []parser.Node, meterSteps bool) (int64, int64, int64) {
	start, end, step := timestamp.FromTime(s.Start), timestamp.FromTime(s.End), durationMilliseconds(s.Interval)
	for _, node := range path {
		subq, ok := node.(*parser.SubqueryExpr)
		if !ok {
			continue
		}
		if meterSteps {
			g, _ := (memoryGrid{start, end, step}).subquery(subq, ng.noStepSubqueryIntervalFn)
			start, end, step = g.start, g.end, g.interval
			if end < start {
				return start, end, step
			}
			continue
		}
		if step > 0 && end >= start {
			end = start + (end-start)/step*step
		}
		offset := durationMilliseconds(subq.OriginalOffset)
		if subq.Timestamp != nil {
			start, end = *subq.Timestamp, *subq.Timestamp
		}
		end -= offset
		lower := start - offset - durationMilliseconds(subq.Range)
		step = durationMilliseconds(subq.Step)
		if step == 0 {
			step = ng.noStepSubqueryIntervalFn(durationMilliseconds(subq.Range))
		}
		start = step * (lower / step)
		if start <= lower {
			start += step
		}
		if end < start {
			return start, end, step
		}
	}
	if step > 0 && end >= start {
		end = start + (end-start)/step*step
	}
	if n.Timestamp != nil {
		start, end, step = *n.Timestamp, *n.Timestamp, 0
	}
	offset := durationMilliseconds(n.OriginalOffset)
	return start - offset, end - offset, step
}

// extractFuncFromPath walks up the path and searches for the first instance of
// a function or aggregation.
func extractFuncFromPath(p []parser.Node) string {
	if len(p) == 0 {
		return ""
	}
	switch n := p[len(p)-1].(type) {
	case *parser.AggregateExpr:
		return n.Op.String()
	case *parser.Call:
		return n.Func.Name
	case *parser.BinaryExpr:
		// If we hit a binary expression we terminate since we only care about functions
		// or aggregations over a single metric.
		return ""
	}
	return extractFuncFromPath(p[:len(p)-1])
}

// extractGroupsFromPath parses vector outer function and extracts grouping information if by or without was used.
func extractGroupsFromPath(p []parser.Node) (bool, []string) {
	if len(p) == 0 {
		return false, nil
	}
	if n, ok := p[len(p)-1].(*parser.AggregateExpr); ok {
		return !n.Without, n.Grouping
	}
	return false, nil
}

// checkAndExpandSeriesSet expands expr's UnexpandedSeriesSet into expr's Series.
// If the Series field is already non-nil, it's a no-op.
func checkAndExpandSeriesSet(ctx context.Context, expr parser.Expr) (annotations.Annotations, error) {
	switch e := expr.(type) {
	case *parser.MatrixSelector:
		return checkAndExpandSeriesSet(ctx, e.VectorSelector)
	case *parser.VectorSelector:
		if e.Series != nil {
			return nil, nil
		}
		span := trace.SpanFromContext(ctx)
		if span.IsRecording() {
			span.AddEvent("expand start", trace.WithAttributes(attribute.String("selector", e.String())))
		}
		series, ws, err := expandSeriesSet(ctx, e.UnexpandedSeriesSet)
		if e.SkipHistogramBuckets {
			for i := range series {
				series[i] = newHistogramStatsSeries(series[i])
			}
		}
		e.Series = series
		if span.IsRecording() {
			span.AddEvent("expand end", trace.WithAttributes(attribute.Int("num_series", len(series))))
		}
		return ws, err
	}
	return nil, nil
}

func expandSeriesSet(ctx context.Context, it storage.SeriesSet) (res []storage.Series, ws annotations.Annotations, err error) {
	// Native readers can transfer an already validated, sorted header slice.
	if bulk, ok := it.(interface {
		ExpandSeriesSet(context.Context) ([]storage.Series, annotations.Annotations, error)
	}); ok {
		return bulk.ExpandSeriesSet(ctx)
	}
	for it.Next() {
		select {
		case <-ctx.Done():
			return nil, nil, ctx.Err()
		default:
		}
		res = append(res, it.At())
	}
	return res, it.Warnings(), it.Err()
}

type errWithWarnings struct {
	err      error
	warnings annotations.Annotations
}

func (e errWithWarnings) Error() string { return e.err.Error() }

// An evaluator evaluates the given expressions over the given fixed
// timestamps. It is attached to an engine through which it connects to a
// querier and reports errors. On timeout or cancellation of its context it
// terminates.
type evaluator struct {
	startTimestamp int64 // Start time in milliseconds.
	endTimestamp   int64 // End time in milliseconds.
	interval       int64 // Interval in milliseconds.

	maxSamples               int
	currentSamples           int
	logger                   *slog.Logger
	lookbackDelta            time.Duration
	samplesStats             *stats.QuerySamples
	noStepSubqueryIntervalFn func(rangeMillis int64) int64
	enableDelayedNameRemoval bool
	enableTypeAndUnitLabels  bool
	useStartTimestamps       bool
	rangeOptimizations       bool
	disableRangeFastPaths    bool
	inSubquery               bool
	rangeSum                 *rangeSum
	querier                  storage.Querier
	strictCompatibility      bool
	mqeMetadata              *mqeMetadataState
	memory                   *estimatedMemory
	memoryPlan               *memoryPlan
	meterSamples             map[*memoryPlanNode]map[string]memorySamples
}

// The ordering code needs labels and counts after a parent's evaluator has
// returned a child's point buffers to the pool.
type mqeCompletedSeries struct {
	labels []labels.Labels
	count  int
}

type mqeMetadataState struct {
	series            map[parser.Expr][]labels.Labels
	completed         map[parser.Expr]mqeCompletedSeries
	unknownSubqueries map[*parser.VectorSelector]struct{}
}

// errorf causes a panic with the input formatted into an error.
func (ev *evaluator) errorf(format string, args ...any) {
	ev.error(fmt.Errorf(format, args...))
}

// error causes a panic with the given error.
func (*evaluator) error(err error) {
	panic(err)
}

// recover is the handler that turns panics into returns from the top level of evaluation.
func (ev *evaluator) recover(expr parser.Expr, ws *annotations.Annotations, errp *error) {
	e := recover()
	if e == nil {
		return
	}

	switch err := e.(type) {
	case runtime.Error:
		// Print the stack trace but do not inhibit the running application.
		buf := make([]byte, 64<<10)
		buf = buf[:runtime.Stack(buf, false)]

		ev.logger.Error("runtime panic during query evaluation", "expr", expr.String(), "err", e, "stacktrace", string(buf))
		*errp = fmt.Errorf("unexpected error: %w", err)
	case errWithWarnings:
		*errp = err.err
		ws.Merge(err.warnings)
	case error:
		*errp = err
	default:
		*errp = fmt.Errorf("%v", err)
	}
}

func (ev *evaluator) Eval(ctx context.Context, expr parser.Expr) (v parser.Value, ws annotations.Annotations, err error) {
	defer ev.recover(expr, &ws, &err)

	if m := ev.memory; m != nil {
		if m.literalBinary != nil {
			m.slice(ev.numSteps(), memoryFloatPoint)
		}
		if m.plan != nil {
			ev.memoryPlan = m.plan
			ev.memoryPlan.root.setGrid(memoryGrid{ev.startTimestamp, ev.endTimestamp, ev.interval}, ev.noStepSubqueryIntervalFn)
		}
	}
	v, ws = ev.eval(ctx, expr)
	if m := ev.memory; m != nil && !m.modeled() && m.instant && expr.Type() == parser.ValueTypeVector {
		m.slice(len(v.(Matrix)), memoryVectorSample)
	}
	if m := ev.memory; m != nil && ev.memoryPlan != nil {
		// The query takes ownership only after accounting succeeds.
		accounted := false
		defer func() {
			if !accounted {
				for _, series := range v.(Matrix) {
					putFPointSlice(series.Floats, ev.strictCompatibility)
					putHPointSlice(series.Histograms)
				}
			}
		}()
		// The evaluator meters the matrices it materializes. Replay the
		// streaming operator lifetimes against a fresh copy of the same cap.
		meter := estimatedMemory{limit: m.limit, instant: m.instant, plan: ev.memoryPlan}
		meter.consumePlan(ctx, ev)
		accounted = true
	}
	if ev.enableDelayedNameRemoval {
		v = ev.cleanupMetricLabels(v)
	}
	return v, ws, nil
}

// EvalSeriesHelper stores extra information about a series.
type EvalSeriesHelper struct {
	// Ordinal number of join signature, used to map left-hand to right-hand in
	// binary operations. For example given the following series, if
	// the join signature is job, instance then:
	// metric{job="a", instance="1", other="x"} -> sigOrdinal 0
	// metric{job="a", instance="1", other="y"} -> sigOrdinal 0
	// metric{job="a", instance="2", other="x"} -> sigOrdinal 1
	sigOrdinal    int
	seriesOrdinal int
}

type cachedResultMetric struct {
	metric labels.Labels
	hash   uint64
}

// EvalNodeHelper stores extra information and caches for evaluating a single node across steps.
type EvalNodeHelper struct {
	strictCompatibility bool

	// Evaluation timestamp.
	Ts int64
	// Vector that can be used for output.
	Out Vector

	// Caches.
	// funcHistogramQuantile and funcHistogramFraction for classic histograms.
	signatureToMetricWithBuckets map[string]*metricWithBuckets
	nativeHistogramSamples       []Sample
	// funcHistogramQuantiles for histograms.
	quantileStrs                  map[float64]string
	signatureToLabelsWithQuantile map[string]map[float64]labels.Labels

	lb           *labels.Builder
	lblBuf       []byte
	lblResultBuf []byte

	// For binary vector matching.
	rightSigs          []Sample
	sigsPresent        []bool
	matchedSigs        []map[uint64]struct{}
	matchedSigsPresent []bool
	resultMetric       map[string]labels.Labels
	resultByOrdinal    map[[2]int]cachedResultMetric
	rightOrdinals      []int
	numSigs            int
	outHashes          []uint64
	firstMatched       []uint64

	mqeExprs    []parser.Expr
	mqeMatrices []Matrix

	// For info series matching.
	rightStrSigs map[string]Sample

	// Additional options for the evaluation.
	enableDelayedNameRemoval bool

	// StartTimestamps optionally provides sample start timestamps aligned with matrix samples.
	StartTimestamps *StartTimestamps

	floatWindowResetFree bool
}

func (enh *EvalNodeHelper) resetSigsPresent() []bool {
	if len(enh.sigsPresent) == 0 {
		enh.sigsPresent = make([]bool, enh.numSigs)
	} else {
		clear(enh.sigsPresent)
	}
	return enh.sigsPresent
}

func (enh *EvalNodeHelper) resetMatchedSigsPresent() []bool {
	if len(enh.matchedSigsPresent) == 0 {
		enh.matchedSigsPresent = make([]bool, enh.numSigs)
	} else {
		clear(enh.matchedSigsPresent)
	}
	return enh.matchedSigsPresent
}

func (enh *EvalNodeHelper) resetRightSigs() []Sample {
	if enh.rightSigs == nil {
		enh.rightSigs = make([]Sample, enh.numSigs)
	} else {
		clear(enh.rightSigs)
	}
	return enh.rightSigs
}

func (enh *EvalNodeHelper) resetMatchedSigs() []map[uint64]struct{} {
	if enh.matchedSigs == nil {
		enh.matchedSigs = make([]map[uint64]struct{}, enh.numSigs)
	} else {
		for i := range enh.matchedSigs {
			clear(enh.matchedSigs[i])
		}
	}
	return enh.matchedSigs
}

func (enh *EvalNodeHelper) resetBuilder(lbls labels.Labels) {
	if enh.lb == nil {
		enh.lb = labels.NewBuilder(lbls)
	} else {
		enh.lb.Reset(lbls)
	}
}

// resetHistograms prepares the histogram caches by splitting the given vector into native and classic histograms.
func (enh *EvalNodeHelper) resetHistograms(inVec Vector, arg parser.Expr) annotations.Annotations {
	var annos annotations.Annotations

	if enh.signatureToMetricWithBuckets == nil {
		enh.signatureToMetricWithBuckets = map[string]*metricWithBuckets{}
	} else {
		for _, v := range enh.signatureToMetricWithBuckets {
			v.buckets = v.buckets[:0]
		}
	}
	enh.nativeHistogramSamples = enh.nativeHistogramSamples[:0]

	for _, sample := range inVec {
		// We are only looking for classic buckets here. Remember
		// the histograms for later treatment.
		if sample.H != nil {
			enh.nativeHistogramSamples = append(enh.nativeHistogramSamples, sample)
			continue
		}

		upperBound, err := strconv.ParseFloat(
			sample.Metric.Get(model.BucketLabel), 64,
		)
		if err != nil {
			if enh.enableDelayedNameRemoval {
				annos.Add(annotations.NewBadBucketLabelWarning(sample.Metric.Get(labels.MetricName), sample.Metric.Get(model.BucketLabel), arg.PositionRange()))
			} else {
				annos.Add(annotations.NewBadBucketLabelWarning("", sample.Metric.Get(model.BucketLabel), arg.PositionRange()))
			}
			continue
		}
		enh.lblBuf = sample.Metric.BytesWithoutLabels(enh.lblBuf, labels.BucketLabel)
		mb, ok := enh.signatureToMetricWithBuckets[string(enh.lblBuf)]
		if !ok {
			sample.Metric = labels.NewBuilder(sample.Metric).
				Del(excludedLabels...).
				Labels()
			mb = &metricWithBuckets{sample.Metric, nil}
			enh.signatureToMetricWithBuckets[string(enh.lblBuf)] = mb
		}
		mb.buckets = append(mb.buckets, Bucket{upperBound, sample.F})
	}

	for idx, sample := range enh.nativeHistogramSamples {
		// We have to reconstruct the exact same signature as above for
		// a classic histogram, just ignoring any le label.
		enh.lblBuf = sample.Metric.Bytes(enh.lblBuf)
		if mb, ok := enh.signatureToMetricWithBuckets[string(enh.lblBuf)]; ok && len(mb.buckets) > 0 {
			// At this data point, we have classic histogram
			// buckets and a native histogram with the same name and
			// labels. Do not evaluate anything.
			if enh.enableDelayedNameRemoval {
				annos.Add(annotations.NewMixedClassicNativeHistogramsWarning(sample.Metric.Get(labels.MetricName), arg.PositionRange()))
			} else {
				annos.Add(annotations.NewMixedClassicNativeHistogramsWarning("", arg.PositionRange()))
			}
			delete(enh.signatureToMetricWithBuckets, string(enh.lblBuf))
			enh.nativeHistogramSamples[idx].H = nil
			continue
		}
	}
	return annos
}

func (enh *EvalNodeHelper) getOrCreateLblsWithQuantile(lbls labels.Labels, quantileLabel string, q float64) labels.Labels {
	if enh.signatureToLabelsWithQuantile == nil {
		enh.signatureToLabelsWithQuantile = make(map[string]map[float64]labels.Labels)
	}

	enh.lblBuf = lbls.Bytes(enh.lblBuf)
	cachedLbls, ok := enh.signatureToLabelsWithQuantile[string(enh.lblBuf)]
	if !ok {
		cachedLbls = make(map[float64]labels.Labels, len(enh.quantileStrs))
		enh.signatureToLabelsWithQuantile[string(enh.lblBuf)] = cachedLbls
	}

	cachedLblsWithQuantile, ok := cachedLbls[q]
	if !ok {
		quantileStr := "NaN"
		if !math.IsNaN(q) {
			// Cannot do map lookup by NaN key.
			quantileStr = enh.quantileStrs[q]
		}
		cachedLblsWithQuantile = labels.NewBuilder(lbls).
			Set(quantileLabel, quantileStr).
			Labels()

		cachedLbls[q] = cachedLblsWithQuantile
	}

	return cachedLblsWithQuantile
}

// rangeEval evaluates the given expressions, and then for each step calls
// the given funcCall with the values computed for each expression at that
// step. The return value is the combination into time series of all the
// function call results.
// The matching (if provided) can be used to prepare the helper
// for each series, then passed to each call funcCall.
func (ev *evaluator) rangeEval(ctx context.Context, matching *parser.VectorMatching, funcCall func([]Vector, Matrix, [][]EvalSeriesHelper, *EvalNodeHelper) (Vector, annotations.Annotations), exprs ...parser.Expr) (Matrix, annotations.Annotations) {
	return ev.rangeEvalWithMetadata(ctx, matching, false, nil, funcCall, exprs...)
}

func (ev *evaluator) rangeEvalAndUnless(ctx context.Context, matching *parser.VectorMatching, isUnless bool, funcCall func([]Vector, Matrix, [][]EvalSeriesHelper, *EvalNodeHelper) (Vector, annotations.Annotations), exprs ...parser.Expr) (Matrix, annotations.Annotations) {
	if !ev.strictCompatibility {
		return ev.rangeEval(ctx, matching, funcCall, exprs...)
	}
	left, leftKnown, warnings, err := ev.mqePreflightMetadata(ctx, exprs[0])
	if err != nil {
		ev.error(errWithWarnings{err, warnings})
	}
	if leftKnown {
		if len(left) == 0 {
			return Matrix{}, warnings
		}
		right, rightKnown, ws, err := ev.mqePreflightMetadata(ctx, exprs[1])
		warnings.Merge(ws)
		if err != nil {
			ev.error(errWithWarnings{err, warnings})
		}
		if rightKnown && !isUnless && len(mqeBinaryMetadata(&parser.BinaryExpr{Op: parser.LAND, VectorMatching: matching}, left, right)) == 0 {
			return Matrix{}, warnings
		}
	}
	result, ws := ev.rangeEvalWithMetadata(ctx, matching, true, nil, funcCall, exprs...)
	warnings.Merge(ws)
	return result, warnings
}

func (ev *evaluator) rangeEvalWithMetadata(ctx context.Context, matching *parser.VectorMatching, skipEmpty bool, binary *parser.BinaryExpr, funcCall func([]Vector, Matrix, [][]EvalSeriesHelper, *EvalNodeHelper) (Vector, annotations.Annotations), exprs ...parser.Expr) (Matrix, annotations.Annotations) {
	numSteps := int((ev.endTimestamp-ev.startTimestamp)/ev.interval) + 1
	matrixes := make([]Matrix, len(exprs))
	originalNumSamples := ev.currentSamples
	useSignatures := matching != nil

	var warnings annotations.Annotations
	for i, e := range exprs {
		if skipEmpty && i == 1 {
			if metadata, ok := ev.mqeExprMetadata(exprs[0]); ok && len(metadata) == 0 {
				for _, series := range matrixes[0] {
					putFPointSlice(series.Floats, ev.strictCompatibility)
					putHPointSlice(series.Histograms)
				}
				ev.currentSamples = originalNumSamples
				return Matrix{}, warnings
			}
		}
		// Functions will take string arguments from the expressions, not the values.
		if e == nil || e.Type() == parser.ValueTypeString {
			continue
		}
		// ev.currentSamples will be updated to the correct value within the ev.eval call.
		val, ws := ev.eval(ctx, e)
		warnings.Merge(ws)
		matrixes[i] = val.(Matrix)
	}

	// Errors, annotations and sample counts from both children are already
	// accounted for. A join with two empty inputs cannot produce points.
	if ev.strictCompatibility && ev.memory == nil && !ev.disableRangeFastPaths && binary != nil && matching != nil &&
		len(matrixes[0]) == 0 && len(matrixes[1]) == 0 && ev.currentSamples <= ev.maxSamples {
		if err := contextDone(ctx, "expression evaluation"); err != nil {
			ev.error(err)
		}
		ev.samplesStats.UpdatePeak(ev.currentSamples)
		ev.currentSamples = originalNumSamples
		return Matrix{}, warnings
	}

	if ev.strictCompatibility && binary != nil && !ev.disableRangeFastPaths && numSteps > 1 {
		if mat, ok := ev.rangeEvalFloatBinary(ctx, binary, matrixes, numSteps); ok {
			ev.currentSamples = originalNumSamples + mat.TotalSamples()
			ev.samplesStats.UpdatePeak(ev.currentSamples)
			return mat, warnings
		}
	}

	// Keep the original point slices so they can be returned to the pool
	// after gatherVector has advanced the input matrices.
	origMatrixes := make([]Matrix, len(exprs))
	for i, matrix := range matrixes {
		origMatrixes[i] = slices.Clone(matrix)
	}

	vectors := make([]Vector, len(exprs)) // Input vectors for the function.
	// Create an output vector that is as big as the input matrix with
	// the most time series.
	biggestLen := 1
	for i := range exprs {
		vectors[i] = make(Vector, 0, len(matrixes[i]))
		if len(matrixes[i]) > biggestLen {
			biggestLen = len(matrixes[i])
		}
	}
	enh := &EvalNodeHelper{Out: make(Vector, 0, biggestLen), enableDelayedNameRemoval: ev.enableDelayedNameRemoval, strictCompatibility: ev.strictCompatibility}
	type seriesAndTimestamp struct {
		Series
		ts int64
	}
	var seriess map[uint64]seriesAndTimestamp
	var seriesPointers map[uint64]*seriesAndTimestamp
	if ev.rangeOptimizations {
		seriesPointers = make(map[uint64]*seriesAndTimestamp, biggestLen)
	} else {
		seriess = make(map[uint64]seriesAndTimestamp, biggestLen)
	}
	tempNumSamples := ev.currentSamples

	var (
		seriesHelpers [][]EvalSeriesHelper
		bufHelpers    [][]EvalSeriesHelper // Buffer updated on each step
	)

	if useSignatures {
		if ev.strictCompatibility && (matching.Card == parser.CardManyToOne || matching.Card == parser.CardOneToMany) {
			enh.mqeExprs, enh.mqeMatrices = exprs, origMatrixes
		}
		sigf := vectorMatchKeyBytes(matching, make([]byte, 0, 1024), ev.strictCompatibility)

		seriesHelpers = make([][]EvalSeriesHelper, len(exprs))
		bufHelpers = make([][]EvalSeriesHelper, len(exprs))

		signatureToOrdinal := make(map[string]int)

		for i := range exprs {
			seriesHelpers[i] = make([]EvalSeriesHelper, len(matrixes[i]))
			bufHelpers[i] = make([]EvalSeriesHelper, len(matrixes[i]))

			for si, series := range matrixes[i] {
				sig := sigf(series.Metric)

				if sigOrd, ok := signatureToOrdinal[string(sig)]; ok {
					seriesHelpers[i][si] = EvalSeriesHelper{sigOrdinal: sigOrd, seriesOrdinal: si + 1}
					continue
				}

				signatureToOrdinal[string(sig)] = enh.numSigs
				seriesHelpers[i][si] = EvalSeriesHelper{sigOrdinal: enh.numSigs, seriesOrdinal: si + 1}
				enh.numSigs++
			}
		}
	}

	for ts := ev.startTimestamp; ts <= ev.endTimestamp; ts += ev.interval {
		if err := contextDone(ctx, "expression evaluation"); err != nil {
			ev.error(err)
		}
		// Reset number of samples in memory after each timestamp.
		ev.currentSamples = tempNumSamples
		// Gather input vectors for this timestamp.
		for i := range exprs {
			var bh []EvalSeriesHelper
			var sh []EvalSeriesHelper
			if useSignatures {
				bh = bufHelpers[i][:0]
				sh = seriesHelpers[i]
			}
			vectors[i], bh = ev.gatherVector(ts, matrixes[i], vectors[i], bh, sh)
			if useSignatures {
				bufHelpers[i] = bh
			}
		}

		// Make the function call.
		enh.Ts = ts
		result, ws := funcCall(vectors, nil, bufHelpers, enh)
		enh.Out = result[:0] // Reuse result vector.
		warnings.Merge(ws)

		vecNumSamples := result.TotalSamples()
		ev.currentSamples += vecNumSamples
		// When we reset currentSamples to tempNumSamples during the next iteration of the loop it also
		// needs to include the samples from the result here, as they're still in memory.
		tempNumSamples += vecNumSamples
		ev.samplesStats.UpdatePeak(ev.currentSamples)

		if ev.currentSamples > ev.maxSamples {
			ev.error(ErrTooManySamples(env))
		}

		// If this could be an instant query, shortcut so as not to change sort order.
		if ev.endTimestamp == ev.startTimestamp {
			if !ev.enableDelayedNameRemoval && result.ContainsSameLabelset() {
				ev.errorf("vector cannot contain metrics with the same labelset")
			}
			mat := make(Matrix, len(result))
			for i, s := range result {
				if s.H == nil {
					mat[i] = Series{Metric: s.Metric, Floats: []FPoint{{T: ts, F: s.F}}, DropName: s.DropName}
				} else {
					mat[i] = Series{Metric: s.Metric, Histograms: []HPoint{{T: ts, H: s.H}}, DropName: s.DropName}
				}
			}
			ev.currentSamples = originalNumSamples + mat.TotalSamples()
			ev.samplesStats.UpdatePeak(ev.currentSamples)
			return mat, warnings
		}

		// Add samples in output vector to output series.
		for i, sample := range result {
			if !ev.rangeOptimizations {
				h := sample.Metric.Hash()
				ss, ok := seriess[h]
				if ok {
					if ss.ts == ts {
						ev.errorf("vector cannot contain metrics with the same labelset")
					}
					ss.ts = ts
				} else {
					ss = seriesAndTimestamp{Series{Metric: sample.Metric, DropName: sample.DropName}, ts}
				}
				ev.addToSeries(&ss.Series, enh.Ts, sample.F, sample.H, numSteps)
				seriess[h] = ss
				continue
			}
			var h uint64
			if len(enh.outHashes) == len(result) {
				h = enh.outHashes[i]
			} else {
				h = sample.Metric.Hash()
			}
			ss, ok := seriesPointers[h]
			if ok {
				if ss.ts == ts {
					ev.errorf("vector cannot contain metrics with the same labelset")
				}
				ss.ts = ts
			} else {
				ss = &seriesAndTimestamp{Series{Metric: sample.Metric, DropName: sample.DropName}, ts}
				seriesPointers[h] = ss
			}
			ev.addToSeries(&ss.Series, enh.Ts, sample.F, sample.H, numSteps)
		}
	}

	// Reuse the original point slices.
	for _, m := range origMatrixes {
		for _, s := range m {
			putFPointSlice(s.Floats, ev.strictCompatibility)
			putHPointSlice(s.Histograms)
		}
	}
	// Assemble the output matrix. By the time we get here we know we don't have too many samples.
	mat := make(Matrix, 0, len(seriess)+len(seriesPointers))
	for _, ss := range seriess {
		mat = append(mat, ss.Series)
	}
	for _, ss := range seriesPointers {
		mat = append(mat, ss.Series)
	}
	ev.currentSamples = originalNumSamples + mat.TotalSamples()
	ev.samplesStats.UpdatePeak(ev.currentSamples)
	return mat, warnings
}

func (ev *evaluator) rangeEvalAgg(ctx context.Context, aggExpr *parser.AggregateExpr, sortedGrouping []string, inputMatrix Matrix, params *fParams) (Matrix, annotations.Annotations) {
	// Parameterized aggregations must still validate their parameters and
	// report warnings even when no series were selected.
	if ev.strictCompatibility && ev.memory == nil && !ev.disableRangeFastPaths && len(inputMatrix) == 0 && aggExpr.Param == nil && ev.currentSamples <= ev.maxSamples {
		if err := contextDone(ctx, "expression evaluation"); err != nil {
			ev.error(err)
		}
		return nil, nil
	}
	var annos annotations.Annotations

	enh := &EvalNodeHelper{enableDelayedNameRemoval: ev.enableDelayedNameRemoval, strictCompatibility: ev.strictCompatibility}
	tempNumSamples := ev.currentSamples

	// Create a mapping from input series to output groups.
	buf := make([]byte, 0, 1024)
	groupToResultIndex := make(map[uint64]int)
	seriesToResult := make([]int, len(inputMatrix))
	var result Matrix

	groupCount := 0
	// MQE emits a group after its last contributing input series.
	for si := len(inputMatrix) - 1; si >= 0; si-- {
		series := inputMatrix[si]
		var groupingKey uint64
		groupingKey, buf = generateGroupingKey(series.Metric, sortedGrouping, aggExpr.Without, buf)
		index, ok := groupToResultIndex[groupingKey]
		// Add a new group if it doesn't exist.
		if !ok {
			if aggExpr.Op != parser.TOPK && aggExpr.Op != parser.BOTTOMK && aggExpr.Op != parser.LIMITK && aggExpr.Op != parser.LIMIT_RATIO {
				m := generateGroupingLabels(enh, series.Metric, aggExpr.Without, sortedGrouping)
				result = append(result, Series{Metric: m})
			}
			index = groupCount
			groupToResultIndex[groupingKey] = index
			groupCount++
		}
		seriesToResult[si] = index
	}
	slices.Reverse(result)
	for i := range seriesToResult {
		seriesToResult[i] = groupCount - 1 - seriesToResult[i]
	}
	if ev.rangeOptimizations && ev.rangeAggregationFloat(ctx, aggExpr.Op, inputMatrix, result, seriesToResult) {
		dst := 0
		for _, series := range result {
			if len(series.Floats) > 0 {
				result[dst] = series
				dst++
			}
		}
		return result[:dst], annos
	}
	// Keep a copy of the original point slice so that it can be returned to the pool.
	origMatrix := slices.Clone(inputMatrix)
	defer func() {
		for _, s := range origMatrix {
			putFPointSlice(s.Floats, ev.strictCompatibility)
			putHPointSlice(s.Histograms)
		}
	}()

	if ev.strictCompatibility && ev.inSubquery && ev.memory == nil && !ev.disableRangeFastPaths && aggExpr.Op == parser.SUM {
		// The output has at most one point per step. A dense float input
		// always advances before the output overwrites a point. A sparse
		// float input is also safe when it is the only member of its group.
		steps := ev.numSteps()
		owners := make([]int, len(result))
		for i, group := range seriesToResult {
			owner := owners[group]
			s := &origMatrix[i]
			switch {
			case owner > 0 && len(origMatrix[owner-1].Floats) == steps:
			case len(s.Histograms) == 0 && (owner == 0 || len(s.Floats) == steps):
				owners[group] = i + 1
			default:
				owners[group] = -1
			}
		}
		for i, owner := range owners {
			if owner > 0 {
				s := &origMatrix[owner-1]
				result[i].Floats, s.Floats = s.Floats[:0], nil
			}
		}
	}
	groups := make([]groupedAggregation, groupCount)

	var seriess map[uint64]Series

	switch aggExpr.Op {
	case parser.TOPK, parser.BOTTOMK, parser.LIMITK:
		// Return early if all k values are less than one.
		if params.Max() < 1 {
			return nil, annos
		}
		if params.HasAnyNaN() {
			ev.errorf("Parameter value is NaN")
		}
		if fParam := params.Min(); fParam <= minInt64 {
			ev.errorf("Scalar value %v underflows int64", fParam)
		}
		if fParam := params.Max(); fParam >= maxInt64 {
			ev.errorf("Scalar value %v overflows int64", fParam)
		}
		seriess = make(map[uint64]Series, len(inputMatrix))

	case parser.LIMIT_RATIO:
		// Return early if all r values are zero.
		if params.Max() == 0 && params.Min() == 0 {
			return nil, annos
		}
		if params.HasAnyNaN() {
			ev.errorf("Ratio value is NaN")
		}
		if params.Max() > 1.0 {
			annos.Add(annotations.NewInvalidRatioWarning(params.Max(), 1.0, aggExpr.Param.PositionRange()))
		}
		if params.Min() < -1.0 {
			annos.Add(annotations.NewInvalidRatioWarning(params.Min(), -1.0, aggExpr.Param.PositionRange()))
		}
		seriess = make(map[uint64]Series, len(inputMatrix))

	case parser.QUANTILE:
		if params.HasAnyNaN() {
			annos.Add(annotations.NewInvalidQuantileWarning(math.NaN(), aggExpr.Param.PositionRange()))
		}
		if params.Max() > 1 {
			annos.Add(annotations.NewInvalidQuantileWarning(params.Max(), aggExpr.Param.PositionRange()))
		}
		if params.Min() < 0 {
			annos.Add(annotations.NewInvalidQuantileWarning(params.Min(), aggExpr.Param.PositionRange()))
		}
	}

	for ts := ev.startTimestamp; ts <= ev.endTimestamp; ts += ev.interval {
		fParam := params.Next()
		if err := contextDone(ctx, "expression evaluation"); err != nil {
			ev.error(err)
		}
		// Reset number of samples in memory after each timestamp.
		ev.currentSamples = tempNumSamples

		// Make the function call.
		enh.Ts = ts
		var ws annotations.Annotations
		switch aggExpr.Op {
		case parser.TOPK, parser.BOTTOMK, parser.LIMITK, parser.LIMIT_RATIO:
			result, ws = ev.aggregationK(aggExpr, fParam, inputMatrix, seriesToResult, groups, enh, seriess)
			// If this could be an instant query, shortcut so as not to change sort order.
			if ev.startTimestamp == ev.endTimestamp {
				annos.Merge(ws)
				return result, annos
			}
		default:
			ws = ev.aggregation(aggExpr, fParam, inputMatrix, result, seriesToResult, groups, enh)
		}

		annos.Merge(ws)

		if ev.currentSamples > ev.maxSamples {
			ev.error(ErrTooManySamples(env))
		}
	}

	// Assemble the output matrix. By the time we get here we know we don't have too many samples.
	switch aggExpr.Op {
	case parser.TOPK, parser.BOTTOMK, parser.LIMITK, parser.LIMIT_RATIO:
		result = make(Matrix, 0, len(seriess))
		if aggExpr.Op == parser.TOPK || aggExpr.Op == parser.BOTTOMK {
			order := make([]int, len(inputMatrix))
			for i := range order {
				order[i] = i
			}
			slices.SortStableFunc(order, func(a, b int) int { return seriesToResult[a] - seriesToResult[b] })
			for _, i := range order {
				if series, ok := seriess[inputMatrix[i].Metric.Hash()]; ok {
					result = append(result, series)
				}
			}
		} else {
			for _, ss := range seriess {
				result = append(result, ss)
			}
		}
	default:
		// Remove empty result rows.
		dst := 0
		for _, series := range result {
			if len(series.Floats) > 0 || len(series.Histograms) > 0 {
				result[dst] = series
				dst++
			}
		}
		result = result[:dst]
	}
	return result, annos
}

// smoothSeries is a helper function that smooths the series by interpolating the values
// based on values before and after the timestamp.
func (ev *evaluator) smoothSeries(series []storage.Series, offset time.Duration, pos posrange.PositionRange) (Matrix, annotations.Annotations) {
	dur := ev.endTimestamp - ev.startTimestamp

	it := storage.NewBuffer(dur + 2*durationMilliseconds(ev.lookbackDelta))

	offMS := offset.Milliseconds()
	step := ev.interval
	lb := durationMilliseconds(ev.lookbackDelta)

	var chkIter chunkenc.Iterator
	mat := make(Matrix, 0, len(series))
	var annos annotations.Annotations

	for _, s := range series {
		ss := Series{Metric: s.Labels()}

		chkIter = s.Iterator(chkIter)
		it.Reset(chkIter)

		var floats []FPoint
		var hists []HPoint
		metricName := s.Labels().Get(labels.MetricName)

		for evalTS := ev.startTimestamp; evalTS <= ev.endTimestamp; evalTS += step {
			// Apply offset to get the data timestamp.
			dataTS := evalTS - offMS
			matrixStart := dataTS - lb
			matrixEnd := dataTS + lb

			floats, hists, _, _ = ev.matrixIterSlice(it, matrixStart, matrixEnd, floats, hists, nil, nil, nil)
			if len(floats) == 0 && len(hists) == 0 {
				continue
			}

			if len(hists) > 0 && len(floats) > 0 {
				annos.Add(annotations.NewMixedFloatsHistogramsWarning(metricName, pos))
				continue
			}

			if len(hists) > 0 {
				// Binary search for the first histogram index with T >= dataTS.
				i := sort.Search(len(hists), func(i int) bool { return hists[i].T >= dataTS })

				switch {
				case i < len(hists) && hists[i].T == dataTS:
					// Exact match.
					ss.Histograms = append(ss.Histograms, HPoint{H: hists[i].H.Copy(), T: evalTS})

				case i > 0 && i < len(hists):
					// Interpolate between prev and next.
					// Use CounterResetHint to determine counter vs gauge: treat as counter
					// unless both samples explicitly carry the gauge hint.
					prev, next := hists[i-1], hists[i]
					if prev.H.UsesCustomBuckets() != next.H.UsesCustomBuckets() {
						annos.Add(annotations.NewMixedExponentialCustomHistogramsWarning(metricName, pos))
						continue
					}
					isCounter := prev.H.CounterResetHint != histogram.GaugeType || next.H.CounterResetHint != histogram.GaugeType
					h, err := interpolateHistograms(prev.H, prev.T, next.H, next.T, dataTS, isCounter, &annos, pos)
					if err != nil {
						annosFromInterpolationError(&annos, err, metricName, pos)
						continue
					}
					ss.Histograms = append(ss.Histograms, HPoint{H: h, T: evalTS})

				case i > 0:
					// No next point yet; carry forward previous value.
					// CounterResetHint is reset to UnknownCounterReset because the hint
					// describes the relationship between consecutive samples, not the value.
					prev := hists[i-1]
					h := prev.H.Copy()
					h.CounterResetHint = histogram.UnknownCounterReset
					ss.Histograms = append(ss.Histograms, HPoint{H: h, T: evalTS})

				default:
					// i == 0 and hists[0].T > dataTS: there is no previous data yet; skip.
				}
			} else {
				// Binary search for the first index with T >= dataTS.
				i := sort.Search(len(floats), func(i int) bool { return floats[i].T >= dataTS })

				switch {
				case i < len(floats) && floats[i].T == dataTS:
					// Exact match.
					ss.Floats = append(ss.Floats, FPoint{F: floats[i].F, T: evalTS})

				case i > 0 && i < len(floats):
					// Interpolate between prev and next.
					// TODO: detect if the sample is a counter, based on __type__ or metadata.
					prev, next := floats[i-1], floats[i]
					val := interpolate(prev, next, dataTS, false)
					ss.Floats = append(ss.Floats, FPoint{F: val, T: evalTS})

				case i > 0:
					// No next point yet; carry forward previous value.
					prev := floats[i-1]
					ss.Floats = append(ss.Floats, FPoint{F: prev.F, T: evalTS})

				default:
					// i == 0 and floats[0].T > dataTS: there is no previous data yet; skip.
				}
			}
		}

		if len(ss.Floats)+len(ss.Histograms) > 0 {
			mat = append(mat, ss)
		}
	}

	return mat, annos
}

// evalSeries generates a Matrix between ev.startTimestamp and ev.endTimestamp (inclusive), each point spaced ev.interval apart, from series given offset.
// For every storage.Series iterator in series, the method iterates in ev.interval sized steps from ev.startTimestamp until and including ev.endTimestamp,
// collecting every corresponding sample (obtained via ev.vectorSelectorSingle) into a Series.
// All of the generated Series are collected into a Matrix, that gets returned.
func (ev *evaluator) evalSeries(ctx context.Context, series []storage.Series, offset time.Duration, recordOrigT bool, memory *memorySeries) Matrix {
	numSteps := int((ev.endTimestamp-ev.startTimestamp)/ev.interval) + 1

	mat := make(Matrix, 0, len(series))
	var prevSS *Series
	it := storage.NewMemoizedEmptyIterator(durationMilliseconds(ev.lookbackDelta))
	var chkIter chunkenc.Iterator
	for i, s := range series {
		var estimated memorySeriesPoints
		if err := contextDone(ctx, "expression evaluation"); err != nil {
			ev.error(err)
		}

		chkIter = s.Iterator(chkIter)
		it.Reset(chkIter)
		ss := Series{
			Metric: s.Labels(),
		}

		for ts, step := ev.startTimestamp, -1; ts <= ev.endTimestamp; ts += ev.interval {
			step++
			_, origT, f, h, ok := ev.vectorSelectorSingle(it, offset, ts)
			if !ok {
				continue
			}

			if h == nil {
				ev.currentSamples++
				ev.samplesStats.IncrementSamplesAtStep(step, 1)
				ev.samplesStats.IncrementSamplesReadAtStep(step, 1)
				if ev.currentSamples > ev.maxSamples {
					ev.error(ErrTooManySamples(env))
				}
				if ss.Floats == nil {
					if memory != nil {
						estimated.floats = memory.slice(numSteps-step, memoryFloatPoint)
					}
					size := numSteps
					if ev.strictCompatibility && ev.memory == nil {
						size -= step
					}
					ss.Floats = ev.reuseOrGetFPointSlices(prevSS, size)
				}
				if recordOrigT {
					// This is an info metric, where we want to track the original sample timestamp.
					// Info metric values should be 1 by convention, therefore we can re-use this
					// space in the sample.
					f = float64(origT)
				}
				ss.Floats = append(ss.Floats, FPoint{F: f, T: ts})
			} else {
				if recordOrigT {
					ev.error(fmt.Errorf("this should be an info metric, with float samples: %s", ss.Metric))
				}

				point := HPoint{H: h, T: ts}
				histSize := point.size()
				ev.currentSamples += histSize
				ev.samplesStats.IncrementSamplesAtStep(step, int64(histSize))
				ev.samplesStats.IncrementSamplesReadAtStep(step, int64(histSize))
				if ev.currentSamples > ev.maxSamples {
					ev.error(ErrTooManySamples(env))
				}
				if ss.Histograms == nil {
					if memory != nil {
						estimated.histograms = memory.slice(numSteps-step, memoryHistogramPoint)
					}
					ss.Histograms = reuseOrGetHPointSlices(prevSS, numSteps)
				}
				ss.Histograms = append(ss.Histograms, point)
			}
		}

		if memory != nil {
			memory.finish(i, ss, ev, estimated)
		}
		if len(ss.Floats)+len(ss.Histograms) > 0 {
			mat = append(mat, ss)
			prevSS = &mat[len(mat)-1]
		}
	}
	ev.samplesStats.UpdatePeak(ev.currentSamples)
	return mat
}

// numSteps returns the number of steps in the evaluator's range,
// treating an instant query (interval == 0) as a single step.
func (ev *evaluator) numSteps() int {
	if ev.interval <= 0 {
		return 1
	}
	return int((ev.endTimestamp-ev.startTimestamp)/ev.interval) + 1
}

// runSubquery evaluates the given SubqueryExpr in a fresh child evaluator
// aligned to the subquery's own step grid and returns the result along with
// the child's samples stats. The caller decides how to merge the child stats
// into the parent: peak and samples-read are always safe to absorb, while
// TotalSamples should only be absorbed when the caller does not later
// re-count the materialized matrix (e.g. evalSubquery does not absorb it).
func (ev *evaluator) runSubquery(ctx context.Context, e *parser.SubqueryExpr) (parser.Value, *stats.QuerySamples, annotations.Annotations) {
	offsetMillis := durationMilliseconds(e.Offset)
	rangeMillis := durationMilliseconds(e.Range)

	// Align the parent end timestamp down to the parent's step grid before
	// applying the subquery offset, so the subquery does not evaluate past
	// the parent's last actual evaluation point when the caller supplied
	// an end timestamp that is not step-aligned.
	parentEnd := ev.endTimestamp
	if ev.interval > 0 {
		parentEnd = ev.startTimestamp + ((ev.endTimestamp-ev.startTimestamp)/ev.interval)*ev.interval
	}
	subqEnd := parentEnd - offsetMillis

	var subqInterval int64
	if e.Step != 0 {
		subqInterval = durationMilliseconds(e.Step)
	} else {
		subqInterval = ev.noStepSubqueryIntervalFn(rangeMillis)
	}
	subqLowerBound := ev.startTimestamp - offsetMillis - rangeMillis
	subqStart := subqInterval * (subqLowerBound / subqInterval)
	if subqStart <= subqLowerBound {
		subqStart += subqInterval
	}

	// Multi-step parents use the child's per-step counts for window
	// attribution. An instant parent uses the child's total. Keep the
	// estimated-memory charge for the reference evaluator's allocations.
	if m := ev.memory; m != nil && subqStart <= subqEnd {
		m.slice(int((subqEnd-subqStart)/subqInterval)+1, 8)
	}
	var childStats *stats.QuerySamples
	if ev.strictCompatibility && ev.memory == nil && !ev.disableRangeFastPaths && ev.numSteps() == 1 {
		childStats = ev.samplesStats.NewChild()
	} else {
		childStats = stats.NewChildWithStepTracking(subqStart, subqEnd, subqInterval)
	}
	newEv := &evaluator{
		startTimestamp:           subqStart,
		endTimestamp:             subqEnd,
		interval:                 subqInterval,
		currentSamples:           ev.currentSamples,
		maxSamples:               ev.maxSamples,
		logger:                   ev.logger,
		lookbackDelta:            ev.lookbackDelta,
		samplesStats:             childStats,
		noStepSubqueryIntervalFn: ev.noStepSubqueryIntervalFn,
		enableDelayedNameRemoval: ev.enableDelayedNameRemoval,
		enableTypeAndUnitLabels:  ev.enableTypeAndUnitLabels,
		useStartTimestamps:       ev.useStartTimestamps,
		querier:                  ev.querier,
		strictCompatibility:      ev.strictCompatibility,
		disableRangeFastPaths:    ev.disableRangeFastPaths,
		inSubquery:               true,
		mqeMetadata:              ev.mqeMetadata,
		memory:                   ev.memory,
		memoryPlan:               ev.memoryPlan,
	}

	if subqStart != ev.startTimestamp {
		// Adjust the offset of selectors based on the new start time of
		// the evaluator since the calculation of the offset with @ happens
		// w.r.t. the start time.
		setOffsetForAtModifier(subqStart, e.Expr)
	}

	res, ws := newEv.eval(ctx, e.Expr)
	if plan := ev.memoryPlan; plan != nil {
		if node := plan.nodes[e]; node != nil && node.steps != 0 {
			last := node.start + int64(node.steps-1)*subqInterval
			if node.start < subqStart {
				newEv.meterSubquerySteps(ctx, e.Expr, node.start, min(last, subqStart-subqInterval))
			}
			// Skip the steps the evaluator already visited, then account
			// for any tail between its last step and the requested end.
			evaluated := memoryGrid{subqStart, subqEnd, subqInterval}.steps()
			if firstExtra := max(node.start, subqStart+int64(evaluated)*subqInterval); firstExtra <= last {
				newEv.meterSubquerySteps(ctx, e.Expr, firstExtra, last)
			}
		}
	}
	ev.currentSamples = newEv.currentSamples
	return res, childStats, ws
}

// evalSubquery evaluates given SubqueryExpr and returns an equivalent
// evaluated MatrixSelector in its place. Note that the Name and LabelMatchers are not set.
// Only PeakSamples and SamplesRead from the subquery are merged into the
// parent; TotalSamples is intentionally not merged because the call/range-vector
// caller will count samples again from the materialized matrix.
//
// outerOffset is durationMilliseconds(subq.OriginalOffset) so the merge can
// shift child timestamps to match the parent step that consumes them.
// outerRange is the outer call's selRange so the merge can drop subquery
// iterations whose timestamps fall in gaps between consecutive outer-step
// windows (i.e. when the outer step is wider than the subquery range).
func (ev *evaluator) evalSubquery(ctx context.Context, subq *parser.SubqueryExpr, outerOffset, outerRange int64) (*parser.MatrixSelector, int, annotations.Annotations) {
	val, childStats, ws := ev.runSubquery(ctx, subq)
	ev.samplesStats.UpdatePeakFromSubquery(childStats)
	ev.samplesStats.MergeSamplesReadFromSubquery(childStats, ev.startTimestamp, ev.interval, ev.numSteps(), outerOffset, outerRange)
	mat := val.(Matrix)
	vs := &parser.VectorSelector{
		OriginalOffset: subq.OriginalOffset,
		Offset:         subq.Offset,
		Series:         make([]storage.Series, 0, len(mat)),
		Timestamp:      subq.Timestamp,
	}
	if subq.Timestamp != nil {
		// The offset of subquery is not modified in case of @ modifier.
		// Hence we take care of that here for the result.
		vs.Offset = subq.OriginalOffset + time.Duration(ev.startTimestamp-*subq.Timestamp)*time.Millisecond
	}
	ms := &parser.MatrixSelector{
		Range:          subq.Range,
		VectorSelector: vs,
	}
	for _, s := range mat {
		// Set any "NotCounterReset" and "CounterReset" hints in native
		// histograms to "UnknownCounterReset" because we might
		// otherwise miss a counter reset happening in samples not
		// returned by the subquery, or we might over-detect counter
		// resets if the sample with a counter reset is returned
		// multiple times by a high-res subquery. This intentionally
		// does not attempt to be clever (like detecting if we are
		// really missing underlying samples or returning underlying
		// samples multiple times) because subqueries on counters are
		// inherently problematic WRT counter reset handling, so we
		// cannot really solve the problem for good. We only want to
		// avoid problems that happen due to the explicitly set counter
		// reset hints and go back to the behavior we already know from
		// float samples.
		for i, hp := range s.Histograms {
			switch hp.H.CounterResetHint {
			case histogram.NotCounterReset, histogram.CounterReset:
				h := *hp.H // Shallow copy is sufficient, we only change CounterResetHint.
				h.CounterResetHint = histogram.UnknownCounterReset
				s.Histograms[i].H = &h
			}
		}
		vs.Series = append(vs.Series, NewStorageSeries(s))
	}
	if ev.mqeMetadata != nil {
		if metadata, known := ev.mqeExprMetadata(subq.Expr); known {
			ev.mqeMetadata.series[vs] = metadata
		} else {
			if ev.mqeMetadata.unknownSubqueries == nil {
				ev.mqeMetadata.unknownSubqueries = make(map[*parser.VectorSelector]struct{})
			}
			ev.mqeMetadata.unknownSubqueries[vs] = struct{}{}
		}
	}
	return ms, mat.TotalSamples(), ws
}

// eval evaluates the given expression as the given AST expression node requires.
func (ev *evaluator) eval(ctx context.Context, expr parser.Expr) (parser.Value, annotations.Annotations) {
	m, plan := ev.memory, ev.memoryPlan
	if m == nil && plan == nil {
		return ev.evalExpression(ctx, expr)
	}
	var base uint64
	charge := m != nil && !m.modeled()
	if charge {
		base = m.used
	}
	value, warnings := ev.evalExpression(ctx, expr)
	if mat, ok := value.(Matrix); ok {
		if charge {
			m.matrixResult(ev, expr, mat, base)
		}
		if plan != nil {
			plan.record(ev, expr, mat)
		}
	}
	return value, warnings
}

func (ev *evaluator) evalExpression(ctx context.Context, expr parser.Expr) (parser.Value, annotations.Annotations) {
	if !ev.strictCompatibility {
		return ev.evalNode(ctx, expr)
	}
	if ev.mqeMetadata == nil {
		switch e := expr.(type) {
		case *parser.AggregateExpr:
			switch e.Op {
			case parser.TOPK, parser.BOTTOMK:
				return ev.evalWithMetadata(ctx, expr)
			case parser.COUNT_VALUES, parser.LIMITK, parser.LIMIT_RATIO:
				// These operators construct their output from the samples.
			default:
				// A selected series can be empty at the evaluation step and
				// still determine when MQE emits its aggregation group.
				if ev.startTimestamp == ev.endTimestamp && (e.Without || len(e.Grouping) != 0) {
					return ev.evalWithMetadata(ctx, expr)
				}
			}
		case *parser.BinaryExpr:
			// Even a provably unique instant join orders its results using
			// the full metadata counts and traversal order of both operands.
			if e.Op.IsSetOperator() || e.VectorMatching != nil && (ev.startTimestamp == ev.endTimestamp || !mqeUniqueMatchInputs(e)) {
				return ev.evalWithMetadata(ctx, expr)
			}
		}
		return ev.evalNode(ctx, expr)
	}
	return ev.evalWithMetadata(ctx, expr)
}

// Joins with a unique "one" side cannot choose a duplicate pair. Other joins
// retain complete operand metadata before evaluation can release temporary nodes.
func mqeUniqueMatchInputs(e *parser.BinaryExpr) bool {
	unique := func(expr parser.Expr) bool { return mqeUniqueMatch(expr, e.VectorMatching) }
	switch e.VectorMatching.Card {
	case parser.CardManyToOne:
		return unique(e.RHS)
	case parser.CardOneToMany:
		return unique(e.LHS)
	default:
		return unique(e.LHS) && unique(e.RHS)
	}
}

func mqeUniqueMatch(expr parser.Expr, matching *parser.VectorMatching) bool {
	switch e := expr.(type) {
	case *parser.ParenExpr:
		return mqeUniqueMatch(e.Expr, matching)
	case *parser.StepInvariantExpr:
		return mqeUniqueMatch(e.Expr, matching)
	case *parser.BinaryExpr:
		if matching.On && slices.Contains(matching.MatchingLabels, labels.MetricName) {
			return false
		}
		if e.LHS.Type() == parser.ValueTypeScalar {
			return mqeUniqueMatch(e.RHS, matching)
		}
		if e.RHS.Type() == parser.ValueTypeScalar {
			return mqeUniqueMatch(e.LHS, matching)
		}
	case *parser.AggregateExpr:
		if e.Without || e.Op == parser.TOPK || e.Op == parser.BOTTOMK || e.Op == parser.COUNT_VALUES || e.Op == parser.LIMITK || e.Op == parser.LIMIT_RATIO {
			return false
		}
		for _, name := range e.Grouping {
			retained := slices.Contains(matching.MatchingLabels, name) == matching.On
			if !retained && !mqeFixedLabel(e.Expr, name) {
				return false
			}
		}
		return true
	case *parser.VectorSelector:
		if matching.On {
			return false
		}
		for _, name := range append([]string{labels.MetricName}, matching.MatchingLabels...) {
			if !mqeFixedLabel(e, name) {
				return false
			}
		}
		return true
	}
	return false
}

func mqeFixedLabel(expr parser.Expr, name string) bool {
	switch e := expr.(type) {
	case *parser.VectorSelector:
		for _, m := range e.LabelMatchers {
			if m.Name == name && m.Type == labels.MatchEqual {
				return true
			}
		}
	case *parser.MatrixSelector:
		return mqeFixedLabel(e.VectorSelector, name)
	case *parser.ParenExpr:
		return mqeFixedLabel(e.Expr, name)
	case *parser.StepInvariantExpr:
		return mqeFixedLabel(e.Expr, name)
	case *parser.Call:
		switch e.Func.Name {
		case "rate", "increase", "delta", "irate", "idelta", "max_over_time", "min_over_time", "sum_over_time", "avg_over_time", "count_over_time", "last_over_time":
			return name != labels.MetricName && mqeFixedLabel(e.Args[0], name)
		}
	}
	return false
}

func (ev *evaluator) evalWithMetadata(ctx context.Context, expr parser.Expr) (parser.Value, annotations.Annotations) {
	if ev.mqeMetadata == nil {
		ev.mqeMetadata = &mqeMetadataState{
			series:    make(map[parser.Expr][]labels.Labels),
			completed: make(map[parser.Expr]mqeCompletedSeries),
		}
		defer func() { ev.mqeMetadata = nil }()
	}
	// Save selector metadata before releasing the already consumed samples.
	if vs, ok := expr.(*parser.VectorSelector); ok && ev.inSubquery && ev.memory == nil && ev.memoryPlan == nil {
		defer ev.releaseSubquerySelect(vs)
	}
	result, warnings := ev.evalNode(ctx, expr)
	if mat, ok := result.(Matrix); ok {
		if !ev.mqeNeedsMetadata(expr, mat) {
			metadata := make([]labels.Labels, len(mat))
			for i, s := range mat {
				metadata[i] = s.Metric
			}
			ev.mqeMetadata.completed[expr] = mqeCompletedSeries{labels: metadata, count: len(mat)}
			return result, warnings
		}
		if metadata, known := ev.mqeSeriesMetadata(expr, mat); known {
			ev.mqeMetadata.series[expr] = metadata
			// Explicit metadata takes precedence. Keep the output count for
			// callers that compare it with their own result length.
			ev.mqeMetadata.completed[expr] = mqeCompletedSeries{count: len(mat)}
			if len(mat) > 1 {
				positions := make(map[string]int, len(mat))
				for i, s := range mat {
					positions[s.Metric.MapKey()] = i
				}
				ordered := make(Matrix, 0, len(mat))
				for _, ls := range metadata {
					key := ls.MapKey()
					if i, exists := positions[key]; exists {
						ordered = append(ordered, mat[i])
						delete(positions, key)
					}
				}
				if len(ordered) == len(mat) {
					copy(mat, ordered)
				}
			}
		} else {
			delete(ev.mqeMetadata.completed, expr)
		}
	}
	return result, warnings
}

func (ev *evaluator) evalNode(ctx context.Context, expr parser.Expr) (parser.Value, annotations.Annotations) {
	// This is the top-level evaluation method.
	// Thus, we check for timeout/cancellation here.
	if err := contextDone(ctx, "expression evaluation"); err != nil {
		ev.error(err)
	}

	if ev.endTimestamp < ev.startTimestamp {
		return Matrix{}, nil
	}

	numSteps := int((ev.endTimestamp-ev.startTimestamp)/ev.interval) + 1

	// Create a new span to help investigate inner evaluation performances.
	ctx, span := otel.Tracer("").Start(ctx, stats.InnerEvalTime.SpanOperation()+" eval "+reflect.TypeOf(expr).String())
	defer span.End()
	if span.IsRecording() {
		if ss, ok := expr.(interface{ ShortString() string }); ok {
			span.SetAttributes(attribute.String("operation", ss.ShortString()))
		}
	}

	switch e := expr.(type) {
	case *parser.AggregateExpr:
		if mat, ws, ok := ev.evalPushedRange(ctx, e.Expr, true); ok {
			return mat, ws
		}
		if vs, ok := e.Expr.(*parser.VectorSelector); ok {
			if pushed, ok := vs.UnexpandedSeriesSet.(interface{ AggregatePushedDown() bool }); ok {
				ws, err := checkAndExpandSeriesSet(ctx, vs)
				if err != nil {
					ev.error(errWithWarnings{fmt.Errorf("expanding series: %w", err), ws})
				}
				if pushed.AggregatePushedDown() {
					mat, warnings := ev.eval(ctx, vs)
					return mat, ws.Merge(warnings)
				}
			}
		}
		// Grouping labels must be sorted (expected both by generateGroupingKey() and aggregation()).
		sortedGrouping := e.Grouping
		slices.Sort(sortedGrouping)

		if e.Op == parser.COUNT_VALUES {
			valueLabel := e.Param.(*parser.StringLiteral)
			if !model.UTF8Validation.IsValidLabelName(valueLabel.Val) {
				ev.errorf("invalid label name %s", valueLabel)
			}
			if !e.Without {
				sortedGrouping = append(sortedGrouping, valueLabel.Val)
				slices.Sort(sortedGrouping)
			}
			return ev.rangeEval(ctx, nil, func(v []Vector, _ Matrix, _ [][]EvalSeriesHelper, enh *EvalNodeHelper) (Vector, annotations.Annotations) {
				return ev.aggregationCountValues(e, sortedGrouping, valueLabel.Val, v[0], enh)
			}, e.Expr)
		}

		var warnings annotations.Annotations
		originalNumSamples := ev.currentSamples
		// e.Param is the number k for topk/bottomk, or q for quantile.
		fp, ws := newFParams(ctx, ev, e.Param)
		warnings.Merge(ws)
		// Now fetch the data to be aggregated.
		var sum *rangeSum
		if ev.memory == nil {
			sum = ev.planRangeSum(e)
		}
		ev.rangeSum = sum
		val, ws := ev.eval(ctx, e.Expr)
		ev.rangeSum = nil
		warnings.Merge(ws)

		var result Matrix
		if sum != nil && sum.input != nil {
			result = sum.result(ctx, ev)
		} else {
			result, ws = ev.rangeEvalAgg(ctx, e, sortedGrouping, val.(Matrix), fp)
			warnings.Merge(ws)
		}
		ev.currentSamples = originalNumSamples + result.TotalSamples()
		ev.samplesStats.UpdatePeak(ev.currentSamples)

		return result, warnings

	case *parser.Call:
		if mat, ws, ok := ev.evalPushedRange(ctx, e, false); ok {
			return mat, ws
		}
		if ev.strictCompatibility && ev.mqeMetadata == nil && ev.startTimestamp == ev.endTimestamp && (e.Func.Name == "sort" || e.Func.Name == "sort_desc") {
			return ev.evalWithMetadata(ctx, expr)
		}
		call := FunctionCalls[e.Func.Name]
		if e.Func.Name == "timestamp" || e.Func.Name == "start_timestamp" {
			// Matrix evaluation always returns the evaluation time,
			// so this function needs special handling when given
			// a vector selector.
			if vs, ok := e.Args[0].(*parser.VectorSelector); ok {
				return ev.rangeEvalTimestampFunctionOverVectorSelector(ctx, vs, call, e)
			}
		}

		// Check if the function has a matrix argument.
		var (
			matrixArgIndex     int
			matrixArg          bool
			matrixFromSubquery bool
			warnings           annotations.Annotations
		)
		for i := range e.Args {
			a := e.Args[i]
			if _, ok := a.(*parser.MatrixSelector); ok {
				matrixArgIndex = i
				matrixArg = true
				break
			}
			// parser.SubqueryExpr can be used in place of parser.MatrixSelector.
			if subq, ok := a.(*parser.SubqueryExpr); ok {
				// A subquery's range matrices may have been assembled from maps.
				// An instant result keeps MQE's subquery series order.
				if ev.strictCompatibility && ev.mqeMetadata == nil && ev.startTimestamp == ev.endTimestamp {
					return ev.evalWithMetadata(ctx, expr)
				}
				matrixArgIndex = i
				matrixArg = true
				matrixFromSubquery = true
				// Replacing parser.SubqueryExpr with parser.MatrixSelector.
				val, totalSamples, ws := ev.evalSubquery(ctx, subq, durationMilliseconds(subq.OriginalOffset), durationMilliseconds(subq.Range))
				e.Args[i] = val
				warnings.Merge(ws)
				defer func() {
					// subquery result takes space in the memory. Get rid of that at the end.
					val.VectorSelector.(*parser.VectorSelector).Series = nil
					ev.currentSamples -= totalSamples
				}()
				break
			}
		}

		// Special handling for functions that work on series not samples.
		switch e.Func.Name {
		case "label_replace":
			return ev.evalLabelReplace(ctx, e)
		case "label_join":
			return ev.evalLabelJoin(ctx, e)
		case "info":
			return ev.evalInfo(ctx, e.Args)
		}

		// Functions with nil entries in FunctionCalls should have been handled before reaching this point.
		if call == nil {
			panic(fmt.Errorf("unexpected nil implementation for function %q", e.Func.Name))
		}

		// Emit a warning when sort is used for range queries.
		if (e.Func.Name == "sort" || e.Func.Name == "sort_desc" || e.Func.Name == "sort_by_label" || e.Func.Name == "sort_by_label_desc") && ev.startTimestamp != ev.endTimestamp {
			warnings.Add(annotations.NewSortInRangeQueryWarning(e.PositionRange()))
		}

		if !matrixArg {
			// Does not have a matrix argument.
			return ev.rangeEval(ctx, nil, func(v []Vector, _ Matrix, _ [][]EvalSeriesHelper, enh *EvalNodeHelper) (Vector, annotations.Annotations) {
				if ev.strictCompatibility && ev.startTimestamp == ev.endTimestamp && (e.Func.Name == "sort" || e.Func.Name == "sort_desc") {
					vec, annos := ev.mqeSort(e, v[0], call, enh)
					return vec, warnings.Merge(annos)
				}
				vec, annos := call(v, nil, e.Args, enh)
				return vec, warnings.Merge(annos)
			}, e.Args...)
		}

		// Evaluate any non-matrix arguments.
		scalarArgs := make([]Matrix, 0, len(e.Args)-1)
		for i, arg := range e.Args {
			if i != matrixArgIndex {
				val, ws := ev.eval(ctx, arg)
				scalarArgs = append(scalarArgs, val.(Matrix))
				warnings.Merge(ws)
			}
		}

		arg := e.Args[matrixArgIndex]
		sel := arg.(*parser.MatrixSelector)
		selVS := sel.VectorSelector.(*parser.VectorSelector)

		switch {
		case selVS.Anchored:
			if _, ok := AnchoredSafeFunctions[e.Func.Name]; !ok {
				ev.errorf("anchored modifier can only be used with: %s - not with %s", strings.Join(slices.Sorted(maps.Keys(AnchoredSafeFunctions)), ", "), e.Func.Name)
			}
		case selVS.Smoothed:
			if _, ok := SmoothedSafeFunctions[e.Func.Name]; !ok {
				ev.errorf("smoothed modifier can only be used with: %s - not with %s", strings.Join(slices.Sorted(maps.Keys(SmoothedSafeFunctions)), ", "), e.Func.Name)
			}
		}

		ws, err := checkAndExpandSeriesSet(ctx, sel)
		warnings.Merge(ws)
		if err != nil {
			ev.error(errWithWarnings{fmt.Errorf("expanding series: %w", err), warnings})
		}
		series := selVS.Series
		releaseSelect := ev.inSubquery && ev.mqeMetadata != nil && ev.memory == nil && ev.memoryPlan == nil && !matrixFromSubquery
		if releaseSelect {
			ev.releaseSubquerySelect(selVS)
		}
		sum := ev.prepareRangeSum(ctx, e, series, numSteps)
		// Share a scratch row across series so sparse range results retain only emitted points.
		reuseOutput := ev.strictCompatibility && ev.memory == nil && ev.memoryPlan == nil &&
			!ev.disableRangeFastPaths && numSteps > 1 && (ev.inSubquery || len(series) > 1)
		var outputFloats []FPoint
		var memory *memorySeries
		if ev.memory != nil && !matrixFromSubquery && len(e.Args) == 1 && e.Func.Name != "absent_over_time" && meterRangeSelector(sel) {
			memory = ev.startMemorySeries(series, nil, sel, e)
		}
		window := newMemoryWindow(memory)
		mat := make(Matrix, 0, len(series)) // Output matrix.
		offset := durationMilliseconds(selVS.Offset)
		selRange := durationMilliseconds(sel.Range)

		var stepRange int64
		switch {
		case selVS.Anchored:
			stepRange = min(selRange+durationMilliseconds(ev.lookbackDelta), ev.interval)
		case selVS.Smoothed:
			stepRange = min(selRange+durationMilliseconds(2*ev.lookbackDelta), ev.interval)
		default:
			stepRange = min(selRange, ev.interval)
		}

		// Reuse objects across steps to save memory allocations.
		var floats []FPoint
		var histograms []HPoint
		var prevSS *Series
		inMatrix := make(Matrix, 1)
		enh := &EvalNodeHelper{Out: make(Vector, 0, 1), enableDelayedNameRemoval: ev.enableDelayedNameRemoval, strictCompatibility: ev.strictCompatibility}
		// Process all the calls for one time series at a time.
		// For anchored and smoothed selectors, we need to iterate over a
		// larger range than the query range to account for the lookback delta.
		// For standard range queries, we iterate over the query range.
		bufferRange := selRange
		switch {
		case selVS.Anchored:
			bufferRange += durationMilliseconds(ev.lookbackDelta)
		case selVS.Smoothed:
			bufferRange += durationMilliseconds(2 * ev.lookbackDelta)
		}

		it := storage.NewBuffer(bufferRange)
		var chkIter chunkenc.Iterator

		var startTimestamps *StartTimestamps
		if ev.useStartTimestamps && (e.Func.Name == "rate" || e.Func.Name == "irate" || e.Func.Name == "increase" || e.Func.Name == "resets") {
			// TODO: consider pooling this.
			startTimestamps = &StartTimestamps{}
		}

		firstMax, lastMax := ev.startTimestamp-offset, ev.endTimestamp-offset
		var floatWindow *floatRangeWindow
		if ev.strictCompatibility && !ev.disableRangeFastPaths && startTimestamps == nil &&
			!selVS.Anchored && !selVS.Smoothed && selVS.Timestamp == nil &&
			ev.startTimestamp != ev.endTimestamp && selRange > ev.interval {
			switch e.Func.Name {
			case "rate", "increase", "resets":
				floatWindow = &floatRangeWindow{}
			}
		}

		// The last_over_time and first_over_time functions act like
		// offset; thus, they should keep the metric name.  For all the
		// other range vector functions, the only change needed is to
		// drop the metric name in the output.
		// However, if the input series (e.g., from a subquery) already has
		// DropName set, we should respect that.
		dropName := (e.Func.Name != "last_over_time" && e.Func.Name != "first_over_time")
		vectorVals := make([]Vector, len(scalarArgs))
		// Reuse requires monotonically increasing window boundaries.
		reuseFloatWindows := floatWindow != nil && ev.memory == nil && ev.memoryPlan == nil &&
			firstMax <= lastMax && firstMax-selRange < firstMax
		fixedWindow := selVS.Timestamp != nil
		var lookbackBefore, lookbackAfter int64
		if selVS.Anchored || selVS.Smoothed {
			lookbackBefore = durationMilliseconds(ev.lookbackDelta)
			if selVS.Smoothed {
				lookbackAfter = lookbackBefore
			}
		}
		// With ordinary advancing windows, retained samples were already
		// counted and newly appended ones are past the previous right edge.
		countAppends := ev.strictCompatibility && ev.memory == nil && ev.memoryPlan == nil && !ev.disableRangeFastPaths && selVS.Timestamp == nil &&
			!selVS.Anchored && !selVS.Smoothed && firstMax <= lastMax &&
			firstMax-selRange <= firstMax && firstMax-ev.interval <= firstMax
		typedCounter := e.Func.Name == "rate" || e.Func.Name == "increase"
		rangeStartOffset := durationMilliseconds(sel.Range + selVS.Offset)
		var rateSeconds float64
		if e.Func.Name == "rate" {
			rateSeconds = sel.Range.Seconds()
		}
		for i, s := range series {
			if releaseSelect {
				series[i] = nil
			}
			var estimated memorySeriesPoints
			if err := contextDone(ctx, "expression evaluation"); err != nil {
				ev.error(err)
			}
			ev.currentSamples -= len(floats) + totalHPointSize(histograms)
			if floats != nil {
				floats = floats[:0]
			}
			if histograms != nil {
				histograms = histograms[:0]
			}
			if startTimestamps != nil {
				startTimestamps.Reset()
			}
			if floatWindow != nil {
				*floatWindow = floatRangeWindow{nextAt: math.MinInt64}
			}
			chkIter = s.Iterator(chkIter)
			var walkFloats bool
			if reuseFloatWindows {
				if ordered, ok := s.(interface{ OrderedFloats() bool }); ok {
					walkFloats = ordered.OrderedFloats()
				}
			}
			var cursor chunkenc.ValueType
			if walkFloats {
				cursor = chkIter.Next()
			} else {
				it.Reset(chkIter)
			}

			// Check if input series already wants to drop the name (e.g., from subquery).
			inputDropName := false
			if storageSeries, ok := s.(*StorageSeries); ok {
				inputDropName = storageSeries.series.DropName
			}

			// Use OR logic: drop name if either the function wants it OR the input wants it.
			seriesDropName := dropName || inputDropName

			metric := s.Labels()
			switch {
			case sum != nil:
				metric = sum.input[i].metric
			case !ev.enableDelayedNameRemoval && seriesDropName:
				metric = metric.DropReserved(schema.IsMetadataLabel)
			}
			floatCount := 0
			outputFloats = outputFloats[:0]
			ss := Series{
				Metric:   metric,
				DropName: seriesDropName,
			}
			inMatrix[0].Metric = s.Labels()
			for ts, step := ev.startTimestamp, -1; ts <= ev.endTimestamp; ts += ev.interval {
				step++
				// Set the non-matrix arguments.
				// They are scalar, so it is safe to use the step number
				// when looking up the argument, as there will be no gaps.
				for j, arg := range scalarArgs {
					vectorVals[j] = Vector{Sample{F: arg[0].Floats[step].F}}
				}
				var maxt int64
				var appended int
				// Evaluate the matrix selector for this series
				// for this step, but only if this is the 1st
				// iteration or no @ modifier has been used.
				refetch := !fixedWindow || step == 0
				if refetch {
					maxt = ts - offset
					mint := maxt - selRange - lookbackBefore
					maxt += lookbackAfter
					// The retained window is unchanged if neither boundary reaches
					// a sample. Still evaluate the function and count the window at
					// this step: extrapolation depends on the evaluation timestamp.
					unchanged := reuseFloatWindows && (floatWindow.exhausted || maxt < floatWindow.nextAt) &&
						len(floats) != 0 && mint < floats[0].T && len(histograms) == 0
					if !unchanged {
						if walkFloats {
							floats, appended = ev.matrixIterFloatSlice(chkIter, &cursor, mint, maxt, floats, floatWindow)
						} else {
							floats, histograms, startTimestamps, appended = ev.matrixIterSlice(it, mint, maxt, floats, histograms, startTimestamps, floatWindow, window)
						}
					}
				}
				if len(floats)+len(histograms) == 0 {
					if reuseFloatWindows {
						if floatWindow.exhausted {
							break
						}
						if next := floatWindow.nextAt; next > maxt {
							// Round up to the first step that can include next.
							// The loop increment accounts for one step.
							skip := (uint64(next) - uint64(maxt) - 1) / uint64(ev.interval)
							if skip >= uint64(numSteps-step-1) {
								break
							}
							ts += int64(skip) * ev.interval
							step += int(skip)
						}
					}
					continue
				}
				// fullWindowCount reflects the matrix window consumed at this
				// step. With an @ modifier the same window is reused across all
				// steps, so floats/histograms persist from step 0; computing
				// this after the conditional re-fetch handles both cases
				// uniformly.
				fullWindowCount := int64(len(floats) + totalHPointSize(histograms))
				// For subquery-derived matrices, SamplesRead was already counted
				// inside evalSubquery via MergeSamplesReadFromSubquery; skip here
				// to avoid double-counting the storage I/O. On step 0 the full
				// window is new; on later steps only points past the previous
				// step's cutoff are new.
				var samplesReadCount int64
				if refetch && !matrixFromSubquery {
					switch {
					case step == 0:
						samplesReadCount = fullWindowCount
					case countAppends:
						samplesReadCount = int64(appended)
					default:
						samplesReadCount = countSamplesAfter(floats, histograms, maxt-ev.interval)
					}
				}
				var resultFloat float64
				var resultHistogram *histogram.FloatHistogram
				var hasResult bool
				if walkFloats && typedCounter {
					// The range function will emit at most one float. Keep it
					// on the typed path through to the output series.
					if len(floats) >= 2 {
						resultFloat = extrapolatedFloatCounter(
							floats, ts-rangeStartOffset, maxt, floatWindow.lastReset, rateSeconds,
						)
						hasResult = true
					}
				} else {
					inMatrix[0].Floats = floats
					inMatrix[0].Histograms = histograms
					enh.Ts = ts
					enh.StartTimestamps = startTimestamps
					if floatWindow != nil {
						enh.floatWindowResetFree = len(histograms) == 0 && floatWindow.lastReset == 0
					}
					out, annos := call(vectorVals, inMatrix, e.Args, enh)
					warnings.Merge(annos)
					if len(out) > 0 {
						resultFloat, resultHistogram, hasResult = out[0].F, out[0].H, true
					}
					enh.Out = out[:0]
				}
				ev.samplesStats.IncrementSamplesAtStep(step, fullWindowCount)
				if samplesReadCount > 0 {
					ev.samplesStats.IncrementSamplesReadAtStep(step, samplesReadCount)
				}

				if hasResult {
					if resultHistogram == nil {
						floatCount++
						switch {
						case sum != nil:
							sum.add(sum.input[i].group, step, resultFloat)
						case reuseOutput:
							outputFloats = append(outputFloats, FPoint{F: resultFloat, T: ts})
						default:
							if ss.Floats == nil {
								if memory != nil {
									estimated.floats = memory.slice(numSteps-step, memoryFloatPoint)
								}
								size := numSteps
								if ev.strictCompatibility && ev.memory == nil {
									size -= step
								}
								ss.Floats = ev.reuseOrGetFPointSlices(prevSS, size)
							}
							ss.Floats = append(ss.Floats, FPoint{F: resultFloat, T: ts})
						}
					} else {
						if ss.Histograms == nil {
							if memory != nil {
								estimated.histograms = memory.slice(numSteps-step, memoryHistogramPoint)
							}
							ss.Histograms = reuseOrGetHPointSlices(prevSS, numSteps)
						}
						ss.Histograms = append(ss.Histograms, HPoint{H: resultHistogram, T: ts})
					}
				}
				// Only buffer stepRange milliseconds from the second step on.
				if !walkFloats {
					it.ReduceDelta(stepRange)
				}
			}
			if memory != nil {
				memory.finish(i, ss, ev, estimated)
			}
			histSamples := totalHPointSize(ss.Histograms)

			if floatCount+histSamples > 0 {
				if ev.currentSamples+floatCount+histSamples > ev.maxSamples {
					ev.error(ErrTooManySamples(env))
				}
				if len(outputFloats) > 0 {
					ss.Floats = append(ev.getFPointSliceExact(floatCount), outputFloats...)
				}
				mat = append(mat, ss)
				prevSS = &mat[len(mat)-1]
				ev.currentSamples += floatCount + histSamples
			}
			if sum != nil {
				sum.finishSeries(ev, i, floatCount)
			}
			if ev.strictCompatibility && !ev.disableRangeFastPaths && matrixFromSubquery && ev.memory == nil && ev.memoryPlan == nil {
				// The synthetic selector's float points are private to this
				// call. All windows have copied the points they needed.
				input := s.(*StorageSeries)
				putFPointSlice(input.series.Floats, ev.strictCompatibility)
				input.series.Floats = nil
			}
			ev.samplesStats.UpdatePeak(ev.currentSamples)

			if e.Func.Name == "rate" || e.Func.Name == "increase" {
				metricName := inMatrix[0].Metric.Get(labels.MetricName)
				if metricName != "" && floatCount > 0 {
					if ev.enableTypeAndUnitLabels {
						// When type-and-unit-labels feature is enabled, check __type__ label
						typeLabel := inMatrix[0].Metric.Get("__type__")
						if typeLabel != string(model.MetricTypeCounter) && typeLabel != string(model.MetricTypeHistogram) {
							warnings.Add(annotations.NewPossibleNonCounterLabelInfo(metricName, typeLabel, e.Args[0].PositionRange()))
						}
					} else if !strings.HasSuffix(metricName, "_total") &&
						!strings.HasSuffix(metricName, "_sum") &&
						!strings.HasSuffix(metricName, "_count") &&
						!strings.HasSuffix(metricName, "_bucket") {
						// Fallback to name suffix checking
						warnings.Add(annotations.NewPossibleNonCounterInfo(metricName, e.Args[0].PositionRange()))
					}
				}
			}
		}
		ev.samplesStats.UpdatePeak(ev.currentSamples)

		ev.currentSamples -= len(floats) + totalHPointSize(histograms)
		putFPointSlice(floats, ev.strictCompatibility)
		putMatrixSelectorHPointSlice(histograms)
		if window != nil {
			window.close()
		}

		// The absent_over_time function returns 0 or 1 series. So far, the matrix
		// contains multiple series. The following code will create a new series
		// with values of 1 for the timestamps where no series has value.
		if e.Func.Name == "absent_over_time" {
			steps := int(1 + (ev.endTimestamp-ev.startTimestamp)/ev.interval)
			// Iterate once to look for a complete series.
			for _, s := range mat {
				if len(s.Floats)+len(s.Histograms) == steps {
					return Matrix{}, warnings
				}
			}

			found := map[int64]struct{}{}

			for i, s := range mat {
				for _, p := range s.Floats {
					found[p.T] = struct{}{}
				}
				for _, p := range s.Histograms {
					found[p.T] = struct{}{}
				}
				if i > 0 && len(found) == steps {
					return Matrix{}, warnings
				}
			}

			newp := make([]FPoint, 0, steps-len(found))
			for ts := ev.startTimestamp; ts <= ev.endTimestamp; ts += ev.interval {
				if _, ok := found[ts]; !ok {
					newp = append(newp, FPoint{T: ts, F: 1})
				}
			}

			return Matrix{
				Series{
					Metric:   createLabelsForAbsentFunction(e.Args[0]),
					Floats:   newp,
					DropName: dropName,
				},
			}, warnings
		}

		if !ev.enableDelayedNameRemoval && mat.ContainsSameLabelset() {
			ev.errorf("vector cannot contain metrics with the same labelset")
		}
		return mat, warnings

	case *parser.ParenExpr:
		return ev.eval(ctx, e.Expr)

	case *parser.UnaryExpr:
		val, ws := ev.eval(ctx, e.Expr)
		mat := val.(Matrix)
		if e.Op == parser.SUB {
			for i := range mat {
				if !ev.enableDelayedNameRemoval {
					mat[i].Metric = mat[i].Metric.DropReserved(schema.IsMetadataLabel)
				}
				mat[i].DropName = true
				for j := range mat[i].Floats {
					mat[i].Floats[j].F = -mat[i].Floats[j].F
				}
				for j := range mat[i].Histograms {
					mat[i].Histograms[j].H = mat[i].Histograms[j].H.Copy().Mul(-1)
				}
			}
			if !ev.enableDelayedNameRemoval {
				mat = ev.mergeSeriesWithSameLabelset(mat)
			}
		}
		return mat, ws

	case *parser.BinaryExpr:
		switch lt, rt := e.LHS.Type(), e.RHS.Type(); {
		case lt == parser.ValueTypeScalar && rt == parser.ValueTypeScalar:
			return ev.rangeEval(ctx, nil, func(v []Vector, _ Matrix, _ [][]EvalSeriesHelper, enh *EvalNodeHelper) (Vector, annotations.Annotations) {
				val := scalarBinop(e.Op, v[0][0].F, v[1][0].F)
				return append(enh.Out, Sample{F: val}), nil
			}, e.LHS, e.RHS)
		case lt == parser.ValueTypeVector && rt == parser.ValueTypeVector:
			switch e.Op {
			case parser.LAND:
				return ev.rangeEvalAndUnless(ctx, e.VectorMatching, false, func(v []Vector, _ Matrix, sh [][]EvalSeriesHelper, enh *EvalNodeHelper) (Vector, annotations.Annotations) {
					return ev.VectorAnd(v[0], v[1], e.VectorMatching, sh[0], sh[1], enh), nil
				}, e.LHS, e.RHS)
			case parser.LOR:
				// MQE can emit a disjoint RHS without consuming the LHS.
				// Preserve OR precedence while matching that demand/error order.
				if ev.strictCompatibility && disjointConstantLabels(e) {
					return ev.rangeEval(ctx, e.VectorMatching, func(v []Vector, _ Matrix, sh [][]EvalSeriesHelper, enh *EvalNodeHelper) (Vector, annotations.Annotations) {
						return ev.VectorOr(v[1], v[0], e.VectorMatching, sh[1], sh[0], enh), nil
					}, e.RHS, e.LHS)
				}
				return ev.rangeEval(ctx, e.VectorMatching, func(v []Vector, _ Matrix, sh [][]EvalSeriesHelper, enh *EvalNodeHelper) (Vector, annotations.Annotations) {
					return ev.VectorOr(v[0], v[1], e.VectorMatching, sh[0], sh[1], enh), nil
				}, e.LHS, e.RHS)
			case parser.LUNLESS:
				return ev.rangeEvalAndUnless(ctx, e.VectorMatching, true, func(v []Vector, _ Matrix, sh [][]EvalSeriesHelper, enh *EvalNodeHelper) (Vector, annotations.Annotations) {
					return ev.VectorUnless(v[0], v[1], e.VectorMatching, sh[0], sh[1], enh), nil
				}, e.LHS, e.RHS)
			default:
				var warnings annotations.Annotations
				if ev.strictCompatibility && e.VectorMatching.Card == parser.CardOneToOne {
					empty, ws := ev.mqeEmptyBinary(ctx, e)
					if empty {
						if ev.mqeMetadata != nil {
							ev.mqeMetadata.series[e] = nil
						}
						return Matrix{}, ws
					}
					warnings = ws
				}
				mat, ws := ev.rangeEvalWithMetadata(ctx, e.VectorMatching, false, e, func(v []Vector, _ Matrix, sh [][]EvalSeriesHelper, enh *EvalNodeHelper) (Vector, annotations.Annotations) {
					vec, err := ev.VectorBinop(e.Op, v[0], v[1], e.VectorMatching, e.ReturnBool, sh[0], sh[1], enh, e.PositionRange())
					return vec, handleVectorBinopError(err, e)
				}, e.LHS, e.RHS)
				if len(warnings) == 0 {
					return mat, ws
				}
				return mat, warnings.Merge(ws)
			}

		case lt == parser.ValueTypeVector && rt == parser.ValueTypeScalar:
			return ev.rangeEvalWithMetadata(ctx, nil, false, e, func(v []Vector, _ Matrix, _ [][]EvalSeriesHelper, enh *EvalNodeHelper) (Vector, annotations.Annotations) {
				vec, err := ev.VectorscalarBinop(e.Op, v[0], Scalar{V: v[1][0].F}, false, e.ReturnBool, enh, e.PositionRange())
				return vec, handleVectorBinopError(err, e)
			}, e.LHS, e.RHS)

		case lt == parser.ValueTypeScalar && rt == parser.ValueTypeVector:
			return ev.rangeEvalWithMetadata(ctx, nil, false, e, func(v []Vector, _ Matrix, _ [][]EvalSeriesHelper, enh *EvalNodeHelper) (Vector, annotations.Annotations) {
				vec, err := ev.VectorscalarBinop(e.Op, v[1], Scalar{V: v[0][0].F}, true, e.ReturnBool, enh, e.PositionRange())
				return vec, handleVectorBinopError(err, e)
			}, e.LHS, e.RHS)
		}

	case *parser.NumberLiteral:
		span.SetAttributes(attribute.Float64("value", e.Val))
		return ev.rangeEval(ctx, nil, func(_ []Vector, _ Matrix, _ [][]EvalSeriesHelper, enh *EvalNodeHelper) (Vector, annotations.Annotations) {
			return append(enh.Out, Sample{F: e.Val, Metric: labels.EmptyLabels()}), nil
		})

	case *parser.StringLiteral:
		span.SetAttributes(attribute.String("value", e.Val))
		return String{V: e.Val, T: ev.startTimestamp}, nil

	case *parser.VectorSelector:
		ws, err := checkAndExpandSeriesSet(ctx, e)
		if err != nil {
			ev.error(errWithWarnings{fmt.Errorf("expanding series: %w", err), ws})
		}
		if e.Smoothed {
			mat, smoothAnnos := ev.smoothSeries(e.Series, e.Offset, e.PositionRange())
			ws.Merge(smoothAnnos)
			return mat, ws
		}
		memory := ev.startMemorySeries(e.Series, e, nil, nil)
		mat := ev.evalSeries(ctx, e.Series, e.Offset, false, memory)
		return mat, ws

	case *parser.MatrixSelector:
		if ev.startTimestamp != ev.endTimestamp {
			panic(errors.New("cannot do range evaluation of matrix selector"))
		}
		return ev.matrixSelector(ctx, e)

	case *parser.SubqueryExpr:
		res, childStats, ws := ev.runSubquery(ctx, e)
		ev.samplesStats.UpdatePeakFromSubquery(childStats)
		// Attribute the subquery's TotalSamples to the parent's end step
		// so they appear in the parent's TotalSamples stat.
		ev.samplesStats.IncrementSamplesAtTimestamp(ev.endTimestamp, childStats.TotalSamples)
		// outerOffset=0, outerRange=0: every subquery iteration becomes part of
		// the parent's matrix output, so no shifting or gap filtering is needed.
		ev.samplesStats.MergeSamplesReadFromSubquery(childStats, ev.startTimestamp, ev.interval, ev.numSteps(), 0, 0)
		return res, ws
	case *parser.StepInvariantExpr:
		newEv := &evaluator{
			startTimestamp:           ev.startTimestamp,
			endTimestamp:             ev.startTimestamp, // Always a single evaluation.
			interval:                 ev.interval,
			currentSamples:           ev.currentSamples,
			maxSamples:               ev.maxSamples,
			logger:                   ev.logger,
			lookbackDelta:            ev.lookbackDelta,
			samplesStats:             ev.samplesStats.NewChild(),
			noStepSubqueryIntervalFn: ev.noStepSubqueryIntervalFn,
			enableDelayedNameRemoval: ev.enableDelayedNameRemoval,
			enableTypeAndUnitLabels:  ev.enableTypeAndUnitLabels,
			useStartTimestamps:       ev.useStartTimestamps,
			querier:                  ev.querier,
			strictCompatibility:      ev.strictCompatibility,
			disableRangeFastPaths:    ev.disableRangeFastPaths,
			mqeMetadata:              ev.mqeMetadata,
			memory:                   ev.memory,
		}
		res, ws := newEv.eval(ctx, e.Expr)
		ev.currentSamples = newEv.currentSamples
		ev.samplesStats.UpdatePeakFromSubquery(newEv.samplesStats)
		for ts, step := ev.startTimestamp, -1; ts <= ev.endTimestamp; ts += ev.interval {
			step++
			ev.samplesStats.IncrementSamplesAtStep(step, newEv.samplesStats.TotalSamples)
		}
		// Subquery ran once; add SamplesRead once at step 0 (not per outer step).
		ev.samplesStats.IncrementSamplesReadAtStep(0, newEv.samplesStats.SamplesRead)
		switch e.Expr.(type) {
		case *parser.MatrixSelector, *parser.SubqueryExpr:
			// We do not duplicate results for range selectors since result is a matrix
			// with their unique timestamps which does not depend on the step.
			return res, ws
		}

		// For every evaluation while the value remains same, the timestamp for that
		// value would change for different eval times. Hence we duplicate the result
		// with changed timestamps.
		mat, ok := res.(Matrix)
		if !ok {
			panic(fmt.Errorf("unexpected result in StepInvariantExpr evaluation: %T", expr))
		}
		for i := range mat {
			if len(mat[i].Floats)+len(mat[i].Histograms) != 1 {
				panic(errors.New("unexpected number of samples"))
			}
			for ts := ev.startTimestamp + ev.interval; ts <= ev.endTimestamp; ts += ev.interval {
				if len(mat[i].Floats) > 0 {
					mat[i].Floats = append(mat[i].Floats, FPoint{
						T: ts,
						F: mat[i].Floats[0].F,
					})
					ev.currentSamples++
				} else {
					point := HPoint{
						T: ts,
						H: mat[i].Histograms[0].H,
					}
					mat[i].Histograms = append(mat[i].Histograms, point)
					ev.currentSamples += point.size()
				}
				if ev.currentSamples > ev.maxSamples {
					ev.error(ErrTooManySamples(env))
				}
			}
		}
		ev.samplesStats.UpdatePeak(ev.currentSamples)
		return res, ws
	}

	panic(fmt.Errorf("unhandled expression of type: %T", expr))
}

// reuseOrGetHPointSlices reuses the space from previous slice to create new slice if the former has lots of room.
// The previous slices capacity is adjusted so when it is re-used from the pool it doesn't overflow into the new one.
func reuseOrGetHPointSlices(prevSS *Series, numSteps int) (r []HPoint) {
	if prevSS != nil && cap(prevSS.Histograms)-2*len(prevSS.Histograms) > 0 {
		r = prevSS.Histograms[len(prevSS.Histograms):]
		prevSS.Histograms = prevSS.Histograms[0:len(prevSS.Histograms):len(prevSS.Histograms)]
		return r
	}

	return getHPointSlice(numSteps)
}

// reuseOrGetFPointSlices reuses the space from previous slice to create new slice if the former has lots of room.
// The previous slices capacity is adjusted so when it is re-used from the pool it doesn't overflow into the new one.
func (ev *evaluator) reuseOrGetFPointSlices(prevSS *Series, numSteps int) (r []FPoint) {
	if prevSS != nil && cap(prevSS.Floats)-2*len(prevSS.Floats) > 0 {
		r = prevSS.Floats[len(prevSS.Floats):]
		prevSS.Floats = prevSS.Floats[0:len(prevSS.Floats):len(prevSS.Floats)]
		return r
	}

	return ev.getFPointSlice(numSteps)
}

func (ev *evaluator) rangeEvalTimestampFunctionOverVectorSelector(ctx context.Context, vs *parser.VectorSelector, call FunctionCall, e *parser.Call) (parser.Value, annotations.Annotations) {
	ws, err := checkAndExpandSeriesSet(ctx, vs)
	if err != nil {
		ev.error(errWithWarnings{fmt.Errorf("expanding series: %w", err), ws})
	}

	seriesIterators := make([]*storage.MemoizedSeriesIterator, len(vs.Series))
	for i, s := range vs.Series {
		it := s.Iterator(nil)
		seriesIterators[i] = storage.NewMemoizedIterator(it, durationMilliseconds(ev.lookbackDelta)-1)
	}

	return ev.rangeEval(ctx, nil, func(_ []Vector, _ Matrix, _ [][]EvalSeriesHelper, enh *EvalNodeHelper) (Vector, annotations.Annotations) {
		if vs.Timestamp != nil {
			// This is a special case for "timestamp()" when the @ modifier is used, to ensure that
			// we return a point for each time step in this case.
			// See https://github.com/prometheus/prometheus/issues/8433.
			vs.Offset = time.Duration(enh.Ts-*vs.Timestamp) * time.Millisecond
		}

		vec := make(Vector, 0, len(vs.Series))

		propagateSTs := e.Func.Name == "start_timestamp" && ev.useStartTimestamps

		var sts []int64
		if propagateSTs {
			if enh.StartTimestamps != nil {
				sts = enh.StartTimestamps.Floats[:0]
			}
			sts = slices.Grow(sts, len(vs.Series))[:0]
		}
		for i, s := range vs.Series {
			it := seriesIterators[i]
			st, t, _, _, ok := ev.vectorSelectorSingle(it, vs.Offset, enh.Ts)
			if !ok {
				continue
			}

			// Note that we ignore the sample values because call only cares about the timestamp.
			vec = append(vec, Sample{
				Metric: s.Labels(),
				T:      t,
			})
			if propagateSTs {
				sts = append(sts, st)
			}

			ev.currentSamples++
			ev.samplesStats.IncrementSamplesAtTimestamp(enh.Ts, 1)
			ev.samplesStats.IncrementSamplesReadAtTimestamp(enh.Ts, 1)
			if ev.currentSamples > ev.maxSamples {
				ev.error(ErrTooManySamples(env))
			}
		}

		if propagateSTs {
			if enh.StartTimestamps == nil {
				enh.StartTimestamps = &StartTimestamps{}
			}
			enh.StartTimestamps.Floats = sts
		} else if enh.StartTimestamps != nil {
			// Clear the slice in case it wasn't empty.
			enh.StartTimestamps.Floats = enh.StartTimestamps.Floats[:0]
		}

		ev.samplesStats.UpdatePeak(ev.currentSamples)
		vec, annos := call([]Vector{vec}, nil, e.Args, enh)
		return vec, ws.Merge(annos)
	})
}

// vectorSelectorSingle evaluates an instant vector for the iterator of one time series.
func (ev *evaluator) vectorSelectorSingle(it *storage.MemoizedSeriesIterator, offset time.Duration, ts int64) (
	int64, int64, float64, *histogram.FloatHistogram, bool,
) {
	refTime := ts - durationMilliseconds(offset)
	var st, t int64
	var v float64
	var h *histogram.FloatHistogram

	valueType := it.Seek(refTime)
	switch valueType {
	case chunkenc.ValNone:
		if it.Err() != nil {
			ev.error(it.Err())
		}
	case chunkenc.ValFloat:
		t, v = it.At()
		st = it.AtST()
	case chunkenc.ValFloatHistogram:
		t, h = it.AtFloatHistogram()
		st = it.AtST()
	default:
		panic(fmt.Errorf("unknown value type %v", valueType))
	}
	if valueType == chunkenc.ValNone || t > refTime {
		var ok bool
		st, t, v, h, ok = it.PeekPrev()
		if !ok || t <= refTime-durationMilliseconds(ev.lookbackDelta) {
			return 0, 0, 0, nil, false
		}
	}
	if value.IsStaleNaN(v) || (h != nil && value.IsStaleNaN(h.Sum)) {
		return 0, 0, 0, nil, false
	}
	return st, t, v, h, true
}

const (
	strictSmallFPointClasses = 8  // up to 255 points
	retainedFPointSlices     = 64 // per large strict size class
)

var (
	fPointPool        zeropool.Pool[[]FPoint]
	strictFPointPools [strictSmallFPointClasses]zeropool.Pool[[]FPoint]
	hPointPool        zeropool.Pool[[]HPoint]

	// matrixSelectorHPool holds reusable histogram slices used by the matrix
	// selector. The key difference between this pool and the hPointPool is that
	// slices returned by this pool should never hold multiple copies of the same
	// histogram pointer since histogram objects are reused across query evaluation
	// steps.
	matrixSelectorHPool zeropool.Pool[[]HPoint]
)

// The large strict classes have a fixed number of slots. Float points contain
// no pointers, and a query can return many more slices than the pool retains.
var largeStrictFPointPools = func() []chan []FPoint {
	pools := make([]chan []FPoint, bits.Len(uint(maxPointsSliceSize))-len(strictFPointPools))
	for i := range pools {
		pools[i] = make(chan []FPoint, retainedFPointSlices)
	}
	return pools
}()

// getFPointSliceExact allocates oversized buffers once when their count is known.
func (ev *evaluator) getFPointSliceExact(size int) []FPoint {
	if size > maxPointsSliceSize {
		return make([]FPoint, 0, size)
	}
	return ev.getFPointSlice(size)
}

func (ev *evaluator) getFPointSlice(sz int) []FPoint {
	if !ev.strictCompatibility {
		if p := fPointPool.Get(); p != nil {
			return p
		}
		return make([]FPoint, 0, min(sz, maxPointsSliceSize))
	}
	sz = min(sz, maxPointsSliceSize)
	if sz == 0 {
		return make([]FPoint, 0)
	}
	class := bits.Len(uint(sz)) - 1
	var p []FPoint
	if class < len(strictFPointPools) {
		p = strictFPointPools[class].Get()
	} else {
		select {
		case p = <-largeStrictFPointPools[class-len(strictFPointPools)]:
		default:
		}
	}
	if cap(p) >= sz {
		return p
	}
	return make([]FPoint, 0, sz)
}

// Group buffers by capacity so a small result cannot pin a large range buffer.
// Oversized buffers are useful to their current query only.
func putFPointSlice(p []FPoint, strict bool) {
	if !strict {
		if p != nil {
			fPointPool.Put(p[:0])
		}
		return
	}
	n := cap(p)
	if n == 0 || n > maxPointsSliceSize {
		return
	}
	class := bits.Len(uint(n)) - 1
	if class < len(strictFPointPools) {
		strictFPointPools[class].Put(p[:0])
		return
	}
	select {
	case largeStrictFPointPools[class-len(strictFPointPools)] <- p[:0]:
	default:
	}
}

// getHPointSlice will return a HPoint slice of size max(maxPointsSliceSize, sz).
// This function is called with an estimated size which often can be over-estimated.
func getHPointSlice(sz int) []HPoint {
	if p := hPointPool.Get(); p != nil {
		return p
	}

	if sz > maxPointsSliceSize {
		sz = maxPointsSliceSize
	}

	return make([]HPoint, 0, sz)
}

func putHPointSlice(p []HPoint) {
	if p != nil {
		hPointPool.Put(p[:0])
	}
}

func getMatrixSelectorHPoints() []HPoint {
	if p := matrixSelectorHPool.Get(); p != nil {
		return p
	}

	return make([]HPoint, 0, matrixSelectorSliceSize)
}

func putMatrixSelectorHPointSlice(p []HPoint) {
	if p != nil {
		matrixSelectorHPool.Put(p[:0])
	}
}

// matrixSelector evaluates a *parser.MatrixSelector expression.
func (ev *evaluator) matrixSelector(ctx context.Context, node *parser.MatrixSelector) (Matrix, annotations.Annotations) {
	var (
		vs = node.VectorSelector.(*parser.VectorSelector)

		offset = durationMilliseconds(vs.Offset)
		maxt   = ev.startTimestamp - offset
		mint   = maxt - durationMilliseconds(node.Range)
		// matrixMint keeps the original mint for smoothed and anchored selectors.
		matrixMint = mint
		// matrixMaxt keeps the original maxt for smoothed and anchored selectors.
		matrixMaxt  = maxt
		matrix      = make(Matrix, 0, len(vs.Series))
		bufferRange = durationMilliseconds(node.Range)
	)
	switch {
	case vs.Anchored:
		bufferRange += durationMilliseconds(ev.lookbackDelta)
		mint -= durationMilliseconds(ev.lookbackDelta)
	case vs.Smoothed:
		bufferRange += 2 * durationMilliseconds(ev.lookbackDelta)
		mint -= durationMilliseconds(ev.lookbackDelta)
		maxt += durationMilliseconds(ev.lookbackDelta)
	}
	it := storage.NewBuffer(bufferRange)
	ws, err := checkAndExpandSeriesSet(ctx, node)
	if err != nil {
		ev.error(errWithWarnings{fmt.Errorf("expanding series: %w", err), ws})
	}

	var chkIter chunkenc.Iterator
	series := vs.Series
	memory := ev.startMemorySeries(series, nil, node, nil)
	window := newMemoryWindow(memory)
	for i, s := range series {
		if err := contextDone(ctx, "expression evaluation"); err != nil {
			ev.error(err)
		}
		chkIter = s.Iterator(chkIter)
		it.Reset(chkIter)
		ss := Series{
			Metric: series[i].Labels(),
		}

		ss.Floats, ss.Histograms, _, _ = ev.matrixIterSlice(it, mint, maxt, nil, nil, nil, nil, window)
		switch {
		case vs.Anchored:
			if ss.Histograms != nil {
				ev.errorf("anchored modifier is not supported with histograms")
			}
			ss.Floats = extendFloats(ss.Floats, matrixMint, matrixMaxt, false)
		case vs.Smoothed:
			if ss.Histograms != nil {
				ev.errorf("smoothed modifier is not supported with histograms")
			}
			ss.Floats = extendFloats(ss.Floats, matrixMint, matrixMaxt, true)
		}
		if memory != nil {
			memory.slice(len(ss.Floats), memoryFloatPoint)
			memory.slice(len(ss.Histograms), memoryHistogramPoint)
		}
		totalSize := int64(len(ss.Floats)) + int64(totalHPointSize(ss.Histograms))
		ev.samplesStats.IncrementSamplesAtTimestamp(ev.startTimestamp, totalSize)
		ev.samplesStats.IncrementSamplesReadAtTimestamp(ev.startTimestamp, totalSize)

		if totalSize > 0 {
			matrix = append(matrix, ss)
		} else {
			putFPointSlice(ss.Floats, ev.strictCompatibility)
			putHPointSlice(ss.Histograms)
		}
	}
	if window != nil {
		window.close()
	}
	return matrix, ws
}

// floatRangeWindow records the index of the last decrease's second sample.
// Index zero means there is no pair with a decrease inside the window.
type floatRangeWindow struct {
	lastReset int
	nextAt    int64 // iterator position after reading the window
	exhausted bool
}

func (w *floatRangeWindow) observe(points []FPoint, f float64) {
	if w != nil && len(points) > 0 && f < points[len(points)-1].F {
		w.lastReset = len(points)
	}
}

// matrixIterFloatSlice advances an ordered float iterator and keeps the
// overlapping samples directly in floats. The current iterator point stays
// positioned at or past maxt so the next step can consume it without a ring.
// The returned sample count includes only newly appended points.
func (ev *evaluator) matrixIterFloatSlice(
	it chunkenc.Iterator, cursor *chunkenc.ValueType, mint, maxt int64, floats []FPoint, window *floatRangeWindow,
) ([]FPoint, int) {
	drop := 0
	for drop < len(floats) && floats[drop].T <= mint {
		drop++
	}
	ev.currentSamples -= drop
	window.lastReset = max(0, window.lastReset-drop)
	if drop != 0 {
		copy(floats, floats[drop:])
		floats = floats[:len(floats)-drop]
	}

	if *cursor != chunkenc.ValNone && it.AtT() < mint {
		*cursor = it.Seek(mint)
	}
	after := mint
	if len(floats) != 0 {
		after = floats[len(floats)-1].T
	}
	previous := len(floats)
	window.nextAt = math.MinInt64
	for *cursor != chunkenc.ValNone {
		t, f := it.At()
		if t > maxt {
			window.nextAt = t
			break
		}
		if t > after && !value.IsStaleNaN(f) {
			if floats == nil {
				floats = ev.getFPointSlice(16)
			}
			window.observe(floats, f)
			floats = append(floats, FPoint{T: t, F: f})
		}
		if t == maxt {
			break
		}
		*cursor = it.Next()
	}
	if *cursor == chunkenc.ValNone {
		if err := it.Err(); err != nil {
			ev.error(err)
		}
		window.exhausted = true
	}
	appended := len(floats) - previous
	ev.currentSamples += appended
	if ev.currentSamples > ev.maxSamples {
		ev.error(ErrTooManySamples(env))
	}
	ev.samplesStats.UpdatePeak(ev.currentSamples)
	return floats, appended
}

// matrixIterSlice populates a matrix vector covering the requested range for a
// single time series, with points retrieved from an iterator.
//
// As an optimization, the matrix vector may already contain points of the same
// time series from the evaluation of an earlier step (with lower mint and maxt
// values). Any such points falling before mint are discarded; points that fall
// into the [mint, maxt] range are retained; only points with later timestamps
// are populated from the iterator.
//
// This function will also optionally track corresponding StartTimestamps for
// each float/histogram datapoint if the passed-in startTimestamps is non-nil.
// In this case, the caller must always pass in startTimestamps with fields
// whose lengths exactly match those of the "floats" and "histograms" slices.
// Typically this is accomplished by passing in either all empty slices or the
// values returned by a previous call. The final result is the sample-equivalent
// count of newly appended points, including histogram sizes.
func (ev *evaluator) matrixIterSlice(
	it *storage.BufferedSeriesIterator, mint, maxt int64,
	floats []FPoint, histograms []HPoint, startTimestamps *StartTimestamps, floatWindow *floatRangeWindow, window *memoryWindow,
) ([]FPoint, []HPoint, *StartTimestamps, int) {
	mintFloats, mintHistograms := mint, mint

	// First floats...
	if len(floats) > 0 && floats[len(floats)-1].T > mint {
		// There is an overlap between previous and current ranges, retain common
		// points. In most such cases:
		//   (a) the overlap is significantly larger than the eval step; and/or
		//   (b) the number of samples is relatively small.
		// so a linear search will be as fast as a binary search.
		var drop int
		for drop = 0; floats[drop].T <= mint; drop++ {
		}
		ev.currentSamples -= drop
		if floatWindow != nil {
			floatWindow.lastReset = max(0, floatWindow.lastReset-drop)
		}
		copy(floats, floats[drop:])
		floats = floats[:len(floats)-drop]
		// Only append points with timestamps after the last timestamp we have.
		mintFloats = floats[len(floats)-1].T

		if startTimestamps != nil {
			// Truncate startTimestamps at the same drop point.
			copy(startTimestamps.Floats, startTimestamps.Floats[drop:])
			startTimestamps.Floats = startTimestamps.Floats[:len(startTimestamps.Floats)-drop]
		}
	} else {
		ev.currentSamples -= len(floats)
		if floatWindow != nil {
			floatWindow.lastReset = 0
		}
		if floats != nil {
			floats = floats[:0]
		}

		if startTimestamps != nil {
			// Clear the startTimestamps since we are clearing floats now.
			startTimestamps.Floats = startTimestamps.Floats[:0]
		}
	}

	// ...then the same for histograms. TODO(beorn7): Use generics?
	if len(histograms) > 0 && histograms[len(histograms)-1].T > mint {
		// There is an overlap between previous and current ranges, retain common
		// points. In most such cases:
		//   (a) the overlap is significantly larger than the eval step; and/or
		//   (b) the number of samples is relatively small.
		// so a linear search will be as fast as a binary search.
		var drop int
		for drop = 0; histograms[drop].T <= mint; drop++ {
		}
		droppedSize := totalHPointSize(histograms[:drop])
		// Rotate the buffer around the drop index so that points before mint can be
		// reused to store new histograms.
		tail := make([]HPoint, drop)
		copy(tail, histograms[:drop])
		copy(histograms, histograms[drop:])
		copy(histograms[len(histograms)-drop:], tail)
		histograms = histograms[:len(histograms)-drop]
		ev.currentSamples -= droppedSize
		// Only append points with timestamps after the last timestamp we have.
		mintHistograms = histograms[len(histograms)-1].T

		if startTimestamps != nil {
			// Truncate startTimestamps at the same drop point.
			copy(startTimestamps.Histograms, startTimestamps.Histograms[drop:])
			startTimestamps.Histograms = startTimestamps.Histograms[:len(startTimestamps.Histograms)-drop]
		}
	} else {
		ev.currentSamples -= totalHPointSize(histograms)
		if histograms != nil {
			histograms = histograms[:0]
		}

		if startTimestamps != nil {
			// Clear the startTimestamps since we are clearing histograms now.
			startTimestamps.Histograms = startTimestamps.Histograms[:0]
		}
	}

	if mint == maxt {
		// Empty range: return the empty slices.
		return floats, histograms, startTimestamps, 0
	}

	beforeAppend := ev.currentSamples
	soughtValueType := it.Seek(maxt)
	if floatWindow != nil {
		floatWindow.exhausted = soughtValueType == chunkenc.ValNone
		if !floatWindow.exhausted {
			floatWindow.nextAt = it.AtT()
		}
	}
	if soughtValueType == chunkenc.ValNone {
		if it.Err() != nil {
			ev.error(it.Err())
		}
	}

	buf := it.Buffer()
loop:
	for {
		switch buf.Next() {
		case chunkenc.ValNone:
			break loop
		case chunkenc.ValFloatHistogram, chunkenc.ValHistogram:
			t := buf.AtT()
			// Values in the buffer are guaranteed to be smaller than maxt.
			if t > mintHistograms {
				if window != nil {
					window.grow(len(histograms)+1, true)
				}
				if histograms == nil {
					histograms = getMatrixSelectorHPoints()
				}
				n := len(histograms)
				if n < cap(histograms) {
					histograms = histograms[:n+1]
				} else {
					histograms = append(histograms, HPoint{H: &histogram.FloatHistogram{}})
				}
				histograms[n].T, histograms[n].H = buf.AtFloatHistogram(histograms[n].H)
				if value.IsStaleNaN(histograms[n].H.Sum) {
					histograms = histograms[:n]
					continue loop
				}
				ev.currentSamples += histograms[n].size()
				if ev.currentSamples > ev.maxSamples {
					ev.error(ErrTooManySamples(env))
				}

				if startTimestamps != nil {
					startTimestamps.Histograms = append(startTimestamps.Histograms, buf.AtST())
				}
			}
		case chunkenc.ValFloat:
			t, f := buf.At()
			if value.IsStaleNaN(f) {
				continue loop
			}
			// Values in the buffer are guaranteed to be smaller than maxt.
			if t > mintFloats {
				ev.currentSamples++
				if ev.currentSamples > ev.maxSamples {
					ev.error(ErrTooManySamples(env))
				}
				if window != nil {
					window.grow(len(floats)+1, false)
				}
				if floats == nil {
					floats = ev.getFPointSlice(16)
				}
				floatWindow.observe(floats, f)
				floats = append(floats, FPoint{T: t, F: f})

				if startTimestamps != nil {
					startTimestamps.Floats = append(startTimestamps.Floats, buf.AtST())
				}
			}
		}
	}
	// The sought sample might also be in the range.
	switch soughtValueType {
	case chunkenc.ValFloatHistogram, chunkenc.ValHistogram:
		if window != nil {
			window.grow(len(histograms)+1, true)
		}
		if it.AtT() != maxt {
			break
		}
		if histograms == nil {
			histograms = getMatrixSelectorHPoints()
		}
		n := len(histograms)
		if n < cap(histograms) {
			histograms = histograms[:n+1]
		} else {
			histograms = append(histograms, HPoint{H: &histogram.FloatHistogram{}})
		}
		if histograms[n].H == nil {
			// Make sure to pass non-nil H to AtFloatHistogram so that it does a deep-copy.
			// Not an issue in the loop above since that uses an intermediate buffer.
			histograms[n].H = &histogram.FloatHistogram{}
		}
		histograms[n].T, histograms[n].H = it.AtFloatHistogram(histograms[n].H)
		if value.IsStaleNaN(histograms[n].H.Sum) {
			histograms = histograms[:n]
			break
		}
		ev.currentSamples += histograms[n].size()
		if ev.currentSamples > ev.maxSamples {
			ev.error(ErrTooManySamples(env))
		}

		if startTimestamps != nil {
			startTimestamps.Histograms = append(startTimestamps.Histograms, it.AtST())
		}
	case chunkenc.ValFloat:
		t, f := it.At()
		if window != nil && !value.IsStaleNaN(f) {
			window.grow(len(floats)+1, false)
		}
		if t == maxt && !value.IsStaleNaN(f) {
			ev.currentSamples++
			if ev.currentSamples > ev.maxSamples {
				ev.error(ErrTooManySamples(env))
			}
			if floats == nil {
				floats = ev.getFPointSlice(16)
			}
			floatWindow.observe(floats, f)
			floats = append(floats, FPoint{T: t, F: f})

			if startTimestamps != nil {
				startTimestamps.Floats = append(startTimestamps.Floats, it.AtST())
			}
		}
	}
	ev.samplesStats.UpdatePeak(ev.currentSamples)
	return floats, histograms, startTimestamps, ev.currentSamples - beforeAppend
}

func (*evaluator) VectorAnd(lhs, rhs Vector, matching *parser.VectorMatching, lhsh, rhsh []EvalSeriesHelper, enh *EvalNodeHelper) Vector {
	if matching.Card != parser.CardManyToMany {
		panic("set operations must only use many-to-many matching")
	}
	if len(lhs) == 0 || len(rhs) == 0 {
		return nil // Short-circuit: AND with nothing is nothing.
	}

	// Ordinals of signatures present on the right-hand side.
	rightSigOrdinalsPresent := enh.resetSigsPresent()
	for _, sh := range rhsh {
		rightSigOrdinalsPresent[sh.sigOrdinal] = true
	}

	for i, ls := range lhs {
		// If there's a matching entry in the right-hand side Vector, add the sample.
		if rightSigOrdinalsPresent[lhsh[i].sigOrdinal] {
			enh.Out = append(enh.Out, ls)
		}
	}
	return enh.Out
}

func (*evaluator) VectorOr(lhs, rhs Vector, matching *parser.VectorMatching, lhsh, rhsh []EvalSeriesHelper, enh *EvalNodeHelper) Vector {
	switch {
	case matching.Card != parser.CardManyToMany:
		panic("set operations must only use many-to-many matching")
	case len(lhs) == 0: // Short-circuit.
		enh.Out = append(enh.Out, rhs...)
		return enh.Out
	case len(rhs) == 0:
		enh.Out = append(enh.Out, lhs...)
		return enh.Out
	}

	leftSigOrdinalsPresent := enh.resetSigsPresent()
	// Add everything from the left-hand-side Vector.
	for i, ls := range lhs {
		leftSigOrdinalsPresent[lhsh[i].sigOrdinal] = true
		enh.Out = append(enh.Out, ls)
	}
	// Add all right-hand side elements which have not been added from the left-hand side.
	for j, rs := range rhs {
		if !leftSigOrdinalsPresent[rhsh[j].sigOrdinal] {
			enh.Out = append(enh.Out, rs)
		}
	}
	return enh.Out
}

func (*evaluator) VectorUnless(lhs, rhs Vector, matching *parser.VectorMatching, lhsh, rhsh []EvalSeriesHelper, enh *EvalNodeHelper) Vector {
	if matching.Card != parser.CardManyToMany {
		panic("set operations must only use many-to-many matching")
	}
	// Short-circuit: empty rhs means we will return everything in lhs;
	// empty lhs means we will return empty - don't need to build a map.
	if len(lhs) == 0 || len(rhs) == 0 {
		enh.Out = append(enh.Out, lhs...)
		return enh.Out
	}

	// Ordinals of signatures present on the right-hand side.
	rightSigOrdinalsPresent := enh.resetSigsPresent()
	for _, sh := range rhsh {
		rightSigOrdinalsPresent[sh.sigOrdinal] = true
	}

	for i, ls := range lhs {
		if !rightSigOrdinalsPresent[lhsh[i].sigOrdinal] {
			enh.Out = append(enh.Out, ls)
		}
	}
	return enh.Out
}

// VectorBinop evaluates a binary operation between two Vectors, excluding set operators.
func (ev *evaluator) VectorBinop(op parser.ItemType, lhs, rhs Vector, matching *parser.VectorMatching, returnBool bool, lhsh, rhsh []EvalSeriesHelper, enh *EvalNodeHelper, pos posrange.PositionRange) (Vector, error) {
	if matching.Card == parser.CardManyToMany {
		panic("many-to-many only allowed for set operators")
	}
	if (len(lhs) == 0 && len(rhs) == 0) ||
		((len(lhs) == 0 || len(rhs) == 0) && matching.FillValues.RHS == nil && matching.FillValues.LHS == nil) {
		return nil, nil // Short-circuit: nothing is going to match.
	}

	// The control flow below handles one-to-one or many-to-one matching.
	// For one-to-many, swap sidedness and account for the swap when calculating
	// values.
	if matching.Card == parser.CardOneToMany {
		lhs, rhs = rhs, lhs
		lhsh, rhsh = rhsh, lhsh
	}

	// All samples from the rhs by their join signature ordinal.
	rightSigs := enh.resetRightSigs()
	rightSigsPresent := enh.resetSigsPresent()
	if ev.rangeOptimizations && len(enh.rightOrdinals) == 0 {
		enh.rightOrdinals = make([]int, enh.numSigs)
	}

	// Add all rhs samples to a map so we can easily find matches later.
	// The rhs is guaranteed to be the 'one' side. Several samples with the same
	// signature make the matching many-to-many, but that is an error only when
	// the group is actually used at this step, as in Mimir's query engine:
	// duplicates nothing on the 'many' side matches are ignored. (go-graphite
	// patch: patches/prometheus-promql-used-duplicates.patch)
	var duplicates map[int][2]Sample
	for i, rs := range rhs {
		sigOrd := rhsh[i].sigOrdinal
		if rightSigsPresent[sigOrd] {
			if duplicates == nil {
				duplicates = make(map[int][2]Sample)
			}
			if _, ok := duplicates[sigOrd]; !ok {
				duplicates[sigOrd] = [2]Sample{rs, rightSigs[sigOrd]}
			}
			continue
		}
		rightSigs[sigOrd] = rs
		if ev.rangeOptimizations {
			enh.rightOrdinals[sigOrd] = rhsh[i].seriesOrdinal
		}
		rightSigsPresent[sigOrd] = true
	}
	duplicateError := func(sigOrd int) {
		pair, ok := duplicates[sigOrd]
		if !ok {
			return
		}
		// oneSide represents which side of the vector represents the 'one' in the many-to-one relationship.
		oneSide := "right"
		if matching.Card == parser.CardOneToMany {
			oneSide = "left"
		}
		ev.mqeGroupedDuplicate(op, matching, returnBool, enh)
		ev.mqeDuplicateError(op, matching, returnBool, enh.Ts, oneSide, pair[1], pair[0])
	}

	var (
		// Tracks the match-signature for one-to-one operations.
		matchedSigsPresent []bool

		// Tracks the match-signature for many-to-one operations, the value is a set of signatures
		// to detect duplicated result elements.
		matchedSigs []map[uint64]struct{}
	)
	if matching.Card == parser.CardOneToOne {
		matchedSigsPresent = enh.resetMatchedSigsPresent()
	} else {
		matchedSigs = enh.resetMatchedSigs()
		if ev.rangeOptimizations {
			matchedSigsPresent = enh.resetMatchedSigsPresent()
			if enh.firstMatched == nil {
				enh.firstMatched = make([]uint64, enh.numSigs)
			}
		}
	}

	if matching.Card == parser.CardOneToOne {
		leftSigs := make(map[int]Sample, len(lhs))
		for i, sample := range lhs {
			sig := lhsh[i].sigOrdinal
			if !rightSigsPresent[sig] {
				continue
			}
			if first, ok := leftSigs[sig]; ok {
				ev.mqeDuplicateError(op, matching, returnBool, enh.Ts, "left", first, sample)
			}
			leftSigs[sig] = sample
		}
	}

	var lastErr error
	enh.outHashes = enh.outHashes[:0]

	doBinOp := func(ls, rs Sample, sigOrd int, ordinals [2]int) {
		// Account for potentially swapped sidedness.
		fl, fr := ls.F, rs.F
		hl, hr := ls.H, rs.H
		if matching.Card == parser.CardOneToMany {
			fl, fr = fr, fl
			hl, hr = hr, hl
		}
		floatValue, histogramValue, keep, info, err := vectorElemBinop(op, fl, fr, hl, hr, pos, ev.strictCompatibility)
		if err != nil {
			lastErr = err
			return
		}
		if info != nil {
			lastErr = info
		}
		if returnBool {
			histogramValue = nil
			if keep {
				floatValue = 1.0
			} else {
				floatValue = 0.0
			}
		}

		dropMetricName := !ev.enableDelayedNameRemoval && returnBool
		var metric labels.Labels
		var metricHash uint64
		if ev.rangeOptimizations && ordinals[0] > 0 && ordinals[1] > 0 {
			if enh.resultByOrdinal == nil {
				enh.resultByOrdinal = make(map[[2]int]cachedResultMetric)
			}
			var ok bool
			var cached cachedResultMetric
			cached, ok = enh.resultByOrdinal[ordinals]
			metric, metricHash = cached.metric, cached.hash
			if !ok {
				cached = cacheResultMetric(ls.Metric, rs.Metric, op, matching, dropMetricName, enh)
				metric, metricHash = cached.metric, cached.hash
				enh.resultByOrdinal[ordinals] = cached
			}
		} else {
			metric = resultMetric(ls.Metric, rs.Metric, op, matching, dropMetricName, enh)
			if ev.rangeOptimizations {
				metricHash = metric.Hash()
			}
		}

		if matching.Card == parser.CardOneToOne {
			if matchedSigsPresent[sigOrd] {
				ev.errorf("multiple matches for labels: many-to-one matching must be explicit (group_left/group_right)")
			}
			matchedSigsPresent[sigOrd] = true
		} else {
			// In many-to-one matching the grouping labels have to ensure a unique metric
			// for the result Vector. Check whether those labels have already been added for
			// the same matching labels.
			var insertSig uint64
			if ev.rangeOptimizations {
				insertSig = metricHash
			} else {
				insertSig = metric.Hash()
			}

			if ev.rangeOptimizations {
				if !matchedSigsPresent[sigOrd] {
					enh.firstMatched[sigOrd] = insertSig
					matchedSigsPresent[sigOrd] = true
				} else {
					if enh.firstMatched[sigOrd] == insertSig {
						ev.errorf("multiple matches for labels: grouping labels must ensure unique matches")
					}
					if matchedSigs[sigOrd] == nil {
						matchedSigs[sigOrd] = map[uint64]struct{}{}
					}
					if _, duplicate := matchedSigs[sigOrd][insertSig]; duplicate {
						ev.errorf("multiple matches for labels: grouping labels must ensure unique matches")
					}
					matchedSigs[sigOrd][insertSig] = struct{}{}
				}
			} else {
				if matchedSigs[sigOrd] == nil {
					matchedSigs[sigOrd] = map[uint64]struct{}{}
				}
				insertedSigs := matchedSigs[sigOrd]

				if _, duplicate := insertedSigs[insertSig]; duplicate {
					ev.errorf("multiple matches for labels: grouping labels must ensure unique matches")
				}
				insertedSigs[insertSig] = struct{}{}
			}
		}

		if !keep && !returnBool {
			return
		}

		if ev.rangeOptimizations {
			enh.outHashes = append(enh.outHashes, metricHash)
		}
		enh.Out = append(enh.Out, Sample{
			Metric:   metric,
			F:        floatValue,
			H:        histogramValue,
			DropName: returnBool,
		})
	}

	// For all lhs samples, find a respective rhs sample and perform
	// the binary operation.
	for i, ls := range lhs {
		sigOrd := lhsh[i].sigOrdinal

		var rs Sample
		if rightSigsPresent[sigOrd] {
			// Found a match in the rhs.
			if duplicates != nil {
				duplicateError(sigOrd)
			}
			rs = rightSigs[sigOrd]
		} else {
			// Have to fall back to the fill value.
			fill := matching.FillValues.RHS
			if fill == nil {
				continue
			}
			rs = Sample{
				Metric: ls.Metric.MatchLabels(matching.On, matching.MatchingLabels...),
				F:      *fill,
			}
		}

		ordinals := [2]int{}
		if ev.rangeOptimizations && rightSigsPresent[sigOrd] {
			ordinals = [2]int{lhsh[i].seriesOrdinal, enh.rightOrdinals[sigOrd]}
		}
		doBinOp(ls, rs, sigOrd, ordinals)
	}

	// For any rhs samples which have not been matched, check if we need to
	// perform the operation with a fill value from the lhs.
	if fill := matching.FillValues.LHS; fill != nil {
		for i, rs := range rhs {
			sigOrd := rhsh[i].sigOrdinal

			if (matching.Card == parser.CardOneToOne && matchedSigsPresent[sigOrd]) ||
				(matching.Card != parser.CardOneToOne && (len(matchedSigs[sigOrd]) > 0 || ev.rangeOptimizations && matchedSigsPresent[sigOrd])) {
				continue // Already matched.
			}
			if duplicates != nil {
				duplicateError(sigOrd)
			}
			ls := Sample{
				Metric: rs.Metric.MatchLabels(matching.On, matching.MatchingLabels...),
				F:      *fill,
			}

			doBinOp(ls, rs, sigOrd, [2]int{})
		}
	}

	return enh.Out, lastErr
}

// resultMetric returns the metric for the given sample(s) based on the Vector
// binary operation and the matching options.
func resultMetric(lhs, rhs labels.Labels, op parser.ItemType, matching *parser.VectorMatching, dropMetricName bool, enh *EvalNodeHelper) labels.Labels {
	if enh.resultMetric == nil {
		enh.resultMetric = make(map[string]labels.Labels, len(enh.Out))
	}

	buf := bytes.NewBuffer(enh.lblResultBuf[:0])
	enh.lblBuf = lhs.Bytes(enh.lblBuf)
	buf.Write(enh.lblBuf)
	enh.lblBuf = rhs.Bytes(enh.lblBuf)
	buf.Write(enh.lblBuf)
	enh.lblResultBuf = buf.Bytes()

	if ret, ok := enh.resultMetric[string(enh.lblResultBuf)]; ok {
		return ret
	}
	str := string(enh.lblResultBuf)

	ret := computeResultMetric(lhs, rhs, op, matching, dropMetricName, enh)
	enh.resultMetric[str] = ret
	return ret
}

func cacheResultMetric(lhs, rhs labels.Labels, op parser.ItemType, matching *parser.VectorMatching, dropMetricName bool, enh *EvalNodeHelper) cachedResultMetric {
	metric := computeResultMetric(lhs, rhs, op, matching, dropMetricName, enh)
	return cachedResultMetric{metric: metric, hash: metric.Hash()}
}

func computeResultMetric(lhs, rhs labels.Labels, op parser.ItemType, matching *parser.VectorMatching, dropMetricName bool, enh *EvalNodeHelper) labels.Labels {
	enh.resetBuilder(lhs)
	if dropMetricName || changesMetricSchema(op) {
		// Setting empty Metadata causes the deletion of those if they exists.
		schema.Metadata{}.SetToLabels(enh.lb)
	}

	if matching.Card == parser.CardOneToOne {
		if matching.On {
			enh.lb.Keep(matching.MatchingLabels...)
		} else {
			enh.lb.Del(matching.MatchingLabels...)
		}
	}
	for _, ln := range matching.Include {
		// Included labels from the `group_x` modifier are taken from the "one"-side.
		if v := rhs.Get(ln); v != "" {
			enh.lb.Set(ln, v)
		} else {
			enh.lb.Del(ln)
		}
	}

	ret := enh.lb.Labels()
	return ret
}

// VectorscalarBinop evaluates a binary operation between a Vector and a Scalar.
func (ev *evaluator) VectorscalarBinop(op parser.ItemType, lhs Vector, rhs Scalar, swap, returnBool bool, enh *EvalNodeHelper, pos posrange.PositionRange) (Vector, error) {
	var lastErr error
	for _, lhsSample := range lhs {
		lf, rf := lhsSample.F, rhs.V
		var rh *histogram.FloatHistogram
		lh := lhsSample.H
		// lhs always contains the Vector. If the original position was different
		// swap for calculating the value.
		if swap {
			lf, rf = rf, lf
			lh, rh = rh, lh
		}
		float, histogram, keep, _, err := vectorElemBinop(op, lf, rf, lh, rh, pos, false)
		if err != nil && !errors.Is(err, annotations.PromQLWarning) {
			lastErr = err
			continue
		}
		// Catch cases where the scalar is the LHS in a scalar-vector comparison operation.
		// We want to always keep the vector element value as the output value, even if it's on the RHS.
		if op.IsComparisonOperator() && swap {
			float = rf
			histogram = rh
		}
		if returnBool {
			if keep {
				float = 1.0
			} else {
				float = 0.0
			}
			keep = true
		}
		if keep {
			lhsSample.F = float
			lhsSample.H = histogram
			if changesMetricSchema(op) || returnBool {
				if !ev.enableDelayedNameRemoval {
					lhsSample.Metric = dropScalarMetricName(lhsSample.Metric, ev.strictCompatibility)
				}
				lhsSample.DropName = true
			}
			enh.Out = append(enh.Out, lhsSample)
		}
	}
	return enh.Out, lastErr
}

func dropScalarMetricName(metric labels.Labels, preserveTypeAndUnit bool) labels.Labels {
	if preserveTypeAndUnit {
		return metric.DropMetricName()
	}
	return metric.DropReserved(schema.IsMetadataLabel)
}

// scalarBinop evaluates a binary operation between two Scalars.
func scalarBinop(op parser.ItemType, lhs, rhs float64) float64 {
	switch op {
	case parser.ADD:
		return lhs + rhs
	case parser.SUB:
		return lhs - rhs
	case parser.MUL:
		return lhs * rhs
	case parser.DIV:
		return lhs / rhs
	case parser.POW:
		return math.Pow(lhs, rhs)
	case parser.MOD:
		return math.Mod(lhs, rhs)
	case parser.EQLC:
		return btos(lhs == rhs)
	case parser.NEQ:
		return btos(lhs != rhs)
	case parser.GTR:
		return btos(lhs > rhs)
	case parser.LSS:
		return btos(lhs < rhs)
	case parser.GTE:
		return btos(lhs >= rhs)
	case parser.LTE:
		return btos(lhs <= rhs)
	case parser.ATAN2:
		return math.Atan2(lhs, rhs)
	}
	panic(fmt.Errorf("operator %q not allowed for Scalar operations", op))
}

// vectorElemBinop evaluates a binary operation between two Vector elements.
func vectorElemBinop(op parser.ItemType, lhs, rhs float64, hlhs, hrhs *histogram.FloatHistogram, pos posrange.PositionRange, strict bool) (res float64, resH *histogram.FloatHistogram, keep bool, info, err error) {
	switch {
	case hlhs == nil && hrhs == nil:
		{
			switch op {
			case parser.ADD:
				return lhs + rhs, nil, true, nil, nil
			case parser.SUB:
				return lhs - rhs, nil, true, nil, nil
			case parser.MUL:
				return lhs * rhs, nil, true, nil, nil
			case parser.DIV:
				return lhs / rhs, nil, true, nil, nil
			case parser.POW:
				return math.Pow(lhs, rhs), nil, true, nil, nil
			case parser.MOD:
				return math.Mod(lhs, rhs), nil, true, nil, nil
			case parser.EQLC:
				return lhs, nil, lhs == rhs, nil, nil
			case parser.NEQ:
				return lhs, nil, lhs != rhs, nil, nil
			case parser.GTR:
				return lhs, nil, lhs > rhs, nil, nil
			case parser.LSS:
				return lhs, nil, lhs < rhs, nil, nil
			case parser.GTE:
				return lhs, nil, lhs >= rhs, nil, nil
			case parser.LTE:
				return lhs, nil, lhs <= rhs, nil, nil
			case parser.ATAN2:
				return math.Atan2(lhs, rhs), nil, true, nil, nil
			case parser.TRIM_LOWER, parser.TRIM_UPPER:
				return 0, nil, false, nil, annotations.NewIncompatibleTypesInBinOpInfo("float", parser.ItemTypeStr[op], "float", pos)
			}
		}
	case hlhs == nil && hrhs != nil:
		{
			switch op {
			case parser.MUL:
				return 0, hrhs.Copy().Mul(lhs).Compact(0), true, nil, nil
			case parser.ADD, parser.SUB, parser.DIV, parser.POW, parser.MOD, parser.EQLC, parser.NEQ, parser.GTR, parser.TRIM_LOWER, parser.TRIM_UPPER, parser.LSS, parser.GTE, parser.LTE, parser.ATAN2:
				return 0, nil, false, nil, annotations.NewIncompatibleTypesInBinOpInfo("float", parser.ItemTypeStr[op], "histogram", pos)
			}
		}
	case hlhs != nil && hrhs == nil:
		{
			switch op {
			case parser.MUL:
				return 0, hlhs.Copy().Mul(rhs).Compact(0), true, nil, nil
			case parser.DIV:
				return 0, hlhs.Copy().Div(rhs).Compact(0), true, nil, nil
			// TrimBuckets mutates its receiver in place, and hlhs may be shared
			// with other samples/series, so trim a copy rather than hlhs itself.
			case parser.TRIM_UPPER:
				return 0, hlhs.Copy().TrimBuckets(rhs, true), true, nil, nil
			case parser.TRIM_LOWER:
				return 0, hlhs.Copy().TrimBuckets(rhs, false), true, nil, nil
			case parser.ADD, parser.SUB, parser.POW, parser.MOD, parser.EQLC, parser.NEQ, parser.GTR, parser.LSS, parser.GTE, parser.LTE, parser.ATAN2:
				return 0, nil, false, nil, annotations.NewIncompatibleTypesInBinOpInfo("histogram", parser.ItemTypeStr[op], "float", pos)
			}
		}
	case hlhs != nil && hrhs != nil:
		{
			switch op {
			case parser.ADD:
				res, counterResetCollision, nhcbBoundsReconciled, err := histogramAdd(hlhs.Copy(), hrhs, strict)
				if err != nil {
					return 0, nil, false, nil, err
				}
				if counterResetCollision {
					err = annotations.NewHistogramCounterResetCollisionWarning(pos, annotations.HistogramAdd)
				}
				if nhcbBoundsReconciled {
					info = annotations.NewMismatchedCustomBucketsHistogramsInfo(pos, annotations.HistogramAdd)
				}
				return 0, res.Compact(0), true, info, err
			case parser.SUB:
				res, counterResetCollision, nhcbBoundsReconciled, err := histogramSub(hlhs.Copy(), hrhs, strict)
				if err != nil {
					return 0, nil, false, nil, err
				}
				// The result must be marked as gauge.
				res.CounterResetHint = histogram.GaugeType
				if counterResetCollision {
					err = annotations.NewHistogramCounterResetCollisionWarning(pos, annotations.HistogramSub)
				}
				if nhcbBoundsReconciled {
					info = annotations.NewMismatchedCustomBucketsHistogramsInfo(pos, annotations.HistogramSub)
				}

				return 0, res.Compact(0), true, info, err
			case parser.EQLC:
				// This operation expects that both histograms are compacted.
				return 0, hlhs, hlhs.Equals(hrhs), nil, nil
			case parser.NEQ:
				// This operation expects that both histograms are compacted.
				return 0, hlhs, !hlhs.Equals(hrhs), nil, nil
			case parser.MUL, parser.DIV, parser.POW, parser.MOD, parser.GTR, parser.LSS, parser.GTE, parser.LTE, parser.ATAN2, parser.TRIM_LOWER, parser.TRIM_UPPER:
				return 0, nil, false, nil, annotations.NewIncompatibleTypesInBinOpInfo("histogram", parser.ItemTypeStr[op], "histogram", pos)
			}
		}
	}
	panic(fmt.Errorf("operator %q not allowed for operations between Vectors", op))
}

type groupedAggregation struct {
	floatValue      float64
	floatMean       float64
	floatKahanC     float64 // Compensation float for Kahan summation.
	histogramValue  *histogram.FloatHistogram
	histogramMean   *histogram.FloatHistogram
	histogramKahanC *histogram.FloatHistogram // Compensation histogram for Kahan summation.
	groupCount      float64
	heap            vectorByValueHeap

	// All bools together for better packing within the struct.
	seen                     bool // Was this output groups seen in the input at this timestamp.
	hasFloat                 bool // Has at least 1 float64 sample aggregated.
	hasHistogram             bool // Has at least 1 histogram sample aggregated.
	incompatibleHistograms   bool // If true, group has seen mixed exponential and custom buckets.
	groupAggrComplete        bool // Used by LIMITK to short-cut series loop when we've reached K elem on every group.
	floatIncrementalMean     bool // True after reverting to incremental calculation for float-based mean value.
	histogramIncrementalMean bool // True after reverting to incremental calculation for histogram-based mean value.
	counterResetSeen         bool // Counter reset hint CounterReset seen. Currently only used for histogram samples.
	notCounterResetSeen      bool // Counter reset hint NotCounterReset seen. Currently only used for histogram samples.
	dropName                 bool // True if any sample in this group has DropName set.
}

// aggregation evaluates sum, avg, count, stdvar, stddev or quantile at one timestep on inputMatrix.
// These functions produce one output series for each group specified in the expression, with just the labels from `by(...)`.
// outputMatrix should be already populated with grouping labels; groups is one-to-one with outputMatrix.
// seriesToResult maps inputMatrix indexes to outputMatrix indexes.
func (ev *evaluator) aggregation(e *parser.AggregateExpr, q float64, inputMatrix, outputMatrix Matrix, seriesToResult []int, groups []groupedAggregation, enh *EvalNodeHelper) annotations.Annotations {
	op := e.Op
	var annos annotations.Annotations
	for i := range groups {
		groups[i].seen = false
	}

	for si := range inputMatrix {
		f, h, ok := ev.nextValues(enh.Ts, &inputMatrix[si])
		if !ok {
			continue
		}

		group := &groups[seriesToResult[si]]
		// Initialize this group if it's the first time we've seen it.
		if !group.seen {
			*group = groupedAggregation{
				seen:                   true,
				floatValue:             f,
				floatMean:              f,
				incompatibleHistograms: false,
				groupCount:             1,
				dropName:               inputMatrix[si].DropName,
			}
			switch op {
			case parser.AVG, parser.SUM:
				if h == nil {
					group.hasFloat = true
				} else {
					group.histogramValue = h.Copy()
					group.hasHistogram = true
					switch h.CounterResetHint {
					case histogram.CounterReset:
						group.counterResetSeen = true
					case histogram.NotCounterReset:
						group.notCounterResetSeen = true
					}
				}
			case parser.STDVAR, parser.STDDEV:
				switch {
				case h != nil:
					// Ignore histograms for STDVAR and STDDEV.
					group.seen = false
					if op == parser.STDVAR {
						annos.Add(annotations.NewHistogramIgnoredInAggregationInfo("stdvar", e.Expr.PositionRange()))
					} else {
						annos.Add(annotations.NewHistogramIgnoredInAggregationInfo("stddev", e.Expr.PositionRange()))
					}
				case math.IsNaN(f), math.IsInf(f, 0):
					group.floatValue = math.NaN()
				default:
					group.floatValue = 0
				}
			case parser.QUANTILE:
				if h != nil {
					group.seen = false
					annos.Add(annotations.NewHistogramIgnoredInAggregationInfo("quantile", e.Expr.PositionRange()))
				}
				group.heap = make(vectorByValueHeap, 1)
				group.heap[0] = Sample{F: f}
			case parser.GROUP:
				group.floatValue = 1
			case parser.MIN, parser.MAX:
				if h != nil {
					group.seen = false
					if op == parser.MIN {
						annos.Add(annotations.NewHistogramIgnoredInAggregationInfo("min", e.Expr.PositionRange()))
					} else {
						annos.Add(annotations.NewHistogramIgnoredInAggregationInfo("max", e.Expr.PositionRange()))
					}
				}
			}
			continue
		}

		if group.incompatibleHistograms {
			continue
		}

		if inputMatrix[si].DropName {
			group.dropName = true
		}

		var (
			nhcbBoundsReconciled bool
			err                  error
		)

		switch op {
		case parser.SUM:
			if h != nil {
				group.hasHistogram = true
				if group.histogramValue != nil {
					switch h.CounterResetHint {
					case histogram.CounterReset:
						group.counterResetSeen = true
					case histogram.NotCounterReset:
						group.notCounterResetSeen = true
					}
					if ev.strictCompatibility {
						group.histogramValue, _, nhcbBoundsReconciled, err = histogramAdd(group.histogramValue, h, true)
					} else {
						group.histogramKahanC, _, nhcbBoundsReconciled, err = group.histogramValue.KahanAdd(h, group.histogramKahanC)
					}
					if err != nil {
						handleAggregationError(err, e, inputMatrix[si].Metric.Get(model.MetricNameLabel), &annos)
						group.incompatibleHistograms = true
					}
					if nhcbBoundsReconciled {
						annos.Add(annotations.NewMismatchedCustomBucketsHistogramsInfo(e.Expr.PositionRange(), annotations.HistogramAgg))
					}
				}
				// Otherwise the aggregation contained floats
				// previously and will be invalid anyway. No
				// point in copying the histogram in that case.
			} else {
				group.hasFloat = true
				group.floatValue, group.floatKahanC = kahansum.Inc(f, group.floatValue, group.floatKahanC)
			}

		case parser.AVG:
			// We improve the accuracy with the help of Kahan summation.
			// For a while, we assumed that incremental mean calculation
			// combined with Kahan summation (see
			// https://stackoverflow.com/questions/61665473/is-it-beneficial-for-precision-to-calculate-the-incremental-mean-average
			// for inspiration) is generally the preferred solution.
			// However, it then turned out that direct mean
			// calculation (still in combination with Kahan
			// summation) is often more accurate. See discussion in
			// https://github.com/prometheus/prometheus/issues/16714
			// . The problem with the direct mean calculation is
			// that it can overflow float64 for inputs on which the
			// incremental mean calculation works just fine. Our
			// current approach is therefore to use direct mean
			// calculation as long as we do not overflow (or
			// underflow) the running sum. Once the latter would
			// happen, we switch to incremental mean calculation.
			// This seems to work reasonably well, but note that a
			// deeper understanding would be needed to find out if
			// maybe an earlier switch to incremental mean
			// calculation would be better in terms of accuracy.
			// Also, we could apply a number of additional means to
			// improve the accuracy, like processing the values in a
			// particular order. For now, we decided that the
			// current implementation is accurate enough for
			// practical purposes, in particular given that changing
			// the order of summation would be hard, given how the
			// PromQL engine implements aggregations.
			group.groupCount++
			if h != nil {
				group.hasHistogram = true
				if group.histogramValue != nil {
					switch h.CounterResetHint {
					case histogram.CounterReset:
						group.counterResetSeen = true
					case histogram.NotCounterReset:
						group.notCounterResetSeen = true
					}
					if ev.strictCompatibility {
						contribution := h.Copy()
						_, _, nhcbBoundsReconciled, err = histogramSub(contribution, group.histogramValue, true)
						if err == nil {
							contribution.Div(group.groupCount)
							group.histogramValue, _, _, err = group.histogramValue.Add(contribution)
						}
					} else {
						if !group.histogramIncrementalMean {
							v := group.histogramValue.Copy()
							var c *histogram.FloatHistogram
							if group.histogramKahanC != nil {
								c = group.histogramKahanC.Copy()
							}
							c, _, nhcbBoundsReconciled, err = v.KahanAdd(h, c)
							if err != nil {
								handleAggregationError(err, e, inputMatrix[si].Metric.Get(model.MetricNameLabel), &annos)
								group.incompatibleHistograms = true
								continue
							}
							if nhcbBoundsReconciled {
								annos.Add(annotations.NewMismatchedCustomBucketsHistogramsInfo(e.Expr.PositionRange(), annotations.HistogramAgg))
							}
							if !v.HasOverflow() {
								group.histogramValue, group.histogramKahanC = v, c
								break
							}
							group.histogramIncrementalMean = true
							group.histogramMean = group.histogramValue.Copy().Div(group.groupCount - 1)
							if group.histogramKahanC != nil {
								group.histogramKahanC.Div(group.groupCount - 1)
							}
						}
						q := (group.groupCount - 1) / group.groupCount
						if group.histogramKahanC != nil {
							group.histogramKahanC.Mul(q)
						}
						toAdd := h.Copy().Div(group.groupCount)
						group.histogramKahanC, _, nhcbBoundsReconciled, err = group.histogramMean.Mul(q).KahanAdd(toAdd, group.histogramKahanC)
					}
					if err != nil {
						handleAggregationError(err, e, inputMatrix[si].Metric.Get(model.MetricNameLabel), &annos)
						group.incompatibleHistograms = true
						continue
					}
					if nhcbBoundsReconciled {
						annos.Add(annotations.NewMismatchedCustomBucketsHistogramsInfo(e.Expr.PositionRange(), annotations.HistogramAgg))
					}
				}
				// Otherwise the aggregation contained floats
				// previously and will be invalid anyway. No
				// point in copying the histogram in that case.
			} else {
				group.hasFloat = true
				if !group.floatIncrementalMean {
					newV, newC := kahansum.Inc(f, group.floatValue, group.floatKahanC)
					if !math.IsInf(newV, 0) {
						// The sum doesn't overflow, so we propagate it to the
						// group struct and continue with the regular
						// calculation of the mean value.
						group.floatValue, group.floatKahanC = newV, newC
						break
					}
					// If we are here, we know that the sum _would_ overflow. So
					// instead of continue to sum up, we revert to incremental
					// calculation of the mean value from here on.
					group.floatIncrementalMean = true
					group.floatMean = group.floatValue / (group.groupCount - 1)
					group.floatKahanC /= group.groupCount - 1
				}
				if ev.strictCompatibility {
					if math.IsInf(group.floatMean, 0) && (math.IsInf(f, 0) && (group.floatMean > 0) == (f > 0) || !math.IsInf(f, 0) && !math.IsNaN(f)) {
						break
					}
					group.floatMean, group.floatKahanC = kahansum.Inc(
						f/group.groupCount-(group.floatMean+group.floatKahanC)/group.groupCount,
						group.floatMean,
						group.floatKahanC,
					)
				} else {
					q := (group.groupCount - 1) / group.groupCount
					group.floatMean, group.floatKahanC = kahansum.Inc(
						f/group.groupCount,
						q*group.floatMean,
						q*group.floatKahanC,
					)
				}

			}

		case parser.GROUP:
			// Do nothing. Required to avoid the panic in `default:` below.

		case parser.MAX:
			if h != nil {
				annos.Add(annotations.NewHistogramIgnoredInAggregationInfo("max", e.Expr.PositionRange()))
				continue
			}
			if group.floatValue < f || math.IsNaN(group.floatValue) {
				group.floatValue = f
			}

		case parser.MIN:
			if h != nil {
				annos.Add(annotations.NewHistogramIgnoredInAggregationInfo("min", e.Expr.PositionRange()))
				continue
			}
			if group.floatValue > f || math.IsNaN(group.floatValue) {
				group.floatValue = f
			}

		case parser.COUNT:
			group.groupCount++

		case parser.STDVAR, parser.STDDEV:
			if h == nil { // Ignore native histograms.
				group.groupCount++
				delta := f - group.floatMean
				group.floatMean += delta / group.groupCount
				group.floatValue += delta * (f - group.floatMean)
			} else {
				if op == parser.STDVAR {
					annos.Add(annotations.NewHistogramIgnoredInAggregationInfo("stdvar", e.Expr.PositionRange()))
				} else {
					annos.Add(annotations.NewHistogramIgnoredInAggregationInfo("stddev", e.Expr.PositionRange()))
				}
			}

		case parser.QUANTILE:
			if h != nil {
				annos.Add(annotations.NewHistogramIgnoredInAggregationInfo("quantile", e.Expr.PositionRange()))
				continue
			}
			group.heap = append(group.heap, Sample{F: f})

		default:
			panic(fmt.Errorf("expected aggregation operator but got %q", op))
		}
	}

	// Construct the output matrix from the aggregated groups.
	numSteps := int((ev.endTimestamp-ev.startTimestamp)/ev.interval) + 1

	for ri, aggr := range groups {
		if !aggr.seen {
			continue
		}
		switch op {
		case parser.AVG:
			if aggr.hasFloat && aggr.hasHistogram {
				// We cannot aggregate histogram sample with a float64 sample.
				annos.Add(annotations.NewMixedFloatsHistogramsAggWarning(e.Expr.PositionRange()))
				continue
			}
			switch {
			case aggr.incompatibleHistograms:
				continue
			case aggr.hasHistogram:
				if !ev.strictCompatibility {
					if aggr.histogramIncrementalMean {
						if aggr.histogramKahanC != nil {
							aggr.histogramValue, _, _, _ = aggr.histogramMean.Add(aggr.histogramKahanC)
							// Add can theoretically return ErrHistogramsIncompatibleSchema, but at
							// this stage errors should not occur if earlier KahanAdd calls succeeded.
						} else {
							aggr.histogramValue = aggr.histogramMean
						}
					} else {
						aggr.histogramValue.Div(aggr.groupCount)
						if aggr.histogramKahanC != nil {
							aggr.histogramValue, _, _, _ = aggr.histogramValue.Add(aggr.histogramKahanC.Div(aggr.groupCount))
							// Add can theoretically return ErrHistogramsIncompatibleSchema, but at
							// this stage errors should not occur if earlier KahanAdd calls succeeded.
						}
					}
				}
				aggr.histogramValue = aggr.histogramValue.Compact(0)
			case aggr.floatIncrementalMean:
				aggr.floatValue = aggr.floatMean + aggr.floatKahanC
			default:
				if ev.strictCompatibility {
					aggr.floatValue = (aggr.floatValue + aggr.floatKahanC) / aggr.groupCount
				} else {
					aggr.floatValue = aggr.floatValue/aggr.groupCount + aggr.floatKahanC/aggr.groupCount
				}
			}

		case parser.COUNT:
			aggr.floatValue = aggr.groupCount

		case parser.STDVAR:
			aggr.floatValue /= aggr.groupCount

		case parser.STDDEV:
			aggr.floatValue = math.Sqrt(aggr.floatValue / aggr.groupCount)

		case parser.QUANTILE:
			aggr.floatValue = quantile(q, aggr.heap)

		case parser.SUM:
			if aggr.hasFloat && aggr.hasHistogram {
				// We cannot aggregate histogram sample with a float64 sample.
				annos.Add(annotations.NewMixedFloatsHistogramsAggWarning(e.Expr.PositionRange()))
				continue
			}
			switch {
			case aggr.incompatibleHistograms:
				continue
			case aggr.hasHistogram:
				if !ev.strictCompatibility && aggr.histogramKahanC != nil {
					aggr.histogramValue, _, _, _ = aggr.histogramValue.Add(aggr.histogramKahanC)
				}
				aggr.histogramValue.Compact(0)
			default:
				if ev.strictCompatibility {
					aggr.floatValue = finishFloatSum(aggr.floatValue, aggr.floatKahanC)
				} else {
					aggr.floatValue += aggr.floatKahanC
				}
			}

		default:
			// For other aggregations, we already have the right value.
		}

		// This only is relevant for AVG and SUM with native histograms
		// involved, but since those booleans aren't touched in other
		// cases, we can just do it here in general.
		if aggr.counterResetSeen && aggr.notCounterResetSeen {
			annos.Add(annotations.NewHistogramCounterResetCollisionWarning(e.Expr.PositionRange(), annotations.HistogramAgg))
		}

		ss := &outputMatrix[ri]
		ev.addToSeries(ss, enh.Ts, aggr.floatValue, aggr.histogramValue, numSteps)
		ss.DropName = aggr.dropName
	}

	return annos
}

// finishFloatSum gives grouped SUM a stable ordinary NaN when the two
// addends carry different NaN signs or payloads.
func finishFloatSum(sum, correction float64) float64 {
	result := sum + correction
	if math.IsNaN(result) {
		return math.NaN()
	}
	return result
}

// aggregationK evaluates topk, bottomk, limitk, or limit_ratio at one timestep on inputMatrix.
// Output that has the same labels as the input, but just k of them per group.
// seriesToResult maps inputMatrix indexes to groups indexes.
// For an instant query, returns a Matrix in descending order for topk or ascending for bottomk, or without any order for limitk / limit_ratio.
// For a range query, aggregates output in the seriess map.
func (ev *evaluator) aggregationK(e *parser.AggregateExpr, fParam float64, inputMatrix Matrix, seriesToResult []int, groups []groupedAggregation, enh *EvalNodeHelper, seriess map[uint64]Series) (Matrix, annotations.Annotations) {
	op := e.Op
	var s Sample
	var annos annotations.Annotations
	// Used to short-cut the loop for LIMITK if we already collected k elements for every group
	groupsRemaining := len(groups)
	for i := range groups {
		groups[i].seen = false
	}
	// advanceRemainingSeries discards any values at the current timestamp `ts`
	// for the remaining input series. In range queries, if these values are not
	// consumed now, they will no longer be accessible in the next evaluation step.
	advanceRemainingSeries := func(ts int64, startIdx int) {
		for i := startIdx; i < len(inputMatrix); i++ {
			_, _, _ = ev.nextValues(ts, &inputMatrix[i])
		}
	}

seriesLoop:
	for si := range inputMatrix {
		f, h, ok := ev.nextValues(enh.Ts, &inputMatrix[si])
		if !ok {
			continue
		}
		s = Sample{Metric: inputMatrix[si].Metric, F: f, H: h, DropName: inputMatrix[si].DropName}

		var k int64
		var r float64
		switch op {
		case parser.TOPK, parser.BOTTOMK, parser.LIMITK:
			k = min(int64(fParam), int64(len(inputMatrix)))
			if k < 1 {
				if enh.Ts != ev.endTimestamp {
					advanceRemainingSeries(enh.Ts, si+1)
				}
				return nil, annos
			}
		case parser.LIMIT_RATIO:
			switch {
			case fParam == 0:
				if enh.Ts != ev.endTimestamp {
					advanceRemainingSeries(enh.Ts, si+1)
				}
				return nil, annos
			case fParam < -1.0:
				r = -1.0
			case fParam > 1.0:
				r = 1.0
			default:
				r = fParam
			}
		}

		group := &groups[seriesToResult[si]]
		// Initialize this group if it's the first time we've seen it.
		if !group.seen {
			// LIMIT_RATIO is a special case, as we may not add this very sample to the heap,
			// while we also don't know the final size of it.
			switch op {
			case parser.LIMIT_RATIO:
				*group = groupedAggregation{
					seen: true,
					heap: make(vectorByValueHeap, 0),
				}
				if ratiosampler.AddRatioSample(r, &s) {
					heap.Push(&group.heap, &s)
				}
			case parser.LIMITK:
				*group = groupedAggregation{
					seen: true,
					heap: make(vectorByValueHeap, 1, k),
				}
				group.heap[0] = s
			case parser.TOPK:
				*group = groupedAggregation{
					seen: true,
					heap: make(vectorByValueHeap, 0, k),
				}
				if s.H != nil {
					group.seen = false
					annos.Add(annotations.NewHistogramIgnoredInAggregationInfo("topk", e.PosRange))
				} else {
					heap.Push(&group.heap, &s)
				}
			case parser.BOTTOMK:
				*group = groupedAggregation{
					seen: true,
					heap: make(vectorByValueHeap, 0, k),
				}
				if s.H != nil {
					group.seen = false
					annos.Add(annotations.NewHistogramIgnoredInAggregationInfo("bottomk", e.PosRange))
				} else {
					heap.Push(&group.heap, &s)
				}
			}
			continue
		}

		switch op {
		case parser.TOPK:
			// We build a heap of up to k elements, with the smallest element at heap[0].
			switch {
			case s.H != nil:
				// Ignore histogram sample and add info annotation.
				annos.Add(annotations.NewHistogramIgnoredInAggregationInfo("topk", e.PosRange))
			case int64(len(group.heap)) < k:
				heap.Push(&group.heap, &s)
			case group.heap[0].F < s.F || (math.IsNaN(group.heap[0].F) && !math.IsNaN(s.F)):
				// This new element is bigger than the previous smallest element - overwrite that.
				group.heap[0] = s
				if k > 1 {
					heap.Fix(&group.heap, 0) // Maintain the heap invariant.
				}
			}

		case parser.BOTTOMK:
			// We build a heap of up to k elements, with the biggest element at heap[0].
			switch {
			case s.H != nil:
				// Ignore histogram sample and add info annotation.
				annos.Add(annotations.NewHistogramIgnoredInAggregationInfo("bottomk", e.PosRange))
			case int64(len(group.heap)) < k:
				heap.Push(mqeBottomKHeap{&group.heap}, &s)
			case group.heap[0].F > s.F || (math.IsNaN(group.heap[0].F) && !math.IsNaN(s.F)):
				// This new element is smaller than the previous biggest element - overwrite that.
				group.heap[0] = s
				if k > 1 {
					heap.Fix(mqeBottomKHeap{&group.heap}, 0) // Maintain the heap invariant.
				}
			}

		case parser.LIMITK:
			if int64(len(group.heap)) < k {
				heap.Push(&group.heap, &s)
			}
			// LIMITK optimization: early break if we've added K elem to _every_ group,
			// especially useful for large timeseries where the user is exploring labels via e.g.
			// limitk(10, my_metric)
			if !group.groupAggrComplete && int64(len(group.heap)) == k {
				group.groupAggrComplete = true
				groupsRemaining--
				if groupsRemaining == 0 {
					// Process other values in the series before breaking the loop in case of range query.
					if enh.Ts != ev.endTimestamp {
						advanceRemainingSeries(enh.Ts, si+1)
					}
					break seriesLoop
				}
			}

		case parser.LIMIT_RATIO:
			if ratiosampler.AddRatioSample(r, &s) {
				heap.Push(&group.heap, &s)
			}

		default:
			panic(fmt.Errorf("expected aggregation operator but got %q", op))
		}
	}

	// Construct the result from the aggregated groups.
	numSteps := int((ev.endTimestamp-ev.startTimestamp)/ev.interval) + 1
	var mat Matrix
	if ev.endTimestamp == ev.startTimestamp {
		mat = make(Matrix, 0, len(groups))
	}

	add := func(lbls labels.Labels, f float64, h *histogram.FloatHistogram, dropName bool) {
		// If this could be an instant query, add directly to the matrix so the result is in consistent order.
		if ev.endTimestamp == ev.startTimestamp {
			if h != nil {
				mat = append(mat, Series{Metric: lbls, Histograms: []HPoint{{T: enh.Ts, H: h}}, DropName: dropName})
			} else {
				mat = append(mat, Series{Metric: lbls, Floats: []FPoint{{T: enh.Ts, F: f}}, DropName: dropName})
			}
		} else {
			// Otherwise the results are added into seriess elements.
			hash := lbls.Hash()
			ss, ok := seriess[hash]
			if !ok {
				ss = Series{Metric: lbls, DropName: dropName}
			}
			ev.addToSeries(&ss, enh.Ts, f, h, numSteps)
			seriess[hash] = ss
		}
	}
	for _, aggr := range groups {
		if !aggr.seen {
			continue
		}
		switch op {
		case parser.TOPK, parser.BOTTOMK:
			ordered := make(Vector, len(aggr.heap))
			nanCount := 0
			for _, sample := range aggr.heap {
				if math.IsNaN(sample.F) {
					nanCount++
				}
			}
			idx := len(ordered) - nanCount - 1
			for len(aggr.heap) > 0 {
				var sample Sample
				if op == parser.TOPK {
					sample = heap.Pop(&aggr.heap).(Sample)
				} else {
					sample = heap.Pop(mqeBottomKHeap{&aggr.heap}).(Sample)
				}
				if math.IsNaN(sample.F) {
					ordered[len(ordered)-nanCount] = sample
					nanCount--
				} else {
					ordered[idx] = sample
					idx--
				}
			}
			for _, sample := range ordered {
				add(sample.Metric, sample.F, sample.H, sample.DropName)
			}

		case parser.LIMITK, parser.LIMIT_RATIO:
			for _, v := range aggr.heap {
				add(v.Metric, v.F, v.H, v.DropName)
			}
		}
	}

	return mat, annos
}

// aggregationCountValues evaluates count_values on vec.
// Outputs as many series per group as there are values in the input.
func (*evaluator) aggregationCountValues(e *parser.AggregateExpr, grouping []string, valueLabel string, vec Vector, enh *EvalNodeHelper) (Vector, annotations.Annotations) {
	type groupCount struct {
		labels labels.Labels
		count  int
	}
	result := map[uint64]*groupCount{}

	var buf []byte
	for _, s := range vec {
		enh.resetBuilder(s.Metric)
		if s.H == nil {
			enh.lb.Set(valueLabel, strconv.FormatFloat(s.F, 'f', -1, 64))
		} else {
			enh.lb.Set(valueLabel, s.H.String())
		}
		metric := enh.lb.Labels()

		// Considering the count_values()
		// operator is less frequently used than other aggregations, we're fine having to
		// re-compute the grouping key on each step for this case.
		var groupingKey uint64
		groupingKey, buf = generateGroupingKey(metric, grouping, e.Without, buf)

		group, ok := result[groupingKey]
		// Add a new group if it doesn't exist.
		if !ok {
			result[groupingKey] = &groupCount{
				labels: generateGroupingLabels(enh, metric, e.Without, grouping),
				count:  1,
			}
			continue
		}

		group.count++
	}

	// Construct the result Vector from the aggregated groups.
	for _, aggr := range result {
		enh.Out = append(enh.Out, Sample{
			Metric: aggr.labels,
			F:      float64(aggr.count),
		})
	}
	return enh.Out, nil
}

func (ev *evaluator) cleanupMetricLabels(v parser.Value) parser.Value {
	if v.Type() == parser.ValueTypeMatrix {
		mat := v.(Matrix)
		for i := range mat {
			if mat[i].DropName {
				mat[i].Metric = mat[i].Metric.DropReserved(schema.IsMetadataLabel)
			}
		}
		return ev.mergeSeriesWithSameLabelset(mat)
	} else if v.Type() == parser.ValueTypeVector {
		vec := v.(Vector)
		for i := range vec {
			if vec[i].DropName {
				vec[i].Metric = vec[i].Metric.DropReserved(schema.IsMetadataLabel)
			}
		}
		if vec.ContainsSameLabelset() {
			ev.errorf("vector cannot contain metrics with the same labelset")
		}
		return vec
	}
	return v
}

// mergeSeriesWithSameLabelset merges series in a matrix that have the same labelset
// after __name__ label removal. This happens when delayed name removal is enabled and
// operations like OR combine series that originally had different names but end up
// with the same labelset after dropping the name. If series with the same labelset
// have overlapping timestamps, an error is returned.
func (ev *evaluator) mergeSeriesWithSameLabelset(mat Matrix) Matrix {
	if len(mat) <= 1 {
		return mat
	}

	// Fast path: check if there are any duplicate labelsets without allocating.
	// This is the common case and we want to avoid allocations.
	if !mat.ContainsSameLabelset() {
		return mat
	}

	// Slow path: there are duplicates, so we need to merge series with non-overlapping timestamps.
	// Group series by their labelset hash.
	seriesByHash := make(map[uint64][]int)
	for i := range mat {
		hash := mat[i].Metric.Hash()
		seriesByHash[hash] = append(seriesByHash[hash], i)
	}

	// Merge series with the same labelset.
	merged := make(Matrix, 0, len(seriesByHash))
	for _, indices := range seriesByHash {
		if len(indices) == 1 {
			// No collision, add as-is.
			merged = append(merged, mat[indices[0]])
			continue
		}

		// Multiple series with the same labelset - merge all samples.
		base := mat[indices[0]]
		for _, idx := range indices[1:] {
			base.Floats = append(base.Floats, mat[idx].Floats...)
			base.Histograms = append(base.Histograms, mat[idx].Histograms...)
		}

		// Sort merged samples by timestamp.
		sort.Slice(base.Floats, func(i, j int) bool {
			return base.Floats[i].T < base.Floats[j].T
		})
		sort.Slice(base.Histograms, func(i, j int) bool {
			return base.Histograms[i].T < base.Histograms[j].T
		})

		// Check for duplicate timestamps in sorted samples.
		for i := 1; i < len(base.Floats); i++ {
			if base.Floats[i].T == base.Floats[i-1].T {
				ev.errorf("vector cannot contain metrics with the same labelset")
			}
		}
		for i := 1; i < len(base.Histograms); i++ {
			if base.Histograms[i].T == base.Histograms[i-1].T {
				ev.errorf("vector cannot contain metrics with the same labelset")
			}
		}

		merged = append(merged, base)
	}

	return merged
}

func (ev *evaluator) addToSeries(ss *Series, ts int64, f float64, h *histogram.FloatHistogram, numSteps int) {
	if h == nil {
		if ss.Floats == nil {
			ss.Floats = ev.getFPointSlice(numSteps)
		}
		ss.Floats = append(ss.Floats, FPoint{T: ts, F: f})
		return
	}
	if ss.Histograms == nil {
		ss.Histograms = getHPointSlice(numSteps)
	}
	ss.Histograms = append(ss.Histograms, HPoint{T: ts, H: h})
}

func (*evaluator) nextValues(ts int64, series *Series) (f float64, h *histogram.FloatHistogram, b bool) {
	switch {
	case len(series.Floats) > 0 && series.Floats[0].T == ts:
		f = series.Floats[0].F
		series.Floats = series.Floats[1:] // Move input vectors forward
	case len(series.Histograms) > 0 && series.Histograms[0].T == ts:
		h = series.Histograms[0].H
		series.Histograms = series.Histograms[1:]
	default:
		return f, h, false
	}
	return f, h, true
}

// handleAggregationError adds the appropriate annotation based on the aggregation error.
func handleAggregationError(err error, e *parser.AggregateExpr, metricName string, annos *annotations.Annotations) {
	pos := e.Expr.PositionRange()
	if errors.Is(err, histogram.ErrHistogramsIncompatibleSchema) {
		annos.Add(annotations.NewMixedExponentialCustomHistogramsWarning(metricName, pos))
	} else if errors.Is(err, histogram.ErrHistogramsIncompatibleBounds) {
		annos.Add(annotations.NewIncompatibleCustomBucketsHistogramsWarning(metricName, pos))
	}
}

// handleVectorBinopError returns the appropriate annotation based on the vector binary operation error.
func handleVectorBinopError(err error, e *parser.BinaryExpr) annotations.Annotations {
	if err == nil {
		return nil
	}
	if errors.Is(err, annotations.PromQLInfo) || errors.Is(err, annotations.PromQLWarning) {
		return annotations.New().Add(err)
	}
	// TODO(NeerajGartia21): Test the exact annotation output once the testing framework can do so.
	if errors.Is(err, histogram.ErrHistogramsIncompatibleSchema) || errors.Is(err, histogram.ErrHistogramsIncompatibleBounds) {
		op := parser.ItemTypeStr[e.Op]
		pos := e.PositionRange()
		return annotations.New().Add(annotations.NewIncompatibleBucketLayoutInBinOpWarning(op, pos))
	}
	return nil
}

// generateGroupingKey builds and returns the grouping key for the given metric and
// grouping labels.
func generateGroupingKey(metric labels.Labels, grouping []string, without bool, buf []byte) (uint64, []byte) {
	if without {
		return metric.HashWithoutLabels(buf, grouping...)
	}

	if len(grouping) == 0 {
		// No need to generate any hash if there are no grouping labels.
		return 0, buf
	}

	return metric.HashForLabels(buf, grouping...)
}

func generateGroupingLabels(enh *EvalNodeHelper, metric labels.Labels, without bool, grouping []string) labels.Labels {
	if b := groupingLabelBuilder(enh, metric, without, grouping); b != nil {
		if enh.strictCompatibility && labels.ImplementationName == "stringlabels" {
			// Grouping can discard most of the input labels. Reuse scratch for
			// projection and retain only the bytes in the resulting label set.
			var group labels.Labels
			enh.lblResultBuf = b.Overwrite(&group, enh.lblResultBuf)
			if labels.Equal(group, metric) {
				return metric
			}
			return group.Copy()
		}
		return b.Labels()
	}
	return labels.EmptyLabels()
}

func groupingLabelBuilder(enh *EvalNodeHelper, metric labels.Labels, without bool, grouping []string) *labels.Builder {
	enh.resetBuilder(metric)
	switch {
	case without:
		enh.lb.Del(grouping...)
		enh.lb.Del(labels.MetricName)
		return enh.lb
	case len(grouping) > 0:
		enh.lb.Keep(grouping...)
		return enh.lb
	default:
		return nil
	}
}

// btos returns 1 if b is true, 0 otherwise.
func btos(b bool) float64 {
	if b {
		return 1
	}
	return 0
}

// changesMetricSchema returns true whether the op operation changes the semantic meaning or
// schema of the metric.
func changesMetricSchema(op parser.ItemType) bool {
	switch op {
	case parser.ADD, parser.SUB, parser.DIV, parser.MUL, parser.POW, parser.MOD, parser.ATAN2:
		return true
	default:
		return false
	}
}

// NewOriginContext returns a new context with data about the origin attached.
func NewOriginContext(ctx context.Context, data map[string]any) context.Context {
	return context.WithValue(ctx, QueryOrigin{}, data)
}

func formatDate(t time.Time) string {
	return t.UTC().Format("2006-01-02T15:04:05.000Z07:00")
}

// unwrapParenExpr does the AST equivalent of removing parentheses around a expression.
func unwrapParenExpr(e *parser.Expr) {
	for {
		p, ok := (*e).(*parser.ParenExpr)
		if !ok {
			break
		}
		*e = p.Expr
	}
}

// foldQueryContextFunctions rewrites calls to start(), end(), range(), and step() into
// NumberLiteral nodes, since their values are constant for a given query execution.
// This allows parent expressions to be correctly recognized as step-invariant by preprocessExprHelper.
func foldQueryContextFunctions(expr parser.Expr, start, end time.Time, step time.Duration) parser.Expr {
	if call, ok := expr.(*parser.Call); ok {
		switch call.Func.Name {
		case "start":
			return &parser.NumberLiteral{Val: float64(timestamp.FromTime(start)) / 1000, PosRange: call.PosRange}
		case "end":
			return &parser.NumberLiteral{Val: float64(timestamp.FromTime(end)) / 1000, PosRange: call.PosRange}
		case "range":
			return &parser.NumberLiteral{Val: end.Sub(start).Seconds(), PosRange: call.PosRange}
		case "step":
			var val float64
			if !start.Equal(end) {
				val = step.Seconds()
			}
			return &parser.NumberLiteral{Val: val, PosRange: call.PosRange}
		}
	}
	switch n := expr.(type) {
	case *parser.BinaryExpr:
		n.LHS = foldQueryContextFunctions(n.LHS, start, end, step)
		n.RHS = foldQueryContextFunctions(n.RHS, start, end, step)
	case *parser.Call:
		for i := range n.Args {
			n.Args[i] = foldQueryContextFunctions(n.Args[i], start, end, step)
		}
	case *parser.AggregateExpr:
		n.Expr = foldQueryContextFunctions(n.Expr, start, end, step)
		if n.Param != nil {
			n.Param = foldQueryContextFunctions(n.Param, start, end, step)
		}
	case *parser.UnaryExpr:
		n.Expr = foldQueryContextFunctions(n.Expr, start, end, step)
	case *parser.ParenExpr:
		n.Expr = foldQueryContextFunctions(n.Expr, start, end, step)
	case *parser.SubqueryExpr:
		n.Expr = foldQueryContextFunctions(n.Expr, start, end, step)
	case *parser.MatrixSelector, *parser.VectorSelector, *parser.NumberLiteral, *parser.StringLiteral:
		// Leaf nodes or nodes without foldable sub-expressions.
	default:
		panic(fmt.Sprintf("foldQueryContextFunctions: unhandled node type %T", expr))
	}
	return expr
}

// PreprocessExpr wraps all possible step invariant parts of the given expression with
// StepInvariantExpr. It also resolves the preprocessors, evaluates duration expressions
// into their numeric values and removes superfluous parenthesis on parameters to functions and aggregations.
func PreprocessExpr(expr parser.Expr, start, end time.Time, step time.Duration) (parser.Expr, error) {
	detectHistogramStatsDecoding(expr)

	expr = foldQueryContextFunctions(expr, start, end, step)

	if err := parser.Walk(&durationVisitor{step: step, queryRange: end.Sub(start)}, expr, nil); err != nil {
		return nil, err
	}

	_, shouldWrap := preprocessExprHelper(expr, start, end)
	if shouldWrap {
		return newStepInvariantExpr(expr), nil
	}
	return expr, nil
}

// preprocessExprHelper wraps child nodes of expr with a StepInvariantExpr,
// at the highest level within the tree that is step-invariant.
// Also resolves start() and end() on selector and subquery nodes.
// Also remove superfluous parenthesis on parameters to functions and aggregations.
// Return isStepInvariant is true when the whole subexpression is step invariant.
// Return shoudlWrap is false for cases like MatrixSelector and StringLiteral that never need to be wrapped.
func preprocessExprHelper(expr parser.Expr, start, end time.Time) (isStepInvariant, shouldWrap bool) {
	switch n := expr.(type) {
	case *parser.VectorSelector:
		switch n.StartOrEnd {
		case parser.START:
			n.Timestamp = makeInt64Pointer(timestamp.FromTime(start))
		case parser.END:
			n.Timestamp = makeInt64Pointer(timestamp.FromTime(end))
		}
		return n.Timestamp != nil, n.Timestamp != nil

	case *parser.AggregateExpr:
		unwrapParenExpr(&n.Expr)
		unwrapParenExpr(&n.Param)
		return preprocessExprHelper(n.Expr, start, end)

	case *parser.BinaryExpr:
		isInvariantLHS, shouldWrapLHS := preprocessExprHelper(n.LHS, start, end)
		isInvariantRHS, shouldWrapRHS := preprocessExprHelper(n.RHS, start, end)
		if isInvariantLHS && isInvariantRHS {
			return true, true
		}

		if shouldWrapLHS {
			n.LHS = newStepInvariantExpr(n.LHS)
		}
		if shouldWrapRHS {
			n.RHS = newStepInvariantExpr(n.RHS)
		}

		return false, false

	case *parser.Call:
		_, ok := AtModifierUnsafeFunctions[n.Func.Name]
		isStepInvariant := !ok
		// A special case to allow timestamp() to be wrapped in a step invariant.
		// timestamp() is considered AtModifierUnsafe, but it can be safe depending on its arguments.
		// ie timestamp(metric @ 1) is step invariant, but timestamp(abs(metric @ 1)) is not.
		isTimestampWithAllArgsStepInvariantSafe := n.Func.Name == "timestamp"
		shouldWrap := make([]bool, len(n.Args))
		for i := range n.Args {
			unwrapParenExpr(&n.Args[i])
			var argIsStepInvariant bool
			argIsStepInvariant, shouldWrap[i] = preprocessExprHelper(n.Args[i], start, end)
			isStepInvariant = isStepInvariant && argIsStepInvariant

			_, argIsVectorSelector := n.Args[i].(*parser.VectorSelector)
			if !argIsStepInvariant || !argIsVectorSelector {
				isTimestampWithAllArgsStepInvariantSafe = false
			}
		}

		if isStepInvariant || isTimestampWithAllArgsStepInvariantSafe {
			// The function and all arguments are step invariant.
			return true, true
		}

		for i, isi := range shouldWrap {
			if isi {
				n.Args[i] = newStepInvariantExpr(n.Args[i])
			}
		}
		return false, false

	case *parser.MatrixSelector:
		// We don't need to wrap a MatrixSelector because functions over range vectors evaluate those directly.
		isStepInvariant, _ := preprocessExprHelper(n.VectorSelector, start, end)
		return isStepInvariant, false

	case *parser.SubqueryExpr:
		// Since we adjust offset for the @ modifier evaluation,
		// it gets tricky to adjust it for every subquery step.
		// Hence we wrap the inside of subquery irrespective of
		// @ on subquery (given it is also step invariant) so that
		// it is evaluated only once w.r.t. the start time of subquery.
		isInvariant, _ := preprocessExprHelper(n.Expr, start, end)
		if isInvariant {
			n.Expr = newStepInvariantExpr(n.Expr)
		}
		switch n.StartOrEnd {
		case parser.START:
			n.Timestamp = makeInt64Pointer(timestamp.FromTime(start))
		case parser.END:
			n.Timestamp = makeInt64Pointer(timestamp.FromTime(end))
		}
		return n.Timestamp != nil, n.Timestamp != nil

	case *parser.ParenExpr:
		return preprocessExprHelper(n.Expr, start, end)

	case *parser.UnaryExpr:
		return preprocessExprHelper(n.Expr, start, end)

	case *parser.StringLiteral, *parser.NumberLiteral:
		return true, false
	}

	panic(fmt.Sprintf("found unexpected node %#v", expr))
}

func newStepInvariantExpr(expr parser.Expr) parser.Expr {
	return &parser.StepInvariantExpr{Expr: expr}
}

// setOffsetForAtModifier modifies the offset of vector and matrix selector
// and subquery in the tree to accommodate the timestamp of @ modifier.
// The offset is adjusted w.r.t. the given evaluation time.
func setOffsetForAtModifier(evalTime int64, expr parser.Expr) {
	getOffset := func(ts *int64, originalOffset time.Duration, path []parser.Node) time.Duration {
		if ts == nil {
			return originalOffset
		}

		subqOffset, _, subqTs := subqueryTimes(path)
		if subqTs != nil {
			subqOffset += time.Duration(evalTime-*subqTs) * time.Millisecond
		}

		offsetForTs := time.Duration(evalTime-*ts) * time.Millisecond
		offsetDiff := offsetForTs - subqOffset
		return originalOffset + offsetDiff
	}

	parser.Inspect(expr, func(node parser.Node, path []parser.Node) error {
		switch n := node.(type) {
		case *parser.VectorSelector:
			n.Offset = getOffset(n.Timestamp, n.OriginalOffset, path)

		case *parser.MatrixSelector:
			vs := n.VectorSelector.(*parser.VectorSelector)
			vs.Offset = getOffset(vs.Timestamp, vs.OriginalOffset, path)

		case *parser.SubqueryExpr:
			n.Offset = getOffset(n.Timestamp, n.OriginalOffset, path)
		}
		return nil
	})
}

// detectHistogramStatsDecoding modifies the expression by setting the
// SkipHistogramBuckets field in those vector selectors for which it is safe to
// return only histogram statistics (sum and count), excluding histogram spans
// and buckets. The function can be treated as an optimization and is not
// required for correctness.
func detectHistogramStatsDecoding(expr parser.Expr) {
	parser.Inspect(expr, func(node parser.Node, path []parser.Node) error {
		n, ok := (node).(*parser.VectorSelector)
		if !ok {
			return nil
		}

	pathLoop:
		for i := len(path) - 1; i >= 0; i-- { // Walk backwards up the path.
			switch p := path[i].(type) {
			case *parser.SubqueryExpr:
				// If we ever see a subquery in the path, we
				// will not skip the buckets. We need the
				// buckets for correct counter reset detection.
				n.SkipHistogramBuckets = false
				break pathLoop

			case *parser.Call:
				switch p.Func.Name {
				case "histogram_count", "histogram_sum", "histogram_avg":
					// We allow skipping buckets preliminarily. But
					// we will continue through the path to see if
					// we find a subquery (or a histogram function)
					// further up (the latter wouldn't make sense,
					// but no harm in detecting it).
					n.SkipHistogramBuckets = true
				case "histogram_quantile", "histogram_quantiles", "histogram_fraction":
					// If we ever see a function that needs the
					// whole histogram, we will not skip the
					// buckets.
					n.SkipHistogramBuckets = false
					break pathLoop
				}

			case *parser.BinaryExpr:
				if p.Op == parser.TRIM_UPPER || p.Op == parser.TRIM_LOWER {
					// Trimming depends on buckets, we will not skip them.
					n.SkipHistogramBuckets = false
					break pathLoop
				}
			}
		}
		return nil
	})
}

func makeInt64Pointer(val int64) *int64 {
	valp := new(int64)
	*valp = val
	return valp
}

// RatioSampler allows unit-testing (previously: Randomizer).
type RatioSampler interface {
	// SampleOffset returns this sample "offset" between [0.0, 1.0].
	SampleOffset(metric *labels.Labels) float64
	// AddRatioSample reports whether the sampling offset for the given sample falls within the specified ratio limit.
	AddRatioSample(ratioLimit float64, sample *Sample) bool
	// AddRatioSampleWithOffset reports whether the given sampling offset falls within the specified ratio limit.
	AddRatioSampleWithOffset(ratioLimit, sampleOffset float64) bool
}

// HashRatioSampler uses Hash(labels.String()) / maxUint64 as a "deterministic"
// value in [0.0, 1.0].
// It is a utility used for limit_ratio aggregations.
type HashRatioSampler struct{}

var ratiosampler RatioSampler = NewHashRatioSampler()

func NewHashRatioSampler() *HashRatioSampler {
	return &HashRatioSampler{}
}

// SampleOffset returns a deterministic sampling offset in the range [0, 1)
// derived from the hash of the provided metric labels.
//
// The offset is computed by normalizing the 64-bit hash value of the label set
// to a float64 fraction of math.MaxUint64. This ensures that metrics with the
// same label set always produce the same offset, while different label sets
// produce uniformly distributed offsets suitable for sampling decisions.
func (*HashRatioSampler) SampleOffset(metric *labels.Labels) float64 {
	const (
		float64MaxUint64 = float64(math.MaxUint64)
	)
	return float64(metric.Hash()) / float64MaxUint64
}

// AddRatioSample returns a bool indicating if the sampling offset for the given sample is
// within the given ratio limit.
//
// See SampleOffset() for further details on the sample offset.
// See AddRatioSampleWithOffset() for further details on the ratioLimit and sampling offset comparison.
func (s *HashRatioSampler) AddRatioSample(ratioLimit float64, sample *Sample) bool {
	sampleOffset := s.SampleOffset(&sample.Metric)
	return s.AddRatioSampleWithOffset(ratioLimit, sampleOffset)
}

// AddRatioSampleWithOffset reports whether the given sampling offset falls within
// the specified ratio limit.
//
// The ratioLimit must be in the range [-1, 1]. The sampleOffset should be derived
// using SampleOffset().
//
// When ratioLimit >= 0, the function returns true if sampleOffset < ratioLimit.
// When ratioLimit < 0, the function returns true if sampleOffset >= 1 + ratioLimit.
//
// Note that this method could be moved into AddRatioSample and removed from the Prometheus codebase,
// but it is useful for downstream projects using this code as a library.
func (*HashRatioSampler) AddRatioSampleWithOffset(ratioLimit, sampleOffset float64) bool {
	// If ratioLimit >= 0: add sample if sampleOffset is lesser than ratioLimit
	//
	// 0.0        ratioLimit                1.0
	//  [---------|--------------------------]
	//  [#########...........................]
	//
	// e.g.:
	//   sampleOffset==0.3 && ratioLimit==0.4
	//     0.3 < 0.4 ? --> add sample
	//
	// Else if ratioLimit < 0: add sample if rand() return the "complement" of ratioLimit>=0 case
	// (loosely similar behavior to negative array index in other programming languages)
	//
	// 0.0       1+ratioLimit               1.0
	//  [---------|--------------------------]
	//  [.........###########################]
	//
	// e.g.:
	//   sampleOffset==0.3 && ratioLimit==-0.6
	//     0.3 >= 0.4 ? --> don't add sample
	return (ratioLimit >= 0 && sampleOffset < ratioLimit) ||
		(ratioLimit < 0 && sampleOffset >= (1.0+ratioLimit))
}

type histogramStatsSeries struct {
	storage.Series
}

func newHistogramStatsSeries(series storage.Series) *histogramStatsSeries {
	return &histogramStatsSeries{Series: series}
}

func (s histogramStatsSeries) Iterator(it chunkenc.Iterator) chunkenc.Iterator {
	// Try to reuse the iterator if we can.
	if statsIterator, ok := it.(*HistogramStatsIterator); ok {
		statsIterator.Reset(s.Series.Iterator(statsIterator.Iterator))
		return statsIterator
	}

	return NewHistogramStatsIterator(s.Series.Iterator(it))
}

// gatherVector gathers a Vector for ts from the series in input.
// output is used as a buffer.
// If bufHelpers and seriesHelpers are provided, seriesHelpers[i] is appended to bufHelpers for every input index i.
// The gathered Vector and bufHelper are returned.
func (ev *evaluator) gatherVector(ts int64, input Matrix, output Vector, bufHelpers, seriesHelpers []EvalSeriesHelper) (Vector, []EvalSeriesHelper) {
	output = output[:0]
	for i, series := range input {
		switch {
		case len(series.Floats) > 0 && series.Floats[0].T == ts:
			s := series.Floats[0]
			output = append(output, Sample{Metric: series.Metric, F: s.F, T: ts, DropName: series.DropName})
			// Move input vectors forward so we don't have to re-scan the same
			// past points at the next step.
			input[i].Floats = series.Floats[1:]
		case len(series.Histograms) > 0 && series.Histograms[0].T == ts:
			s := series.Histograms[0]
			output = append(output, Sample{Metric: series.Metric, H: s.H, T: ts, DropName: series.DropName})
			input[i].Histograms = series.Histograms[1:]
		default:
			continue
		}
		if len(seriesHelpers) > 0 {
			bufHelpers = append(bufHelpers, seriesHelpers[i])
		}

		// Don't add histogram size here because we only
		// copy the pointer above, not the whole
		// histogram.
		ev.currentSamples++
		if ev.currentSamples > ev.maxSamples {
			ev.error(ErrTooManySamples(env))
		}
	}
	ev.samplesStats.UpdatePeak(ev.currentSamples)

	return output, bufHelpers
}

// extendFloats extends the floats to the given mint and maxt.
// This function is used with matrix selectors that are smoothed or anchored.
func extendFloats(floats []FPoint, mint, maxt int64, smoothed bool) []FPoint {
	lastSampleIndex := len(floats) - 1

	firstSampleIndex := max(0, sort.Search(lastSampleIndex, func(i int) bool { return floats[i].T > mint })-1)
	if smoothed {
		lastSampleIndex = sort.Search(lastSampleIndex, func(i int) bool { return floats[i].T >= maxt })
	}

	if floats[lastSampleIndex].T <= mint {
		return []FPoint{}
	}

	// TODO: detect if the sample is a counter, based on __type__ or metadata.
	left := pickOrInterpolateLeft(floats, firstSampleIndex, mint, smoothed, false)
	right := pickOrInterpolateRight(floats, lastSampleIndex, maxt, smoothed, false)

	// Filter out samples at boundaries or outside the range.
	if floats[firstSampleIndex].T <= mint {
		firstSampleIndex++
	}
	if floats[lastSampleIndex].T >= maxt {
		lastSampleIndex--
	}

	count := max(lastSampleIndex-firstSampleIndex+1, 0)
	out := make([]FPoint, 0, count+2)

	out = append(out, FPoint{T: mint, F: left})
	out = append(out, floats[firstSampleIndex:lastSampleIndex+1]...)
	out = append(out, FPoint{T: maxt, F: right})

	return out
}

// mqeBottomKHeap follows MQE 3.0.1's bottomKLess, including NaN handling.
type mqeBottomKHeap struct{ *vectorByValueHeap }

func (h mqeBottomKHeap) Less(i, j int) bool {
	a, b := (*h.vectorByValueHeap)[i].F, (*h.vectorByValueHeap)[j].F
	if math.IsNaN(a) {
		return false
	}
	if math.IsNaN(b) {
		return true
	}
	return a > b
}

func (ev *evaluator) mqeDuplicateError(op parser.ItemType, matching *parser.VectorMatching, returnBool bool, ts int64, side string, first, second Sample) {
	group := labels.NewBuilder(first.Metric)
	if matching.On {
		group.Keep(matching.MatchingLabels...)
		group.Del(labels.MetricName)
	} else {
		group.Del(matching.MatchingLabels...)
		if !op.IsComparisonOperator() || returnBool {
			group.Del(labels.MetricName)
		}
	}
	ev.errorf("found duplicate series for the match group %s on the %s side of the operation at timestamp %s: %s and %s",
		group.Labels().String(), side, time.UnixMilli(ts).UTC().Format(time.RFC3339Nano), first.Metric.String(), second.Metric.String())
}

// A one-to-one MQE join with no output series never evaluates either
// operand's samples. In particular, rate and increase emit no sample infos.
func (ev *evaluator) mqeEmptyBinary(ctx context.Context, expr *parser.BinaryExpr) (bool, annotations.Annotations) {
	matching := expr.VectorMatching
	if ev.enableDelayedNameRemoval || matching.FillValues.LHS != nil || matching.FillValues.RHS != nil {
		return false, nil
	}
	if ev.mqeMetadata == nil {
		ev.mqeMetadata = &mqeMetadataState{series: make(map[parser.Expr][]labels.Labels)}
		defer func() { ev.mqeMetadata = nil }()
	}
	left, known, warnings, err := ev.mqePreflightMetadata(ctx, expr.LHS)
	if err != nil {
		ev.error(errWithWarnings{err, warnings})
	}
	if !known || len(left) == 0 {
		return known, warnings
	}
	right, known, ws, err := ev.mqePreflightMetadata(ctx, expr.RHS)
	warnings.Merge(ws)
	if err != nil {
		ev.error(errWithWarnings{err, warnings})
	}
	if !known || len(right) == 0 {
		return known, warnings
	}
	key := vectorMatchKey(matching, nil, true)
	if key(left[0]) == key(right[0]) {
		return false, warnings
	}
	if len(left) > len(right) {
		left, right = right, left
	}
	keys := make(map[string]struct{}, len(left))
	for _, ls := range left {
		keys[key(ls)] = struct{}{}
	}
	for _, ls := range right {
		if _, match := keys[key(ls)]; match {
			return false, warnings
		}
	}
	return true, warnings
}

// MQE resolves join headers before reading either operand's samples.
// Operations whose headers require sample values retain the evaluator fallback.
func (ev *evaluator) mqePreflightMetadata(ctx context.Context, expr parser.Expr) ([]labels.Labels, bool, annotations.Annotations, error) {
	if metadata, ok := ev.mqeMetadata.series[expr]; ok {
		return metadata, true, nil, nil
	}
	var children []parser.Expr
	switch e := expr.(type) {
	case *parser.VectorSelector, *parser.MatrixSelector:
		warnings, err := checkAndExpandSeriesSet(ctx, expr)
		if err != nil {
			return nil, false, warnings, fmt.Errorf("expanding series: %w", err)
		}
		metadata, known := ev.mqeExprMetadata(expr)
		if known {
			ev.mqeMetadata.series[expr] = metadata
		}
		return metadata, known, warnings, nil
	case *parser.ParenExpr:
		children = []parser.Expr{e.Expr}
	case *parser.StepInvariantExpr:
		children = []parser.Expr{e.Expr}
	case *parser.UnaryExpr:
		children = []parser.Expr{e.Expr}
	case *parser.AggregateExpr:
		switch e.Op {
		case parser.COUNT_VALUES, parser.TOPK, parser.BOTTOMK, parser.LIMITK, parser.LIMIT_RATIO:
			return nil, false, nil, nil
		}
		if e.Param != nil && !mqeConstantScalar(e.Param) {
			return nil, false, nil, nil
		}
		children = []parser.Expr{e.Expr}
	case *parser.BinaryExpr:
		if matching := e.VectorMatching; matching != nil && !e.Op.IsSetOperator() {
			// A nested join needs full output labels. Unproven matching groups
			// could create a large Cartesian product before sample validation.
			if matching.FillValues.LHS != nil || matching.FillValues.RHS != nil || !mqeUniqueMatchInputs(e) {
				return nil, false, nil, nil
			}
		}
		for _, child := range []parser.Expr{e.LHS, e.RHS} {
			if child.Type() == parser.ValueTypeScalar {
				if !mqeConstantScalar(child) {
					return nil, false, nil, nil
				}
			} else {
				children = append(children, child)
			}
		}
	case *parser.Call:
		// These MQE definitions only transform input labels in SeriesMetadata.
		switch e.Func.Name {
		case "rate", "increase", "delta", "irate", "idelta", "changes", "resets", "deriv", "predict_linear",
			"avg_over_time", "sum_over_time", "min_over_time", "max_over_time", "count_over_time", "present_over_time",
			"first_over_time", "last_over_time", "stddev_over_time", "stdvar_over_time", "quantile_over_time", "mad_over_time",
			"abs", "acos", "acosh", "asin", "asinh", "atan", "atanh", "ceil", "cos", "cosh", "exp", "floor",
			"ln", "log10", "log2", "sin", "sinh", "sqrt", "tan", "tanh", "deg", "rad", "sgn", "timestamp":
		default:
			return nil, false, nil, nil
		}
		for _, arg := range e.Args {
			if arg.Type() == parser.ValueTypeScalar {
				if !mqeConstantScalar(arg) {
					return nil, false, nil, nil
				}
			} else {
				children = append(children, arg)
			}
		}
	default:
		return nil, false, nil, nil
	}
	var warnings annotations.Annotations
	for i, child := range children {
		metadata, known, ws, err := ev.mqePreflightMetadata(ctx, child)
		warnings.Merge(ws)
		if err != nil || !known {
			return nil, false, warnings, err
		}
		if e, ok := expr.(*parser.BinaryExpr); ok && i == 0 && len(metadata) == 0 && e.VectorMatching != nil &&
			(e.Op == parser.LAND || e.Op == parser.LUNLESS || e.VectorMatching.Card == parser.CardOneToOne) {
			ev.mqeMetadata.series[expr] = nil
			return nil, true, warnings, nil
		}
	}
	metadata, known := ev.mqeSeriesMetadata(expr, nil)
	if known {
		ev.mqeMetadata.series[expr] = metadata
	}
	return metadata, known, warnings, nil
}

func mqeConstantScalar(expr parser.Expr) bool {
	switch e := expr.(type) {
	case *parser.NumberLiteral:
		return true
	case *parser.ParenExpr:
		return mqeConstantScalar(e.Expr)
	case *parser.StepInvariantExpr:
		return mqeConstantScalar(e.Expr)
	case *parser.UnaryExpr:
		return mqeConstantScalar(e.Expr)
	case *parser.BinaryExpr:
		return mqeConstantScalar(e.LHS) && mqeConstantScalar(e.RHS)
	}
	return false
}

// Avoid materializing metadata when every selected series produced samples and
// the existing evaluator already preserves MQE's intermediate order.
func (ev *evaluator) mqeNeedsMetadata(expr parser.Expr, mat Matrix) bool {
	changed := func(child parser.Expr) bool {
		_, explicit := ev.mqeMetadata.series[child]
		_, complete := ev.mqeMetadata.completed[child]
		return explicit || !complete
	}
	switch e := expr.(type) {
	case *parser.VectorSelector:
		return len(mat) != len(e.Series)
	case *parser.AggregateExpr:
		return len(mat) == 0 || changed(e.Expr) || (e.Op == parser.TOPK || e.Op == parser.BOTTOMK) && ev.startTimestamp != ev.endTimestamp
	case *parser.BinaryExpr:
		return len(mat) == 0 || changed(e.LHS) || changed(e.RHS) || ev.startTimestamp != ev.endTimestamp || e.VectorMatching != nil || e.Op.IsComparisonOperator() && !e.ReturnBool
	case *parser.Call:
		for _, arg := range e.Args {
			if (arg.Type() == parser.ValueTypeVector || arg.Type() == parser.ValueTypeMatrix) && (changed(arg) || len(mat) != ev.mqeMetadata.completed[arg].count) {
				return true
			}
		}
		return ev.startTimestamp != ev.endTimestamp
	case *parser.ParenExpr:
		return changed(e.Expr)
	case *parser.StepInvariantExpr:
		return changed(e.Expr)
	case *parser.UnaryExpr:
		return changed(e.Expr)
	}
	return false
}

// A selector inside the serial subquery is read once. The sample evaluator
// is done with it, but a parent can still need its headers for MQE order.
func (ev *evaluator) releaseSubquerySelect(vs *parser.VectorSelector) {
	if _, ok := ev.mqeMetadata.completed[vs]; !ok {
		if metadata, known := ev.mqeExprMetadata(vs); known {
			ev.mqeMetadata.series[vs] = metadata
		}
	}
	vs.Series = nil
	vs.UnexpandedSeriesSet = nil
}

// MQE orders intermediate series using all metadata, including series with no
// samples at the evaluation time. Keep those labels separate from sample storage.
func (ev *evaluator) mqeExprMetadata(expr parser.Expr) ([]labels.Labels, bool) {
	if metadata, ok := ev.mqeMetadata.series[expr]; ok {
		return metadata, true
	}
	if completed, ok := ev.mqeMetadata.completed[expr]; ok {
		return completed.labels, true
	}
	switch e := expr.(type) {
	case *parser.VectorSelector:
		if _, unknown := ev.mqeMetadata.unknownSubqueries[e]; unknown {
			return nil, false
		}
		metadata := make([]labels.Labels, len(e.Series))
		for i, s := range e.Series {
			metadata[i] = s.Labels()
		}
		return metadata, true
	case *parser.MatrixSelector:
		return ev.mqeExprMetadata(e.VectorSelector)
	case *parser.ParenExpr:
		return ev.mqeExprMetadata(e.Expr)
	case *parser.StepInvariantExpr:
		return ev.mqeExprMetadata(e.Expr)
	}
	return nil, false
}

func (ev *evaluator) mqeSeriesMetadata(expr parser.Expr, mat Matrix) ([]labels.Labels, bool) {
	actual := func() ([]labels.Labels, bool) {
		metadata := make([]labels.Labels, len(mat))
		for i, s := range mat {
			metadata[i] = s.Metric
		}
		return metadata, true
	}
	switch e := expr.(type) {
	case *parser.VectorSelector, *parser.MatrixSelector, *parser.ParenExpr, *parser.StepInvariantExpr:
		return ev.mqeExprMetadata(expr)
	case *parser.AggregateExpr:
		if e.Op == parser.COUNT_VALUES || (e.Op == parser.TOPK || e.Op == parser.BOTTOMK) && ev.startTimestamp == ev.endTimestamp {
			return actual()
		}
		if vs, plan := rangePushdownSelector(e.Expr); plan != nil {
			if _, grouped, pushed, _ := plan.RangePushdown(); grouped && pushed {
				return ev.mqeExprMetadata(vs)
			}
		}
		inner, known := ev.mqeExprMetadata(e.Expr)
		if vs, ok := e.Expr.(*parser.VectorSelector); ok {
			if pushed, ok := vs.UnexpandedSeriesSet.(interface{ AggregatePushedDown() bool }); ok && pushed.AggregatePushedDown() {
				return inner, known
			}
		}
		if !known {
			return nil, false
		}
		if e.Op == parser.TOPK || e.Op == parser.BOTTOMK {
			last := make(map[string]int, len(inner))
			enh := &EvalNodeHelper{strictCompatibility: true}
			for i, ls := range inner {
				group := generateGroupingLabels(enh, ls, e.Without, e.Grouping)
				last[group.MapKey()] = i
			}
			metadata := slices.Clone(inner)
			slices.SortStableFunc(metadata, func(a, b labels.Labels) int {
				aGroup := generateGroupingLabels(enh, a, e.Without, e.Grouping)
				bGroup := generateGroupingLabels(enh, b, e.Without, e.Grouping)
				return last[aGroup.MapKey()] - last[bGroup.MapKey()]
			})
			return metadata, true
		}
		seen := make(map[string]bool, len(inner))
		metadata := make([]labels.Labels, 0, len(inner))
		enh := &EvalNodeHelper{}
		var scratch []byte
		for i := len(inner) - 1; i >= 0; i-- {
			ls := labels.EmptyLabels()
			if b := groupingLabelBuilder(enh, inner[i], e.Without, e.Grouping); b != nil {
				scratch = b.Overwrite(&ls, scratch)
			}
			// The scratch key is safe for lookup only. Store an owned key
			// and label set for the last occurrence, as required by MQE order.
			if seen[ls.MapKey()] {
				continue
			}
			if labels.ImplementationName == "stringlabels" {
				ls = ls.Copy()
			}
			seen[ls.MapKey()] = true
			metadata = append(metadata, ls)
		}
		slices.Reverse(metadata)
		return metadata, true
	case *parser.BinaryExpr:
		if metadata, ok := ev.mqeMetadata.series[e]; ok {
			return metadata, true
		}
		if e.LHS.Type() == parser.ValueTypeScalar || e.RHS.Type() == parser.ValueTypeScalar {
			vector := e.LHS
			if vector.Type() == parser.ValueTypeScalar {
				vector = e.RHS
			}
			inner, known := ev.mqeExprMetadata(vector)
			if !known {
				return nil, false
			}
			metadata := slices.Clone(inner)
			if changesMetricSchema(e.Op) || e.ReturnBool {
				for i := range metadata {
					metadata[i] = dropScalarMetricName(metadata[i], ev.strictCompatibility)
				}
			}
			return metadata, true
		}
		left, leftKnown := ev.mqeExprMetadata(e.LHS)
		// AND and UNLESS can skip the RHS altogether when the LHS has no
		// headers. Its unevaluated metadata cannot affect their output.
		if leftKnown && len(left) == 0 && (e.Op == parser.LAND || e.Op == parser.LUNLESS) {
			return nil, true
		}
		right, rightKnown := ev.mqeExprMetadata(e.RHS)
		if !leftKnown || !rightKnown {
			return nil, false
		}
		return mqeBinaryMetadata(e, left, right), true
	case *parser.Call:
		if metadata, ok := ev.mqeMetadata.series[e]; ok {
			return metadata, true
		}
		if e.Func.Name == "sort" || e.Func.Name == "sort_desc" || e.Func.Name == "sort_by_label" || e.Func.Name == "sort_by_label_desc" {
			return actual()
		}
		for _, arg := range e.Args {
			if arg.Type() != parser.ValueTypeVector && arg.Type() != parser.ValueTypeMatrix {
				continue
			}
			inner, known := ev.mqeExprMetadata(arg)
			if !known || e.Func.Name == "label_replace" || e.Func.Name == "label_join" || e.Func.Name == "histogram_quantile" || e.Func.Name == "absent" || e.Func.Name == "absent_over_time" {
				return nil, false
			}
			metadata := slices.Clone(inner)
			if e.Func.Name != "last_over_time" && e.Func.Name != "first_over_time" {
				for i := range metadata {
					metadata[i] = metadata[i].DropReserved(schema.IsMetadataLabel)
				}
			}
			return metadata, true
		}
		return actual()
	case *parser.UnaryExpr:
		inner, known := ev.mqeExprMetadata(e.Expr)
		if !known {
			return nil, false
		}
		metadata := slices.Clone(inner)
		if e.Op == parser.SUB {
			for i := range metadata {
				metadata[i] = metadata[i].DropReserved(schema.IsMetadataLabel)
			}
		}
		return metadata, true
	}
	return actual()
}

func vectorMatchKey(matching *parser.VectorMatching, buf []byte, reuseBuffer bool) func(labels.Labels) string {
	key := vectorMatchKeyBytes(matching, buf, reuseBuffer)
	return func(ls labels.Labels) string { return string(key(ls)) }
}

// The returned key shares the scratch buffer. Map lookups can use it directly
// while insertions save their own string.
func vectorMatchKeyBytes(matching *parser.VectorMatching, buf []byte, reuseBuffer bool) func(labels.Labels) []byte {
	names := slices.Clone(matching.MatchingLabels)
	if !matching.On {
		names = append(names, labels.MetricName)
	}
	slices.Sort(names)
	return func(ls labels.Labels) []byte {
		key := buf
		if matching.On {
			key = ls.BytesWithLabels(key, names...)
		} else {
			key = ls.BytesWithoutLabels(key, names...)
		}
		if reuseBuffer {
			buf = key
		}
		return key
	}
}

func mqeBinaryMetadata(e *parser.BinaryExpr, left, right []labels.Labels) []labels.Labels {
	matching := e.VectorMatching
	key := vectorMatchKeyBytes(matching, nil, true)
	if e.Op == parser.LOR {
		lastLeft := make(map[string]int, len(left))
		for i, ls := range left {
			lastLeft[string(key(ls))] = i
		}
		metadata := make([]labels.Labels, 0, len(left)+len(right))
		nextLeft := 0
		for _, ls := range right {
			if last, exists := lastLeft[string(key(ls))]; exists && last >= nextLeft {
				metadata = append(metadata, left[nextLeft:last+1]...)
				nextLeft = last + 1
			}
			metadata = append(metadata, ls)
		}
		metadata = append(metadata, left[nextLeft:]...)
		// DeduplicateAndMerge emits identical label sets after their last input.
		seen := make(map[string]bool, len(metadata))
		out := make([]labels.Labels, 0, len(metadata))
		for i := len(metadata) - 1; i >= 0; i-- {
			k := metadata[i].MapKey()
			if !seen[k] {
				seen[k] = true
				out = append(out, metadata[i])
			}
		}
		slices.Reverse(out)
		return out
	}
	if e.Op.IsSetOperator() {
		rightKeys := make(map[string]bool, len(right))
		for _, ls := range right {
			rightKeys[string(key(ls))] = true
		}
		var metadata []labels.Labels
		for _, ls := range left {
			if e.Op != parser.LAND || rightKeys[string(key(ls))] {
				metadata = append(metadata, ls)
			}
		}
		return metadata
	}
	many, one := left, right
	if matching.Card == parser.CardOneToMany {
		many, one = right, left
	}
	oneGroups := make(map[string][]int, len(one))
	for i, ls := range one {
		k := key(ls)
		oneGroups[string(k)] = append(oneGroups[string(k)], i)
	}
	type output struct {
		metric    labels.Labels
		many, one int
	}
	outputs := make([]output, 0, len(many))
	indices := make(map[string]int, len(many))
	enh := &EvalNodeHelper{}
	for i, ls := range many {
		for _, j := range oneGroups[string(key(ls))] {
			metric := computeResultMetric(ls, one[j], e.Op, matching, e.ReturnBool, enh)
			k := metric.String()
			if idx, exists := indices[k]; exists {
				outputs[idx].many = max(outputs[idx].many, i)
				outputs[idx].one = max(outputs[idx].one, j)
			} else {
				indices[k] = len(outputs)
				outputs = append(outputs, output{metric, i, j})
			}
		}
	}
	favourOne := matching.Card == parser.CardOneToOne && len(left) < len(right)
	slices.SortFunc(outputs, func(a, b output) int {
		if favourOne {
			if a.one != b.one {
				return a.one - b.one
			}
			return a.many - b.many
		}
		if a.many != b.many {
			return a.many - b.many
		}
		return a.one - b.one
	})
	metadata := make([]labels.Labels, len(outputs))
	for i, out := range outputs {
		metadata[i] = out.metric
	}
	return metadata
}

// Sort includes MQE's empty metadata entries as zero-valued sort keys, then
// removes them from the sample result while retaining the complete header order.
func (ev *evaluator) mqeSort(expr *parser.Call, input Vector, call FunctionCall, enh *EvalNodeHelper) (Vector, annotations.Annotations) {
	floats := 0
	for _, s := range input {
		if s.H == nil {
			floats++
		}
	}
	if series, complete := ev.mqeMetadata.completed[expr.Args[0]]; complete && series.count == floats {
		if _, explicit := ev.mqeMetadata.series[expr.Args[0]]; !explicit {
			return call([]Vector{input}, nil, expr.Args, enh)
		}
	}
	metadata, known := ev.mqeExprMetadata(expr.Args[0])
	if !known || len(metadata) == floats {
		return call([]Vector{input}, nil, expr.Args, enh)
	}
	present := make(map[string]Sample, floats)
	for _, s := range input {
		if s.H == nil {
			present[s.Metric.MapKey()] = s
		}
	}
	complete := make(Vector, 0, len(metadata))
	for _, ls := range metadata {
		s, ok := present[ls.MapKey()]
		if !ok {
			s = Sample{Metric: ls}
		}
		complete = append(complete, s)
	}
	ordered, warnings := call([]Vector{complete}, nil, expr.Args, enh)
	headers := make([]labels.Labels, 0, len(ordered))
	output := ordered[:0]
	for _, s := range ordered {
		headers = append(headers, s.Metric)
		if _, ok := present[s.Metric.MapKey()]; ok {
			output = append(output, s)
		}
	}
	ev.mqeMetadata.series[expr] = headers
	return output, warnings
}

// MQE consumes whole series in output order before moving to the next group.
// Resolve an already-detected float conflict from the original operand matrices;
// successful queries retain their existing evaluation path.
func (ev *evaluator) mqeGroupedDuplicate(op parser.ItemType, matching *parser.VectorMatching, returnBool bool, enh *EvalNodeHelper) {
	if matching.Card != parser.CardManyToOne && matching.Card != parser.CardOneToMany || ev.mqeMetadata == nil || len(enh.mqeExprs) != 2 {
		return
	}
	left, leftKnown := ev.mqeExprMetadata(enh.mqeExprs[0])
	right, rightKnown := ev.mqeExprMetadata(enh.mqeExprs[1])
	if !leftKnown || !rightKnown {
		return
	}
	many, one, matrix := left, right, enh.mqeMatrices[1]
	side := "right"
	if matching.Card == parser.CardOneToMany {
		many, one, matrix, side = right, left, enh.mqeMatrices[0], "left"
	}
	names := slices.Clone(matching.MatchingLabels)
	if !matching.On {
		names = append(names, labels.MetricName)
	}
	slices.Sort(names)
	key := func(ls labels.Labels) string {
		if matching.On {
			return string(ls.BytesWithLabels(nil, names...))
		}
		return string(ls.BytesWithoutLabels(nil, names...))
	}
	include := slices.Clone(matching.Include)
	slices.Sort(include)
	type groupKey struct{ match, extra string }
	type group struct {
		series  Matrix
		checked bool
	}
	groups := map[groupKey]*group{}
	byMatch := map[string][]*group{}
	byLabels := make(map[string]Series, len(matrix))
	for _, s := range matrix {
		// Mixed and histogram conflicts keep the existing diagnostic path.
		if len(s.Histograms) != 0 {
			return
		}
		byLabels[s.Metric.MapKey()] = s
	}
	for _, ls := range one {
		k := groupKey{key(ls), string(ls.BytesWithLabels(nil, include...))}
		g := groups[k]
		if g == nil {
			g = &group{}
			groups[k] = g
			byMatch[k.match] = append(byMatch[k.match], g)
		}
		s, ok := byLabels[ls.MapKey()]
		if !ok {
			s.Metric = ls
		}
		g.series = append(g.series, s)
	}
	byOutput := map[string]*group{}
	helper := &EvalNodeHelper{}
	for _, ls := range many {
		for _, g := range byMatch[key(ls)] {
			metric := computeResultMetric(ls, g.series[0].Metric, op, matching, returnBool, helper)
			byOutput[metric.MapKey()] = g
		}
	}
	expr := &parser.BinaryExpr{Op: op, VectorMatching: matching, ReturnBool: returnBool}
	for _, ls := range mqeBinaryMetadata(expr, left, right) {
		g := byOutput[ls.MapKey()]
		if g == nil || g.checked {
			continue
		}
		g.checked = true
		if len(g.series) < 2 {
			continue
		}
		sort.Slice(g.series, func(i, j int) bool {
			a, b := g.series[i].Floats, g.series[j].Floats
			return len(a) != 0 && (len(b) == 0 || a[0].T < b[0].T)
		})
		positions := make([]int, len(g.series))
		for {
			next, first := int64(math.MaxInt64), -1
			for i, s := range g.series {
				if positions[i] == len(s.Floats) {
					continue
				}
				ts := s.Floats[positions[i]].T
				if ts == next && first >= 0 {
					ev.mqeDuplicateError(op, matching, returnBool, ts, side, Sample{Metric: g.series[first].Metric}, Sample{Metric: s.Metric})
				}
				if ts < next {
					next, first = ts, i
				}
			}
			if first < 0 {
				break
			}
			positions[first]++
		}
	}
}
