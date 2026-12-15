package accounting

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
)

var ErrReconcile = errors.New("journal coverage or balance mismatch")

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

type candidate struct {
	Review
	report Report
	csv    bytes.Buffer
}

var ErrPeriodOrder = errors.New("close months in sequence from the first activity, check for gaps in existing closes")

// Prior months are sealed. Re-check that this month's journals equal the
// plans frozen with their decisions and that both sides agree, independently
// of the commit-time checks.
func reconcile(ctx context.Context, tx pgx.Tx, entity, book string, date time.Time) (*candidate, error) {
	x := new(candidate)
	var allowed bool
	if err := tx.QueryRow(ctx, "SELECT osl_can_close($1,$2,$3)", entity, book, date).Scan(&allowed); err != nil {
		return nil, err
	}
	if !allowed {
		return nil, ErrPeriodOrder
	}
	end := date.AddDate(0, 1, 0)
	var mismatch bool
	err := tx.QueryRow(ctx, `SELECT count(*),count(*) FILTER (WHERE outcome='NO_POSTING_REQUIRED'),
 coalesce(bool_or(accounting_date>=$3 AND NOT osl_decision_matches(entity,book,source,event_id)),false),
 (SELECT count(*) FROM osl_processing WHERE entity=$1 AND book=$2 AND status='HELD' AND accounting_date>=$3 AND accounting_date<$4),
 (SELECT count(*) FROM osl_processing WHERE entity=$1 AND book=$2 AND status='FAILED' AND accounting_date>=$3 AND accounting_date<$4)
 FROM accounting_decisions WHERE entity=$1 AND book=$2 AND accounting_date<$4`, entity, book, date, end).Scan(&x.Decisions, &x.NoPosting, &mismatch, &x.Held, &x.Failed)
	if err != nil {
		return nil, err
	}
	var balanced bool
	err = tx.QueryRow(ctx, `SELECT b.currency,
 osl_amount(coalesce(sum(l.amount) FILTER (WHERE l.side='debit'),0),b.currency),
 osl_amount(coalesce(sum(l.amount) FILTER (WHERE l.side='credit'),0),b.currency),
 coalesce(sum(l.amount) FILTER (WHERE l.side='debit'),0)=coalesce(sum(l.amount) FILTER (WHERE l.side='credit'),0)
 FROM accounting_books b LEFT JOIN osl_lines l ON (l.entity,l.book)=(b.entity,b.book) AND l.accounting_date>=$3 AND l.accounting_date<$4
 WHERE b.entity=$1 AND b.book=$2 GROUP BY b.currency`, entity, book, date, end).Scan(&x.Currency, &x.Debit, &x.Credit, &balanced)
	if err != nil {
		return nil, err
	}
	if mismatch || !balanced {
		return nil, ErrReconcile
	}
	x.report, err = compute(ctx, tx, entity, book, date)
	if err != nil {
		return nil, err
	}
	x.OpenItems = len(x.report.Items)
	if err = writeJournal(ctx, tx, entity, book, date, &x.csv); err != nil {
		return nil, err
	}
	h := sha256.New()
	if err = json.NewEncoder(h).Encode(x.report); err != nil {
		return nil, err
	}
	h.Write(x.csv.Bytes())
	x.Digest = fmt.Sprintf("%x", h.Sum(nil))
	return x, nil
}

type Request struct{ Entity, Book, Month, RunID string }

func (r Request) locked(ctx context.Context, db DB, fn func(pgx.Tx, time.Time) error) error {
	if err := ValidatePeriod(r.Entity, r.Book, r.Month); err != nil {
		return err
	}
	if !token.MatchString(r.RunID) {
		return errors.New("invalid run ID")
	}
	date, _ := time.Parse("2006-01", r.Month)
	return pgx.BeginFunc(ctx, db, func(tx pgx.Tx) error {
		if err := lock(ctx, tx, r.Entity, r.Book); err != nil {
			return err
		}
		return fn(tx, date)
	})
}

