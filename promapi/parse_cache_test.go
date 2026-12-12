package promapi

import (
	"net/http"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/prometheus/prometheus/model/labels"
	"github.com/prometheus/prometheus/promql"
	"github.com/prometheus/prometheus/promql/parser"
)

var cacheCorpus = []string{
	`up`,
	`sum by (role) (label_replace(demo_ready{state="ok",worker=~"(api|batch)-[0-9]+"},"role","$1","worker","(.*)-[0-9]+"))`,
	`rate(demo_requests_total{job!~"a|b"}[5m] offset -1m @ 1000)`,
	`max_over_time(x[1h:5m] @ start() offset 10m)`,
	`sum without (cluster) (a) / on (pod) group_left (node) b > bool 0.5`,
	`a + ignoring (x) group_right b unless c and d or e`,
	`topk(5, sum by (a) (rate(x[1m])))`,
	`quantile by (cluster) (0.95, sum by (pod) (max by (pod, c) (rate(y[5m]))))`,
	`count_values("v", x)`,
	`-(x) ^ 2 % 3`,
	`(a + b)[30m:1m]`,
	`histogram_quantile(0.99, sum by (le) (rate(h_bucket[5m])))`,
	`holt_winters(up[5m], 0.2, 0.1)`,
	`vector(1) + scalar(sum(up))`,
	`"literal"`,
	`3.5`,
	`absent_over_time(nonexistent{job="x"}[10m])`,
	`{__name__=~"demo_.*|example_.*"}`,
}

// stripMatchers swaps label matchers (they hold compiled functions that
// DeepEqual cannot compare) for their printed form.
func stripMatchers(e parser.Expr) []string {
	var out []string
	parser.Inspect(e, func(n parser.Node, _ []parser.Node) error {
		if vs, ok := n.(*parser.VectorSelector); ok {
			for _, m := range vs.LabelMatchers {
				out = append(out, m.String())
			}
			vs.LabelMatchers = nil
		}
		return nil
	})
	return out
}

func requireSameTree(t *testing.T, q string, got, want parser.Expr) {
	t.Helper()
	if got.String() != want.String() {
		t.Fatalf("%s: %s != %s", q, got, want)
	}
	if gm, wm := stripMatchers(got), stripMatchers(want); !reflect.DeepEqual(gm, wm) {
		t.Fatalf("%s: matchers %v != %v", q, gm, wm)
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("%s: trees differ", q)
	}
}

func nodes(e parser.Expr) map[parser.Node]bool {
	out := map[parser.Node]bool{}
	parser.Inspect(e, func(n parser.Node, _ []parser.Node) error {
		if n != nil {
			out[n] = true
		}
		return nil
	})
	return out
}

func TestCachingParserReturnsPrivateCopies(t *testing.T) {
	base := queryParser
	p := newCachingParser(base, ParseCacheOptions{MaxEntries: 32, MaxBytes: 1 << 20}).(*cachingParser)
	for _, q := range cacheCorpus {
		first, err := p.ParseExpr(q)
		if err != nil {
			t.Fatal(q, err)
		}
		if _, ok := p.entries[q]; !ok {
			t.Fatalf("%s: not cached (unknown node type)", q)
		}
		second, err := p.ParseExpr(q)
		if err != nil {
			t.Fatal(q, err)
		}
		firstNodes := nodes(first)
		for n := range nodes(second) {
			if firstNodes[n] {
				t.Fatalf("%s: copies share node %T", q, n)
			}
		}
		// The engine rewrites its tree; later copies must not see it.
		start, end := time.Unix(1000, 0), time.Unix(4600, 0)
		_, _ = promql.PreprocessExpr(first, start, end, 0)
		parser.Inspect(second, func(n parser.Node, _ []parser.Node) error {
			if vs, ok := n.(*parser.VectorSelector); ok {
				vs.Offset = time.Hour
				vs.LabelMatchers[0].Value = "private mutation"
				vs.LabelMatchers[0] = labels.MustNewMatcher(labels.MatchEqual, "x", "y")
			}
			return nil
		})
		third, err := p.ParseExpr(q)
		if err != nil {
			t.Fatal(q, err)
		}
		fresh, err := base.ParseExpr(q)
		if err != nil {
			t.Fatal(q, err)
		}
		requireSameTree(t, q, third, fresh)
	}
}

