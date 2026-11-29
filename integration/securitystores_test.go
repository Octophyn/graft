package integration

// SQL implementations of the security module's store interfaces, checked with
// security/storetest against real Postgres and MySQL. They prove that the
// interfaces can be implemented on a shared database (with Touch, Rotate and
// Consume atomic as their contracts require) and serve as reference code for
// applications that keep sessions and remembered logins in their own database.

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/Octophyn/graft/db"
	"github.com/Octophyn/graft/security"
	"github.com/Octophyn/graft/security/storetest"
)

type sqlStores struct {
	d     *db.DB
	table string
}

// q fills in the table name and turns each ? into the dialect's placeholder.
func (s sqlStores) q(query string) string {
	var b strings.Builder
	n := 0
	for _, c := range strings.ReplaceAll(query, "{t}", s.table) {
		if c == '?' {
			n++
			b.WriteString(s.d.Dialect().Placeholder(n))
			continue
		}
		b.WriteRune(c)
	}
	return b.String()
}

func utc(t time.Time) time.Time { return t.UTC() }

// ---- sessions

type sqlSessionStore struct{ sqlStores }

type sessionBody struct {
	Roles, Scopes []string
	Claims        map[string]any
	CSRF          string
}

func (s sqlSessionStore) Load(ctx context.Context, key string) (security.SessionData, bool, error) {
	var body string
	var d security.SessionData
	err := s.d.QueryRow(ctx, s.q("SELECT subject, body, created, last_seen FROM {t} WHERE k = ? AND expires > ?"), key, utc(time.Now())).
		Scan(&d.Subject, &body, &d.Created, &d.LastSeen)
	if errors.Is(err, sql.ErrNoRows) {
		return security.SessionData{}, false, nil
	}
	if err != nil {
		return security.SessionData{}, false, err
	}
	var b sessionBody
	if err := json.Unmarshal([]byte(body), &b); err != nil {
		return security.SessionData{}, false, err
	}
	d.Roles, d.Scopes, d.Claims, d.CSRF = b.Roles, b.Scopes, b.Claims, b.CSRF
	return d, true, nil
}

func (s sqlSessionStore) Save(ctx context.Context, key string, d security.SessionData, ttl time.Duration) error {
	body, err := json.Marshal(sessionBody{d.Roles, d.Scopes, d.Claims, d.CSRF})
	if err != nil {
		return err
	}
	// One upsert, not DELETE then INSERT: two saves of one key at once would
	// race to the INSERT and one would fail on the primary key.
	upsert := " ON CONFLICT (k) DO UPDATE SET subject = EXCLUDED.subject, body = EXCLUDED.body, created = EXCLUDED.created," +
		" last_seen = EXCLUDED.last_seen, expires = EXCLUDED.expires"
	if s.d.Dialect().Name() == "mysql" {
		upsert = " ON DUPLICATE KEY UPDATE subject = VALUES(subject), body = VALUES(body), created = VALUES(created)," +
			" last_seen = VALUES(last_seen), expires = VALUES(expires)"
	}
	_, err = s.d.Exec(ctx, s.q("INSERT INTO {t} (k, subject, body, created, last_seen, expires) VALUES (?, ?, ?, ?, ?, ?)"+upsert),
		key, d.Subject, string(body), utc(d.Created), utc(d.LastSeen), utc(time.Now().Add(ttl)))
	return err
}

// Touch is one conditional UPDATE: a deleted or expired row is not revived.
func (s sqlSessionStore) Touch(ctx context.Context, key string, lastSeen time.Time, ttl time.Duration) error {
	now := time.Now()
	_, err := s.d.Exec(ctx, s.q("UPDATE {t} SET last_seen = ?, expires = ? WHERE k = ? AND expires > ?"), utc(lastSeen), utc(now.Add(ttl)), key, utc(now))
	return err
}

func (s sqlSessionStore) Delete(ctx context.Context, key string) error {
	_, err := s.d.Exec(ctx, s.q("DELETE FROM {t} WHERE k = ?"), key)
	return err
}

func (s sqlSessionStore) SessionsOf(ctx context.Context, subject string) ([]security.SessionInfo, error) {
	rows, err := s.d.Query(ctx, s.q("SELECT k, created FROM {t} WHERE subject = ? AND expires > ?"), subject, utc(time.Now()))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []security.SessionInfo
	for rows.Next() {
		var i security.SessionInfo
		if err := rows.Scan(&i.Key, &i.Created); err != nil {
			return nil, err
		}
		out = append(out, i)
	}
	return out, rows.Err()
}

// ---- remember-me

type sqlRememberStore struct{ sqlStores }

func (s sqlRememberStore) Load(ctx context.Context, series string) (security.RememberToken, bool, error) {
	var t security.RememberToken
	err := s.d.QueryRow(ctx, s.q("SELECT subject, hash, prev_hash, created, rotated, expires FROM {t} WHERE series = ?"), series).
		Scan(&t.Subject, &t.Hash, &t.PrevHash, &t.Created, &t.Rotated, &t.Expires)
	if errors.Is(err, sql.ErrNoRows) {
		return security.RememberToken{}, false, nil
	}
	return t, err == nil, err
}

