// Package outbox publishes messages reliably from database transactions.
//
// The problem: "save the order, then publish OrderCreated" can fail between the
// two steps and leave them inconsistent. The outbox fixes it by writing the
// event to a table in the same transaction as your data. A relay then publishes
// the committed rows to the broker, so the event exists if and only if the data
// does.
//
//	err := db.Tx(ctx, func(ctx context.Context) error {
//	    if err := orders.Insert(ctx, &o); err != nil { return err }
//	    return outbox.Publish(ctx, ob, OrderCreated, Created{ID: o.ID})
//	})
//
// Delivery is at-least-once: a crash between publishing and marking a row
// published sends it again, with the same message id. Consumers deduplicate on
// that id: see Inbox.
package outbox

import (
	"context"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"strings"
	"time"

	"github.com/Octophyn/graft"
	"github.com/Octophyn/graft/db"
	"github.com/Octophyn/graft/messaging"
)

const outboxDDL = `CREATE TABLE IF NOT EXISTS graft_outbox (
	id           VARCHAR(64)  PRIMARY KEY,
	topic        VARCHAR(255) NOT NULL,
	msg_key      VARCHAR(255) NOT NULL,
	headers      TEXT         NOT NULL,
	body         TEXT         NOT NULL,
	created_at   TIMESTAMP    NOT NULL,
	published_at TIMESTAMP,
	attempts     INTEGER      NOT NULL DEFAULT 0,
	last_error   TEXT
)`

const (
	outboxIndexDDL = `CREATE INDEX IF NOT EXISTS graft_outbox_pending ON graft_outbox (published_at, created_at)`
	inboxDDL       = `CREATE TABLE IF NOT EXISTS graft_inbox (
	consumer     VARCHAR(128) NOT NULL,
	message_id   VARCHAR(64)  NOT NULL,
	processed_at TIMESTAMP    NOT NULL,
	PRIMARY KEY (consumer, message_id)
)`
	leaseDDL = `CREATE TABLE IF NOT EXISTS graft_leases (
	name       VARCHAR(128) PRIMARY KEY,
	holder     VARCHAR(128) NOT NULL,
	expires_at TIMESTAMP    NOT NULL
)`
)

// ErrNoTransaction is returned by Publish outside db.Tx when RequireTransaction is on.
var ErrNoTransaction = errors.New("outbox: Publish must run inside db.Tx, so the message is committed together with your data")

// Outbox writes messages to the outbox table.
type Outbox struct {
	d     *db.DB
	cfg   Config
	log   *slog.Logger
	now   func() time.Time
	mysql bool // MySQL spells upserts and some column types differently
}

// New builds the Outbox, on Postgres, MySQL or SQLite.
func New(d *db.DB, cfg Config, log *slog.Logger) (*Outbox, error) {
	name := d.Dialect().Name()
	if err := checkDialect(name); err != nil {
		return nil, err
	}
	return &Outbox{d: d, cfg: cfg, log: log, now: func() time.Time { return time.Now().UTC() }, mysql: name == "mysql"}, nil
}

// checkDialect rejects databases whose SQL the outbox does not speak.
func checkDialect(name string) error {
	switch name {
	case "postgres", "sqlite", "mysql":
		return nil
	}
	return fmt.Errorf("outbox: the %s dialect is not supported (supported: postgres, mysql and sqlite)", name)
}

// Start creates the tables when auto_migrate is on.
func (o *Outbox) Start(ctx context.Context) error {
	ctx = graft.Untraced(ctx)
	if !o.cfg.AutoMigrate {
		return nil
	}
	for _, ddl := range []string{o.types(outboxDDL), o.types(inboxDDL), o.types(leaseDDL)} {
		// Instances starting together race on CREATE TABLE IF NOT EXISTS
		// (Postgres can fail one with a duplicate key on its catalog): a
		// failure is fine if the table exists afterwards.
		if _, err := o.d.Exec(ctx, ddl); err != nil && !o.tableExists(ctx, ddl) {
			return fmt.Errorf("outbox: creating tables: %w", err)
		}
	}
	if err := o.createIndex(ctx); err != nil {
		if ok, _ := o.indexExists(ctx); !ok {
			return fmt.Errorf("outbox: creating tables: %w", err)
		}
	}
	return nil
}

// tableExists reports whether the table a CREATE TABLE statement creates exists.
func (o *Outbox) tableExists(ctx context.Context, ddl string) bool {
	name := strings.Fields(strings.TrimPrefix(ddl, "CREATE TABLE IF NOT EXISTS "))[0]
	_, err := o.d.Exec(ctx, "SELECT 1 FROM "+name+" WHERE 1 = 0")
	return err == nil
}

// indexExists reports whether the relay's index exists.
func (o *Outbox) indexExists(ctx context.Context) (bool, error) {
	var stmt string
	switch o.d.Dialect().Name() {
	case "mysql":
		stmt = "SELECT COUNT(*) FROM information_schema.statistics WHERE table_schema = DATABASE() AND table_name = 'graft_outbox' AND index_name = 'graft_outbox_pending'"
	case "postgres":
		stmt = "SELECT COUNT(*) FROM pg_indexes WHERE schemaname = current_schema() AND indexname = 'graft_outbox_pending'"
	default:
		stmt = "SELECT COUNT(*) FROM sqlite_master WHERE type = 'index' AND name = 'graft_outbox_pending'"
	}
	var n int
	err := o.d.QueryRow(ctx, stmt).Scan(&n)
	return err == nil && n > 0, err
}

