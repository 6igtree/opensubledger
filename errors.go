package opensubledger

import (
	"errors"
	"fmt"

	"github.com/6igtree/opensubledger/internal/accounting"
	"github.com/jackc/pgx/v5"
)

// Compare errors with errors.Is. Other errors come from the database or the
// connection, and their text may change.
var (
	// ErrInvalidEvent reports an event that no book could accept.
	ErrInvalidEvent = accounting.ErrInvalidEvent
	// ErrInvalidPolicy reports a policy file that cannot be used.
	ErrInvalidPolicy = errors.New("invalid policy")
	// ErrUnknownEntity reports an entity without a registered policy.
	ErrUnknownEntity = accounting.ErrUnknownEntity
	// ErrUnhandled reports an event type that no policy in force handles.
	ErrUnhandled = accounting.ErrUnhandledEvent
	// ErrConflict reports an event ID registered earlier with other content.
	ErrConflict = accounting.ErrConflictingEvent
	// ErrIsolation reports a transaction that is not READ COMMITTED.
	ErrIsolation = accounting.ErrIsolation
	// ErrNotFound reports a missing event, book or close.
	ErrNotFound = errors.New("not found")

	// ErrCloseBlocked reports events, conflicts or schedules that must be
	// resolved before closing. CheckClose lists them.
	ErrCloseBlocked = errors.New("unresolved items block the close")
	// ErrCloseOrder reports a month that is not the next one to close.
	ErrCloseOrder = accounting.ErrPeriodOrder
	// ErrMismatch reports journals that differ from the recorded decisions.
	ErrMismatch = accounting.ErrReconcile
	// ErrReviewChanged reports a digest that is not the one under review.
	ErrReviewChanged = accounting.ErrDigest
	// ErrDecided reports a review that is no longer open for a decision.
	ErrDecided = accounting.ErrDecided
)

// OverlapError lists the purposes that could count something twice. Pass
// them to RegisterPolicy to confirm that they do not.
type OverlapError struct {
	Purposes []string
	message  string
}

func (e *OverlapError) Error() string { return e.message }

func notFound(err error) error {
	if errors.Is(err, pgx.ErrNoRows) {
		return ErrNotFound
	}
	return err
}

func closeError(err error) error {
	for _, blocked := range []error{accounting.ErrUnresolved, accounting.ErrDueDeferral, accounting.ErrPendingReinstatement, accounting.ErrQuarantine} {
		if errors.Is(err, blocked) {
			return fmt.Errorf("%w: %w", ErrCloseBlocked, err)
		}
	}
	return notFound(err)
}
