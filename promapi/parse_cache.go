package promapi

import (
	"container/list"
	"errors"
	"slices"
	"strings"
	"sync"
	"unsafe"

	"github.com/grafana/regexp/syntax"
	"github.com/prometheus/prometheus/model/labels"
	"github.com/prometheus/prometheus/promql/parser"
)

// ParseCacheOptions bounds the ASTs retained by one API. Both limits must
// be positive to enable the cache.
type ParseCacheOptions struct {
	MaxEntries int `mapstructure:"max_entries"`
	MaxBytes   int `mapstructure:"max_bytes"`
}

func (o ParseCacheOptions) Validate() error {
	if o.MaxEntries < 0 || o.MaxBytes < 0 || (o.MaxEntries == 0) != (o.MaxBytes == 0) {
		return errors.New("Prometheus parse cache requires positive max_entries and max_bytes, or both zero")
	}
	return nil
}

type cacheEntry struct {
	query string
	expr  parser.Expr
	bytes int64
}

type cachingParser struct {
	parser.Parser
	maxEntries int
	maxBytes   int64

	mu      sync.Mutex
	entries map[string]*list.Element
	lru     list.List
	bytes   int64
}

// newCachingParser retains pristine trees. The evaluator is free to mutate
// its own copy while another request hits the same entry.
func newCachingParser(p parser.Parser, o ParseCacheOptions) parser.Parser {
	if o.MaxEntries == 0 {
		return p
	}
	return &cachingParser{
		Parser: p, maxEntries: o.MaxEntries, maxBytes: int64(o.MaxBytes),
		entries: make(map[string]*list.Element),
	}
}

func (p *cachingParser) ParseExpr(input string) (parser.Expr, error) {
	p.mu.Lock()
	if elem := p.entries[input]; elem != nil {
		p.lru.MoveToFront(elem)
		e := elem.Value.(cacheEntry).expr
		p.mu.Unlock()
		copy, _ := copyExpr(e) // Only trees supported by copyExpr are inserted.
		return copy, nil
	}
	p.mu.Unlock()
	if int64(len(input)) > p.maxBytes {
		return p.Parser.ParseExpr(input)
	}

	// AST strings may alias the input. Own just the query bytes, even if the
	// form parser returned a substring of the request body.
	input = strings.Clone(input)
	e, err := p.Parser.ParseExpr(input)
	if err != nil {
		return e, err
	}
	bytes := 128 + int64(len(input)) + expressionBytes(e)
	if bytes > p.maxBytes {
		return e, nil
	}
	if copy, ok := copyExpr(e); ok {
		p.put(cacheEntry{query: input, expr: e, bytes: bytes})
		return copy, nil
	}
	return e, nil
}

func (p *cachingParser) put(e cacheEntry) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if elem := p.entries[e.query]; elem != nil {
		p.lru.MoveToFront(elem)
		return
	}
	for len(p.entries) >= p.maxEntries || e.bytes > p.maxBytes-p.bytes {
		oldest := p.lru.Back()
		old := p.lru.Remove(oldest).(cacheEntry)
		delete(p.entries, old.query)
		p.bytes -= old.bytes
	}
	p.entries[e.query] = p.lru.PushFront(e)
	p.bytes += e.bytes
}

// expressionBytes charges owned AST state and estimates the compiled matcher
// footprint. The entry limit also bounds the number of retained regex graphs.
func expressionBytes(e parser.Expr) int64 {
	const stringBytes = int64(unsafe.Sizeof(""))
	switch e := e.(type) {
	case *parser.AggregateExpr:
		return int64(unsafe.Sizeof(*e)) + stringBytes*int64(cap(e.Grouping)) + expressionBytes(e.Expr) + expressionBytes(e.Param)
	case *parser.BinaryExpr:
		n := int64(unsafe.Sizeof(*e)) + expressionBytes(e.LHS) + expressionBytes(e.RHS)
		if v := e.VectorMatching; v != nil {
			n += int64(unsafe.Sizeof(*v)) + stringBytes*int64(cap(v.MatchingLabels)+cap(v.Include)) + 16
		}
		return n
	case *parser.Call:
		n := int64(unsafe.Sizeof(*e)) + int64(unsafe.Sizeof(parser.Expr(nil)))*int64(cap(e.Args))
		for _, a := range e.Args {
			n += expressionBytes(a)
		}
		return n
	case *parser.MatrixSelector:
		return int64(unsafe.Sizeof(*e)) + expressionBytes(e.VectorSelector) + expressionBytes(e.RangeExpr)
	case *parser.SubqueryExpr:
		return int64(unsafe.Sizeof(*e)) + 8 + expressionBytes(e.Expr) + expressionBytes(e.RangeExpr) +
			expressionBytes(e.OriginalOffsetExpr) + expressionBytes(e.StepExpr)
	case *parser.DurationExpr:
		if e != nil {
			return int64(unsafe.Sizeof(*e)) + expressionBytes(e.LHS) + expressionBytes(e.RHS)
		}
	case *parser.NumberLiteral:
		return int64(unsafe.Sizeof(*e))
	case *parser.StringLiteral:
		return int64(unsafe.Sizeof(*e)) + int64(len(e.Val))
	case *parser.ParenExpr:
		return int64(unsafe.Sizeof(*e)) + expressionBytes(e.Expr)
	case *parser.UnaryExpr:
		return int64(unsafe.Sizeof(*e)) + expressionBytes(e.Expr)
	case *parser.StepInvariantExpr:
		return int64(unsafe.Sizeof(*e)) + expressionBytes(e.Expr)
	case *parser.VectorSelector:
		n := int64(unsafe.Sizeof(*e)) + 8 + int64(unsafe.Sizeof((*labels.Matcher)(nil)))*int64(cap(e.LabelMatchers)) + expressionBytes(e.OriginalOffsetExpr)
		for _, m := range e.LabelMatchers {
			n += int64(unsafe.Sizeof(*m)) + int64(len(m.Name)+len(m.Value))
			if m.Type == labels.MatchRegexp || m.Type == labels.MatchNotRegexp {
				n += 512 + 64*int64(len(m.Value))
				// Text length alone misses counted repetitions, especially
				// nested ones. Inspect their syntax without compiling again.
				if strings.Contains(m.Value, "{") {
					re, err := syntax.Parse(m.Value, syntax.Perl|syntax.DotNL)
					if err != nil {
						n += 128 << 20 // Conservatively charge the compiler limit.
					} else {
						n += 64 * regexpInstructions(re)
					}
				}
				n += (16 << 10) * int64(strings.Count(m.Value, `\p`)+strings.Count(m.Value, `\P`))
			}
		}
		return n
	}
	return 0
}