func (s sqlRememberStore) Save(ctx context.Context, series string, t security.RememberToken) error {
	_, err := s.d.Exec(ctx, s.q("INSERT INTO {t} (series, subject, hash, prev_hash, created, rotated, expires) VALUES (?, ?, ?, ?, ?, ?, ?)"),
		series, t.Subject, t.Hash, t.PrevHash, utc(t.Created), utc(t.Rotated), utc(t.Expires))
	return err
}

// Rotate is a compare-and-swap: the UPDATE only matches while hash is still
// fromHash, and the database serialises concurrent UPDATEs of one row. (The
// new hash always differs from the old one, so MySQL's "rows changed" count
// equals "rows matched" here.)
func (s sqlRememberStore) Rotate(ctx context.Context, series, fromHash string, t security.RememberToken) (bool, error) {
	res, err := s.d.Exec(ctx, s.q("UPDATE {t} SET subject = ?, hash = ?, prev_hash = ?, created = ?, rotated = ?, expires = ? WHERE series = ? AND hash = ?"),
		t.Subject, t.Hash, t.PrevHash, utc(t.Created), utc(t.Rotated), utc(t.Expires), series, fromHash)
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	return n == 1, err
}

func (s sqlRememberStore) Delete(ctx context.Context, series string) error {
	_, err := s.d.Exec(ctx, s.q("DELETE FROM {t} WHERE series = ?"), series)
	return err
}

func (s sqlRememberStore) DeleteSubject(ctx context.Context, subject string) error {
	_, err := s.d.Exec(ctx, s.q("DELETE FROM {t} WHERE subject = ?"), subject)
	return err
}

// ---- one-time tokens

type sqlOneTimeStore struct{ sqlStores }

func (s sqlOneTimeStore) Put(ctx context.Context, key, address string, ttl time.Duration) error {
	_, err := s.d.Exec(ctx, s.q("INSERT INTO {t} (k, address, expires) VALUES (?, ?, ?)"), key, address, utc(time.Now().Add(ttl)))
	return err
}

// Consume reads the address, then deletes the row only if it is still there
// and live: of concurrent consumers exactly one DELETE affects it.
func (s sqlOneTimeStore) Consume(ctx context.Context, key string) (string, bool, error) {
	now := utc(time.Now())
	var addr string
	err := s.d.QueryRow(ctx, s.q("SELECT address FROM {t} WHERE k = ? AND expires > ?"), key, now).Scan(&addr)
	if errors.Is(err, sql.ErrNoRows) {
		return "", false, nil
	}
	if err != nil {
		return "", false, err
	}
	res, err := s.d.Exec(ctx, s.q("DELETE FROM {t} WHERE k = ? AND expires > ?"), key, now)
	if err != nil {
		return "", false, err
	}
	n, err := res.RowsAffected()
	return addr, n == 1, err
}

func TestSQLSecurityStoresMeetTheirContracts(t *testing.T) {
	forEachEngine(t, func(t *testing.T, e engine, dsn string) {
		d := e.open(t, e.isolated(t, dsn), db.MigrationSet{})
		ts := strings.ReplaceAll(e.ts, "TIMESTAMPTZ", "TIMESTAMPTZ(6)")
		t.Run("session", func(t *testing.T) {
			storetest.SessionStore(t, func(t *testing.T) security.SessionStore {
				tbl := e.table(t, d, "CREATE TABLE {t} (k VARCHAR(64) PRIMARY KEY, subject VARCHAR(255) NOT NULL, body "+e.text+
					" NOT NULL, created "+ts+" NOT NULL, last_seen "+ts+" NOT NULL, expires "+ts+" NOT NULL)")
				return sqlSessionStore{sqlStores{d, tbl}}
			})
		})
		t.Run("remember", func(t *testing.T) {
			storetest.RememberStore(t, func(t *testing.T) security.RememberStore {
				tbl := e.table(t, d, "CREATE TABLE {t} (series VARCHAR(64) PRIMARY KEY, subject VARCHAR(255) NOT NULL, hash VARCHAR(64) NOT NULL,"+
					" prev_hash VARCHAR(64) NOT NULL, created "+ts+" NOT NULL, rotated "+ts+" NOT NULL, expires "+ts+" NOT NULL)")
				return sqlRememberStore{sqlStores{d, tbl}}
			})
		})
		t.Run("one-time", func(t *testing.T) {
			storetest.OneTimeStore(t, func(t *testing.T) security.OneTimeStore {
				tbl := e.table(t, d, "CREATE TABLE {t} (k VARCHAR(64) PRIMARY KEY, address VARCHAR(320) NOT NULL, expires "+ts+" NOT NULL)")
				return sqlOneTimeStore{sqlStores{d, tbl}}
			})
		})
	})
}
