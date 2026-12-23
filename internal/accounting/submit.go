package accounting

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	pb "github.com/6igtree/opensubledger/gen/opensubledger/v1alpha1"
	"github.com/6igtree/opensubledger/internal/contract"
	"github.com/jackc/pgx/v5"
)

// Rejection says why an event was not registered. Sending the same event
// again cannot succeed until someone changes the event or the configuration,
// unlike after any other error of Submit.
type Rejection struct {
	Reason     string               `json:"reason"`
	Message    string               `json:"message"`
	Violations []contract.Violation `json:"violations,omitempty"`
}

// Reasons are the names of RejectionReason in the contract.
const (
	RejectedInvalid     = "INVALID"
	RejectedUnknownType = "UNKNOWN_TYPE"
	RejectedUnhandled   = "UNHANDLED"
	RejectedConflict    = "CONFLICT"
)

func (r *Rejection) Error() string {
	var b strings.Builder
	b.WriteString(r.Message)
	for i, v := range r.Violations {
		b.WriteString([]string{": ", "; "}[min(i, 1)])
		if v.Field != "" {
			b.WriteString(v.Field + ": ")
		}
		b.WriteString(v.Message)
	}
	return b.String()
}

// Is matches rejections by reason.
func (r *Rejection) Is(target error) bool {
	t, ok := target.(*Rejection)
	return ok && t.Message == "" && t.Reason == r.Reason
}

var (
	ErrInvalidEvent     error = &Rejection{Reason: RejectedInvalid}
	ErrUnknownType      error = &Rejection{Reason: RejectedUnknownType}
	ErrUnhandledEvent   error = &Rejection{Reason: RejectedUnhandled}
	ErrConflictingEvent error = &Rejection{Reason: RejectedConflict}
)

func invalid(v ...contract.Violation) *Rejection {
	return &Rejection{RejectedInvalid, "the event breaks the contract", v}
}

func invalidJSON(err error) *Rejection {
	return invalid(contract.Violation{Rule: "json", Message: err.Error()})
}

// Outcome tells whether one event was registered. Exactly one member is set.
type Outcome struct {
	Accepted *Submission `json:"accepted,omitempty"`
	Rejected *Rejection  `json:"rejected,omitempty"`
}

// Submit registers events one by one, each in a transaction of its own, and
// returns their outcomes in order. An accepted event is stored with its
// decisions and journals. A rejected one changes nothing, except that a
// conflict is quarantined.
//
// After an error it is unknown what was stored. Submit all events again:
// registered ones return their stored outcome.
//
// An event that refers to a later one waits, and the worker resumes it.
func Submit(ctx context.Context, db DB, events ...*pb.AccountingEvent) ([]Outcome, error) {
	if len(events) == 0 {
		return nil, errors.New("no events")
	}
	outcomes := make([]Outcome, len(events))
	for i, m := range events {
		s, err := submitOne(ctx, db, m)
		if r, ok := errors.AsType[*Rejection](err); ok {
			outcomes[i].Rejected = r
			continue
		}
		if err != nil {
			return nil, fmt.Errorf("event %d: %w", i+1, err)
		}
		outcomes[i].Accepted = &s
	}
	return outcomes, nil
}

// SubmitJSON is Submit for events in the Protobuf JSON mapping.
func SubmitJSON(ctx context.Context, db DB, raws ...json.RawMessage) ([]Outcome, error) {
	outcomes := make([]Outcome, len(raws))
	var events []*pb.AccountingEvent
	var at []int
	for i, raw := range raws {
		m, err := contract.FromJSON(raw)
		if err != nil {
			outcomes[i].Rejected = invalidJSON(err)
			continue
		}
		events, at = append(events, m), append(at, i)
	}
	if len(events) == 0 && len(raws) > 0 {
		return outcomes, nil
	}
	registered, err := Submit(ctx, db, events...)
	if err != nil {
		return nil, err
	}
	for i, o := range registered {
		outcomes[at[i]] = o
	}
	return outcomes, nil
}

func submitOne(ctx context.Context, db DB, m *pb.AccountingEvent) (Submission, error) {
	e, err := newEvent(m)
	if err != nil {
		return Submission{}, err
	}
	if e.Source == reinstatementSource {
		return Submission{}, invalid(contract.Violation{Field: "source", Rule: "source.reserved",
			Message: "use request-reinstatement for manual re-recognition"})
	}
	var s Submission
	var conflict bool
	err = writeTx(ctx, db, func(tx pgx.Tx) error {
		s, conflict, err = register(ctx, tx, e)
		return err
	})
	if err == nil && conflict {
		err = &Rejection{Reason: RejectedConflict, Message: fmt.Sprintf(
			"%s/%s is registered with different content; the difference is quarantined for review", e.Source, e.ID)}
	}
	if err != nil {
		return Submission{}, err
	}
	return s, nil
}

// register stores a checked event in tx, or quarantines it if its identity
// is taken by different content.
func register(ctx context.Context, tx pgx.Tx, e Event) (s Submission, conflict bool, err error) {
	var known bool
	if err := tx.QueryRow(ctx, "SELECT EXISTS(SELECT FROM accounting_entities WHERE entity=$1)", e.Entity).Scan(&known); err != nil {
		return s, false, err
	}
	if !known {
		return s, false, &Rejection{Reason: RejectedUnhandled, Message: fmt.Sprintf("unknown entity %q: apply a policy first", e.Entity)}
	}
	// Types only widen, so what was registered under one still fits it.
	if err := checkType(ctx, tx, e); err != nil {
		return s, false, err
	}
	if _, err := tx.Exec(ctx, "SELECT osl_lock_entity($1)", e.Entity); err != nil {
		return s, false, err
	}
	old, err := load(ctx, tx, e.Entity, e.Source, e.ID)
	if err == nil {
		if sameEvent(old.Event, e) {
			return old, false, nil
		}
		return s, true, quarantine(ctx, tx, e)
	}
	if !errors.Is(err, pgx.ErrNoRows) {
		return s, false, err
	}
	books, err := loadBooks(ctx, tx, e.Entity)
	if err != nil {
		return s, false, err
	}
	s, err = receive(ctx, tx, books, e)
	return s, false, err
}
