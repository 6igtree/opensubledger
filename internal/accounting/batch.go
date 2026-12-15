package accounting

import (
	"bufio"
	"context"
	"fmt"
	"io"

	"github.com/jackc/pgx/v5"
)

func DecodeBatch(r io.Reader) ([]Event, error) {
	var events []Event
	s := bufio.NewScanner(r)
	for s.Scan() {
		e, err := DecodeEvent(s.Bytes())
		if err != nil {
			return nil, fmt.Errorf("line %d: %w", len(events)+1, err)
		}
		events = append(events, e)
	}
	if err := s.Err(); err != nil {
		return nil, err
	}
	if len(events) == 0 {
		return nil, fmt.Errorf("empty batch")
	}
	return events, nil
}

// PostBatch imports a small, single-book batch atomically. Explicit allocation
// targets, not source timestamps or transaction IDs, determine dependencies.
func PostBatch(ctx context.Context, c *pgx.Conn, events []Event) ([]Result, error) {
	if len(events) == 0 {
		return nil, fmt.Errorf("empty batch")
	}
	first := events[0]
	pending := make([]int, len(events))
	for i, e := range events {
		if err := e.Validate(); err != nil {
			return nil, fmt.Errorf("event %d: %w", i+1, err)
		}
		if e.Entity != first.Entity || e.Book != first.Book {
			return nil, fmt.Errorf("mixed entities or books")
		}
		pending[i] = i
	}
	results := make([]Result, len(events))
	err := pgx.BeginFunc(ctx, c, func(tx pgx.Tx) error {
		if err := lock(ctx, tx, first.Entity, first.Book); err != nil {
			return fmt.Errorf("lock book (apply a policy first): %w", err)
		}
		var cutoff *string
		err := tx.QueryRow(ctx, `SELECT to_char(max(period),'YYYY-MM') FROM accounting_closes WHERE entity=$1 AND book=$2`, first.Entity, first.Book).Scan(&cutoff)
		if err != nil {
			return err
		}
		for len(pending) > 0 {
			next := make([]int, 0)
			for _, i := range pending {
				e := events[i]
				if (cutoff == nil || e.Date[:7] > *cutoff) && len(events) > 1 && len(e.Allocations) > 0 {
					var missing bool
					err := tx.QueryRow(ctx, `SELECT EXISTS (
 SELECT FROM jsonb_array_elements($3::jsonb) a WHERE NOT EXISTS (
 SELECT FROM journal_entries WHERE entity=$1 AND book=$2
 AND subject=a->>'subject' AND purpose=a->>'purpose'))`, e.Entity, e.Book, e.Allocations).Scan(&missing)
					if err != nil {
						return err
					}
					if missing {
						next = append(next, i)
						continue
					}
				}
				result, err := postLocked(ctx, tx, e, cutoff)
				if err != nil {
					return fmt.Errorf("%s/%s: %w", e.Source, e.ID, err)
				}
				results[i] = result
			}
			if len(next) == len(pending) {
				e := events[next[0]]
				return fmt.Errorf("%s/%s: missing or cyclic allocation dependency", e.Source, e.ID)
			}
			pending = next
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return results, nil
}

// Trace returns the original decisions, including events with no journal lines.
func Trace(ctx context.Context, c *pgx.Conn, entity, book, transaction string) ([]Result, error) {
	if !token.MatchString(transaction) {
		return nil, fmt.Errorf("invalid transaction_id")
	}
	rows, err := c.Query(ctx, `SELECT e.payload,e.version,e.action,e.decision_rule,e.reason,
 COALESCE((SELECT jsonb_agg(jsonb_build_object('rule',j.rule_id,'purpose',j.purpose,'postings',j.postings) ORDER BY j.ordinal)
 FROM journal_entries j WHERE (j.entity,j.book,j.source,j.event_id)=(e.entity,e.book,e.source,e.event_id)),'[]'::jsonb)
 FROM accounting_events e
 WHERE entity=$1 AND book=$2 AND payload->>'transaction_id'=$3
 ORDER BY accounting_date,recorded_at,source,event_id`, entity, book, transaction)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(row pgx.CollectableRow) (Result, error) {
		var r Result
		err := row.Scan(&r.Event, &r.Version, &r.Action, &r.DecisionRule, &r.Reason, &r.Entries)
		return r, err
	})
}
