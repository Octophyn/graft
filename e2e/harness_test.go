package e2e

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	healthpb "google.golang.org/grpc/health/grpc_health_v1"
	"google.golang.org/grpc/metadata"
	"google.golang.org/protobuf/types/known/emptypb"
	"google.golang.org/protobuf/types/known/wrapperspb"

	"github.com/Octophyn/graft"
	"github.com/Octophyn/graft/errs"
	"github.com/Octophyn/graft/rpc"
	"github.com/Octophyn/graft/test"
	"github.com/Octophyn/graft/web"
	"github.com/Octophyn/graft/web/ws"
)

// startHarness boots the whole test app with graft/test: in-process requests,
// no port, a throwaway database, and cleanup plus goroutine-leak checking.
func startHarness(t *testing.T, extra ...graft.Option) *test.App {
	t.Helper()
	expectDatabasesClosed(t)
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"id":7,"page":1,"kind":"b","tags":null,"since_set":false,"timeout":"5s","verbose":false,"trace":"","session":""}`))
	}))
	t.Cleanup(upstream.Close)
	opts := append(appOptions(),
		test.Config(map[string]any{
			"upstream":  map[string]any{"base_url": upstream.URL},
			"heartbeat": map[string]any{"interval": "1h"},
			"grpc":      map[string]any{"disabled": true},
			"database":  map[string]any{"dsn": "file:" + filepath.Join(t.TempDir(), "h.db") + "?_pragma=busy_timeout(5000)&_pragma=journal_mode(WAL)"},
		}))
	return test.Start(t, append(opts, extra...)...)
}

// Every parameterless GET the test app declares must answer within its own
// typed declaration: a status it lists, a body of the declared shape.
func TestE2EHonoursItsDeclaredContract(t *testing.T) {
	app := startHarness(t)
	var d web.Descriptor
	if err := json.Unmarshal(app.GET("/_graft/docs/api.json").ExpectStatus(200).Body, &d); err != nil { // a document, not an envelope
		t.Fatal(err)
	}

	checked := 0
	for _, e := range d.Endpoints {
		if e.Method != "GET" || strings.ContainsAny(e.Path, "{}") || strings.HasPrefix(e.Path, "/_graft") || e.Name == "samples.slow" || e.Stream != nil { // streams get their own test
			continue
		}
		res := app.GET(e.Path).Do()
		if problems := res.Contract(); len(problems) > 0 {
			t.Errorf("%s %s (%d): %s", e.Method, e.Path, res.Status, strings.Join(problems, "; "))
		}
		checked++
	}
	if checked < 8 {
		t.Fatalf("expected the crawl to cover the sample endpoints, covered %d", checked)
	}
	t.Logf("%d endpoints checked against their declarations", checked)
}

func TestE2EUsersThroughTheHarness(t *testing.T) {
	app := startHarness(t)
	var created User
	app.POST("/api/v1/users").JSON(map[string]string{"name": "Ada Lovelace", "email": "ada@example.com"}).
		ExpectStatus(201).ExpectContract().JSON(&created)
	var got User
	app.GET("/api/v1/users/1").ExpectStatus(200).ExpectContract().JSON(&got)
	if got.Email != "ada@example.com" {
		t.Fatalf("%+v", got)
	}
	app.GET("/api/v1/users/99").ExpectStatus(404).ExpectError("USER_NOT_FOUND").ExpectContract()
	app.POST("/api/v1/users").JSON(map[string]string{"name": "x", "email": "nope"}).ExpectStatus(422).ExpectContract()
}

func TestE2EResilienceSample(t *testing.T) {
	app := startHarness(t)
	call := func(mode string) CallResult {
		var r CallResult
		app.GET("/api/v1/samples/resilience/call").Query("mode", mode).ExpectStatus(200).ExpectContract().JSON(&r)
		return r
	}
	if r := call("ok"); r.Source != "live" || r.Attempts != 1 || r.Breaker != "closed" {
		t.Fatalf("a healthy dependency: %+v", r)
	}
	if r := call("flaky"); r.Source != "live" || r.Attempts != 2 {
		t.Fatalf("a retry hides a transient failure: %+v", r)
	}
	if r := call("slow"); r.Source != "fallback" || r.Attempts != 3 {
		t.Fatalf("each attempt times out, then the fallback answers: %+v", r)
	}
	// A dependency that is down: the breaker opens after 3 failures, then calls are not even tried.
	r := call("down")
	if r.Source != "fallback" || r.Breaker != "open" {
		t.Fatalf("%+v", r)
	}
	if r = call("down"); r.Source != "fallback" || r.Attempts != 0 || r.Breaker != "open" {
		t.Fatalf("an open circuit rejects without calling the dependency: %+v", r)
	}
	if r = call("ok"); r.Source != "fallback" || r.Attempts != 0 {
		t.Fatalf("even a healthy request is held back while the circuit is open: %+v", r)
	}

	var h HedgedResult
	app.GET("/api/v1/samples/resilience/hedged").ExpectStatus(200).ExpectContract().JSON(&h)
	if h.Value != "fast attempt" || h.Millis > 500 {
		t.Fatalf("the hedged attempt overtakes the slow one: %+v", h)
	}

	// The registry exposes breaker state to /metrics.
	app.GET("/metrics").ExpectStatus(200).ExpectBodyContains(`graft_breaker_state{name="sample-dependency"} 2`)
	app.GET("/metrics").Do().ExpectBodyContains(`graft_bulkhead_in_flight{name="sample-dependency"}`)
}

func TestE2EGrpcSample(t *testing.T) {
	app := startHarness(t)
	conn, err := test.Get[*rpc.Server](t, app).Conn()
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	greet := rpc.Call[*wrapperspb.StringValue, *wrapperspb.StringValue](conn, greeterService, "Greet")

	// a public unary call, and a typed error that crosses the wire with its code
	out, err := greet(ctx, wrapperspb.String("ada"))
	if err != nil || !strings.HasPrefix(out.Value, "hello ada at ") {
		t.Fatalf("%v %v", out, err)
	}
	if _, err := greet(ctx, wrapperspb.String("")); !errors.Is(err, errNameRequired) || errs.From(err).HTTPStatus != 400 {
		t.Fatalf("the remote error is the same typed error here: %v", err)
	}

	// a server stream
	st, err := rpc.CallServerStream[*wrapperspb.Int32Value, *wrapperspb.Int32Value](conn, greeterService, "Countdown")(ctx, wrapperspb.Int32(3))
	if err != nil {
		t.Fatal(err)
	}
	var seen []int32
	for {
		m, err := st.Recv()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		seen = append(seen, m.Value)
	}
	if fmt.Sprint(seen) != "[3 2 1]" {
		t.Fatal(seen)
	}

	// the security module authenticates gRPC calls with the same JWTs and API keys as HTTP
	whoami := rpc.Call[*emptypb.Empty, *wrapperspb.StringValue](conn, greeterService, "Whoami")
	audit := rpc.Call[*emptypb.Empty, *wrapperspb.StringValue](conn, greeterService, "Audit")
	if _, err := whoami(ctx, &emptypb.Empty{}); errs.From(err).GRPCCode != int(codes.Unauthenticated) {
		t.Fatalf("no credentials: %v", err)
	}
	token := func(user, pass string) context.Context {
		var res struct {
			AccessToken string `json:"access_token"`
		}
		app.POST("/api/v1/auth/token").JSON(map[string]string{"username": user, "password": pass}).ExpectStatus(200).JSON(&res)
		return metadata.AppendToOutgoingContext(ctx, "authorization", "Bearer "+res.AccessToken)
	}
	if out, err := whoami(token("ada", "lovelace"), &emptypb.Empty{}); err != nil || out.Value != "ada" {
		t.Fatalf("%v %v", out, err)
	}
	if _, err := audit(token("bob", "builder"), &emptypb.Empty{}); errs.From(err).GRPCCode != int(codes.PermissionDenied) {
		t.Fatalf("bob's token lacks the scope: %v", err)
	}
	keyed := metadata.AppendToOutgoingContext(ctx, "x-api-key", "demo-service-key")
	if out, err := audit(keyed, &emptypb.Empty{}); err != nil || out.Value != "audit log for reporting-service" {
		t.Fatalf("an API key (granting reports:read) works over gRPC too: %v %v", out, err)
	}
	bad := metadata.AppendToOutgoingContext(ctx, "authorization", "Bearer not-a-jwt")
	if _, err := greet2(bad, conn); errs.From(err).GRPCCode != int(codes.Unauthenticated) {
		t.Fatalf("a bad token is rejected even on a public method, as on HTTP: %v", err)
	}

	// an HTTP handler calling the gRPC service: the typed client, the same typed errors
	var res RpcGreetRes
	app.GET("/api/v1/samples/rpc/greet").Query("name", "grace").ExpectStatus(200).ExpectContract().JSON(&res)
	if res.Via != "grpc" || !strings.HasPrefix(res.Message, "hello grace at ") {
		t.Fatalf("%+v", res)
	}
	app.GET("/api/v1/samples/rpc/greet").Query("name", " ").ExpectStatus(400).ExpectError("NAME_REQUIRED") // the remote error surfaces as the same typed error

	// metrics and health are wired with no extra code
	app.GET("/metrics").Do().ExpectBodyContains(`rpc_server_handled_total{code="OK",method="Greet",service="e2e.v1.Greeter"}`)
	hres := new(healthpb.HealthCheckResponse)
	if err := conn.Invoke(ctx, "/grpc.health.v1.Health/Check", &healthpb.HealthCheckRequest{Service: greeterService}, hres); err != nil || hres.Status != healthpb.HealthCheckResponse_SERVING {
		t.Fatalf("%v %v", hres, err)
	}
}

func greet2(ctx context.Context, conn *grpc.ClientConn) (*wrapperspb.StringValue, error) {
	return rpc.Call[*wrapperspb.StringValue, *wrapperspb.StringValue](conn, greeterService, "Greet")(ctx, wrapperspb.String("x"))
}

func TestE2EServerSentEvents(t *testing.T) {
	app := startHarness(t, test.Listen())
	// a finite stream, read in-process; the contract checks every event against TickEvent
	res := app.GET("/api/v1/samples/events/ticker").Query("count", "3").Query("interval_ms", "0").ExpectStatus(200).ExpectContract()
	ev := res.Events()
	if len(ev) != 3 || ev[0].Name != "tick" || ev[0].ID != "1" || ev[2].ID != "3" || !strings.Contains(ev[1].Data, `"n":2`) {
		t.Fatalf("%+v", ev)
	}
	app.GET("/api/v1/samples/events/ticker").Query("count", "0").ExpectStatus(422).ExpectError("VALIDATION_FAILED")

	// a live feed: create a note, and the job's event arrives on the open stream
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	req, _ := http.NewRequestWithContext(ctx, "GET", app.URL()+"/api/v1/samples/events/notes", nil)
	stream, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer stream.Body.Close()
	if !strings.HasPrefix(stream.Header.Get("Content-Type"), "text/event-stream") {
		t.Fatal(stream.Header)
	}
	got := make(chan string, 1)
	go func() {
		sc := bufio.NewScanner(stream.Body)
		var name string
		for sc.Scan() {
			switch line := sc.Text(); {
			case strings.HasPrefix(line, "event: "):
				name = strings.TrimPrefix(line, "event: ")
			case strings.HasPrefix(line, "data: ") && name == "note":
				got <- strings.TrimPrefix(line, "data: ")
				return
			}
		}
	}()
	time.Sleep(100 * time.Millisecond) // let the stream open
	app.POST("/api/v1/samples/notes").JSON(map[string]string{"title": "live note"}).ExpectStatus(201)
	select {
	case data := <-got:
		if !strings.Contains(data, `"title":"live note"`) {
			t.Fatal(data)
		}
	case <-time.After(8 * time.Second):
		t.Fatal("the processed note never reached the stream")
	}
}

func TestE2EWebSocketChat(t *testing.T) {
	app := startHarness(t, test.Listen())
	ctx := context.Background()
	text := func(c *ws.Conn) ChatOut {
		var m ChatOut
		app.ReadJSON(c, &m)
		return m
	}
	ada := app.Dial("/api/v1/samples/ws/rooms/lobby?name=ada")
	if m := text(ada); m.From != "system" || m.Text != "ada joined" || m.Room != "lobby" {
		t.Fatalf("%+v", m)
	}
	bob := app.Dial("/api/v1/samples/ws/rooms/lobby?name=bob")
	if m := text(ada); m.Text != "bob joined" {
		t.Fatalf("presence reaches the others: %+v", m)
	}
	text(bob) // bob's own join notice
	other := app.Dial("/api/v1/samples/ws/rooms/elsewhere")
	text(other)

	_ = ada.WriteMessage(ctx, ws.Text, []byte(`{"text":"hello bob"}`))
	if m := text(bob); m.From != "ada" || m.Text != "hello bob" {
		t.Fatalf("%+v", m)
	}
	text(ada) // she hears herself too

	// a message that breaks the declared rule is refused to the sender; the socket stays open
	_ = ada.WriteMessage(ctx, ws.Text, []byte(`{"text":""}`))
	var violations []web.Violation
	if env := app.ReadJSON(ada, &violations); env.Status != web.StatusFailure || env.Code != "VALIDATION_FAILED" ||
		len(violations) != 1 || violations[0].Field != "text" {
		t.Fatalf("%+v %+v", env, violations)
	}
	_ = ada.WriteMessage(ctx, ws.Text, []byte(`not json`))
	if env := app.ReadJSON(ada, nil); env.Status != web.StatusFailure || env.Code != "WEBSOCKET_BAD_MESSAGE" {
		t.Fatalf("%+v", env)
	}
	_ = ada.WriteMessage(ctx, ws.Text, []byte(`{"text":"still here"}`))
	if m := text(bob); m.Text != "still here" {
		t.Fatalf("%+v", m)
	}

	// rooms are isolated, and leaving is announced
	_ = other.WriteMessage(ctx, ws.Text, []byte(`{"text":"psst"}`))
	if m := text(other); m.Text != "psst" {
		t.Fatalf("%+v", m)
	}
	_ = bob.Close(ws.CloseNormal, "bye")
	text(ada) // her own "still here"
	if m := text(ada); m.Text != "bob left" {
		t.Fatalf("%+v", m)
	}

	// the upgrade request is validated like any request
	_, res, err := ws.Dial(ctx, "ws"+strings.TrimPrefix(app.URL(), "http")+"/api/v1/samples/ws/rooms/x", ws.DialOptions{})
	if err == nil || res.StatusCode != 422 {
		t.Fatalf("a too-short room name is a normal 422: %v %v", res, err)
	}
	// and the stream endpoints are documented with their message types
	var d web.Descriptor
	if err := json.Unmarshal(app.GET("/_graft/docs/api.json").ExpectStatus(200).Body, &d); err != nil { // a document, not an envelope
		t.Fatal(err)
	}
	found := 0
	for _, e := range d.Endpoints {
		switch e.Name {
		case "samples.ws_chat":
			if e.Stream == nil || e.Stream.Kind != "websocket" || e.Stream.Receive != "ChatIn" || e.Stream.Send != "ChatOut" {
				t.Errorf("%+v", e.Stream)
			}
			found++
		case "samples.sse_notes", "samples.sse_ticker":
			if e.Stream == nil || e.Stream.Kind != "sse" {
				t.Errorf("%s: %+v", e.Name, e.Stream)
			}
			found++
		}
	}
	if found != 3 {
		t.Fatalf("found %d of the 3 streaming endpoints in the docs", found)
	}
}
