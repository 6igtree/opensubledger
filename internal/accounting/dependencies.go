package accounting

import (
	"context"
	"errors"

	"github.com/jackc/pgx/v5"
)

type dependency struct {
	Entity, Book, Source, ID string
	Attempt                  int
}

// ResumeDependencies runs a bounded sweep. Each result commits separately.
// The scan is only a hint: racing workers must check again under the entity lock.
func ResumeDependencies(ctx context.Context, db DB) (int, error) {
	var work []dependency
	err := writeTx(ctx, db, func(tx pgx.Tx) error {
		var initialized bool
		if err := tx.QueryRow(ctx, "SELECT to_regclass('osl_dependency_queue') IS NOT NULL").Scan(&initialized); err != nil || !initialized {
			return err
		}
		// Attempt zero denotes a first attempt queued by an explicit backfill.
		// Reserve capacity for both queues on every sweep.
		rows, err := tx.Query(ctx, `(SELECT entity,book,source,event_id,attempt FROM osl_dependency_queue
 WHERE action IS NOT NULL ORDER BY processed_at,entity,book,source,event_id LIMIT 50)
 UNION ALL (SELECT entity,book,source,event_id,0 FROM osl_pending_backfill t
 JOIN accounting_events e USING(entity,source,event_id)
 ORDER BY t.accounting_date,e.occurred_at,e.received_at,entity,book,source,event_id LIMIT 50)`)
		if err != nil {
			return err
		}
		work, err = pgx.CollectRows(rows, pgx.RowToStructByPos[dependency])
		return err
	})
	if err != nil {
		return 0, err
	}
	count := 0
	var failures error
	for _, w := range work {
		if ctx.Err() != nil {
			return count, ctx.Err()
		}
		changed, err := resumeDependency(ctx, db, w)
		if err != nil {
			failures = errors.Join(failures, err)
			continue
		}
		if changed {
			count++
		}
	}
	return count, failures
}

func resumeDependency(ctx context.Context, db DB, w dependency) (bool, error) {
	changed := false
	err := writeTx(ctx, db, func(tx pgx.Tx) error {
		if err := lock(ctx, tx, w.Entity, w.Book); err != nil {
			return err
		}
		if w.Attempt == 0 {
			var err error
			changed, err = processBackfill(ctx, tx, w)
			return err
		}
		var action string
		var e Event
		var p Policy
		a := attempt{book: w.Book, number: w.Attempt + 1}
		err := tx.QueryRow(ctx, `SELECT q.action,e.payload,p.definition,to_char(q.accounting_date,'YYYY-MM-DD'),p.version,'dependency:'||gen_random_uuid()::text
 FROM osl_dependency_queue q JOIN accounting_events e USING(entity,source,event_id)
 JOIN accounting_policies p ON (p.entity,p.book,p.version)=(q.entity,q.book,osl_policy_in_force(q.entity,q.book,q.accounting_date))
 WHERE (q.entity,q.book,q.source,q.event_id,q.attempt)=($1,$2,$3,$4,$5) AND q.action IS NOT NULL`, w.Entity, w.Book, w.Source, w.ID, w.Attempt).Scan(&action, &e, &p, &a.date, &a.version, &a.op)
		if errors.Is(err, pgx.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		changed = true
		if action != "READY" {
			return a.insert(ctx, tx, e, StatusHeld, &Hold{Reason: action}, nil)
		}
		return decide(ctx, tx, w.Book, p, a.date, e, a)
	})
	return changed && err == nil, err
}
