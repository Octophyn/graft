package codegentest

import (
	"context"
	"encoding/json"
	"math/big"
	"net/netip"
	"time"
)

// Response types that exercise every rule of the generated JSON encoders.
// The conformance test encodes many values of each with the generated code
// and with encoding/json and requires the same bytes.

// Color has its own MarshalText: encoded by encoding/json wherever it appears.
type Color int

// MarshalText implements encoding.TextMarshaler.
func (c Color) MarshalText() ([]byte, error) {
	return []byte([]string{"red", "green", "blue"}[c%3]), nil
}

// Celsius is a defined float type.
type Celsius float32

// Blob is a defined byte slice (base64).
type Blob []byte

// Labels is a defined map type.
type Labels map[string]string

// Meta is embedded and its fields promoted.
type Meta struct {
	Version int    `json:"version"`
	Owner   string `json:"owner,omitempty"`
	Shadow  string // hidden by Everything.Shadow (shallower)
	Tie     string // two at the same depth, neither tagged: both vanish
}

// audit is unexported but embedded: its exported fields are still promoted.
type audit struct {
	CreatedBy string    `json:"created_by"`
	At        time.Time `json:"at"`
	Tie       string
}

// Inner is a nested struct.
type Inner struct {
	N    int      `json:"n"`
	Opt  *float64 `json:"opt,omitempty"`
	List []Inner2 `json:"list"`
}

// Inner2 is nested two levels down.
type Inner2 struct {
	S string `json:"s"`
}

// Everything covers the field kinds, tags and omitempty.
type Everything struct {
	Meta
	audit
	Shadow      string            `json:"Shadow"`
	Str         string            `json:"str"`
	Esc         string            `json:"esc,omitempty"`
	B           bool              `json:"b,omitempty"`
	I8          int8              `json:"i8"`
	I           int               `json:"i,omitempty"`
	I64         int64             `json:"i64"`
	U8          uint8             `json:"u8"`
	U64         uint64            `json:"u64,omitempty"`
	F32         float32           `json:"f32"`
	F64         float64           `json:"f64,omitempty"`
	C           Celsius           `json:"c"`
	Dur         time.Duration     `json:"dur"`
	When        time.Time         `json:"when"`
	WhenP       *time.Time        `json:"when_p,omitempty"`
	Bytes       []byte            `json:"bytes"`
	Blob        Blob              `json:"blob,omitempty"`
	Tags        Tags              `json:"tags"`
	Ptr         *Inner            `json:"ptr"`
	PtrOmit     *Inner            `json:"ptr_omit,omitempty"`
	Nested      Inner             `json:"nested"`
	Many        []*Inner          `json:"many"`
	ByName      map[string]Inner  `json:"by_name"`
	Labels      Labels            `json:"labels,omitempty"`
	Counts      map[string]int    `json:"counts"`
	Any         any               `json:"any"`
	AnyOmit     any               `json:"any_omit,omitempty"`
	Color       Color             `json:"color"`
	Colors      []Color           `json:"colors"`
	Addr        netip.Addr        `json:"addr"`
	Big         *big.Int          `json:"big"`
	BigV        big.Int           `json:"big_v"` // its MarshalJSON has a pointer receiver: used only when addressable
	Raw         json.RawMessage   `json:"raw"`
	Arr         [2]int            `json:"arr"`
	Level       Level             `json:"level,omitempty"`
	Port        Port              `json:"port"`
	Matrix      [][]string        `json:"matrix"`
	Deep        map[string][]bool `json:"deep"`
	Skipped     string            `json:"-"`
	Dash        string            `json:"-,"`
	unexported  string
	NoTag       string
	Weird       string `json:"!#$%&()*+-./:;<=>?@[]^_{|}~ x"`
	Unicode     string `json:"名前"`
	FirstOmitOK string `json:"z_last,omitempty"`
}

// OmitFirst starts with fields that may be left out: the commas are decided
// at run time.
type OmitFirst struct {
	A string `json:"a,omitempty"`
	B int    `json:"b,omitempty"`
	C bool   `json:"c"`
	D string `json:"d,omitempty"`
}

// AllOmit may encode as {}.
type AllOmit struct {
	A string `json:"a,omitempty"`
	B []int  `json:"b,omitempty"`
}

// Stringly uses `,string`: it stays on encoding/json.
type Stringly struct {
	N int `json:"n,string"`
}

// Holder refers to a type the generator leaves to encoding/json.
type Holder struct {
	S  Stringly  `json:"s"`
	SP *Stringly `json:"sp"`
}

// OddTag has a json name encoding/json's versions have parsed differently: it
// stays on encoding/json.
type OddTag struct {
	Invalid string `json:"in\"valid"`
}

// Linked is recursive: it stays on encoding/json.
type Linked struct {
	V    int     `json:"v"`
	Next *Linked `json:"next"`
}

// The handlers below make these the package's response types.

func getEverything(context.Context, SmallReq) (Everything, error)        { return Everything{}, nil }
func getEverythingPtr(context.Context, SmallReq) (*Everything, error)    { return nil, nil }
func listEverything(context.Context, SmallReq) ([]Everything, error)     { return nil, nil }
func mapEverything(context.Context, SmallReq) (map[string]*Inner, error) { return nil, nil }
func getOmitFirst(context.Context, SmallReq) (OmitFirst, error)          { return OmitFirst{}, nil }
func getAllOmit(context.Context, SmallReq) (AllOmit, error)              { return AllOmit{}, nil }
func getHolder(context.Context, SmallReq) (Holder, error)                { return Holder{}, nil }
func getStringly(context.Context, SmallReq) (Stringly, error)            { return Stringly{}, nil }
func getOddTag(context.Context, SmallReq) (OddTag, error)                { return OddTag{}, nil }
func getLinked(context.Context, SmallReq) (Linked, error)                { return Linked{}, nil }

var _ = []any{getEverything, getEverythingPtr, listEverything, mapEverything, getOmitFirst, getAllOmit, getHolder, getStringly, getLinked, getOddTag}
