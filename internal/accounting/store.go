package accounting

import (
	"context"
	_ "embed"
	"errors"
	"fmt"
	"reflect"

	"github.com/jackc/pgx/v5"
)

//go:embed schema.sql
var schema string

func Init(ctx context.Context, c *pgx.Conn) error {
	_, err := c.Exec(ctx, schema)
	return err
}

// Serialize policy changes, posting and closing within a book only.
func lock(ctx context.Context, tx pgx.Tx, entity, book string) error {
	var one int
	return tx.QueryRow(ctx, "SELECT 1 FROM accounting_books WHERE entity=$1 AND book=$2 FOR UPDATE", entity, book).Scan(&one)
}

func Apply(ctx context.Context, c *pgx.Conn, p Policy) error {
	if err := p.Validate(); err != nil {
		return err
	}
	return pgx.BeginFunc(ctx, c, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, "INSERT INTO accounting_books VALUES($1,$2) ON CONFLICT DO NOTHING", p.Entity, p.Book); err != nil {
			return err
		}
		if err := lock(ctx, tx, p.Entity, p.Book); err != nil {
			return err
		}
		var same bool
		err := tx.QueryRow(ctx, "SELECT definition=$4::jsonb FROM accounting_policies WHERE entity=$1 AND book=$2 AND version=$3", p.Entity, p.Book, p.Version, p).Scan(&same)
		if err == nil {
			if same {
				return nil
			}
			return fmt.Errorf("policy version already exists with different contents")
		}
		if !errors.Is(err, pgx.ErrNoRows) {
			return err
		}
		tag, err := tx.Exec(ctx, `INSERT INTO accounting_policies(entity,book,version,effective_from,definition)
 SELECT $1,$2,$3,$4::text::date,$5::jsonb
 WHERE NOT EXISTS (SELECT FROM accounting_policies WHERE entity=$1 AND book=$2 AND (version >= $3 OR effective_from >= $4::text::date))
 AND NOT EXISTS (SELECT FROM accounting_events WHERE entity=$1 AND book=$2 AND accounting_date >= $4::text::date)
 AND NOT EXISTS (SELECT FROM accounting_closes WHERE entity=$1 AND book=$2 AND period >= date_trunc('month',$4::text::date)::date)`, p.Entity, p.Book, p.Version, p.EffectiveFrom, p)
		if err == nil && tag.RowsAffected() != 1 {
			return fmt.Errorf("version and effective date must advance without changing posted or closed history")
		}
		return err
	})
}

func ValidatePeriod(entity, book, month string) error {
	if !token.MatchString(entity) || !token.MatchString(book) || !validDate(month+"-01") {
		return fmt.Errorf("expected entity, book and YYYY-MM")
	}
	return nil
}

func load(ctx context.Context, tx pgx.Tx, e Event) (Result, error) {
	var result Result
	err := tx.QueryRow(ctx, "SELECT payload,version,action,decision_rule,reason FROM accounting_events WHERE entity=$1 AND book=$2 AND source=$3 AND event_id=$4", e.Entity, e.Book, e.Source, e.ID).Scan(&result.Event, &result.Version, &result.Action, &result.DecisionRule, &result.Reason)
	if err != nil {
		return Result{}, err
	}
	rows, err := tx.Query(ctx, "SELECT rule_id,purpose,postings FROM journal_entries WHERE entity=$1 AND book=$2 AND source=$3 AND event_id=$4 ORDER BY ordinal", e.Entity, e.Book, e.Source, e.ID)
	if err != nil {
		return Result{}, err
	}
	result.Entries, err = pgx.CollectRows(rows, pgx.RowToStructByPos[Entry])
	return result, err
}

func Lookup(ctx context.Context, c *pgx.Conn, e Event) (Result, error) {
	var out Result
	err := pgx.BeginTxFunc(ctx, c, pgx.TxOptions{AccessMode: pgx.ReadOnly}, func(tx pgx.Tx) error {
		var err error
		out, err = load(ctx, tx, e)
		return err
	})
	return out, err
}

func Post(ctx context.Context, c *pgx.Conn, e Event) (Result, error) {
	results, err := PostBatch(ctx, c, []Event{e})
	if err != nil {
		return Result{}, err
	}
	return results[0], nil
}

// postLocked runs under the book lock held by PostBatch.
func postLocked(ctx context.Context, tx pgx.Tx, e Event, cutoff *string) (Result, error) {
	old, err := load(ctx, tx, e)
	if err == nil {
		if !reflect.DeepEqual(old.Event, e) {
			return Result{}, fmt.Errorf("conflicting event id %s", e.ID)
		}
		return old, nil
	}
	if !errors.Is(err, pgx.ErrNoRows) {
		return Result{}, err
	}
	if cutoff != nil && e.Date[:7] <= *cutoff {
		return hold(ctx, tx, e, *cutoff)
	}
	var p Policy
	err = tx.QueryRow(ctx, `SELECT definition FROM accounting_policies WHERE entity=$1 AND book=$2 AND effective_from <= $3::text::date ORDER BY effective_from DESC LIMIT 1`, e.Entity, e.Book, e.Date).Scan(&p)
	if err != nil {
		return Result{}, fmt.Errorf("select effective policy: %w", err)
	}
	result, err := p.Evaluate(e)
	if err != nil {
		return Result{}, err
	}
	_, err = tx.Exec(ctx, `INSERT INTO accounting_events(entity,book,source,event_id,subject,accounting_date,version,payload,action,decision_rule,reason,expected_entries) VALUES($1,$2,$3,$4,$5,$6::text::date,$7,$8,$9,$10,$11,$12)`, e.Entity, e.Book, e.Source, e.ID, e.Subject, e.Date, p.Version, e, result.Action, result.DecisionRule, result.Reason, result.Entries)
	if err != nil {
		return Result{}, err
	}
	for i, j := range result.Entries {
		_, err = tx.Exec(ctx, `INSERT INTO journal_entries(entity,book,source,event_id,subject,purpose,rule_id,ordinal,postings) VALUES($1,$2,$3,$4,$5,$6,$7,$8,$9)`, e.Entity, e.Book, e.Source, e.ID, e.Subject, j.Purpose, j.Rule, i, j.Postings)
		if err != nil {
			return Result{}, fmt.Errorf("post %s/%s: %w", e.Subject, j.Purpose, err)
		}
	}
	return result, nil
}

// Replay verifies a posted event against the original policy without writing.
func Replay(ctx context.Context, c *pgx.Conn, key Event) (Result, error) {
	old, err := Lookup(ctx, c, key)
	if err != nil {
		return Result{}, err
	}
	var p Policy
	err = c.QueryRow(ctx, "SELECT definition FROM accounting_policies WHERE entity=$1 AND book=$2 AND version=$3", key.Entity, key.Book, old.Version).Scan(&p)
	if err != nil {
		return Result{}, err
	}
	got, err := p.Evaluate(old.Event)
	if err != nil {
		return Result{}, err
	}
	if !reflect.DeepEqual(got, old) {
		return Result{}, fmt.Errorf("replay mismatch for %s/%s", key.Source, key.ID)
	}
	return got, nil
}
