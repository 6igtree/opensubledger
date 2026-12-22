package opensubledger

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/6igtree/opensubledger/internal/accounting"
	"github.com/6igtree/opensubledger/internal/closing"
	"go.temporal.io/sdk/client"
)

// CloseState is the state of a monthly close.
type CloseState string

const (
	ClosePending  CloseState = "PENDING"  // waits for an approver
	CloseApproved CloseState = "APPROVED" // waits for the worker
	CloseRejected CloseState = "REJECTED"
	CloseStale    CloseState = "STALE"   // the book changed after approval
	CloseExpired  CloseState = "EXPIRED" // no decision in seven days
	Closed        CloseState = "CLOSED"
)

// Close is one attempt to close a month. Digest identifies everything under
// review: decisions, balances, open items and the journal export.
type Close struct {
	ID        string     `json:"id"`
	Entity    string     `json:"entity"`
	Book      string     `json:"book"`
	Month     string     `json:"month"`
	State     CloseState `json:"state"`
	Digest    string     `json:"digest"`
	Currency  string     `json:"currency"`
	Debit     string     `json:"debit"`  // posted in the month
	Credit    string     `json:"credit"` // posted in the month
	Decisions int64      `json:"decisions"`
	OpenItems int        `json:"open_items"`
	ExpiresAt time.Time  `json:"expires_at"`
	Reviewer  string     `json:"reviewer,omitempty"`
	DecidedAt *time.Time `json:"decided_at,omitempty"`
}

// CloseCheck tells whether a month could be closed now.
type CloseCheck struct {
	Ready bool `json:"ready"`
	// Blockers lists unresolved items by reason, as JSON for display. Its
	// contents may change.
	Blockers map[string][]json.RawMessage `json:"blockers,omitempty"`
}

// CheckClose reports what blocks closing a month, without starting a close.
func (l *Ledger) CheckClose(ctx context.Context, entity, book, month string) (CloseCheck, error) {
	c, err := accounting.CheckClose(ctx, l.db, entity, book, month)
	if err != nil {
		return CloseCheck{}, notFound(err)
	}
	out := CloseCheck{Ready: c.InOrder && c.Reconciled && len(c.Blockers) == 0}
	for reason, g := range c.Blockers {
		if out.Blockers == nil {
			out.Blockers = map[string][]json.RawMessage{}
		}
		out.Blockers[reason] = g.Items
	}
	return out, nil
}

// RequestClose starts closing a month and returns the ID of the close. While
// a close of the month is running, it returns that one.
//
// The month is checked first: it fails with ErrCloseBlocked, ErrCloseOrder,
// also for a month that is already closed, or ErrMismatch. The worker then
// checks again and stores the review, usually within seconds. Until then
// [Ledger.Close] returns ErrNotFound. After [Approver.Decide] the worker
// checks the book once more and closes the month if nothing changed.
func (l *Ledger) RequestClose(ctx context.Context, entity, book, month string) (id string, err error) {
	c, err := accounting.CheckClose(ctx, l.db, entity, book, month)
	switch {
	case err != nil:
		return "", notFound(err)
	case !c.InOrder:
		return "", ErrCloseOrder
	case len(c.Blockers) > 0:
		return "", ErrCloseBlocked
	case !c.Reconciled:
		return "", ErrMismatch
	}
	for {
		run, err := closing.Start(ctx, l.temporal, closing.Period{Entity: entity, Book: book, Month: month})
		if err != nil {
			return "", fmt.Errorf("start the close: %w", err)
		}
		current, err := loadClose(ctx, l.db, run.GetRunID())
		if errors.Is(err, ErrNotFound) || err == nil && (current.State == ClosePending || current.State == CloseApproved) {
			return run.GetRunID(), nil
		}
		if err != nil {
			return "", err
		}
		// The database already has the result of this run, but its workflow
		// is still ending. Wait for that, then start the new close.
		_ = run.Get(ctx, nil)
		if err := ctx.Err(); err != nil {
			return "", err
		}
	}
}

// Close returns a close by ID, or [ErrNotFound].
func (l *Ledger) Close(ctx context.Context, id string) (Close, error) {
	return loadClose(ctx, l.db, id)
}

// Approver decides on closes. Its connections need the role osl_approver,
// which connections of a Ledger must not have.
type Approver struct {
	db       DB
	temporal client.Client
}

// NewApprover returns an Approver on connections with the role osl_approver.
func NewApprover(db DB, c client.Client) *Approver { return &Approver{db, c} }

// Close returns a close to review, or [ErrNotFound].
func (a *Approver) Close(ctx context.Context, id string) (Close, error) {
	return loadClose(ctx, a.db, id)
}

// Decide approves or rejects the close with the digest the reviewer saw. The
// application authenticates the reviewer and passes their ID. Repeating a
// decision is allowed; changing it returns [ErrDecided].
//
// The decision is stored in the database. The worker is told to act on it at
// once; if Temporal cannot be reached, it finds the decision by itself within
// 15 minutes. The result then shows in the State of the close.
func (a *Approver) Decide(ctx context.Context, id, digest, reviewer string, approve bool) error {
	v, err := accounting.LoadReview(ctx, a.db, id)
	if err != nil {
		return notFound(err)
	}
	if _, err := accounting.Decide(ctx, a.db, id, digest, reviewer, approve); err != nil {
		return notFound(err)
	}
	p := closing.Period{Entity: v.Request.Entity, Book: v.Request.Book, Month: v.Request.Month}
	// Not an error for the caller: the stored decision does not depend on it.
	_ = a.temporal.SignalWorkflow(ctx, p.ID(), id, closing.Signal, nil)
	return nil
}

func loadClose(ctx context.Context, db DB, id string) (Close, error) {
	v, err := accounting.LoadReview(ctx, db, id)
	if err != nil {
		return Close{}, notFound(err)
	}
	return Close{ID: id, Entity: v.Request.Entity, Book: v.Request.Book, Month: v.Request.Month,
		State: CloseState(v.Decision), Digest: v.Summary.Digest, Currency: v.Summary.Currency,
		Debit: v.Summary.Debit, Credit: v.Summary.Credit, Decisions: v.Summary.Decisions, OpenItems: v.Summary.OpenItems,
		ExpiresAt: v.ExpiresAt, Reviewer: v.Reviewer, DecidedAt: v.DecidedAt}, nil
}