// types adapts the DDL to MySQL: TEXT holds only 64 KB there (a message body
// can be larger), and TIMESTAMP keeps whole seconds in the session's time
// zone, where the relay needs microseconds in UTC to keep publish order.
func (o *Outbox) types(ddl string) string {
	if !o.mysql {
		return ddl
	}
	return strings.NewReplacer(" TEXT ", " LONGTEXT ", " TEXT\n", " LONGTEXT\n", " TIMESTAMP ", " DATETIME(6) ", " TIMESTAMP,", " DATETIME(6) NULL,").Replace(ddl)
}

// createIndex creates the relay's index; MySQL has no CREATE INDEX IF NOT EXISTS.
func (o *Outbox) createIndex(ctx context.Context) error {
	if !o.mysql {
		_, err := o.d.Exec(ctx, outboxIndexDDL)
		return err
	}
	if ok, err := o.indexExists(ctx); err != nil || ok {
		return err
	}
	_, err := o.d.Exec(ctx, "CREATE INDEX graft_outbox_pending ON graft_outbox (published_at, created_at)")
	return err
}

// ignoreDuplicate ends an INSERT so that a row whose key already exists is
// left alone and counts as 0 rows affected. On MySQL that is a no-op update
// rather than INSERT IGNORE, which would also hide unrelated errors.
func (o *Outbox) ignoreDuplicate(keys ...string) string {
	if o.mysql {
		return " ON DUPLICATE KEY UPDATE " + keys[0] + " = " + keys[0]
	}
	return " ON CONFLICT (" + strings.Join(keys, ", ") + ") DO NOTHING"
}

func (o *Outbox) ph(n int) string { return o.d.Dialect().Placeholder(n) }

func (o *Outbox) phs(from, count int) string {
	out := make([]string, count)
	for i := range out {
		out[i] = o.ph(from + i)
	}
	return strings.Join(out, ", ")
}

// Publish stores the message for topic in the outbox, as part of the
// transaction in ctx. The relay publishes it once that transaction commits; if
// it rolls back the message never exists.
//
// Giving the same messaging.WithID twice stores the message once.
func Publish[T any](ctx context.Context, o *Outbox, t messaging.Topic[T], v T, opts ...messaging.PublishOption) error {
	msg, err := t.Message(ctx, v, opts...)
	if err != nil {
		return err
	}
	return o.Add(ctx, msg)
}

// Add stores an already built message (see Topic.Message).
func (o *Outbox) Add(ctx context.Context, msg messaging.Message) error {
	if o.cfg.RequireTransaction && !db.InTx(ctx) {
		return ErrNoTransaction
	}
	id := msg.Headers[messaging.HeaderID]
	if id == "" {
		return errors.New("outbox: message has no id (build it with Topic.Message)")
	}
	headers, err := json.Marshal(msg.Headers)
	if err != nil {
		return err
	}
	_, err = o.d.Exec(ctx, "INSERT INTO graft_outbox (id, topic, msg_key, headers, body, created_at, attempts) VALUES ("+o.phs(1, 7)+")"+o.ignoreDuplicate("id"),
		id, msg.Topic, msg.Key, string(headers), base64.StdEncoding.EncodeToString(msg.Body), o.now(), 0)
	if err != nil {
		return fmt.Errorf("outbox: storing message for %s: %w", msg.Topic, err)
	}
	return nil
}

// row is a stored message.
type row struct {
	ID        string
	Topic     string
	MsgKey    string
	Headers   string
	Body      string
	CreatedAt time.Time
	Attempts  int
}

func (r row) message() (messaging.Message, error) {
	var h map[string]string
	if err := json.Unmarshal([]byte(r.Headers), &h); err != nil {
		return messaging.Message{}, fmt.Errorf("row %s: bad headers: %w", r.ID, err)
	}
	body, err := base64.StdEncoding.DecodeString(r.Body)
	if err != nil {
		return messaging.Message{}, fmt.Errorf("row %s: bad body: %w", r.ID, err)
	}
	return messaging.Message{Topic: r.Topic, Key: r.MsgKey, Headers: h, Body: body}, nil
}

// live is the condition for rows the relay still tries (not parked), with its
// placeholder at position n; liveArg is its argument.
func (o *Outbox) live(n int) string { return "(attempts < " + o.ph(n) + ")" }
func (o *Outbox) liveArg() int {
	if o.cfg.MaxAttempts <= 0 {
		return math.MaxInt32
	}
	return o.cfg.MaxAttempts
}

// Parked returns how many messages were given up on after MaxAttempts.
func (o *Outbox) Parked(ctx context.Context) (int, error) {
	type agg struct{ N int }
	a, err := db.QueryOne[agg](ctx, o.d, "SELECT COUNT(*) AS n FROM graft_outbox WHERE published_at IS NULL AND NOT "+o.live(1), o.liveArg())
	return a.N, err
}

// Pending returns how many messages are waiting to be published, and the age of
// the oldest. Parked messages (see Config.MaxAttempts) are not counted.
func (o *Outbox) Pending(ctx context.Context) (n int, oldest time.Duration, err error) {
	type agg struct {
		N      int
		Oldest sql.NullTime
	}
	a, err := db.QueryOne[agg](ctx, o.d, "SELECT COUNT(*) AS n, MIN(created_at) AS oldest FROM graft_outbox WHERE published_at IS NULL AND "+o.live(1), o.liveArg())
	if err != nil {
		return 0, 0, err
	}
	if a.Oldest.Valid {
		oldest = o.now().Sub(a.Oldest.Time)
	}
	return a.N, oldest, nil
}
