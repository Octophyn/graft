package bench

import (
	"testing"
	"time"

	"github.com/Octophyn/graft/di"
)

// Fifty providers in a chain (each depends on the one before) built by the
// container. Generated: distinct types are needed, so the file is spelled out.
type svc0 struct{}
type svc1 struct{ prev *svc0 }
type svc2 struct{ prev *svc1 }
type svc3 struct{ prev *svc2 }
type svc4 struct{ prev *svc3 }
type svc5 struct{ prev *svc4 }
type svc6 struct{ prev *svc5 }
type svc7 struct{ prev *svc6 }
type svc8 struct{ prev *svc7 }
type svc9 struct{ prev *svc8 }
type svc10 struct{ prev *svc9 }
type svc11 struct{ prev *svc10 }
type svc12 struct{ prev *svc11 }
type svc13 struct{ prev *svc12 }
type svc14 struct{ prev *svc13 }
type svc15 struct{ prev *svc14 }
type svc16 struct{ prev *svc15 }
type svc17 struct{ prev *svc16 }
type svc18 struct{ prev *svc17 }
type svc19 struct{ prev *svc18 }
type svc20 struct{ prev *svc19 }
type svc21 struct{ prev *svc20 }
type svc22 struct{ prev *svc21 }
type svc23 struct{ prev *svc22 }
type svc24 struct{ prev *svc23 }
type svc25 struct{ prev *svc24 }
type svc26 struct{ prev *svc25 }
type svc27 struct{ prev *svc26 }
type svc28 struct{ prev *svc27 }
type svc29 struct{ prev *svc28 }
type svc30 struct{ prev *svc29 }
type svc31 struct{ prev *svc30 }
type svc32 struct{ prev *svc31 }
type svc33 struct{ prev *svc32 }
type svc34 struct{ prev *svc33 }
type svc35 struct{ prev *svc34 }
type svc36 struct{ prev *svc35 }
type svc37 struct{ prev *svc36 }
type svc38 struct{ prev *svc37 }
type svc39 struct{ prev *svc38 }
type svc40 struct{ prev *svc39 }
type svc41 struct{ prev *svc40 }
type svc42 struct{ prev *svc41 }
type svc43 struct{ prev *svc42 }
type svc44 struct{ prev *svc43 }
type svc45 struct{ prev *svc44 }
type svc46 struct{ prev *svc45 }
type svc47 struct{ prev *svc46 }
type svc48 struct{ prev *svc47 }
type svc49 struct{ prev *svc48 }