func (r Request) Prepare(ctx context.Context, db DB) (bool, error) {
	var closed bool
	err := r.locked(ctx, db, func(tx pgx.Tx, date time.Time) error {
		var exists bool
		err := tx.QueryRow(ctx, `SELECT EXISTS(SELECT FROM accounting_closes WHERE entity=$1 AND book=$2 AND period=$3),
 EXISTS(SELECT FROM close_reviews WHERE entity=$1 AND book=$2 AND period=$3 AND run_id=$4)`, r.Entity, r.Book, date, r.RunID).Scan(&closed, &exists)
		if err != nil || closed || exists {
			return err
		}
		x, err := reconcile(ctx, tx, r.Entity, r.Book, date)
		if err != nil {
			return err
		}
		_, err = tx.Exec(ctx, "INSERT INTO close_reviews(run_id,entity,book,period,summary) VALUES($1,$2,$3,$4,$5)", r.RunID, r.Entity, r.Book, date, x.Review)
		return err
	})
	return closed, err
}

func (r Request) Decide(ctx context.Context, db DB, reviewer string, approve bool) (string, error) {
	if !ValidReviewer(reviewer) {
		return "", errors.New("invalid reviewer")
	}
	var outcome string
	err := r.locked(ctx, db, func(tx pgx.Tx, date time.Time) error {
		var prev Review
		var closed bool
		err := tx.QueryRow(ctx, `SELECT summary,coalesce(outcome,''),EXISTS(SELECT FROM accounting_closes WHERE entity=$1 AND book=$2 AND period=$3)
 FROM close_reviews LEFT JOIN close_decisions USING(run_id) WHERE entity=$1 AND book=$2 AND period=$3 AND run_id=$4`, r.Entity, r.Book, date, r.RunID).Scan(&prev, &outcome, &closed)
		if err != nil || outcome != "" {
			return err
		}
		outcome = "REJECTED"
		if approve {
			outcome = "STALE"
			if !closed {
				x, err := reconcile(ctx, tx, r.Entity, r.Book, date)
				if err != nil && !errors.Is(err, ErrPeriodOrder) {
					return err
				}
				if err == nil && x.Review == prev {
					outcome = "CLOSED"
					_, err = tx.Exec(ctx, "INSERT INTO accounting_closes(entity,book,period) VALUES($1,$2,$3)", r.Entity, r.Book, date)
					if err != nil {
						return err
					}
					x.report.Closed = true
					_, err = tx.Exec(ctx, "INSERT INTO accounting_snapshots(entity,book,period,report,journal_csv) VALUES($1,$2,$3,$4,$5)", r.Entity, r.Book, date, x.report, x.csv.Bytes())
					if err != nil {
						return err
					}
				}
			}
		}
		_, err = tx.Exec(ctx, "INSERT INTO close_decisions(run_id,reviewer,outcome) VALUES($1,$2,$3)", r.RunID, reviewer, outcome)
		return err
	})
	return outcome, err
}

func ValidReviewer(id string) bool { return token.MatchString(id) }

// CloseReview is a close request with its summary and current decision.
type CloseReview struct {
	Request  Request `json:"request"`
	Summary  Review  `json:"summary"`
	Decision string  `json:"decision"`
	Reviewer string  `json:"reviewer"`
}

func LoadReview(ctx context.Context, db DB, runID string) (CloseReview, error) {
	v := CloseReview{Request: Request{RunID: runID}}
	err := pgx.BeginTxFunc(ctx, db, pgx.TxOptions{AccessMode: pgx.ReadOnly}, func(tx pgx.Tx) error {
		return tx.QueryRow(ctx, `SELECT entity,book,to_char(period,'YYYY-MM'),summary,coalesce(outcome,'PENDING'),coalesce(reviewer,'')
 FROM close_reviews LEFT JOIN close_decisions USING(run_id) WHERE run_id=$1`, runID).Scan(&v.Request.Entity, &v.Request.Book, &v.Request.Month, &v.Summary, &v.Decision, &v.Reviewer)
	})
	return v, err
}
