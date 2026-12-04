package codegentest

import (
	"encoding/json"
	"math"
	"math/big"
	"math/rand/v2"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"strings"
	"testing"
	"time"

	"github.com/Octophyn/graft/web"
)

// The contract of the generated JSON encoders: for every value, in every
// shape an endpoint can return it (value, pointer, slice element, map value),
// the envelope's bytes are those encoding/json produces, and a value
// encoding/json refuses (NaN, a year past 9999) is refused too.
func TestGeneratedEncodersMatchEncodingJSON(t *testing.T) {
	r := rand.New(rand.NewPCG(7, 11))
	values := []any{}
	for i := range 400 {
		e := randEverything(r, i)
		o := OmitFirst{A: choose(r, "", "a"), B: choose(r, 0, 5), C: r.IntN(2) == 0, D: choose(r, "", "d")}
		a := AllOmit{A: choose(r, "", "x"), B: choose(r, nil, []int{}, []int{1})}
		h := Holder{S: Stringly{N: i}, SP: choose(r, nil, &Stringly{N: -i})}
		values = append(values, e, &e, []Everything{e, randEverything(r, i+1)}, map[string]*Inner{"k": e.Ptr, "a": {N: i}}, o, a, h, &h)
	}
	values = append(values, []Everything(nil), []Everything{}, (*Everything)(nil), map[string]*Inner(nil), Linked{V: 1, Next: &Linked{V: 2}}, OddTag{Invalid: "x"})
	for i, v := range values {
		gen, genStatus := envelope(t, v, true)
		ref, refStatus := envelope(t, v, false)
		if gen != ref || genStatus != refStatus {
			t.Fatalf("value %d (%T):\ngenerated  %d %s\nreflective %d %s", i, v, genStatus, gen, refStatus, ref)
		}
	}
	// Values encoding/json refuses are refused (a 500) on both paths.
	for _, v := range []any{Everything{F64: math.NaN()}, Everything{F32: float32(math.Inf(1))}, Everything{When: time.Date(10000, 1, 1, 0, 0, 0, 0, time.UTC)}} {
		_, genStatus := envelope(t, v, true)
		_, refStatus := envelope(t, v, false)
		if genStatus != 500 || refStatus != 500 {
			t.Fatalf("%v: generated %d, reflective %d, want 500", v, genStatus, refStatus)
		}
	}
	// The generated path is the one taken.
	if gen, _ := envelope(t, OmitFirst{C: true}, true); !strings.Contains(gen, `"data":{"c":true}`) {
		t.Fatal(gen)
	}
}

func envelope(t *testing.T, v any, generated bool) (string, int) {
	t.Helper()
	web.SetCodegen(generated)
	defer web.SetCodegen(true)
	w := httptest.NewRecorder()
	web.WriteEnvelope(w, httptest.NewRequest(http.MethodGet, "/", nil), 200, web.Envelope[any]{Data: v, RequestID: "r", TraceID: "t"})
	return w.Body.String(), w.Code
}

func choose[T any](r *rand.Rand, opts ...T) T { return opts[r.IntN(len(opts))] }

var nasty = []string{"", "plain", "a\"b\\c", "\n\r\t\b\f\x00\x1f", "<&>", "  ", "bad\xff", "é漢😀", "x"}

func randEverything(r *rand.Rand, i int) Everything {
	s := func() string { return choose(r, nasty...) }
	f := func() float64 {
		return choose(r, 0, -0.0, 1.5, 1e-7, 1e21, 123456.789, -3.25e-9, math.MaxFloat64, r.NormFloat64()*math.Pow(10, float64(r.IntN(40)-20)))
	}
	zone := choose(r, time.UTC, time.FixedZone("p", 5*3600+1800), time.FixedZone("m", -7*3600))
	when := time.Date(1900+r.IntN(200), time.Month(1+r.IntN(12)), 1+r.IntN(28), r.IntN(24), r.IntN(60), r.IntN(60), r.IntN(1e9), zone)
	inner := func() *Inner {
		return choose(r, nil, &Inner{N: r.IntN(9), Opt: choose(r, nil, ptr(f())), List: choose(r, nil, []Inner2{}, []Inner2{{S: s()}, {S: s()}})})
	}
	e := Everything{
		Meta:   Meta{Version: r.IntN(5), Owner: s(), Shadow: "hidden", Tie: "gone"},
		audit:  audit{CreatedBy: s(), At: when, Tie: "gone"},
		Shadow: s(), Str: s(), Esc: s(), B: r.IntN(2) == 0,
		I8: int8(r.IntN(256) - 128), I: choose(r, 0, -1, math.MaxInt), I64: choose[int64](r, math.MinInt64, 0, 42),
		U8: uint8(r.IntN(256)), U64: choose[uint64](r, 0, math.MaxUint64), F32: float32(f()), F64: f(), C: Celsius(f()),
		Dur: time.Duration(r.Int64()), When: when, WhenP: choose(r, nil, &when),
		Bytes: choose(r, nil, []byte{}, []byte{0, 1, 2, 255}), Blob: choose(r, nil, Blob{}, Blob("blob")),
		Tags: choose(r, nil, Tags{}, Tags{s(), s()}), Ptr: inner(), PtrOmit: inner(),
		Nested:  Inner{N: i, List: []Inner2{{S: s()}}},
		Many:    choose(r, nil, []*Inner{}, []*Inner{inner(), inner()}),
		ByName:  choose(r, nil, map[string]Inner{}, map[string]Inner{s(): {N: 1}, s(): {N: 2}, "z": {}}),
		Labels:  choose(r, nil, Labels{}, Labels{s(): s(), "b": s()}),
		Counts:  choose(r, nil, map[string]int{"b": 2, "a": 1, "": 0}),
		Any:     choose[any](r, nil, s(), 3.5, []any{1, "x", nil}, map[string]any{"k": []int{1}}, Inner2{S: s()}, &Inner2{S: s()}),
		AnyOmit: choose[any](r, nil, "", 0, false),
		Color:   Color(r.IntN(9)), Colors: choose(r, nil, []Color{1, 2}),
		Addr: choose(r, netip.Addr{}, netip.MustParseAddr("10.0.0.1"), netip.MustParseAddr("::1")),
		Big:  choose(r, nil, big.NewInt(int64(r.IntN(1e6))), new(big.Int).Lsh(big.NewInt(1), 100)),
		Raw:  choose(r, nil, json.RawMessage(`{ "a" : [1, 2] }`), json.RawMessage(`"x"`)),
		Arr:  [2]int{i, -i}, Level: choose[Level](r, "", "high"), Port: Port(r.IntN(65536)),
		Matrix:  choose(r, nil, [][]string{{s()}, nil, {}}),
		Deep:    choose(r, nil, map[string][]bool{"x": {true, false}, "n": nil}),
		Skipped: "never", Dash: s(), unexported: "never", NoTag: s(), Weird: s(), Unicode: s(),
		FirstOmitOK: choose(r, "", "last"),
	}
	e.BigV.SetInt64(int64(i) * 1000003)
	return e
}

func ptr[T any](v T) *T { return &v }

// These must be generated (the build fails here otherwise), so the test above
// compares generated code, not encoding/json with itself.
var _ = []any{graftJSON_Everything, graftJSON_Inner, graftJSON_Inner2, graftJSON_OmitFirst, graftJSON_AllOmit, graftJSON_Holder}
