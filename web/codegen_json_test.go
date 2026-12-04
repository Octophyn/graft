package web

import (
	"bytes"
	"encoding/json"
	"math"
	"math/rand/v2"
	"testing"
	"time"
)

// stdJSON is what encoding/json writes for v with HTML escaping off.
func stdJSON(t *testing.T, v any) (string, error) {
	t.Helper()
	var b bytes.Buffer
	enc := json.NewEncoder(&b)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(v); err != nil {
		return "", err
	}
	return string(bytes.TrimSuffix(b.Bytes(), []byte("\n"))), nil
}

func TestJSONHelpersMatchEncodingJSON(t *testing.T) {
	check := func(v any, write func(*bytes.Buffer) error) {
		t.Helper()
		want, wantErr := stdJSON(t, v)
		var b bytes.Buffer
		err := write(&b)
		if (err != nil) != (wantErr != nil) {
			t.Fatalf("%#v: error %v, encoding/json %v", v, err, wantErr)
		}
		if err == nil && b.String() != want {
			t.Fatalf("%#v: %s, encoding/json %s", v, b.String(), want)
		}
	}
	strs := []string{"", "plain", "a\bb\fc\n\r\t", "\x00\x01\x1f\x7f", "<script>&</script>", "  ", "bad\xff\xfeutf8", "é漢😀", `q"b\`, "\xed\xa0\x80"}
	for _, s := range strs {
		check(s, func(b *bytes.Buffer) error { JSONString(b, s); return nil })
	}
	r := rand.New(rand.NewPCG(1, 2))
	floats := []float64{0, math.Copysign(0, -1), 1, -1, 0.1, 1e-6, 9.99999e-7, 1e20, 1e21, 1e-7, 123456789.125, math.MaxFloat64, math.SmallestNonzeroFloat64, math.NaN(), math.Inf(1), math.Inf(-1)}
	for range 2000 {
		floats = append(floats, math.Float64frombits(r.Uint64()), r.NormFloat64()*math.Pow(10, float64(r.IntN(60)-30)))
	}
	for _, f := range floats {
		check(f, func(b *bytes.Buffer) error { return JSONFloat(b, f, 64) })
		f32 := float32(f)
		check(f32, func(b *bytes.Buffer) error { return JSONFloat(b, float64(f32), 32) })
	}
	for _, i := range []int64{0, 1, -1, math.MaxInt64, math.MinInt64} {
		check(i, func(b *bytes.Buffer) error { JSONInt(b, i); return nil })
	}
	for _, u := range []uint64{0, 1, math.MaxUint64} {
		check(u, func(b *bytes.Buffer) error { JSONUint(b, u); return nil })
	}
	for _, v := range []bool{true, false} {
		check(v, func(b *bytes.Buffer) error { JSONBool(b, v); return nil })
	}
	for _, v := range [][]byte{nil, {}, {0, 1, 2, 255}, []byte("hello world!")} {
		check(v, func(b *bytes.Buffer) error { JSONBytes(b, v); return nil })
	}
	zones := []*time.Location{time.UTC, time.FixedZone("x", 5*3600+1800), time.FixedZone("y", -(9*3600 + 30*60)), time.FixedZone("big", 24*3600), time.FixedZone("sec", 3600+7)}
	times := []time.Time{{}, time.Unix(0, 0), time.Date(2026, 12, 4, 10, 30, 0, 123456000, time.UTC), time.Date(10000, 1, 1, 0, 0, 0, 0, time.UTC), time.Date(-1, 1, 1, 0, 0, 0, 0, time.UTC), time.Now()}
	for _, tm := range times {
		for _, z := range zones {
			v := tm.In(z)
			check(v, func(b *bytes.Buffer) error { return JSONTime(b, v) })
		}
	}
	check(map[string]int{"b": 1}, func(b *bytes.Buffer) error { return JSONValue(b, map[string]int{"b": 1}) })
	keys := JSONKeys(map[string]int{"b": 1, "a": 2, "B": 3, "é": 4, "": 5})
	if want := []string{"", "B", "a", "b", "é"}; len(keys) != len(want) || keys[0] != want[0] || keys[1] != want[1] || keys[2] != want[2] || keys[4] != want[4] {
		t.Fatalf("keys %q", keys)
	}
}
