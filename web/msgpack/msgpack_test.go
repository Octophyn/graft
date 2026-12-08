package msgpack

import (
	"bytes"
	"context"
	"encoding/hex"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/Octophyn/graft/web"
)

// Reference encodings from the MessagePack specification.
func TestFromJSONMatchesTheSpec(t *testing.T) {
	for js, want := range map[string]string{
		`null`: "c0", `true`: "c3", `false`: "c2",
		`0`: "00", `127`: "7f", `128`: "cc80", `256`: "cd0100", `65536`: "ce00010000", `4294967296`: "cf0000000100000000",
		`-1`: "ff", `-32`: "e0", `-33`: "d0df", `-129`: "d1ff7f", `-32769`: "d2ffff7fff", `-2147483649`: "d3ffffffff7fffffff",
		`18446744073709551615`: "cfffffffffffffffff",
		`1.5`:                  "cb3ff8000000000000",
		`"a"`:                  "a161", `[]`: "90", `{}`: "80",
		`{"a":[1,"b"]}`: "81a1619201a162",
	} {
		got, err := FromJSON([]byte(js))
		if err != nil || hex.EncodeToString(got) != want {
			t.Errorf("%s: %x %v, want %s", js, got, err, want)
		}
	}
	long := strings.Repeat("x", 40)
	if got, _ := FromJSON([]byte(`"` + long + `"`)); got[0] != 0xd9 || got[1] != 40 {
		t.Errorf("str8: %x", got[:2])
	}
	arr := "[" + strings.TrimSuffix(strings.Repeat("1,", 20), ",") + "]"
	if got, _ := FromJSON([]byte(arr)); got[0] != 0xdc {
		t.Errorf("array16: %x", got[:3])
	}
}

// Every JSON document survives the round trip, field order included.
func TestRoundTrip(t *testing.T) {
	for _, js := range []string{
		`{"status":"success","msg":"","code":"OK","data":{"id":7,"tags":["a","b"],"price":19.99,"neg":-40000,"big":9007199254740993,"nil":null,"ok":true,"nested":{"x":[{},[]]}}}`,
		`"unicode: é ✓ \u0000 \"quoted\""`,
		`[1e+21,0.000001,-0.5]`,
	} {
		mp, err := FromJSON([]byte(js))
		if err != nil {
			t.Fatal(err)
		}
		back, err := ToJSON(mp)
		if err != nil {
			t.Fatal(err)
		}
		var a, b any
		_ = json.Unmarshal([]byte(js), &a)
		_ = json.Unmarshal(back, &b)
		if ja, _ := json.Marshal(a); string(ja) != func() string { jb, _ := json.Marshal(b); return string(jb) }() {
			t.Errorf("%s\n-> %s", js, back)
		}
	}
}

func TestToJSONConvertsBinaryAndTimestamps(t *testing.T) {
	ts := time.Date(2026, 12, 6, 10, 30, 0, 500, time.UTC)
	ts64 := uint64(ts.Nanosecond())<<34 | uint64(ts.Unix())
	mp := []byte{0x83,
		0xa3, 'b', 'i', 'n', 0xc4, 3, 1, 2, 3,
		0xa2, 't', '4', 0xd6, 0xff, 0, 0, 0, 60,
		0xa2, 't', '8', 0xd7, 0xff}
	for i := 7; i >= 0; i-- {
		mp = append(mp, byte(ts64>>(8*i)))
	}
	js, err := ToJSON(mp)
	if err != nil {
		t.Fatal(err)
	}
	want := `{"bin":"AQID","t4":"1970-01-01T00:01:00Z","t8":"2026-12-06T10:30:00.0000005Z"}`
	if string(js) != want {
		t.Fatalf("%s\nwant %s", js, want)
	}
}

