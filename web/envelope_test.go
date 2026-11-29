package web

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/Octophyn/graft/errs"
)

type envSignupBody struct {
	Email string `json:"email"`
	Age   int    `json:"age"`
}

func (b *envSignupBody) Fields() []Decl {
	return []Decl{Field(&b.Email).Required().Email(), Field(&b.Age).Min(18)}
}

type envSignupReq struct{ Body Body[envSignupBody] }

// The envelope has exactly these keys, in this order, on success and failure.
func TestEnvelopeShapeIsTheSameForSuccessAndFailure(t *testing.T) {
	r := defaultRouter(Config{}, slog.New(slog.NewTextHandler(io.Discard, nil)))
	Get(r, "/ok", Endpoint[Empty, rUser]{Run: func(context.Context, Empty) (rUser, error) { return rUser{1, "ada"}, nil }})
	Get(r, "/taken", Endpoint[Empty, rUser]{Run: func(context.Context, Empty) (rUser, error) {
		return rUser{}, errs.Conflict("EMAIL_TAKEN", "email already registered").With("email", "a@b.c")
	}})
	Get(r, "/none", Endpoint[Empty, Empty]{Run: func(context.Context, Empty) (Empty, error) { return Empty{}, nil }})

	keys := func(body []byte) string {
		dec := json.NewDecoder(bytes.NewReader(body))
		var out []string
		_, _ = dec.Token() // {
		for dec.More() {
			k, _ := dec.Token()
			out = append(out, k.(string))
			var skip json.RawMessage
			_ = dec.Decode(&skip)
		}
		return strings.Join(out, ",")
	}
	const want = "status,msg,code,request_id,trace_id,data"
	for path, status := range map[string]int{"/ok": 200, "/taken": 409, "/none": 200, "/missing": 404} {
		w := do(r, "GET", path, "", "X-Request-ID", "r-123")
		if w.Code != status || w.Header().Get("Content-Type") != "application/json" || keys(w.Body.Bytes()) != want {
			t.Errorf("%s: %d %q %s", path, w.Code, w.Header().Get("Content-Type"), w.Body)
		}
		var env Envelope[any]
		_ = json.Unmarshal(w.Body.Bytes(), &env)
		if env.RequestID != "r-123" {
			t.Errorf("%s: request id %q", path, env.RequestID)
		}
	}
	if w := do(r, "GET", "/ok", ""); w.Body.String() != `{"status":"success","msg":"","code":"OK","request_id":"`+graftID(w)+`","trace_id":"`+traceID(w)+`","data":{"id":1,"name":"ada"}}`+"\n" {
		t.Errorf("success: %s", w.Body)
	}
	w := do(r, "GET", "/taken", "")
	if !strings.HasPrefix(w.Body.String(), `{"status":"failure","msg":"email already registered","code":"EMAIL_TAKEN",`) ||
		!strings.HasSuffix(w.Body.String(), `"data":{"email":"a@b.c"}}`+"\n") {
		t.Errorf("failure: %s", w.Body)
	}
	if w := do(r, "GET", "/none", ""); !strings.HasSuffix(w.Body.String(), `"data":null}`+"\n") {
		t.Errorf("web.Empty: %s", w.Body)
	}
}

func graftID(w *httptest.ResponseRecorder) string { return w.Header().Get("X-Request-Id") }

func traceID(w *httptest.ResponseRecorder) string {
	var env Envelope[any]
	_ = json.Unmarshal(w.Body.Bytes(), &env)
	return env.TraceID
}