func TestCachingParserErrorsAndBounds(t *testing.T) {
	base := queryParser
	p := newCachingParser(base, ParseCacheOptions{MaxEntries: 2, MaxBytes: 1 << 20}).(*cachingParser)
	if _, want := base.ParseExpr(`sum(`); want == nil {
		t.Fatal("invalid query accepted by the base parser")
	} else if _, err := p.ParseExpr(`sum(`); err == nil || err.Error() != want.Error() {
		t.Fatalf("error %v, want %v", err, want)
	}
	if len(p.entries) != 0 {
		t.Fatal("error cached")
	}
	for _, query := range []string{"up", "down", "up", "up "} {
		if _, err := p.ParseExpr(query); err != nil {
			t.Fatal(err)
		}
	}
	if p.entries["up"] == nil || p.entries["up "] == nil || p.entries["down"] != nil {
		t.Fatal("LRU failed to keep exact keys or evicted the wrong entry")
	}

	e, err := base.ParseExpr("up")
	if err != nil {
		t.Fatal(err)
	}
	budget := 128 + len("up") + int(expressionBytes(e))
	p = newCachingParser(base, ParseCacheOptions{MaxEntries: 10, MaxBytes: budget}).(*cachingParser)
	for _, query := range []string{"up", "sum(rate(up[5m]))", "db"} {
		if _, err := p.ParseExpr(query); err != nil {
			t.Fatal(err)
		}
		if p.bytes > int64(budget) {
			t.Fatalf("retained %d bytes above budget %d", p.bytes, budget)
		}
	}
	if p.entries["up"] != nil || len(p.entries) != 1 || p.entries["db"] == nil {
		t.Fatal("byte limit did not evict the old entry or bypass the oversized entry")
	}
	p = newCachingParser(base, ParseCacheOptions{MaxEntries: 10, MaxBytes: 4096}).(*cachingParser)
	const repeated = `{x=~"a{100}b{100}"}`
	if _, err := p.ParseExpr(repeated); err != nil {
		t.Fatal(err)
	}
	if len(p.entries) != 0 {
		t.Fatal("compiled counted repetition must be charged above the test byte budget")
	}

	if newCachingParser(base, ParseCacheOptions{}) != base {
		t.Fatal("zero limits did not disable caching")
	}
}

func TestCachingParserConcurrent(t *testing.T) {
	p := newCachingParser(queryParser, ParseCacheOptions{MaxEntries: 32, MaxBytes: 1 << 20})
	var wg sync.WaitGroup
	for g := range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := range 36 {
				q := cacheCorpus[(i+g)%len(cacheCorpus)]
				e, err := p.ParseExpr(q)
				if err != nil {
					t.Error(err)
					return
				}
				_, _ = promql.PreprocessExpr(e, time.Unix(0, 0), time.Unix(3600, 0), 0)
			}
		}()
	}
	wg.Wait()
}

