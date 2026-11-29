package e2e

// Messaging and the transactional outbox (graft/messaging, graft/outbox).
//
//   - A typed topic is declared once: messaging.NewTopic[NoteCreatedEvent].
//   - The note and its event are written in ONE transaction (outbox.Publish
//     inside db.Tx). A relay publishes committed events to the broker, so the
//     event exists if and only if the note does; a rolled-back batch emits
//     nothing, and a crash between "save" and "publish" cannot lose an event.
//   - A consumer builds a read model (note_index). Delivery is at-least-once,
//     so the handler is wrapped in outbox.Idempotent: the message id is stored
//     in the same transaction as the write, which turns duplicates into one
//     effect.
//   - A message the handler rejects permanently (title "poison: ...") is moved
//     to the topic's dead-letter topic with the reason, instead of blocking the
//     queue or being lost.
//   - The broker here is the in-memory one; a Kafka/NATS driver is a drop-in.

import (
	"context"
	"errors"
	"strings"
	"sync"
	"time"

	"github.com/Octophyn/graft"
	"github.com/Octophyn/graft/db"
	"github.com/Octophyn/graft/messaging"
	"github.com/Octophyn/graft/outbox"
	"github.com/Octophyn/graft/web"
)

// NoteCreatedEvent is the payload of the notes.created topic.
type NoteCreatedEvent struct {
	NoteID int64  `json:"note_id"`
	Title  string `json:"title"`
}

// NoteCreatedTopic is declared once and used by both the publisher and the consumer.
var NoteCreatedTopic = messaging.NewTopic[NoteCreatedEvent]("notes.created")

// IndexedNote is a row of the read model.
type IndexedNote struct {
	NoteID int64
	Title  string
}

// DeadLetter is a message the consumer could not process.
type DeadLetter struct {
	Topic    string `json:"topic"`
	Body     string `json:"body"`
	Error    string `json:"error"`
	Attempts string `json:"attempts"`
	Group    string `json:"group"`
}

// DeadLetters collects dead-lettered messages for the sample's endpoint.
type DeadLetters struct {
	mu    sync.Mutex
	items []DeadLetter
}

func NewDeadLetters() *DeadLetters { return &DeadLetters{} }

func (d *DeadLetters) add(m messaging.Message) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.items = append(d.items, DeadLetter{Topic: m.Topic, Body: string(m.Body), Error: m.Headers[messaging.HeaderError],
		Attempts: m.Headers[messaging.HeaderAttempts], Group: m.Headers[messaging.HeaderGroup]})
	if len(d.items) > sampleCap { // a sample app: keep the most recent
		d.items = append(d.items[:0], d.items[len(d.items)-sampleCap:]...)
	}
}

func (d *DeadLetters) list() []DeadLetter {
	d.mu.Lock()
	defer d.mu.Unlock()
	return append([]DeadLetter{}, d.items...)
}

func MessagingSampleModule() graft.Module {
	return graft.NewModule("samples-messaging",
		graft.Provide(NewDeadLetters),
		graft.Invoke(func(c *messaging.Consumers, in *outbox.Inbox, d *db.DB) {
			// The read-model consumer: exactly-once effect on top of at-least-once delivery.
			messaging.Subscribe(c, NoteCreatedTopic, "note-index",
				outbox.Idempotent(in, "note-index", func(ctx context.Context, ev NoteCreatedEvent) error {
					if strings.HasPrefix(ev.Title, "poison:") {
						return messaging.Permanent(errors.New("title is not indexable"))
					}
					ph := d.Dialect().Placeholder
					_, err := d.Exec(ctx, "INSERT INTO note_index (note_id, title) VALUES ("+ph(1)+", "+ph(2)+")", ev.NoteID, ev.Title)
					return err
				}),
				messaging.MaxAttempts(3),
				messaging.Backoff(func(attempt int) time.Duration { return time.Duration(attempt) * 100 * time.Millisecond }))

		}),
		// A collector on the dead-letter topic (in real life: an alert, or a replay tool).
		graft.Invoke(func(b messaging.Broker, dead *DeadLetters) error {
			_, err := b.Subscribe(context.Background(), messaging.SubscribeSpec{Topic: NoteCreatedTopic.DLQ(), Group: "dlq-collector", MaxInFlight: 4},
				func(_ context.Context, del messaging.Delivery) { dead.add(del.Message); _ = del.Ack() })
			return err
		}),
		graft.Invoke(func(r *web.Router, d *db.DB, dead *DeadLetters) {
			api := r.Group("/api/v1/samples")
			web.Get(api, "/note-index", web.Endpoint[web.Empty, []IndexedNote]{
				Name: "samples.note_index", Summary: "The read model built by the consumer from NoteCreated events", Tags: []string{"messaging"},
				Run: func(ctx context.Context, _ web.Empty) ([]IndexedNote, error) {
					rows, err := db.QueryAll[IndexedNote](ctx, d, "SELECT note_id, title FROM note_index ORDER BY note_id")
					if rows == nil {
						rows = []IndexedNote{}
					}
					return rows, err
				},
			})
			web.Get(api, "/dead-letters", web.Endpoint[web.Empty, []DeadLetter]{
				Name: "samples.dead_letters", Summary: "Messages the consumer gave up on, with the reason", Tags: []string{"messaging"},
				Run: func(context.Context, web.Empty) ([]DeadLetter, error) { return dead.list(), nil },
			})
		}),
	)
}
