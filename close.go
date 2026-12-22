package opensubledger

import (
	"context"
	"encoding/json"
	"time"

	"github.com/6igtree/opensubledger/internal/accounting"
)

// CloseState is the state of a monthly close.
type CloseState string

const (
	ClosePending  CloseState = "PENDING"  // waits for an approver
	CloseApproved CloseState = "APPROVED" // waits for ConfirmClose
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

// PrepareClose checks a month and stores a review for approval. The caller
// chooses the ID, unique in the database; the same ID returns the same close.
// A new ID for the same month replaces a close nobody decided on.
//
// If the month is already closed, the state is Closed and Digest is empty
// unless this ID closed it. It fails with ErrCloseBlocked, ErrCloseOrder or
// ErrMismatch.
//
// Steps are PrepareClose, [Approver.Decide], then ConfirmClose. They need no
// Temporal. Do not mix them with the close command for the same month.
func (l *Ledger) PrepareClose(ctx context.Context, id, entity, book, month string) (Close, error) {
	closed, err := (accounting.Request{Entity: entity, Book: book, Month: month, RunID: id}).Prepare(ctx, l.db)
	if err != nil {
		return Close{}, closeError(err)
	}
	c, err := loadClose(ctx, l.db, id)
	if closed && err == ErrNotFound {
		return Close{ID: id, Entity: entity, Book: book, Month: month, State: Closed}, nil
	}
	return c, err
}

// Close returns a close by ID, or [ErrNotFound].
func (l *Ledger) Close(ctx context.Context, id string) (Close, error) {
	return loadClose(ctx, l.db, id)
}

// ConfirmClose finishes a decided close. It checks the book again and closes
// the month only if nothing changed since the review; otherwise the state is
// CloseStale and a new close is needed. Without a decision it stays
// ClosePending. Calling it again returns the same result.
func (l *Ledger) ConfirmClose(ctx context.Context, id string) (Close, error) {
	if _, err := accounting.Confirm(ctx, l.db, id); err != nil {
		return Close{}, closeError(err)
	}
	return loadClose(ctx, l.db, id)
}

// Approver decides on closes. Its connections need the role osl_approver,
// which connections of a Ledger must not have.
type Approver struct{ db DB }

// NewApprover returns an Approver on connections with the role osl_approver.
func NewApprover(db DB) *Approver { return &Approver{db} }

// Close returns a close to review, or [ErrNotFound].
func (a *Approver) Close(ctx context.Context, id string) (Close, error) {
	return loadClose(ctx, a.db, id)
}

// Decide approves or rejects the close with the digest the reviewer saw. The
// application authenticates the reviewer and passes their ID. Repeating a
// decision is allowed; changing it returns [ErrDecided].
func (a *Approver) Decide(ctx context.Context, id, digest, reviewer string, approve bool) error {
	_, err := accounting.Decide(ctx, a.db, id, digest, reviewer, approve)
	return closeError(err)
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
