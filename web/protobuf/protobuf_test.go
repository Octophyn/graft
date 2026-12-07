package protobuf

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"runtime"
	"strings"
	"testing"

	"google.golang.org/protobuf/encoding/protowire"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/descriptorpb"
	"google.golang.org/protobuf/types/known/structpb"
	"google.golang.org/protobuf/types/known/wrapperspb"

	"github.com/Octophyn/graft/errs"
	"github.com/Octophyn/graft/web"
)

type greetReq struct {
	Body web.Body[*wrapperspb.StringValue]
}

type plain struct {
	Name string `json:"name"`
}

func server(t *testing.T) *httptest.Server {
	t.Helper()
	r := web.NewRouter()
	Register(r)
	web.Post(r, "/greet", web.Endpoint[greetReq, *wrapperspb.StringValue]{StrictJSON: true,
		Run: func(_ context.Context, in greetReq) (*wrapperspb.StringValue, error) {
			if in.Body.Value.GetValue() == "" {
				return nil, errs.Unprocessable("NAME_REQUIRED", "a name is required").With("field", "value")
			}
			return wrapperspb.String("hello " + in.Body.Value.GetValue()), nil
		}})
	web.Post(r, "/nested", web.Endpoint[struct {
		Body web.Body[*descriptorpb.DescriptorProto]
	}, *wrapperspb.Int32Value]{StrictJSON: true, Run: func(_ context.Context, in struct {
		Body web.Body[*descriptorpb.DescriptorProto]
	}) (*wrapperspb.Int32Value, error) {
		return wrapperspb.Int32(int32(len(in.Body.Value.GetField()))), nil
	}})
	web.Get(r, "/plain", web.Endpoint[web.Empty, plain]{Run: func(context.Context, web.Empty) (plain, error) { return plain{"x"}, nil }})
	srv := httptest.NewServer(r)
	t.Cleanup(srv.Close)
	return srv
}

