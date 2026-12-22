package accounting

import (
	"context"
	"encoding/json"
	"errors"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

var (
	ErrDueDeferral          = errors.New("resolve due deferred recognitions before closing: inspect close-check")
	ErrUnresolved           = errors.New("unresolved events through close month")
	ErrPendingReinstatement = errors.New("resolve pending reinstatements before closing")
	ErrQuarantine           = errors.New("unresolved conflicting events: inspect quarantine before closing")
	ErrReconcile            = errors.New("journal coverage or balance mismatch")
	ErrPeriodOrder          = errors.New("close months in sequence from the configured start or first activity")
	ErrDigest               = errors.New("the digest differs from the stored review")
	ErrDecided              = errors.New("the review was already decided or is no longer pending")
	ErrNotWithdrawable      = errors.New("only an approved reinstatement that is not posted can be withdrawn")
)

// Review is what an approver sees and approves; the digest identifies its
// full contents (see osl_close_material).
type Review struct {
	FirstPeriod string `json:"first_period,omitempty"`
	Decisions   int64  `json:"decisions_to_date"`
	NoPosting   int64  `json:"no_posting_to_date"`
	Held        int64  `json:"held_in_period"`
	Failed      int64  `json:"failed_in_period"`
	Currency    string `json:"currency"`
	Debit       string `json:"debit"`
	Credit      string `json:"credit"`
	OpenItems   int    `json:"open_items"`
	Digest      string `json:"digest"`
}

type BlockerGroup struct {
	Count int64             `json:"count"`
	Items []json.RawMessage `json:"items"`
}

type CloseCheck struct {
	InOrder    bool                    `json:"in_order"`
	Reconciled bool                    `json:"reconciled"`
	Summary    Review                  `json:"summary"`
	Blockers   map[string]BlockerGroup `json:"blockers"`
}

// CheckClose reads the same snapshot as preparation without creating or expiring a review.
func CheckClose(ctx context.Context, db DB, entity, book, month string) (CloseCheck, error) {
	var v CloseCheck
	if err := ValidatePeriod(entity, book, month); err != nil {
		return v, err
	}
	err := pgx.BeginTxFunc(ctx, db, pgx.TxOptions{AccessMode: pgx.ReadOnly}, func(tx pgx.Tx) error {
		return tx.QueryRow(ctx, `SELECT m.in_order,m.reconciled,m.summary,m.summary->'blockers'
 FROM accounting_books b CROSS JOIN LATERAL osl_close_material(b.entity,b.book,$3::text::date) m
 WHERE b.entity=$1 AND b.book=$2`, entity, book, month+"-01").Scan(&v.InOrder, &v.Reconciled, &v.Summary, &v.Blockers)
	})
	return v, err
}

type Request struct{ Entity, Book, Month, RunID string }

// call runs one close function in its own transaction.
func call(ctx context.Context, db DB, dst any, sql string, args ...any) error {
	return closeError(writeTx(ctx, db, func(tx pgx.Tx) error { return tx.QueryRow(ctx, sql, args...).Scan(dst) }))
}

// closeError maps the errors the close functions raise.
func closeError(err error) error {
	pg, ok := errors.AsType[*pgconn.PgError](err)
	switch {
	case !ok:
		return err
	case pg.Code == "P0002":
		return pgx.ErrNoRows
	case pg.Code == "OSL01":
		return ErrPeriodOrder
	case pg.Code == "OSL02":
		return ErrReconcile
	case pg.Code == "OSL03":
		return ErrDigest
	case pg.Code == "OSL11":
		return ErrDueDeferral
	case pg.Code == "OSL10":
		return ErrUnresolved
	case pg.Code == "OSL08":
		return ErrPendingReinstatement
	case pg.Code == "OSL05":
		return ErrQuarantine
	case pg.Code == "OSL04":
		return ErrDecided
	case pg.Code == "OSL09":
		return ErrNotWithdrawable
	}
	return err
}

// Prepare stores the review of the run and reports whether the month is
// already closed. It runs as osl_app.
func (r Request) Prepare(ctx context.Context, db DB) (bool, error) {
	return r.PrepareUntil(ctx, db, time.Time{})
}

// PrepareUntil pins the workflow deadline, including time spent waiting
// for a worker. A zero deadline uses the database's seven-day limit.
func (r Request) PrepareUntil(ctx context.Context, db DB, deadline time.Time) (bool, error) {
	if err := ValidatePeriod(r.Entity, r.Book, r.Month); err != nil {
		return false, err
	}
	if !token.MatchString(r.RunID) {
		return false, errors.New("invalid run ID")
	}
	var closed bool
	var expires *time.Time
	if !deadline.IsZero() {
		expires = &deadline
	}
	err := call(ctx, db, &closed, "SELECT osl_prepare_close($1,$2,$3,$4::text::date,$5)", r.RunID, r.Entity, r.Book, r.Month+"-01", expires)
	return closed, err
}

// Decide records an approver's decision on the review with the given
// digest. It runs as osl_approver; osl_app cannot call it.
func Decide(ctx context.Context, db DB, runID, digest, reviewer string, approve bool) (string, error) {
	if !ValidReviewer(reviewer) {
		return "", errors.New("invalid reviewer")
	}
	var state string
	err := call(ctx, db, &state, "SELECT osl_decide_close($1,$2,$3,$4)", runID, digest, approve, reviewer)
	return state, err
}

// Confirm closes the month of an approved run if nothing changed since the
// review: CLOSED, STALE or REJECTED, recorded once, or PENDING without a
// decision. It runs as osl_app.
func Confirm(ctx context.Context, db DB, runID string) (string, error) {
	var outcome string
	err := call(ctx, db, &outcome, "SELECT osl_confirm_close($1)", runID)
	return outcome, err
}

func ValidReviewer(id string) bool { return token.MatchString(id) }

// CloseReview is a close run with its summary and state: PENDING, APPROVED
// or REJECTED before confirmation, then the recorded result.
type CloseReview struct {
	ExpiresAt  time.Time  `json:"expires_at"`
	Request    Request    `json:"request"`
	Summary    Review     `json:"summary"`
	Decision   string     `json:"decision"`
	Reviewer   string     `json:"reviewer"`
	DecidedBy  string     `json:"decided_by,omitempty"`
	DecidedAt  *time.Time `json:"decided_at,omitempty"`
	RecordedAt *time.Time `json:"recorded_at,omitempty"`
}

func LoadReview(ctx context.Context, db DB, runID string) (CloseReview, error) {
	v := CloseReview{Request: Request{RunID: runID}}
	err := pgx.BeginTxFunc(ctx, db, pgx.TxOptions{AccessMode: pgx.ReadOnly}, func(tx pgx.Tx) error {
		return tx.QueryRow(ctx, `SELECT c.entity,c.book,to_char(c.period,'YYYY-MM'),c.summary||jsonb_build_object('digest',c.digest),
 coalesce(x.outcome,CASE WHEN a.approve THEN 'APPROVED' WHEN NOT a.approve THEN 'REJECTED'
 WHEN c.expires_at<=clock_timestamp() THEN 'EXPIRED' ELSE 'PENDING' END),
 coalesce(a.reviewer,''),coalesce(a.decided_by,''),a.decided_at,x.recorded_at,c.expires_at
 FROM close_reviews c LEFT JOIN close_approvals a USING(run_id) LEFT JOIN close_results x USING(run_id) WHERE c.run_id=$1`, runID).
			Scan(&v.Request.Entity, &v.Request.Book, &v.Request.Month, &v.Summary, &v.Decision, &v.Reviewer, &v.DecidedBy, &v.DecidedAt, &v.RecordedAt, &v.ExpiresAt)
	})
	return v, err
}

// RecoverExpiredCloses settles reviews even when the workflow timed out
// before its last poll. Confirm rechecks the decision under the entity lock.
func RecoverExpiredCloses(ctx context.Context, db DB) (int, error) {
	var runs []string
	err := writeTx(ctx, db, func(tx pgx.Tx) error {
		var initialized bool
		if err := tx.QueryRow(ctx, "SELECT to_regclass('close_reviews') IS NOT NULL").Scan(&initialized); err != nil || !initialized {
			return err
		}
		rows, err := tx.Query(ctx, `SELECT r.run_id FROM close_reviews r
 WHERE r.expires_at<=statement_timestamp() AND NOT EXISTS(SELECT FROM close_results x WHERE x.run_id=r.run_id)
 ORDER BY r.expires_at,r.run_id LIMIT 10`)
		if err != nil {
			return err
		}
		runs, err = pgx.CollectRows(rows, pgx.RowTo[string])
		return err
	})
	if err != nil {
		return 0, err
	}
	var failures error
	for _, id := range runs {
		if _, err := Confirm(ctx, db, id); err != nil {
			failures = errors.Join(failures, err)
		}
	}
	return len(runs), failures
}