// Malformed or hostile input is refused without allocating what it claims.
func TestToJSONRefusesBadInput(t *testing.T) {
	deep := bytes.Repeat([]byte{0x91}, maxDepth+2)
	deep = append(deep, 0xc0)
	for name, mp := range map[string][]byte{
		"empty":       {},
		"truncated":   {0xa5, 'a'},
		"huge str":    {0xdb, 0xff, 0xff, 0xff, 0xff, 'a'},
		"huge array":  {0xdd, 0xff, 0xff, 0xff, 0xff},
		"huge map":    {0xdf, 0x7f, 0xff, 0xff, 0xff, 0xa1, 'a', 0xc0},
		"int key":     {0x81, 0x01, 0xc0},
		"nan":         {0xcb, 0x7f, 0xf8, 0, 0, 0, 0, 0, 1},
		"ext":         {0xd4, 0x05, 0x00},
		"never used":  {0xc1},
		"trailing":    {0xc0, 0xc0},
		"deep":        deep,
		"bad ts size": {0xc7, 3, 0xff, 0, 0, 0},
	} {
		if _, err := ToJSON(mp); err == nil {
			t.Errorf("%s accepted", name)
		}
	}
}

type order struct {
	Customer string   `json:"customer"`
	Total    int      `json:"total"`
	Tags     []string `json:"tags,omitempty"`
}

func (o *order) Fields() []web.Decl {
	return []web.Decl{web.Field(&o.Customer).Required(), web.Field(&o.Total).Min(1)}
}

type createReq struct {
	Body web.Body[order]
}

type created struct {
	ID       int       `json:"id"`
	Customer string    `json:"customer"`
	At       time.Time `json:"at"`
}

func server(t *testing.T) *httptest.Server {
	t.Helper()
	r := web.NewRouter()
	Register(r)
	web.Post(r, "/orders", web.Endpoint[createReq, created]{StrictJSON: true,
		Run: func(_ context.Context, in createReq) (created, error) {
			return created{ID: 7, Customer: in.Body.Value.Customer, At: time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)}, nil
		}})
	srv := httptest.NewServer(r)
	t.Cleanup(srv.Close)
	return srv
}

func call(t *testing.T, srv *httptest.Server, ct, accept string, body []byte) (*http.Response, []byte) {
	t.Helper()
	req, _ := http.NewRequest("POST", srv.URL+"/orders", bytes.NewReader(body))
	req.Header.Set("Content-Type", ct)
	if accept != "" {
		req.Header.Set("Accept", accept)
	}
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	b, _ := io.ReadAll(res.Body)
	return res, b
}

func mp(t *testing.T, js string) []byte {
	b, err := FromJSON([]byte(js))
	if err != nil {
		t.Fatal(err)
	}
	return b
}

// MessagePack in and out of a typed endpoint: the same envelope and fields as
// JSON, validation and strict mode as for JSON, failures in MessagePack.
func TestEndpointSpeaksMessagePack(t *testing.T) {
	srv := server(t)
	res, body := call(t, srv, MediaType, MediaType, mp(t, `{"customer":"ada","total":3}`))
	if res.StatusCode != 200 || res.Header.Get("Content-Type") != MediaType {
		t.Fatalf("%d %s %s", res.StatusCode, res.Header.Get("Content-Type"), body)
	}
	js, err := ToJSON(body)
	if err != nil {
		t.Fatal(err)
	}
	var env web.Envelope[created]
	if err := json.Unmarshal(js, &env); err != nil || env.Status != "success" || env.Code != "OK" || env.Data.ID != 7 || env.Data.Customer != "ada" || env.Data.At.Year() != 2026 {
		t.Fatalf("%s %v", js, err)
	}
	// The JSON answer to the same request has the same shape.
	_, jsBody := call(t, srv, "application/json", "", []byte(`{"customer":"ada","total":3}`))
	var a, b map[string]any
	_ = json.Unmarshal(jsBody, &a)
	_ = json.Unmarshal(js, &b)
	if a["data"].(map[string]any)["at"] != b["data"].(map[string]any)["at"] || len(a) != len(b) {
		t.Fatalf("json %s\nmsgpack %s", jsBody, js)
	}

	// x-msgpack is accepted; validation failures come back in MessagePack.
	res, body = call(t, srv, "application/x-msgpack", MediaType, mp(t, `{"customer":"","total":0}`))
	js, _ = ToJSON(body)
	if res.StatusCode != 422 || res.Header.Get("Content-Type") != MediaType || !strings.Contains(string(js), `"VALIDATION_FAILED"`) {
		t.Fatalf("validation: %d %s", res.StatusCode, js)
	}
	// Strict mode: an unknown field is refused, as for JSON (JSON error when not asked for MessagePack).
	res, body = call(t, srv, MediaType, "", mp(t, `{"customer":"ada","total":3,"extra":1}`))
	if res.StatusCode != 400 || !strings.Contains(string(body), `"INVALID_BODY"`) || !strings.HasPrefix(res.Header.Get("Content-Type"), "application/json") {
		t.Fatalf("strict: %d %s", res.StatusCode, body)
	}
	// A wrong type names the field.
	_, body = call(t, srv, MediaType, "", mp(t, `{"customer":"ada","total":"three"}`))
	if !strings.Contains(string(body), `"field":"total"`) {
		t.Fatalf("type error: %s", body)
	}
	// Malformed MessagePack is a 400, not a 500.
	if res, body := call(t, srv, MediaType, "", []byte{0xdb, 0xff, 0xff, 0xff, 0xff}); res.StatusCode != 400 {
		t.Fatalf("malformed: %d %s", res.StatusCode, body)
	}
	// An unknown Content-Type lists what is accepted.
	res, body = call(t, srv, "application/xml", "", []byte(`<x/>`))
	if res.StatusCode != 415 || !strings.Contains(string(body), "application/msgpack") {
		t.Fatalf("415: %d %s", res.StatusCode, body)
	}
	// Nothing acceptable: 406, in JSON.
	if res, _ := call(t, srv, "application/json", "text/csv", []byte(`{"customer":"ada","total":3}`)); res.StatusCode != 406 {
		t.Fatalf("406: %d", res.StatusCode)
	}
}

