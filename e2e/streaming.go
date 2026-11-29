package e2e

// Streaming, Server-Sent Events and WebSocket.
//
// Both are typed endpoints like any other: the request is bound and validated
// before the stream or the socket starts (so a bad parameter or a missing login
// is a normal HTTP error), messages are typed Go values, and both appear in
// Graft Docs with their message types.
//
//   - web.SSE: the server pushes events to a browser's EventSource or to curl.
//     Idle streams get keep-alive comments; Last-Event-ID can resume.
//   - web.WebSocket: two-way typed messages. Rules declared on the incoming
//     message type (Fields()) are enforced by Recv. Browsers cannot set an
//     Authorization header, so real apps authenticate with a cookie or a token
//     the request type reads from the query.
//
// Open streams and sockets are ended for you when the server shuts down
// (SSE just ends, WebSocket clients get 1001 "going away").

import (
	"context"
	"sync"
	"time"

	"github.com/Octophyn/graft"
	"github.com/Octophyn/graft/web"
)

// ---- SSE

type TickEvent struct {
	N  int       `json:"n"`
	At time.Time `json:"at"`
}

type TickerReq struct {
	Count      web.Query[int]
	IntervalMS web.Query[int]
}

func (r *TickerReq) Fields() []web.Decl {
	return []web.Decl{
		web.QueryParam(&r.Count).Default(5).Range(1, 1000).Doc("How many ticks to send, then the stream ends"),
		web.QueryParam(&r.IntervalMS).Name("interval_ms").Default(200).Range(0, 10000).Doc("Pause between ticks"),
	}
}

// ---- WebSocket chat

// ChatIn is what a client sends. The rules are enforced for every message.
type ChatIn struct {
	Text string `json:"text"`
}

func (m *ChatIn) Fields() []web.Decl {
	return []web.Decl{web.Field(&m.Text).Required().MaxLen(200).Doc("The message")}
}

// ChatOut is what the server sends: chat messages and presence notices.
type ChatOut struct {
	Room string    `json:"room"`
	From string    `json:"from"`
	Text string    `json:"text"`
	At   time.Time `json:"at"`
}

type ChatReq struct {
	Room web.Path[string]
	Name web.Query[string]
}

func (r *ChatReq) Fields() []web.Decl {
	return []web.Decl{
		web.PathParam(&r.Room).MinLen(2).MaxLen(30).Doc("Room name"),
		web.QueryParam(&r.Name).Default("guest").MaxLen(20).Doc("Display name"),
	}
}

// ChatHub fans messages out to the members of each room.
type ChatHub struct {
	mu    sync.Mutex
	rooms map[string]map[*chatMember]struct{}
}

type chatMember struct{ out chan ChatOut }

func NewChatHub() *ChatHub { return &ChatHub{rooms: map[string]map[*chatMember]struct{}{}} }

func (h *ChatHub) join(room string) *chatMember {
	m := &chatMember{out: make(chan ChatOut, 64)}
	h.mu.Lock()
	if h.rooms[room] == nil {
		h.rooms[room] = map[*chatMember]struct{}{}
	}
	h.rooms[room][m] = struct{}{}
	h.mu.Unlock()
	return m
}

func (h *ChatHub) leave(room string, m *chatMember) {
	h.mu.Lock()
	delete(h.rooms[room], m)
	if len(h.rooms[room]) == 0 {
		delete(h.rooms, room)
	}
	h.mu.Unlock()
}

// say delivers to every member; one whose queue is full (a stuck client) misses
// the message rather than slowing the room down.
func (h *ChatHub) say(msg ChatOut) {
	h.mu.Lock()
	defer h.mu.Unlock()
	for m := range h.rooms[msg.Room] {
		select {
		case m.out <- msg:
		default:
		}
	}
}

func StreamingSampleModule() graft.Module {
	return graft.NewModule("samples-streaming",
		graft.Provide(NewChatHub),
		graft.Invoke(func(r *web.Router, events *NoteEvents, hub *ChatHub) {
			api := r.Group("/api/v1/samples")
			tags := []string{"samples", "streaming"}

			web.SSE(api, "/events/ticker", web.SSEEndpoint[TickerReq, TickEvent]{
				Name: "samples.sse_ticker", Summary: "A finite stream of ticks (Server-Sent Events)", Tags: tags,
				EventName: func(TickEvent) string { return "tick" },
				EventID:   func(e TickEvent) string { return itoa(e.N) },
				Run: func(ctx context.Context, in TickerReq, send func(TickEvent) error) error {
					for i := 1; i <= in.Count.Value; i++ {
						if err := send(TickEvent{N: i, At: time.Now().UTC()}); err != nil {
							return err // the client went away
						}
						select {
						case <-ctx.Done():
							return nil
						case <-time.After(time.Duration(in.IntervalMS.Value) * time.Millisecond):
						}
					}
					return nil
				},
			})

			// A live feed of what the background job processes: create a note and
			// its event arrives here a moment later.
			web.SSE(api, "/events/notes", web.SSEEndpoint[web.Empty, NoteEvent]{
				Name: "samples.sse_notes", Summary: "Live feed of processed note events", Tags: tags,
				EventName: func(NoteEvent) string { return "note" },
				EventID:   func(e NoteEvent) string { return itoa(int(e.NoteID)) },
				Run: func(ctx context.Context, _ web.Empty, send func(NoteEvent) error) error {
					feed, cancel := events.subscribe()
					defer cancel()
					for {
						select {
						case <-ctx.Done():
							return nil
						case ev := <-feed:
							if err := send(ev); err != nil {
								return err
							}
						}
					}
				},
			})

			web.WebSocket(api, "/ws/rooms/{room}", web.WSEndpoint[ChatReq, ChatIn, ChatOut]{
				Name: "samples.ws_chat", Summary: "Multi-room chat over WebSocket", Tags: tags,
				MaxMessageBytes: 4096,
				Run: func(ctx context.Context, in ChatReq, c *web.WSConn[ChatIn, ChatOut]) error {
					room, name := in.Room.Value, in.Name.Value
					me := hub.join(room)
					defer hub.leave(room, me)
					hub.say(ChatOut{Room: room, From: "system", Text: name + " joined", At: time.Now().UTC()})
					defer hub.say(ChatOut{Room: room, From: "system", Text: name + " left", At: time.Now().UTC()})

					wctx, stop := context.WithCancel(ctx)
					defer stop()
					go func() { // deliver what the room says to this client
						for {
							select {
							case <-wctx.Done():
								return
							case msg := <-me.out:
								if c.Send(wctx, msg) != nil {
									return
								}
							}
						}
					}()
					for {
						msg, err := c.Recv(ctx)
						switch {
						case err == nil:
							hub.say(ChatOut{Room: room, From: name, Text: msg.Text, At: time.Now().UTC()})
						case web.IsWSMessageProblem(err): // bad JSON or a broken rule: tell the sender (a failure envelope), keep the socket
							_ = c.SendError(ctx, err)
						default:
							return err // the client closed, or the connection failed
						}
					}
				},
			})
		}),
	)
}
