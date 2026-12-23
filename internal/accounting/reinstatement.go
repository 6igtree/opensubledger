package accounting

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
)

// Manual operations are book-specific. Their event is published only when
// the approved journal is committed. Submit cannot use this source.
const reinstatementSource = "osl.reinstatement"

type Reinstatement struct {
	Book        string     `json:"book"`
	Event       Event      `json:"event"`
	Decision    Decision   `json:"decision"`
	ReversalID  int64      `json:"reversal_id"`
	Digest      string     `json:"digest"`
	Status      string     `json:"status"`
	RequestedAt time.Time  `json:"requested_at"`
	RequestedBy string     `json:"requested_by"`
	Reviewer    string     `json:"reviewer,omitempty"`
	DecidedBy   string     `json:"decided_by,omitempty"`
	DecidedAt   *time.Time `json:"decided_at,omitempty"`
	// Withdrawal is recorded besides the approval, which stays as it was.
	Withdrawal *Withdrawal `json:"withdrawal,omitempty"`
}

type Withdrawal struct {
	Reviewer  string    `json:"reviewer"`
	Reason    string    `json:"reason"`
	DecidedBy string    `json:"decided_by"`
	DecidedAt time.Time `json:"decided_at"`
}

func readReinstatement(ctx context.Context, tx pgx.Tx, entity, id string) (Reinstatement, error) {
	var r Reinstatement
	var w struct {
		reviewer, reason, by *string
		at                   *time.Time
	}
	err := tx.QueryRow(ctx, `SELECT book,payload,decision,reversal_id,digest,status,requested_at,requested_by,
 coalesce(reviewer,''),coalesce(decided_by,''),decided_at,withdrawal_reviewer,withdrawal_reason,withdrawn_by,withdrawn_at
 FROM osl_reinstatements WHERE entity=$1 AND operation_id=$2`, entity, id).
		Scan(&r.Book, &r.Event, &r.Decision, &r.ReversalID, &r.Digest, &r.Status, &r.RequestedAt, &r.RequestedBy, &r.Reviewer, &r.DecidedBy, &r.DecidedAt,
			&w.reviewer, &w.reason, &w.by, &w.at)
	if err == nil && w.at != nil {
		r.Withdrawal = &Withdrawal{*w.reviewer, *w.reason, *w.by, *w.at}
	}
	return r, err
}

func GetReinstatement(ctx context.Context, db DB, entity, id string) (Reinstatement, error) {
	var r Reinstatement
	err := pgx.BeginFunc(ctx, db, func(tx pgx.Tx) error {
		var err error
		r, err = readReinstatement(ctx, tx, entity, id)
		return err
	})
	return r, err
}

// Repeated requests return the same review, even after the policy changes.
func RequestReinstatement(ctx context.Context, db DB, bookName string, raw json.RawMessage) (Reinstatement, error) {
	e, err := DecodeEvent(raw)
	if err != nil {
		return Reinstatement{}, err
	}
	if e.Source != reinstatementSource {
		return Reinstatement{}, fmt.Errorf("expected source %s", reinstatementSource)
	}
	var r Reinstatement
	err = writeTx(ctx, db, func(tx pgx.Tx) error {
		if err := lock(ctx, tx, e.Entity, bookName); err != nil {
			return err
		}
		old, err := readReinstatement(ctx, tx, e.Entity, e.ID)
		if err == nil {
			if old.Book != bookName || !sameEvent(old.Event, e) {
				return ErrOperationUsed
			}
			r = old
			return nil
		}
		if !errors.Is(err, pgx.ErrNoRows) {
			return err
		}
		if err := checkType(ctx, tx, e); err != nil {
			return err
		}
		books, err := loadBooks(ctx, tx, e.Entity)
		if err != nil {
			return err
		}
		for _, b := range books {
			if b.name != bookName {
				continue
			}
			p, _, ok, err := b.effective(e)
			if err != nil {
				return err
			}
			if !ok {
				break
			}
			d, err := p.Evaluate(e)
			if err != nil {
				return err
			}
			if len(d.Recognitions) != 1 || d.Recognitions[0].Kind != "re_recognition" {
				return errors.New("expected exactly one re-recognition")
			}
			normalized, err := e.MarshalJSON()
			if err != nil {
				return err
			}
			_, err = tx.Exec(ctx, `INSERT INTO reinstatement_requests(entity,book,operation_id,normalized,decision)
 VALUES($1,$2,$3,$4,$5)`, e.Entity, bookName, e.ID, normalized, d)
			if err != nil {
				return err
			}
			r, err = readReinstatement(ctx, tx, e.Entity, e.ID)
			return err
		}
		return errors.New("no applicable reinstatement policy")
	})
	return r, err
}

func DecideReinstatement(ctx context.Context, db DB, entity, id, digest, reviewer string, approve bool) (string, error) {
	if !ValidReviewer(reviewer) {
		return "", errors.New("invalid reviewer")
	}
	var state string
	err := call(ctx, db, &state, "SELECT osl_decide_reinstatement($1,$2,$3,$4,$5)", entity, id, digest, reviewer, approve)
	return state, err
}

// WithdrawReinstatement takes back an approval found wrong before posting,
// with the reason. Only the approver role can.
func WithdrawReinstatement(ctx context.Context, db DB, entity, id, digest, reviewer, reason string) (string, error) {
	if !ValidReviewer(reviewer) || strings.TrimSpace(reason) == "" {
		return "", errors.New("reviewer and reason required")
	}
	var state string
	err := call(ctx, db, &state, "SELECT osl_withdraw_reinstatement($1,$2,$3,$4,$5)", entity, id, digest, reviewer, reason)
	return state, err
}

// Use the same intake, journal and deferred checks as ordinary events.
// Any failure rolls back the internal event as well as the accounting rows.
func PostReinstatement(ctx context.Context, db DB, entity, id string) (Submission, error) {
	var s Submission
	err := writeTx(ctx, db, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, "SELECT osl_lock_entity($1)", entity); err != nil {
			return err
		}
		r, err := readReinstatement(ctx, tx, entity, id)
		if err != nil {
			return err
		}
		if r.Status == "POSTED" {
			s, err = load(ctx, tx, entity, reinstatementSource, id)
			return err
		}
		if r.Status != "APPROVED" {
			return fmt.Errorf("reinstatement is %s", r.Status)
		}
		var p Policy
		err = tx.QueryRow(ctx, `SELECT p.definition FROM reinstatement_requests q JOIN accounting_policies p
 ON (p.entity,p.book,p.version)=(q.entity,q.book,q.policy_version) WHERE q.entity=$1 AND q.operation_id=$2`, entity, id).Scan(&p)
		if err != nil {
			return err
		}
		s, err = receive(ctx, tx, []book{{name: r.Book, policies: []Policy{p}}}, r.Event)
		if err != nil {
			return err
		}
		if len(s.Books) != 1 || !reflect.DeepEqual(s.Books[0].Decision, &r.Decision) {
			return errors.New("reinstatement did not produce the approved decision")
		}
		return nil
	})
	if err != nil {
		return Submission{}, err
	}
	return s, nil
}