func do(t *testing.T, srv *httptest.Server, method, path, ct, accept string, body []byte) (*http.Response, []byte) {
	t.Helper()
	req, _ := http.NewRequest(method, srv.URL+path, bytes.NewReader(body))
	if ct != "" {
		req.Header.Set("Content-Type", ct)
	}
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

func marshal(t *testing.T, m proto.Message) []byte {
	b, err := proto.Marshal(m)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func TestEndpointSpeaksProtobuf(t *testing.T) {
	srv := server(t)
	res, body := do(t, srv, "POST", "/greet", MediaType, MediaType, marshal(t, wrapperspb.String("ada")))
	if res.StatusCode != 200 || res.Header.Get("Content-Type") != MediaType {
		t.Fatalf("%d %s %q", res.StatusCode, res.Header.Get("Content-Type"), body)
	}
	env, err := DecodeEnvelope(body)
	if err != nil || env.Status != "success" || env.Code != "OK" {
		t.Fatalf("%+v %v", env, err)
	}
	var out wrapperspb.StringValue
	if err := env.Unpack(&out); err != nil || out.GetValue() != "hello ada" {
		t.Fatalf("%v %v", out.GetValue(), err)
	}
	// The same endpoint still answers JSON.
	if res, body := do(t, srv, "POST", "/greet", MediaType, "", marshal(t, wrapperspb.String("ada"))); res.StatusCode != 200 || !strings.Contains(string(body), `"status":"success"`) {
		t.Fatalf("json: %d %s", res.StatusCode, body)
	}

	// A failure in protobuf: the code, and the details as a Value.
	res, body = do(t, srv, "POST", "/greet", MediaType, MediaType, marshal(t, wrapperspb.String("")))
	env, _ = DecodeEnvelope(body)
	if res.StatusCode != 422 || env.Status != "failure" || env.Code != "NAME_REQUIRED" {
		t.Fatalf("failure: %d %+v", res.StatusCode, env)
	}
	if v, err := env.Failure(); err != nil || v.GetStructValue().GetFields()["field"].GetStringValue() != "value" {
		t.Fatalf("details: %v %v", v, err)
	}
	if err := env.Unpack(&out); err == nil {
		t.Fatal("a failure does not unpack as the message")
	}

	// Strict: an unknown field is refused, at any depth.
	unknown := protowire.AppendString(protowire.AppendTag(marshal(t, wrapperspb.String("ada")), 9, protowire.BytesType), "x")
	if res, body := do(t, srv, "POST", "/greet", MediaType, "", unknown); res.StatusCode != 400 || !strings.Contains(string(body), "INVALID_BODY") {
		t.Fatalf("strict: %d %s", res.StatusCode, body)
	}
	nestedOK := marshal(t, &descriptorpb.DescriptorProto{Field: []*descriptorpb.FieldDescriptorProto{{Name: proto.String("a")}}})
	if res, body := do(t, srv, "POST", "/nested", MediaType, "", nestedOK); res.StatusCode != 200 || !strings.Contains(string(body), `"data":{"value":1}`) {
		t.Fatalf("nested: %d %s", res.StatusCode, body)
	}
	field := protowire.AppendVarint(protowire.AppendTag(marshal(t, &descriptorpb.FieldDescriptorProto{Name: proto.String("a")}), 99, protowire.VarintType), 1)
	nestedBad := protowire.AppendBytes(protowire.AppendTag(nil, 2, protowire.BytesType), field)
	if res, body := do(t, srv, "POST", "/nested", MediaType, "", nestedBad); res.StatusCode != 400 || !strings.Contains(string(body), `"field":"field[0]"`) {
		t.Fatalf("nested unknown: %d %s", res.StatusCode, body)
	}
	// Garbage is a 400.
	if res, body := do(t, srv, "POST", "/greet", MediaType, "", []byte{0xff, 0xff, 0xff}); res.StatusCode != 400 {
		t.Fatalf("garbage: %d %s", res.StatusCode, body)
	}

	// Only message types: a plain endpoint does not offer protobuf.
	if res, body := do(t, srv, "GET", "/plain", "", MediaType, nil); res.StatusCode != 406 {
		t.Fatalf("plain: %d %s", res.StatusCode, body)
	}
	if res, _ := do(t, srv, "GET", "/plain", "", MediaType+", application/json;q=0.5", nil); res.StatusCode != 200 || !strings.HasPrefix(res.Header.Get("Content-Type"), "application/json") {
		t.Fatalf("fallback to JSON: %d", res.StatusCode)
	}
}

func TestDocsListProtobufOnlyForMessages(t *testing.T) {
	r := web.NewRouter()
	Register(r)
	web.Post(r, "/greet", web.Endpoint[greetReq, *wrapperspb.StringValue]{Run: func(context.Context, greetReq) (*wrapperspb.StringValue, error) { return nil, nil }})
	web.Get(r, "/plain", web.Endpoint[web.Empty, plain]{Run: func(context.Context, web.Empty) (plain, error) { return plain{}, nil }})
	d := r.Describe(web.AppDoc{Name: "x"}, web.Config{})
	for _, e := range d.Endpoints {
		b, _ := json.Marshal(e)
		has := strings.Contains(string(b), MediaType)
		if (e.Path == "/greet") != has {
			t.Errorf("%s: %s", e.Path, b)
		}
	}
}

// The strict check walks a message in time and memory proportional to its
// size, however deep: a deeply nested google.protobuf.Value must not cost
// gigabytes.
func TestStrictCheckIsLinearInDepth(t *testing.T) {
	v := structpb.NewNullValue()
	for range 4900 {
		v = structpb.NewListValue(&structpb.ListValue{Values: []*structpb.Value{v}})
	}
	body, err := proto.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	var ms0, ms1 runtime.MemStats
	runtime.GC()
	runtime.ReadMemStats(&ms0)
	var dst *structpb.Value
	if err := (format{}).Decode(bytes.NewReader(body), &dst, true); err != nil {
		t.Fatal(err)
	}
	runtime.ReadMemStats(&ms1)
	if got := ms1.TotalAlloc - ms0.TotalAlloc; got > 64<<20 {
		t.Fatalf("decoding a %d-byte body allocated %d MB", len(body), got>>20)
	}
}
