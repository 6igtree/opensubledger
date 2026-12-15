package accounting

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"time"

	"github.com/jackc/pgx/v5"
)

var ErrReconcile = errors.New("journal coverage or balance mismatch")

type Review struct {
	Events    int64  `json:"events_to_date"`
	NoPosting int64  `json:"no_posting_to_date"`
	Debit     string `json:"debit_jpy"`
	Credit    string `json:"credit_jpy"`
	OpenItems int    `json:"open_items"`
	Digest    string `json:"digest"`
}

type candidate struct {
	Review
	report Report
	csv    bytes.Buffer
}

var ErrPeriodOrder = errors.New("close months in sequence from the first activity, check for gaps in existing closes")

// Re-evaluate only decisions written before expected_entries existed.
func checkLegacy(ctx context.Context, tx pgx.Tx, entity, book string, date time.Time) error {
	rows, err := tx.Query(ctx, `SELECT e.payload,e.version,e.action,e.decision_rule,e.reason,p.definition,
 coalesce(jsonb_agg(jsonb_build_object('rule',j.rule_id,'purpose',j.purpose,'postings',j.postings)
 ORDER BY j.ordinal) FILTER (WHERE j.ordinal IS NOT NULL),'[]'::jsonb),
 coalesce(min(j.ordinal)=0 AND max(j.ordinal)=count(j.ordinal)-1,true)
 FROM accounting_events e JOIN accounting_policies p USING(entity,book,version)
 LEFT JOIN journal_entries j ON (j.entity,j.book,j.source,j.event_id)=(e.entity,e.book,e.source,e.event_id)
 WHERE e.entity=$1 AND e.book=$2 AND e.accounting_date >= $3 AND e.accounting_date < $4 AND e.expected_entries IS NULL
 GROUP BY e.entity,e.book,e.source,e.event_id,p.entity,p.book,p.version`, entity, book, date, date.AddDate(0, 1, 0))
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var actual Result
		var p Policy
		var contiguous bool
		if err = rows.Scan(&actual.Event, &actual.Version, &actual.Action, &actual.DecisionRule, &actual.Reason, &p, &actual.Entries, &contiguous); err != nil {
			return err
		}
		want, err := p.Evaluate(actual.Event)
		if err != nil || !contiguous || !reflect.DeepEqual(want, actual) {
			return ErrReconcile
		}
	}
	return rows.Err()
}

// Prior months are sealed. Compare this month's complete ordered journal plans
// with actual postings, including all dimensions and allocations.
func reconcile(ctx context.Context, tx pgx.Tx, entity, book string, date time.Time) (*candidate, error) {
	x := new(candidate)
	var allowed bool
	if err := tx.QueryRow(ctx, "SELECT osl_can_close($1,$2,$3)", entity, book, date).Scan(&allowed); err != nil {
		return nil, err
	}
	if !allowed {
		return nil, ErrPeriodOrder
	}
	if err := checkLegacy(ctx, tx, entity, book, date); err != nil {
		return nil, err
	}
	var missing bool
	err := tx.QueryRow(ctx, `SELECT count(*),count(*) FILTER(WHERE action='NO_POSTING'),
 EXISTS(SELECT FROM accounting_events e WHERE e.entity=$1 AND e.book=$2 AND e.accounting_date >= $3
 AND e.accounting_date < $4 AND e.expected_entries IS NOT NULL AND (
 (e.action='POST') <> (jsonb_array_length(e.expected_entries)>0)
 OR (SELECT count(*) <> jsonb_array_length(e.expected_entries)
 OR bool_or(j.ordinal<0 OR e.expected_entries->j.ordinal IS DISTINCT FROM
 jsonb_build_object('rule',j.rule_id,'purpose',j.purpose,'postings',j.postings))
 FROM journal_entries j WHERE (j.entity,j.book,j.source,j.event_id)=(e.entity,e.book,e.source,e.event_id))))
 FROM accounting_events WHERE entity=$1 AND book=$2 AND accounting_date<$4`, entity, book, date, date.AddDate(0, 1, 0)).Scan(&x.Events, &x.NoPosting, &missing)
	if err != nil {
		return nil, err
	}
	err = tx.QueryRow(ctx, `SELECT coalesce(sum(yen) FILTER(WHERE side='debit'),0)::text,coalesce(sum(yen) FILTER(WHERE side='credit'),0)::text
 FROM osl_lines WHERE entity=$1 AND book=$2 AND accounting_date >= $3 AND accounting_date < $4`, entity, book, date, date.AddDate(0, 1, 0)).Scan(&x.Debit, &x.Credit)
	if err != nil {
		return nil, err
	}
	if missing || x.Debit != x.Credit {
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

func (r Request) locked(ctx context.Context, c *pgx.Conn, fn func(pgx.Tx, time.Time) error) error {
	if err := ValidatePeriod(r.Entity, r.Book, r.Month); err != nil {
		return err
	}
	if !token.MatchString(r.RunID) {
		return errors.New("invalid run ID")
	}
	date, _ := time.Parse("2006-01", r.Month)
	return pgx.BeginFunc(ctx, c, func(tx pgx.Tx) error {
		if err := lock(ctx, tx, r.Entity, r.Book); err != nil {
			return err
		}
		return fn(tx, date)
	})
}

func (r Request) Prepare(ctx context.Context, c *pgx.Conn) (bool, error) {
	var closed bool
	err := r.locked(ctx, c, func(tx pgx.Tx, date time.Time) error {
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

func (r Request) Decide(ctx context.Context, c *pgx.Conn, reviewer string, approve bool) (string, error) {
	if !ValidReviewer(reviewer) {
		return "", errors.New("invalid reviewer")
	}
	var outcome string
	err := r.locked(ctx, c, func(tx pgx.Tx, date time.Time) error {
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
