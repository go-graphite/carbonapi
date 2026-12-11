package promqlcompat

import (
	"sync"
	"testing"

	"github.com/prometheus/prometheus/promql/parser"
)

func TestLegacyAliasIsScoped(t *testing.T) {
	p := NewParser(parser.Options{})
	e, err := p.ParseExpr(`holt_winters(up[5m],0.2,0.1)`)
	if err != nil {
		t.Fatal(err)
	}
	call := e.(*parser.Call)
	if call.Func.Name != "double_exponential_smoothing" || call.Func.Experimental {
		t.Fatal(call.Func)
	}
	if got := Reprint("holt_winters(up[5m],0.2,0.1)", e); got != "holt_winters(up[5m], 0.2, 0.1)" {
		t.Fatal(got)
	}
	again, err := p.ParseExpr("holt_winters(up[5m],0.2,0.1)")
	if err != nil || again.(*parser.Call).Func.Name != "double_exponential_smoothing" {
		t.Fatalf("printing alias changed the shared parser: %v", err)
	}
	for _, q := range []string{`double_exponential_smoothing(up[5m],0.2,0.1)`, `info(up)`} {
		if _, err = p.ParseExpr(q); err == nil {
			t.Fatal("unexpectedly enabled experimental function", q)
		}
	}
	if _, err = parser.NewParser(parser.Options{}).ParseExpr(`holt_winters(up[5m],0.2,0.1)`); err == nil {
		t.Fatal("mutated global registry")
	}
	e, err = p.ParseExpr(`label_replace(up,"name","holt_winters()","id",".*")`)
	if err != nil {
		t.Fatal(err)
	}
	if got := e.(*parser.Call).Args[2].(*parser.StringLiteral).Val; got != "holt_winters()" {
		t.Fatal(got)
	}
}
func TestLegacyAliasConcurrentParsers(t *testing.T) {
	var wg sync.WaitGroup
	for range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for range 20 {
				if _, err := NewParser(parser.Options{}).ParseExpr(`holt_winters(up[5m],0.2,0.1)`); err != nil {
					t.Error(err)
				}
				if _, err := parser.NewParser(parser.Options{}).ParseExpr(`holt_winters(up[5m],0.2,0.1)`); err == nil {
					t.Error("leaked registry")
				}
			}
		}()
	}
	wg.Wait()
}
