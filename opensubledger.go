// Package opensubledger embeds the accounting subledger in a Go application.
//
// An application sends accounting events, facts such as "this delivery was
// completed". Policies written in YAML decide when, how much and to which
// accounts each book posts. PostgreSQL stores the events, decisions and
// journals, and its constraints keep them balanced, unique and append-only.
//
// Register events with [Ledger.Transact], so a business update and its
// accounting commit together:
//
//	err := ledger.Transact(ctx, func(tx *opensubledger.Tx) error {
//		if _, err := tx.Exec(ctx, "UPDATE deliveries SET status='completed' WHERE id=$1", id); err != nil {
//			return err
//		}
//		_, err := tx.Submit(ctx, event)
//		return err
//	})
//
// # Temporal
//
// Temporal carries on work that waits: a close until it is approved, and an
// event until the one it refers to arrives. Run [RunWorker] in the application
// or in its own process. Events are posted directly in PostgreSQL, so
// registering them does not depend on Temporal being up.
//
// # Database
//
// The package works on connections of github.com/jackc/pgx/v5. Set the search
// path of every connection so that the schema passed to [Init] is found. The
// login needs the role osl_app, plus its own privileges on business tables
// it changes in the same transaction. Approvals need a separate login with
// the role osl_approver, see [NewApprover].
//
// Retrying failed events, resolving held ones and other corrections are done
// with the opensubledger command on the same database.
//
// # Compatibility
//
// Until version 1.0 any release may change this package and the database
// schema. The tables are not part of the API: read through this package.
package opensubledger

import (
	"context"
	"errors"
	"fmt"
	"io"
	"slices"

	"github.com/6igtree/opensubledger/internal/accounting"
	"github.com/jackc/pgx/v5"
	"go.temporal.io/sdk/client"
)

// DB is a *pgxpool.Pool or a *pgx.Conn. A Ledger is safe for concurrent use
// if its DB is, so servers should use a pool.
type DB interface {
	Begin(ctx context.Context) (pgx.Tx, error)
	BeginTx(ctx context.Context, opts pgx.TxOptions) (pgx.Tx, error)
}

// Init creates the tables, functions and missing roles in the current schema
// of the connection, and does nothing if they exist. It needs a login that
// can create roles and act as osl_owner. It does not upgrade an older schema.
func Init(ctx context.Context, admin DB) error { return accounting.Init(ctx, admin) }

// Ledger records events and reads books.
type Ledger struct {
	db       DB
	temporal client.Client
}

// New returns a Ledger on connections with the role osl_app. The Temporal
// client is used by RequestClose only. Create it with client.NewLazyClient if
// the application must start while Temporal is down.
func New(db DB, c client.Client) *Ledger { return &Ledger{db, c} }

// RegisterPolicy registers one version of a book's policy from YAML. The
// first version creates the entity and book. Registering the same version
// again does nothing; changing it is refused.
//
// A purpose that could recognize the same objects as another one is refused
// with an [OverlapError] until its name is passed in acknowledge.
func (l *Ledger) RegisterPolicy(ctx context.Context, yaml []byte, acknowledge ...string) error {
	p, err := accounting.Parse(yaml)
	if err != nil {
		return fmt.Errorf("%w: %w", ErrInvalidPolicy, err)
	}
	err = accounting.Apply(ctx, l.db, p, acknowledge...)
	if o, ok := errors.AsType[*accounting.OverlapError](err); ok {
		e := &OverlapError{message: o.Error()}
		for _, x := range o.Overlaps {
			if !slices.Contains(e.Purposes, x.Purpose) {
				e.Purposes = append(e.Purposes, x.Purpose)
			}
		}
		return e
	}
	return err
}

// Preview evaluates an event with a policy, without a database. It checks
// neither duplicates, open items nor closed months.
func Preview(yaml []byte, e Event) (BookResult, error) {
	p, err := accounting.Parse(yaml)
	if err != nil {
		return BookResult{}, fmt.Errorf("%w: %w", ErrInvalidPolicy, err)
	}
	raw, err := e.encode()
	if err != nil {
		return BookResult{}, err
	}
	in, err := accounting.DecodeEvent(raw)
	if err != nil {
		return BookResult{}, fmt.Errorf("%w: %w", ErrInvalidEvent, err)
	}
	d, err := p.Evaluate(in)
	if err != nil {
		return BookResult{}, err
	}
	return bookResult(accounting.BookResult{Book: p.Book, Status: accounting.StatusCompleted,
		AccountingDate: d.AccountingDate, PolicyVersion: d.PolicyVersion, Decision: &d}), nil
}