// regexpInstructions estimates the space needed by the repeated program
// without expanding it, and saturates at the compiler's instruction limit.
func regexpInstructions(re *syntax.Regexp) int64 {
	n := 1 + 8*int64(len(re.Rune))
	for _, sub := range re.Sub {
		n += regexpInstructions(sub)
	}
	if re.Op == syntax.OpRepeat {
		n *= 1 + int64(max(re.Min, re.Max))
	}
	return min(n, (128<<20)/64)
}

// copyExpr deep-copies a parsed tree. It reports false for node types or
// evaluation state it does not know, and callers then parse again.
func copyExpr(e parser.Expr) (parser.Expr, bool) {
	switch e := e.(type) {
	case nil:
		return nil, true
	case *parser.AggregateExpr:
		c := *e
		c.Grouping = slices.Clone(e.Grouping)
		return &c, copyInto(&c.Expr, e.Expr) && copyInto(&c.Param, e.Param)
	case *parser.BinaryExpr:
		c := *e
		if m := e.VectorMatching; m != nil {
			v := *m
			v.MatchingLabels, v.Include = slices.Clone(m.MatchingLabels), slices.Clone(m.Include)
			v.FillValues.LHS, v.FillValues.RHS = clonePtr(m.FillValues.LHS), clonePtr(m.FillValues.RHS)
			c.VectorMatching = &v
		}
		return &c, copyInto(&c.LHS, e.LHS) && copyInto(&c.RHS, e.RHS)
	case *parser.DurationExpr:
		return copyDuration(e)
	case *parser.Call:
		c := *e
		c.Args = slices.Clone(e.Args)
		for i, a := range e.Args {
			if !copyInto(&c.Args[i], a) {
				return nil, false
			}
		}
		return &c, true
	case *parser.MatrixSelector:
		c := *e
		var ok bool
		c.RangeExpr, ok = copyDuration(e.RangeExpr)
		return &c, ok && copyInto(&c.VectorSelector, e.VectorSelector)
	case *parser.SubqueryExpr:
		c := *e
		c.Timestamp = clonePtr(e.Timestamp)
		var ok1, ok2, ok3 bool
		c.RangeExpr, ok1 = copyDuration(e.RangeExpr)
		c.OriginalOffsetExpr, ok2 = copyDuration(e.OriginalOffsetExpr)
		c.StepExpr, ok3 = copyDuration(e.StepExpr)
		return &c, ok1 && ok2 && ok3 && copyInto(&c.Expr, e.Expr)
	case *parser.NumberLiteral:
		c := *e
		return &c, true
	case *parser.StringLiteral:
		c := *e
		return &c, true
	case *parser.ParenExpr:
		c := *e
		return &c, copyInto(&c.Expr, e.Expr)
	case *parser.UnaryExpr:
		c := *e
		return &c, copyInto(&c.Expr, e.Expr)
	case *parser.StepInvariantExpr:
		c := *e
		return &c, copyInto(&c.Expr, e.Expr)
	case *parser.VectorSelector:
		if e.UnexpandedSeriesSet != nil || e.Series != nil {
			return nil, false
		}
		c := *e
		c.Timestamp = clonePtr(e.Timestamp)
		c.LabelMatchers = slices.Clone(e.LabelMatchers)
		if len(c.LabelMatchers) > 0 {
			matchers := make([]labels.Matcher, len(c.LabelMatchers))
			for i, m := range c.LabelMatchers {
				matchers[i] = *m
				c.LabelMatchers[i] = &matchers[i]
			}
		}
		var ok bool
		c.OriginalOffsetExpr, ok = copyDuration(e.OriginalOffsetExpr)
		return &c, ok
	default:
		return nil, false
	}
}

func copyInto(dst *parser.Expr, src parser.Expr) bool {
	c, ok := copyExpr(src)
	*dst = c
	return ok
}

func copyDuration(e *parser.DurationExpr) (*parser.DurationExpr, bool) {
	if e == nil {
		return nil, true
	}
	c := *e
	return &c, copyInto(&c.LHS, e.LHS) && copyInto(&c.RHS, e.RHS)
}

func clonePtr[T any](p *T) *T {
	if p == nil {
		return nil
	}
	v := *p
	return &v
}