// The descriptor and the OpenAPI document list MessagePack beside JSON.
func TestDocsListTheFormat(t *testing.T) {
	r := web.NewRouter()
	Register(r)
	web.Post(r, "/orders", web.Endpoint[createReq, created]{Run: func(context.Context, createReq) (created, error) { return created{}, nil }})
	d := r.Describe(web.AppDoc{Name: "x"}, web.Config{})
	e := d.Endpoints[0]
	if len(e.Body.Formats) != 2 || e.Body.Formats[0] != MediaType || len(e.Responses[0].Formats) != 1 {
		t.Fatalf("%+v %+v", e.Body, e.Responses)
	}
	oa, _ := json.Marshal(web.BuildOpenAPI(d, web.Config{}))
	if strings.Count(string(oa), `"application/msgpack"`) < 2 {
		t.Fatalf("openapi: %s", oa)
	}
}

func FuzzToJSON(f *testing.F) {
	for _, s := range []string{`{"a":[1,-2,3.5,"x",null,true]}`, `"s"`, `[[[]]]`} {
		b, _ := FromJSON([]byte(s))
		f.Add(b)
	}
	f.Add([]byte{0xd7, 0xff, 1, 2, 3, 4, 5, 6, 7, 8})
	f.Fuzz(func(t *testing.T, b []byte) {
		js, err := ToJSON(b)
		if err != nil {
			return
		}
		if !json.Valid(js) {
			t.Fatalf("invalid JSON from %x: %s", b, js)
		}
		if _, err := FromJSON(js); err != nil {
			t.Fatalf("its JSON does not convert back: %v", err)
		}
	})
}

// Converting a deep response copies each byte once: a large leaf under many
// levels costs about its size, not its size times the depth. Anything JSON
// nests (up to encoding/json's limit) converts.
func TestFromJSONIsLinearInDepth(t *testing.T) {
	leaf := `"` + strings.Repeat("x", 1<<20) + `"`
	js := strings.Repeat("[", 500) + leaf + strings.Repeat("]", 500)
	var ms0, ms1 runtime.MemStats
	runtime.GC()
	runtime.ReadMemStats(&ms0)
	if _, err := FromJSON([]byte(js)); err != nil {
		t.Fatal(err)
	}
	runtime.ReadMemStats(&ms1)
	if got := ms1.TotalAlloc - ms0.TotalAlloc; got > 32<<20 {
		t.Fatalf("converting %d bytes allocated %d MB", len(js), got>>20)
	}
	deep := strings.Repeat("[", 2000) + "1" + strings.Repeat("]", 2000)
	mp, err := FromJSON([]byte(deep))
	if err != nil {
		t.Fatalf("2000 levels convert as they encode in JSON: %v", err)
	}
	if back, err := ToJSON(mp); err != nil || string(back) != deep {
		t.Fatalf("round trip: %v", err)
	}
}
