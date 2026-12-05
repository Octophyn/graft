package avro

import (
	"bytes"
	"errors"
	"runtime"
	"strings"
	"testing"
	"time"
)

// zigzag encodes n as an Avro long.
func zigzag(n int64) []byte {
	u := uint64((n << 1) ^ (n >> 63))
	var out []byte
	for u >= 0x80 {
		out = append(out, byte(u)|0x80)
		u >>= 7
	}
	return append(out, byte(u))
}

func cat(parts ...[]byte) []byte { return bytes.Join(parts, nil) }

type hostileT struct {
	IDs   []int64          `avro:"ids"`
	Tags  map[string]int64 `avro:"tags"`
	Nulls []any            `avro:"nulls"`
	Name  *string          `avro:"name"`
}

const hostileSchema = `{"type":"record","name":"H","fields":[
 {"name":"ids","type":{"type":"array","items":"long"}},
 {"name":"tags","type":{"type":"map","values":"long"}},
 {"name":"nulls","type":{"type":"array","items":"null"}},
 {"name":"name","type":["null","string"]}]}`

const nestedSchema = `{"type":"record","name":"Node","fields":[{"name":"next","type":["null","Node"]}]}`

// Crafted messages are refused before any decoding: none can make the
// consumer allocate or loop out of proportion to its size (the class of
// GO-2026-5046/5047/5048).
func TestHostileMessagesAreRefusedCheaply(t *testing.T) {
	c := MustCodec[hostileT](hostileSchema)
	empty := cat(zigzag(0), zigzag(0), zigzag(0), zigzag(0)) // a valid, empty message
	if _, err := c.Decode(empty); err != nil {
		t.Fatalf("a valid message: %v", err)
	}
	cases := map[string][]byte{
		"array claims 2^31 longs":       cat(zigzag(1<<31-1), zigzag(1)),
		"array with a huge sized block": cat(zigzag(-(1 << 40)), zigzag(1<<40)),
		"map claims 2^31 entries":       cat(zigzag(0), zigzag(1<<31-1), zigzag(1), []byte("k"), zigzag(1)),
		"a million zero-size items":     cat(zigzag(0), zigzag(0), zigzag(1_000_000), zigzag(0), zigzag(0)),
		"overflowing varint":            cat(bytes.Repeat([]byte{0xff}, 11)),
		"string longer than the input":  cat(zigzag(0), zigzag(0), zigzag(0), zigzag(1), zigzag(1<<40)),
		"union index out of range":      cat(zigzag(0), zigzag(0), zigzag(0), zigzag(7)),
		"truncated":                     {0x02},
		"trailing garbage":              append(append([]byte{}, empty...), 0x00, 0x01),
		"negative length":               cat(zigzag(0), zigzag(0), zigzag(0), zigzag(1), zigzag(-5)),
	}
	for name, b := range cases {
		var before, after runtime.MemStats
		runtime.GC()
		runtime.ReadMemStats(&before)
		start := time.Now()
		_, err := c.Decode(b)
		elapsed := time.Since(start)
		runtime.ReadMemStats(&after)
		if err == nil {
			t.Errorf("%s: accepted", name)
			continue
		}
		if grew := after.TotalAlloc - before.TotalAlloc; grew > 1<<20 {
			t.Errorf("%s: allocated %d bytes before refusing", name, grew)
		}
		if elapsed > 50*time.Millisecond {
			t.Errorf("%s: took %v", name, elapsed)
		}
	}

	deep := MustCodec[map[string]any](nestedSchema)
	var b []byte
	for range 1000 {
		b = append(b, zigzag(1)...) // "next" is a Node, a thousand times
	}
	b = append(b, zigzag(0)...)
	if _, err := deep.Decode(b); err == nil || !errors.Is(err, errMalformed) {
		t.Fatalf("nesting is bounded: %v", err)
	}
	if _, err := c.Decode(make([]byte, MaxMessageBytes+1)); err == nil || !strings.Contains(err.Error(), "larger than") {
		t.Fatalf("size cap: %v", err)
	}
}

func FuzzDecode(f *testing.F) {
	c := MustCodec[hostileT](hostileSchema)
	ok, _ := c.Encode(hostileT{IDs: []int64{1, 2}, Tags: map[string]int64{"a": 1}, Nulls: []any{nil}})
	f.Add(ok)
	f.Add([]byte{})
	f.Add(cat(zigzag(1<<31-1), zigzag(1)))
	f.Fuzz(func(t *testing.T, b []byte) {
		_, _ = c.Decode(b) // must never panic, whatever the bytes
	})
}

type kind string

type customer struct {
	Name  string `avro:"name"`
	Email *string
}

type rich struct {
	ID       int64            `avro:"id"`
	Kind     kind             `avro:"kind"`
	Price    float64          `avro:"price"`
	Qty      int32            `avro:"qty"`
	Paid     bool             `avro:"paid"`
	Note     *string          `avro:"note"`
	Customer customer         `avro:"customer"`
	Lines    []customer       `avro:"lines"`
	Meta     map[string]int64 `avro:"meta"`
	Hash     [4]byte          `avro:"hash"`
	Raw      []byte           `avro:"raw"`
	At       time.Time        `avro:"at"`
	Ignored  string           `avro:"-"`
}

const richSchema = `{"type":"record","name":"Rich","namespace":"shop","fields":[
 {"name":"id","type":"long"},
 {"name":"kind","type":{"type":"enum","name":"Kind","symbols":["retail","wholesale"]}},
 {"name":"price","type":"double"},
 {"name":"qty","type":"int"},
 {"name":"paid","type":"boolean"},
 {"name":"note","type":["null","string"],"default":null},
 {"name":"customer","type":{"type":"record","name":"Customer","fields":[
   {"name":"name","type":"string"},{"name":"email","type":["null","string"],"default":null}]}},
 {"name":"lines","type":{"type":"array","items":"Customer"}},
 {"name":"meta","type":{"type":"map","values":"long"}},
 {"name":"hash","type":{"type":"fixed","name":"Hash","size":4}},
 {"name":"raw","type":"bytes"},
 {"name":"at","type":{"type":"long","logicalType":"timestamp-millis"}}]}`

func TestMappingRoundTrip(t *testing.T) {
	c := MustCodec[rich](richSchema)
	note, email := "gift", "ada@example.com"
	at := time.Date(2026, 12, 6, 10, 30, 0, 0, time.UTC)
	in := rich{ID: 9, Kind: "wholesale", Price: 12.5, Qty: 3, Paid: true, Note: &note,
		Customer: customer{Name: "Ada", Email: &email}, Lines: []customer{{Name: "Bob"}},
		Meta: map[string]int64{"x": 1}, Hash: [4]byte{1, 2, 3, 4}, Raw: []byte("raw"), At: at, Ignored: "no"}
	b, err := c.Encode(in)
	if err != nil {
		t.Fatal(err)
	}
	out, err := c.Decode(b)
	if err != nil {
		t.Fatal(err)
	}
	if out.ID != 9 || out.Kind != "wholesale" || out.Price != 12.5 || out.Qty != 3 || !out.Paid || *out.Note != "gift" ||
		out.Customer.Name != "Ada" || *out.Customer.Email != email || len(out.Lines) != 1 || out.Lines[0].Email != nil ||
		out.Meta["x"] != 1 || out.Hash != [4]byte{1, 2, 3, 4} || string(out.Raw) != "raw" || !out.At.Equal(at) || out.Ignored != "" {
		t.Fatalf("%+v", out)
	}
	in.Kind = "unknown"
	if _, err := c.Encode(in); err == nil {
		t.Fatal("a value outside the enum is refused")
	}
}
