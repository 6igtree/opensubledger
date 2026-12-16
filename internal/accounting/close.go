package accounting

import (
	"context"
	"errors"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

var (
	ErrUnresolved           = errors.New("unresolved events through close month")
	ErrPendingReinstatement = errors.New("resolve pending reinstatements before closing")
	ErrQuarantine           = errors.New("unresolved conflicting events: inspect quarantine before closing")
	ErrReconcile            = errors.New("journal coverage or balance mismatch")
	ErrPeriodOrder          = errors.New("close months in sequence from the first activity, check for gaps in existing closes")
	ErrDigest               = errors.New("the digest differs from the stored review")
	ErrDecided              = errors.New("the review was already decided or is no longer pending")
	ErrNotWithdrawable      = errors.New("only an approved reinstatement that is not posted can be withdrawn")
)

// Review is what an approver sees and approves; the digest identifies its
// full contents (see osl_close_material).
type Review struct {
	Decisions int64  `json:"decisions_to_date"`
	NoPosting int64  `json:"no_posting_to_date"`
	Held      int64  `json:"held_in_period"`
	Failed    int64  `json:"failed_in_period"`
	Currency  string `json:"currency"`
	Debit     string `json:"debit"`
	Credit    string `json:"credit"`
	OpenItems int    `json:"open_items"`
	Digest    string `json:"digest"`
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
	if err := ValidatePeriod(r.Entity, r.Book, r.Month); err != nil {
		return false, err
	}
	if !token.MatchString(r.RunID) {
		return false, errors.New("invalid run ID")
	}
	var closed bool
	err := call(ctx, db, &closed, "SELECT osl_prepare_close($1,$2,$3,$4::text::date)", r.RunID, r.Entity, r.Book, r.Month+"-01")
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
 coalesce(x.outcome,CASE a.approve WHEN true THEN 'APPROVED' WHEN false THEN 'REJECTED' ELSE 'PENDING' END),
 coalesce(a.reviewer,''),coalesce(a.decided_by,''),a.decided_at,x.recorded_at
 FROM close_reviews c LEFT JOIN close_approvals a USING(run_id) LEFT JOIN close_results x USING(run_id) WHERE c.run_id=$1`, runID).
			Scan(&v.Request.Entity, &v.Request.Book, &v.Request.Month, &v.Summary, &v.Decision, &v.Reviewer, &v.DecidedBy, &v.DecidedAt, &v.RecordedAt)
	})
	return v, err
}