// Validation errors carry the violations, one object per field, as data.
func TestValidationErrorDataIsTheListOfViolations(t *testing.T) {
	r := NewRouter()
	Post(r, "/signup", Endpoint[envSignupReq, Empty]{Run: func(context.Context, envSignupReq) (Empty, error) { return Empty{}, nil }})
	w := do(r, "POST", "/signup", `{"email":"nope","age":3}`, "Content-Type", "application/json")
	var env Envelope[[]Violation]
	if err := json.Unmarshal(w.Body.Bytes(), &env); err != nil || w.Code != 422 || env.Status != StatusFailure || env.Code != "VALIDATION_FAILED" {
		t.Fatalf("%d %s %v", w.Code, w.Body, err)
	}
	fields := map[string]string{}
	for _, v := range env.Data {
		fields[v.Field] = v.Message
	}
	if len(env.Data) != 2 || fields["email"] == "" || fields["age"] == "" {
		t.Fatalf("%+v", env.Data)
	}
	// unparseable parameters are a list too
	Get(r, "/n/{id}", Endpoint[struct{ ID Path[int] }, Empty]{Run: func(context.Context, struct{ ID Path[int] }) (Empty, error) { return Empty{}, nil }})
	w = do(r, "GET", "/n/abc", "")
	var bad Envelope[[]Violation]
	if err := json.Unmarshal(w.Body.Bytes(), &bad); err != nil || w.Code != 400 || len(bad.Data) != 1 || bad.Data[0].Field != "id" || bad.Data[0].In != "path" {
		t.Fatalf("%d %s", w.Code, w.Body)
	}
}

func TestEnvelopeStringsAreEscapedLikeEncodingJSON(t *testing.T) {
	for _, s := range []string{"", "plain", `quote " and \ backslash`, "nl\n cr\r tab\t ctl\x01", "<html>&", "bad \xff utf8", "sep    ", "ünïcødé 😀"} {
		var buf bytes.Buffer
		appendJSONString(&buf, s)
		var want bytes.Buffer
		enc := json.NewEncoder(&want)
		enc.SetEscapeHTML(false)
		_ = enc.Encode(s)
		if buf.String()+"\n" != want.String() {
			t.Errorf("%q: got %s want %s", s, buf.String(), want.String())
		}
	}
}

func TestStatusCodes(t *testing.T) {
	for status, want := range map[int]string{404: "NOT_FOUND", 416: "REQUESTED_RANGE_NOT_SATISFIABLE", 412: "PRECONDITION_FAILED", 500: "INTERNAL_SERVER_ERROR", 599: "INTERNAL", 499: "ERROR"} {
		if got := statusCode(status); got != want {
			t.Errorf("%d: %s, want %s", status, got, want)
		}
	}
}

// A plain handler mounted with Handle, http.FileServer, http.ServeContent:
// whatever they write as an error becomes a failure envelope.
func TestForeignHandlerErrorsBecomeEnvelopes(t *testing.T) {
	r := NewRouter()
	r.HandleFunc("GET /plain", func(w http.ResponseWriter, r *http.Request) { http.Error(w, "secret stack trace", http.StatusTeapot) })
	r.HandleFunc("GET /json", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(400)
		_, _ = io.WriteString(w, `{"error":"invalid_grant"}`) // a protocol answer: left alone
	})
	r.HandleFunc("GET /fine", func(w http.ResponseWriter, r *http.Request) { _, _ = io.WriteString(w, "hello") })
	respRoute(r, "/file", File{Content: strings.NewReader("0123456789"), Name: "a.txt"}, nil)

	w := do(r, "GET", "/plain", "")
	p := problem(t, w)
	if w.Code != 418 || p.Code != "I_M_A_TEAPOT" || strings.Contains(w.Body.String(), "secret") {
		t.Fatalf("%d %s", w.Code, w.Body)
	}
	if w := do(r, "GET", "/json", ""); w.Body.String() != `{"error":"invalid_grant"}` {
		t.Fatalf("JSON a handler writes itself passes through: %s", w.Body)
	}
	if w := do(r, "GET", "/fine", ""); w.Code != 200 || w.Body.String() != "hello" {
		t.Fatalf("success passes through: %d %s", w.Code, w.Body)
	}
	w = do(r, "GET", "/file", "", "Range", "bytes=50-60")
	if p := problem(t, w); w.Code != 416 || p.Code != "REQUESTED_RANGE_NOT_SATISFIABLE" || w.Header().Get("Content-Range") != "" {
		t.Fatalf("%d %v %s", w.Code, w.Header(), w.Body)
	}
	if w := do(r, "GET", "/file", "", "Range", "bytes=2-4"); w.Code != 206 || w.Body.String() != "234" {
		t.Fatalf("ranges still work: %d %s", w.Code, w.Body)
	}
}

