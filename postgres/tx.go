package postgres

import (
	"context"
	"fmt"
	"log/slog"
	"runtime/debug"
	"sync"

	"github.com/jackc/pgx/v5"
)

type txKey struct{}

// txScope is one Transact call: its transaction or savepoint, and the work
// waiting for the outermost commit.
type txScope struct {
	tx     pgx.Tx
	parent *txScope // nil for the outermost transaction

	// mu guards what follows: a transaction is used by one goroutine at a
	// time, but nothing stops two from registering work.
	mu          sync.Mutex
	state       txState
	afterCommit []func(ctx context.Context) error
}

type txState int

const (
	txOpen txState = iota
	txCommitted
	txRolledBack
)

// register takes fn if the scope is still open, and otherwise reports how
// it ended.
func (s *txScope) register(fn func(ctx context.Context) error) txState {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.state == txOpen {
		s.afterCommit = append(s.afterCommit, fn)
	}
	return s.state
}

// end closes the scope and returns the work it held.
func (s *txScope) end(state txState) []func(ctx context.Context) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.state = state
	fns := s.afterCommit
	s.afterCommit = nil
	return fns
}

// Transact runs fn in a transaction on conn. The transaction travels in the
// context fn receives: every repository that takes its connection from
// [ConnFrom] with that context joins it, whichever package it lives in. It
// commits when fn returns nil and rolls back when fn returns an error or
// panics.
//
//	err := postgres.Transact(ctx, pool, func(ctx context.Context) error {
//	    order, err := orders.Create(ctx, in)   // one package
//	    if err != nil {
//	        return err
//	    }
//	    return stock.Reserve(ctx, order.Items) // another, same transaction
//	})
//
// Called with a context that already carries a transaction, it opens a
// savepoint inside it, so a function that needs atomicity can ask for it
// without knowing whether its caller already did.
//
// Pass the context on. A call made with another context, such as
// context.Background(), runs outside the transaction and is not rolled back
// with it.
//
// Work registered with [AfterCommit] runs before Transact returns, once the
// outermost transaction has committed.
func Transact(ctx context.Context, conn Conn, fn func(ctx context.Context) error) error {
	parent, _ := ctx.Value(txKey{}).(*txScope)
	scope := &txScope{parent: parent}

	err := pgx.BeginFunc(ctx, ConnFrom(ctx, conn), func(tx pgx.Tx) error {
		scope.tx = tx
		return fn(context.WithValue(ctx, txKey{}, scope))
	})
	if err != nil {
		scope.end(txRolledBack)
		return fmt.Errorf("transaction: %w", err)
	}

	// The context fn had still carries the scope, and a closure may have
	// kept it: from here on work registered with it follows the outcome.
	for _, after := range scope.end(txCommitted) {
		// A savepoint that held hands its work to the transaction around
		// it, which may still roll back.
		AfterCommit(ctx, after)
	}
	return nil
}

// ConnFrom returns the transaction ctx carries, or fallback, usually the
// pool, when it carries none. A repository takes its connection from it on
// every call, so the same method works inside and outside [Transact].
func ConnFrom(ctx context.Context, fallback Conn) Conn {
	if scope, ok := ctx.Value(txKey{}).(*txScope); ok {
		return scope.tx
	}
	return fallback
}

// AfterCommit runs fn once the transaction ctx carries has committed, and
// never if it rolls back. It is for work that must not happen for a write
// that did not: dropping a cache entry, telling other replicas.
//
//	if err := r.setEmail(ctx, id, email); err != nil {
//	    return err
//	}
//	postgres.AfterCommit(ctx, func(ctx context.Context) error {
//	    return cache.Delete(ctx, key)
//	})
//
// Inside nested [Transact] calls fn waits for the outermost commit, and is
// dropped if its savepoint, or any transaction around it, rolls back. With a
// context that carries no transaction the write before it is already
// committed, so fn runs at once: a method can call AfterCommit without
// knowing whether its caller opened a transaction. Only a transaction opened
// by Transact counts. One opened with pgx.BeginFunc is not in the context:
// fn would run at once, before its commit.
//
// Functions run in the order they were registered, before Transact returns.
// Each receives a context with the values of the one Transact was called
// with (the request ID, the trace) and no transaction. It has no deadline
// and is not canceled when the caller's is: the write is committed whether
// or not the caller is still waiting, so fn bounds its own work.
//
// The transaction is committed by then and nothing can undo it, so an error
// or a panic of fn is logged through [slog.Default] and Transact still
// returns nil. fn does not run when the process dies right after the commit,
// or when the commit's answer is lost with the connection and Transact
// returns an error for a transaction that did commit. Work that must not be
// lost is a job or an event written inside the transaction, not this.
func AfterCommit(ctx context.Context, fn func(ctx context.Context) error) {
	scope, _ := ctx.Value(txKey{}).(*txScope)
	for ; scope != nil; scope = scope.parent {
		switch scope.register(fn) {
		case txOpen, txRolledBack:
			// Waiting for the commit, or dropped with what was rolled back.
			return
		case txCommitted:
			// A context kept past its Transact call: the work has the fate
			// of the transaction around that one, if there is one.
		}
	}
	runAfterCommit(ctx, fn)
}

func runAfterCommit(ctx context.Context, fn func(ctx context.Context) error) {
	// No transaction, which is over if there was one, and no cancellation.
	ctx = context.WithoutCancel(context.WithValue(ctx, txKey{}, nil))

	defer func() {
		if recovered := recover(); recovered != nil {
			slog.Default().ErrorContext(ctx, "postgres: work after a commit panicked",
				slog.Any("panic", recovered),
				slog.String("stack", string(debug.Stack())),
			)
		}
	}()
	if err := fn(ctx); err != nil {
		slog.Default().ErrorContext(ctx, "postgres: work after a commit failed", slog.Any("error", err))
	}
}
