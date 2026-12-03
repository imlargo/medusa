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
	tx pgx.Tx

	// mu guards afterCommit: a transaction is used by one goroutine at a
	// time, but nothing stops two from registering work.
	mu          sync.Mutex
	afterCommit []func(ctx context.Context) error
}

func (s *txScope) add(fns ...func(ctx context.Context) error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.afterCommit = append(s.afterCommit, fns...)
}

func (s *txScope) take() []func(ctx context.Context) error {
	s.mu.Lock()
	defer s.mu.Unlock()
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
	parent, nested := ctx.Value(txKey{}).(*txScope)
	scope := &txScope{}

	err := pgx.BeginFunc(ctx, ConnFrom(ctx, conn), func(tx pgx.Tx) error {
		scope.tx = tx
		return fn(context.WithValue(ctx, txKey{}, scope))
	})
	if err != nil {
		return fmt.Errorf("transaction: %w", err)
	}

	// A savepoint that held hands its work to the transaction around it,
	// which may still roll back.
	if nested {
		parent.add(scope.take()...)
		return nil
	}
	for _, after := range scope.take() {
		runAfterCommit(ctx, after)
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
// knowing whether its caller opened a transaction.
//
// fn receives the context the outermost Transact was called with, which
// carries no transaction and may already be canceled. Functions run in the
// order they were registered, before Transact returns.
//
// The transaction is committed by then and nothing can undo it, so an error
// or a panic of fn is logged through [slog.Default] and Transact still
// returns nil. A process that dies right after the commit never runs fn.
// Work that must not be lost is a job or an event written inside the
// transaction, not this.
func AfterCommit(ctx context.Context, fn func(ctx context.Context) error) {
	if scope, ok := ctx.Value(txKey{}).(*txScope); ok {
		scope.add(fn)
		return
	}
	runAfterCommit(ctx, fn)
}

func runAfterCommit(ctx context.Context, fn func(ctx context.Context) error) {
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