func TestQueryExpressionByteLimit(t *testing.T) {
	_, mux := schedulingAPI(t, QueryLimits{MaxExpressionBytes: 4}, FrontendOptions{
		Coalesce:   CoalesceOptions{MaxInflight: 2, MaxResponseBytes: 4096},
		ParseCache: ParseCacheOptions{MaxEntries: 4, MaxBytes: 4096},
	})
	for _, tc := range []struct {
		path, expect string
		code         int
	}{
		{"/api/v1/query?query=+1++&time=1000", "", 200},
		{"/api/v1/query?query=+1+++&time=1000", "query expression exceeds the limit of 4 bytes", 400},
		{"/prometheus/api/v1/query?query=+1+++&time=bad", "valid timestamp", 400},
		{"/api/v1/query?query=+1+++&time=1000&timeout=bad", "valid duration", 400},
		{"/prometheus/api/v1/query_range?query=+1+++&start=1&end=3&step=1", "query expression exceeds the limit of 4 bytes", 400},
		{"/api/v1/format_query?query=%22%E2%98%83%22", "query expression exceeds the limit of 4 bytes", 400},
		{"/api/v1/query_exemplars?query=+1+++", "query expression exceeds the limit of 4 bytes", 400},
	} {
		w := schedulingRequest(t.Context(), mux, "alpha", tc.path, "", "")
		if w.Code != tc.code || !strings.Contains(w.Body.String(), tc.expect) {
			t.Errorf("%s: %d %q", tc.path, w.Code, w.Body)
		}
	}
}

type countingQueryParser struct {
	parser.Parser
	calls int
}

func (p *countingQueryParser) ParseExpr(input string) (parser.Expr, error) {
	p.calls++
	return p.Parser.ParseExpr(input)
}

func TestStrictQueryParseCacheReuse(t *testing.T) {
	plain := FrontendOptions{Engine: "strict"}
	cached := FrontendOptions{Engine: "strict", ParseCache: ParseCacheOptions{MaxEntries: 32, MaxBytes: 1 << 20}}
	for _, route := range []struct {
		name, prefix string
		split        time.Duration
	}{
		{"direct", "", 0},
		{"frontend", "/prometheus", 24 * time.Hour},
	} {
		t.Run(route.name, func(t *testing.T) {
			control, candidate := http.NewServeMux(), http.NewServeMux()
			data := strictEngineData()
			engineRouteAPIWithOptions(t, data, route.split, plain).RegisterQueries(control, "")
			api := engineRouteAPIWithOptions(t, data, route.split, cached)
			p := api.parser.(*cachingParser)
			counter := &countingQueryParser{Parser: p.Parser}
			p.Parser = counter
			api.RegisterQueries(candidate, "")

			for _, tt := range []struct {
				endpoint, query string
				code            int
				changesWithGrid bool
			}{
				{"query", "  demo_window @ end() offset -250ms", 200, true},
				{"query_range", "  demo_window offset 250ms @ start()", 200, true},
				{"query_range", "vector(time())", 200, true},
				{"query_range", "  sort(demo_order)", 200, true},
				{"query", "  sum(\n  }", 400, false},
				{"query_range", "  step()", 400, false},
				{"query_range", "  demo_window[2m]", 400, false},
			} {
				t.Run(tt.query, func(t *testing.T) {
					req := strictFixtureRequest(route.prefix, tt.endpoint, tt.query)
					first := req.serve(candidate)
					want := req.serve(control)
					if first.Code != tt.code || first.Code != want.Code || first.Body.String() != want.Body.String() {
						t.Fatalf("first HTTP %d %s; uncached HTTP %d %s", first.Code, first.Body, want.Code, want.Body)
					}
					before := counter.calls
					if tt.changesWithGrid {
						if tt.endpoint == "query" {
							req.params.Set("time", "11.8")
						} else {
							req.params.Set("start", "11.5")
							req.params.Set("end", "13.3")
							req.params.Set("step", "0.5")
						}
					}
					got, want := req.serve(candidate), req.serve(control)
					if got.Code != want.Code || got.Body.String() != want.Body.String() {
						t.Fatalf("second HTTP %d %s; uncached HTTP %d %s", got.Code, got.Body, want.Code, want.Body)
					}
					// Even a parsed matrix that the range constructor rejects is cached.
					wantParse := tt.code != 200 && tt.query != "  demo_window[2m]"
					if reparsed := counter.calls > before; reparsed != wantParse {
						t.Fatalf("underlying parses after reuse = %d, want parse = %t", counter.calls-before, wantParse)
					}
				})
			}
		})
	}
}