func newSvc0() *svc0           { return &svc0{} }
func newSvc1(p *svc0) *svc1    { return &svc1{prev: p} }
func newSvc2(p *svc1) *svc2    { return &svc2{prev: p} }
func newSvc3(p *svc2) *svc3    { return &svc3{prev: p} }
func newSvc4(p *svc3) *svc4    { return &svc4{prev: p} }
func newSvc5(p *svc4) *svc5    { return &svc5{prev: p} }
func newSvc6(p *svc5) *svc6    { return &svc6{prev: p} }
func newSvc7(p *svc6) *svc7    { return &svc7{prev: p} }
func newSvc8(p *svc7) *svc8    { return &svc8{prev: p} }
func newSvc9(p *svc8) *svc9    { return &svc9{prev: p} }
func newSvc10(p *svc9) *svc10  { return &svc10{prev: p} }
func newSvc11(p *svc10) *svc11 { return &svc11{prev: p} }
func newSvc12(p *svc11) *svc12 { return &svc12{prev: p} }
func newSvc13(p *svc12) *svc13 { return &svc13{prev: p} }
func newSvc14(p *svc13) *svc14 { return &svc14{prev: p} }
func newSvc15(p *svc14) *svc15 { return &svc15{prev: p} }
func newSvc16(p *svc15) *svc16 { return &svc16{prev: p} }
func newSvc17(p *svc16) *svc17 { return &svc17{prev: p} }
func newSvc18(p *svc17) *svc18 { return &svc18{prev: p} }
func newSvc19(p *svc18) *svc19 { return &svc19{prev: p} }
func newSvc20(p *svc19) *svc20 { return &svc20{prev: p} }
func newSvc21(p *svc20) *svc21 { return &svc21{prev: p} }
func newSvc22(p *svc21) *svc22 { return &svc22{prev: p} }
func newSvc23(p *svc22) *svc23 { return &svc23{prev: p} }
func newSvc24(p *svc23) *svc24 { return &svc24{prev: p} }
func newSvc25(p *svc24) *svc25 { return &svc25{prev: p} }
func newSvc26(p *svc25) *svc26 { return &svc26{prev: p} }
func newSvc27(p *svc26) *svc27 { return &svc27{prev: p} }
func newSvc28(p *svc27) *svc28 { return &svc28{prev: p} }
func newSvc29(p *svc28) *svc29 { return &svc29{prev: p} }
func newSvc30(p *svc29) *svc30 { return &svc30{prev: p} }
func newSvc31(p *svc30) *svc31 { return &svc31{prev: p} }
func newSvc32(p *svc31) *svc32 { return &svc32{prev: p} }
func newSvc33(p *svc32) *svc33 { return &svc33{prev: p} }
func newSvc34(p *svc33) *svc34 { return &svc34{prev: p} }
func newSvc35(p *svc34) *svc35 { return &svc35{prev: p} }
func newSvc36(p *svc35) *svc36 { return &svc36{prev: p} }
func newSvc37(p *svc36) *svc37 { return &svc37{prev: p} }
func newSvc38(p *svc37) *svc38 { return &svc38{prev: p} }
func newSvc39(p *svc38) *svc39 { return &svc39{prev: p} }
func newSvc40(p *svc39) *svc40 { return &svc40{prev: p} }
func newSvc41(p *svc40) *svc41 { return &svc41{prev: p} }
func newSvc42(p *svc41) *svc42 { return &svc42{prev: p} }
func newSvc43(p *svc42) *svc43 { return &svc43{prev: p} }
func newSvc44(p *svc43) *svc44 { return &svc44{prev: p} }
func newSvc45(p *svc44) *svc45 { return &svc45{prev: p} }
func newSvc46(p *svc45) *svc46 { return &svc46{prev: p} }
func newSvc47(p *svc46) *svc47 { return &svc47{prev: p} }
func newSvc48(p *svc47) *svc48 { return &svc48{prev: p} }
func newSvc49(p *svc48) *svc49 { return &svc49{prev: p} }

func buildFifty() (*di.Container, error) {
	c := di.New()
	for _, ctor := range []any{newSvc0, newSvc1, newSvc2, newSvc3, newSvc4, newSvc5, newSvc6, newSvc7, newSvc8, newSvc9, newSvc10, newSvc11, newSvc12, newSvc13, newSvc14, newSvc15, newSvc16, newSvc17, newSvc18, newSvc19, newSvc20, newSvc21, newSvc22, newSvc23, newSvc24, newSvc25, newSvc26, newSvc27, newSvc28, newSvc29, newSvc30, newSvc31, newSvc32, newSvc33, newSvc34, newSvc35, newSvc36, newSvc37, newSvc38, newSvc39, newSvc40, newSvc41, newSvc42, newSvc43, newSvc44, newSvc45, newSvc46, newSvc47, newSvc48, newSvc49} {
		if err := c.Provide(ctor); err != nil {
			return nil, err
		}
	}
	return c, c.Build()
}

// TestStartup50Providers is the plan's budget: wiring 50 providers takes under
// 100 ms. (Measured it is a small fraction of that; the budget is generous so a
// slow CI machine does not make it flaky.)
func TestStartup50Providers(t *testing.T) {
	start := time.Now()
	c, err := buildFifty()
	if err != nil {
		t.Fatal(err)
	}
	if d := time.Since(start); d > 100*time.Millisecond {
		t.Fatalf("building 50 providers took %v, budget 100ms", d)
	} else {
		t.Logf("50 providers built in %v", d)
	}
	if _, err := di.Get[*svc49](c); err != nil {
		t.Fatal(err)
	}
}
