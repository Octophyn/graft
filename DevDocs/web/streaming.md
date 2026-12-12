# Server-Sent Events and WebSocket

Streaming endpoints are typed declarations like any other: bound, validated, authenticated and documented. Each message carries the response envelope.

Both kinds are typed endpoints and appear in the docs. The protocol package
underneath, `web/ws`, passes the Autobahn WebSocket testsuite as a server and as
a client (`make autobahn`).

## Server-Sent Events

```go
web.SSE(api, "/events/ticker", web.SSEEndpoint[TickerReq, Tick]{
	Name: "ticker", Summary: "Count to n",
	Open: func(ctx context.Context, in TickerReq) error { return nil }, // real HTTP errors before the stream starts
	Run: func(ctx context.Context, in TickerReq, send func(Tick) error) error {
		for i := 1; i <= in.Count.Value; i++ {
			if err := send(Tick{N: i}); err != nil { return err } // client gone
		}
		return nil
	},
	EventName: func(Tick) string { return "tick" },
	EventID:   func(t Tick) string { return strconv.Itoa(t.N) }, // resume via Last-Event-ID header
})
```

Also: `Heartbeat` (keep-alive, default 15s), `Retry`, `WriteTimeout` (default 10s),
`MaxConnections` (default 1000 open streams per endpoint, then 503 `TOO_MANY_CONNECTIONS`;
negative for no limit).

Each event's `data:` line is one success envelope whose `data` is the event (a string or
`[]byte` event is a JSON string):

```
id: 1
event: tick
data: {"status":"success","msg":"","code":"OK","request_id":"7f3c9a1e2b4d6f80","trace_id":"","data":{"n":1}}
```

An error returned by `Run` after the stream has opened becomes a final `event: error` whose
data is a failure envelope (`{"status":"failure","msg":"...","code":"SOURCE_DOWN",...}`);
errors before it opens (binding, auth, `Open`) are normal HTTP failure envelopes.

## WebSocket

```go
web.WebSocket(api, "/ws/rooms/{room}", web.WSEndpoint[ChatReq, ChatIn, ChatOut]{
	Name: "chat", MaxMessageBytes: 4096, Origins: []string{"https://app.example.com"},
	Run: func(ctx context.Context, in ChatReq, c *web.WSConn[ChatIn, ChatOut]) error {
		for {
			msg, err := c.Recv(ctx)           // rules on ChatIn.Fields() enforced here
			if err != nil { return nil }
			if err := c.Send(ctx, ChatOut{Text: msg.Text}); err != nil { return err }
		}
	},
})
```

The upgrade request is bound, validated and authenticated like any request (a
failure is a normal HTTP failure envelope). Same-origin only unless `Origins` is
set. Every message the server sends is a success envelope in a text frame whose
`data` is the `Out` value (only an `Out` of `[]byte` is sent as a raw binary
frame); clients send `In` as plain JSON. `c.SendError(ctx, err)` answers a bad
message with a failure envelope and keeps the socket open (see
`web.IsWSMessageProblem`). The result of `Run` becomes the close code: `nil` is
1000 and `web.WSClose{Code, Reason}` chooses; any other error is first sent as a
failure envelope message, then closes with 1007 (undecodable message), 1008 (a
4xx `*errs.Error`) or 1011 (anything else, sent as the generic `INTERNAL`). The
protocol is a dependency-free RFC 6455 implementation in `web/ws` (usable
directly with `ws.Accept`/`ws.Dial`).

Open streams and sockets are ended on shutdown (SSE ends; WebSocket clients get
1001).