// Submit registers events of one entity in a transaction of its own. Use
// Transact or SubmitTx to commit them with business data.
//
// All events are registered, or none. The error is nil even if a book could
// not decide: check [Result.Completed]. Such an event is stored and blocks
// the month's close, so that a gap in a policy does not stop the business.
//
// Submitting an event again returns its stored result. If the content of an
// event differs from the stored one, Submit records the difference for
// review, registers nothing and returns [ErrConflict].
func (l *Ledger) Submit(ctx context.Context, events ...Event) ([]Result, error) {
	raws, err := encode(events)
	if err != nil {
		return nil, err
	}
	return results(accounting.Submit(ctx, l.db, raws...))
}

// SubmitTx is Submit in a transaction the caller manages. Prefer Transact,
// which also handles conflicts.
//
// The entity is locked until the transaction ends. Submit last, commit
// promptly, and submit several entities in a fixed order. The transaction
// must be READ COMMITTED, or SubmitTx returns [ErrIsolation].
//
// After an error the transaction is still usable and holds none of the
// events. After ErrConflict, a caller that rolls back must then call
// RecordConflicts with the same events, or the conflict goes unnoticed.
func (l *Ledger) SubmitTx(ctx context.Context, tx pgx.Tx, events ...Event) ([]Result, error) {
	raws, err := encode(events)
	if err != nil {
		return nil, err
	}
	return results(accounting.SubmitTx(ctx, tx, raws...))
}

// RecordConflicts stores the events that differ from registered ones for
// review and reports whether there were any. It never registers an event.
// Call it only after the transaction that returned ErrConflict has ended.
func (l *Ledger) RecordConflicts(ctx context.Context, events ...Event) (bool, error) {
	raws, err := encode(events)
	if err != nil {
		return false, err
	}
	return accounting.RecordConflicts(ctx, l.db, raws...)
}

// Tx is a transaction started by Transact. Use it for business tables too.
type Tx struct {
	pgx.Tx
	conflicts [][]Event
}

// Submit registers events in the transaction. See [Ledger.SubmitTx].
func (t *Tx) Submit(ctx context.Context, events ...Event) ([]Result, error) {
	raws, err := encode(events)
	if err != nil {
		return nil, err
	}
	out, err := results(accounting.SubmitTx(ctx, t.Tx, raws...))
	if errors.Is(err, ErrConflict) {
		t.conflicts = append(t.conflicts, slices.Clone(events))
	}
	return out, err
}

// Transact runs fn in a READ COMMITTED transaction and commits it, or rolls
// it back if fn returns an error or panics. If a rollback would lose the
// record of a conflicting event, Transact stores it afterwards.
//
// fn must not commit or roll back, and should not call other services: the
// entity stays locked from the first Submit until the transaction ends.
func (l *Ledger) Transact(ctx context.Context, fn func(tx *Tx) error) error {
	t := &Tx{}
	err := pgx.BeginTxFunc(ctx, l.db, pgx.TxOptions{IsoLevel: pgx.ReadCommitted}, func(tx pgx.Tx) error {
		t.Tx = tx
		return fn(t)
	})
	if err == nil {
		return nil
	}
	for _, events := range t.conflicts {
		if _, e := l.RecordConflicts(ctx, events...); e != nil {
			err = errors.Join(err, fmt.Errorf("record conflicting events: %w", e))
		}
	}
	return err
}

// Event returns the stored result of an event, or [ErrNotFound].
func (l *Ledger) Event(ctx context.Context, entity, source, id string) (Result, error) {
	s, err := accounting.Lookup(ctx, l.db, entity, source, id)
	if err != nil {
		return Result{}, notFound(err)
	}
	return result(s), nil
}

// Transaction returns the events with a transaction ID and what the book
// made of them.
func (l *Ledger) Transaction(ctx context.Context, entity, book, id string) ([]Result, error) {
	return results(accounting.Trace(ctx, l.db, entity, book, id))
}

// Unresolved returns the events that block closing the month (YYYY-MM),
// including those of earlier months.
func (l *Ledger) Unresolved(ctx context.Context, entity, book, month string) ([]Result, error) {
	return results(accounting.Unresolved(ctx, l.db, entity, book, month))
}

// Balances returns the balances and open items at the end of a month.
func (l *Ledger) Balances(ctx context.Context, entity, book, month string) (Balances, error) {
	r, err := accounting.MonthEnd(ctx, l.db, entity, book, month)
	if err != nil {
		return Balances{}, notFound(err)
	}
	return balances(r), nil
}

// WriteJournal writes the month's journal lines as CSV.
func (l *Ledger) WriteJournal(ctx context.Context, w io.Writer, entity, book, month string) error {
	return notFound(accounting.JournalCSV(ctx, l.db, entity, book, month, w))
}
