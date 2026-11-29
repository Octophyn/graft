package db

import (
	"context"
	stdsql "database/sql"
	"errors"
	"fmt"
	"math/rand/v2"
	"strconv"
	"time"

	"github.com/Octophyn/graft"
)

// ErrRollbackOnly is returned when a transaction that joined an outer one
// failed, and the outer function swallowed the error: committing would persist
// half the work, so the whole transaction is rolled back instead.
var ErrRollbackOnly = errors.New("db: transaction was marked rollback-only by a failed inner call")

type txKey struct{}

type txState struct {
	db           *DB
	tx           *stdsql.Tx
	savepoints   int
	rollbackOnly bool
	afterCommit  []func(context.Context)
}

func txFrom(ctx context.Context) *txState {
	st, _ := ctx.Value(txKey{}).(*txState)
	return st
}

// InTx reports whether ctx carries an open transaction.
func InTx(ctx context.Context) bool { return txFrom(ctx) != nil }

// AfterCommit runs fn once the outermost transaction in ctx commits, and
// never if it rolls back. Outside a transaction it runs immediately. Use it
// for side effects (publishing events, cache invalidation) that must only
// follow a durable write.
func AfterCommit(ctx context.Context, fn func(context.Context)) {
	if st := txFrom(ctx); st != nil {
		st.afterCommit = append(st.afterCommit, fn)
		return
	}
	fn(ctx)
}

// TxOption customises a transaction.
type TxOption func(*txConfig)

type txConfig struct {
	readOnly    bool
	isolation   stdsql.IsolationLevel
	retries     int
	requiresNew bool
	nested      bool
}

// ReadOnly opens a read-only transaction.
func ReadOnly() TxOption { return func(c *txConfig) { c.readOnly = true } }

// Isolation sets the isolation level (not all drivers support all levels).
func Isolation(l stdsql.IsolationLevel) TxOption { return func(c *txConfig) { c.isolation = l } }

// Retry re-runs the whole function up to n more times when the database
// reports a transient conflict (serialization failure, deadlock, busy), with
// jittered exponential backoff. The function must be safe to re-run: no side
// effects outside the transaction, or use AfterCommit for them.
func Retry(n int) TxOption { return func(c *txConfig) { c.retries = n } }

// RequiresNew always starts a separate transaction, even inside another one.
func RequiresNew() TxOption { return func(c *txConfig) { c.requiresNew = true } }

// Nested runs inside an existing transaction as a savepoint: if the function
// fails only its own work is rolled back and the outer transaction can go on.
func Nested() TxOption { return func(c *txConfig) { c.nested = true } }

// Tx runs fn in a transaction and commits if it returns nil, rolls back if it
// returns an error or panics. The transaction travels in the context passed
// to fn: every DB and Repository call made with that context joins it.
//
// Inside an existing transaction Tx joins it (propagation "required"); use
// Nested for a savepoint or RequiresNew for an independent transaction.
func (d *DB) Tx(ctx context.Context, fn func(ctx context.Context) error, opts ...TxOption) error {
	var cfg txConfig
	for _, o := range opts {
		o(&cfg)
	}
	if st := txFrom(ctx); st != nil && st.db == d && !cfg.requiresNew {
		if cfg.nested {
			return d.savepoint(ctx, st, fn)
		}
		err := fn(ctx)
		if err != nil {
			st.rollbackOnly = true
		}
		return err
	}
	ctx, span := graft.StartSpan(ctx, graft.SpanInternal, "db.transaction", graft.StringAttr("db.system", d.dialect.Name()))
	for attempt := 0; ; attempt++ {
		err := d.runTx(ctx, fn, cfg)
		if err == nil || attempt >= cfg.retries || !d.dialect.IsRetryable(err) {
			span.End(err)
			return err
		}
		backoff := time.Duration(1<<min(attempt, 6)) * 10 * time.Millisecond
		backoff += time.Duration(rand.Int64N(int64(backoff)))
		d.log.Warn("transaction conflict, retrying", "attempt", attempt+1, "of", cfg.retries, "backoff", backoff, "error", err)
		if err := sleep(ctx, backoff); err != nil {
			span.End(err)
			return err
		}
	}
}

// Tx is the generic form of DB.Tx for functions that return a value.
func Tx[T any](ctx context.Context, d *DB, fn func(ctx context.Context) (T, error), opts ...TxOption) (T, error) {
	var out T
	err := d.Tx(ctx, func(ctx context.Context) error {
		v, err := fn(ctx)
		out = v
		return err
	}, opts...)
	if err != nil {
		var zero T
		return zero, err
	}
	return out, nil
}

func (d *DB) runTx(ctx context.Context, fn func(context.Context) error, cfg txConfig) (err error) {
	if err := d.admit(ctx); err != nil {
		return err
	}
	tx, err := d.pool.BeginTx(ctx, &stdsql.TxOptions{Isolation: cfg.isolation, ReadOnly: cfg.readOnly})
	if err != nil {
		return fmt.Errorf("db: begin transaction: %w", err)
	}
	st := &txState{db: d, tx: tx}
	txCtx := context.WithValue(ctx, txKey{}, st)

	defer func() {
		if p := recover(); p != nil {
			if rbErr := tx.Rollback(); rbErr != nil && !errors.Is(rbErr, stdsql.ErrTxDone) {
				d.log.Error("rollback after panic failed", "error", rbErr)
			}
			panic(p)
		}
	}()

	if err = fn(txCtx); err != nil {
		if rbErr := tx.Rollback(); rbErr != nil && !errors.Is(rbErr, stdsql.ErrTxDone) {
			err = errors.Join(err, fmt.Errorf("db: rollback: %w", rbErr))
		}
		return err
	}
	if st.rollbackOnly {
		_ = tx.Rollback()
		return ErrRollbackOnly
	}
	if err = tx.Commit(); err != nil {
		return fmt.Errorf("db: commit: %w", err)
	}
	for _, hook := range st.afterCommit {
		d.runHook(txCtx, hook)
	}
	return nil
}

// runHook isolates a failing after-commit callback: the data is already
// committed, so a panic must not turn success into an error.
func (d *DB) runHook(ctx context.Context, hook func(context.Context)) {
	defer func() {
		if p := recover(); p != nil {
			d.log.Error("after-commit hook panicked", "panic", p)
		}
	}()
	// The transaction is finished; hooks see a context without it.
	hook(context.WithValue(ctx, txKey{}, (*txState)(nil)))
}

func (d *DB) savepoint(ctx context.Context, st *txState, fn func(context.Context) error) (err error) {
	st.savepoints++
	name := "graft_sp_" + strconv.Itoa(st.savepoints)
	if _, err := st.tx.ExecContext(ctx, "SAVEPOINT "+name); err != nil {
		return fmt.Errorf("db: savepoint: %w", err)
	}
	defer func() {
		if p := recover(); p != nil {
			_, _ = st.tx.ExecContext(context.WithoutCancel(ctx), "ROLLBACK TO SAVEPOINT "+name)
			panic(p)
		}
	}()
	if err = fn(ctx); err != nil {
		if _, rbErr := st.tx.ExecContext(context.WithoutCancel(ctx), "ROLLBACK TO SAVEPOINT "+name); rbErr != nil {
			err = errors.Join(err, fmt.Errorf("db: rollback to savepoint: %w", rbErr))
		}
		return err
	}
	if _, err := st.tx.ExecContext(ctx, "RELEASE SAVEPOINT "+name); err != nil {
		return fmt.Errorf("db: release savepoint: %w", err)
	}
	return nil
}