func TestDocsMissingFileIsAnEnvelope(t *testing.T) {
	r, _ := docsRouter(t, DocsConfig{Enabled: true})
	w := req(r, "GET", DocsPath+"/no-such-file.js", nil, nil, nil)
	if p := problem(t, w); w.Code != 404 || p.Code != "NOT_FOUND" {
		t.Fatalf("%d %s", w.Code, w.Body)
	}
}

type failingReader struct{ n int }

func (f *failingReader) Read(p []byte) (int, error) {
	if f.n > 0 {
		return 0, errors.New("upstream broke")
	}
	f.n++
	return copy(p, "partial "), nil
}

// A failure after the response has started aborts the connection: no envelope
// (or anything else) is appended to a body that is already on the wire.
func TestFailureAfterTheResponseStartedAborts(t *testing.T) {
	r := defaultRouter(Config{}, slog.New(slog.NewTextHandler(io.Discard, nil)))
	Get(r, "/stream", Endpoint[Empty, Stream]{Run: func(context.Context, Empty) (Stream, error) {
		return Stream{ContentType: "text/plain", Body: &failingReader{}}, nil
	}})
	r.HandleFunc("GET /panic", func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, "half")
		panic("late bug")
	})
	srv := httptest.NewServer(r)
	defer srv.Close()
	for _, path := range []string{"/stream", "/panic"} {
		res, err := http.Get(srv.URL + path)
		if err != nil {
			continue // aborted before the buffered headers even left: also a broken transfer
		}
		body, rerr := io.ReadAll(res.Body)
		res.Body.Close()
		if rerr == nil {
			t.Errorf("%s: the transfer must be aborted, got a complete body %q", path, body)
		}
		if strings.Contains(string(body), `"status"`) {
			t.Errorf("%s: an envelope was appended to a started body: %q", path, body)
		}
	}
}

func TestWriteDataAndWriteEnvelope(t *testing.T) {
	r := NewRouter()
	r.HandleFunc("GET /data", func(w http.ResponseWriter, r *http.Request) { WriteData(w, r, 201, map[string]int{"n": 1}) })
	r.HandleFunc("GET /down", func(w http.ResponseWriter, r *http.Request) {
		WriteEnvelope(w, r, 503, Envelope[any]{Msg: "down", Data: []string{"db"}})
	})
	if w := do(r, "GET", "/data", ""); w.Code != 201 || !strings.Contains(w.Body.String(), `"status":"success","msg":"","code":"OK"`) || !strings.Contains(w.Body.String(), `"data":{"n":1}`) {
		t.Fatalf("%d %s", w.Code, w.Body)
	}
	if w := do(r, "GET", "/down", ""); w.Code != 503 || !strings.Contains(w.Body.String(), `"status":"failure","msg":"down","code":"SERVICE_UNAVAILABLE"`) {
		t.Fatalf("%d %s", w.Code, w.Body)
	}
}

func TestMsgFieldsOfTheResponseVocabulary(t *testing.T) {
	r := NewRouter()
	respRoute(r, "/created", Created[rUser]{Body: rUser{1, "ada"}, Msg: "user created"}, nil)
	respRoute(r, "/deleted", NoContent{Msg: "user deleted"}, nil)
	if w := get(t, r, "GET", "/created"); w.Code != 201 || !strings.Contains(w.Body.String(), `"msg":"user created"`) {
		t.Fatalf("%d %s", w.Code, w.Body)
	}
	if w := get(t, r, "GET", "/deleted"); w.Code != 200 || !strings.Contains(w.Body.String(), `"msg":"user deleted"`) {
		t.Fatalf("%d %s", w.Code, w.Body)
	}
}

func TestEncodeFailureIsAnInternalEnvelope(t *testing.T) {
	r := NewRouter()
	Get(r, "/bad", Endpoint[Empty, map[string]any]{Run: func(context.Context, Empty) (map[string]any, error) {
		return map[string]any{"f": func() {}}, nil
	}})
	w := do(r, "GET", "/bad", "")
	if p := problem(t, w); w.Code != 500 || p.Code != "INTERNAL" || p.Msg != "internal error" {
		t.Fatalf("%d %s", w.Code, w.Body)
	}
}
