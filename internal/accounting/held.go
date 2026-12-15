package accounting

import (
	"context"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
)

// HELD is an intake status. It produces neither a decision nor a journal.
const ActionHeld = "HELD"

type HeldEvent struct {
	Event         Event     `json:"event"`
	ReceivedAt    time.Time `json:"received_at"`
	ClosedThrough string    `json:"closed_through"`
}

func hold(ctx context.Context, tx pgx.Tx, e Event, cutoff string) (Result, error) {
	tag, err := tx.Exec(ctx, `INSERT INTO held_events(entity,book,source,event_id,accounting_date,payload,closed_through)
 VALUES($1,$2,$3,$4,$5::text::date,$6,($7::text||'-01')::date) ON CONFLICT DO NOTHING`, e.Entity, e.Book, e.Source, e.ID, e.Date, e, cutoff)
	if err != nil {
		return Result{}, err
	}
	if tag.RowsAffected() == 0 {
		var same bool
		err = tx.QueryRow(ctx, `SELECT payload=$5::jsonb FROM held_events WHERE entity=$1 AND book=$2 AND source=$3 AND event_id=$4`, e.Entity, e.Book, e.Source, e.ID, e).Scan(&same)
		if err != nil {
			return Result{}, err
		}
		if !same {
			return Result{}, fmt.Errorf("conflicting held event id %s", e.ID)
		}
	}
	return Result{Event: e, Action: ActionHeld, Reason: "CLOSED_PERIOD", Entries: []Entry{}}, nil
}

func Held(ctx context.Context, c *pgx.Conn, entity, book, month string) ([]HeldEvent, error) {
	if err := ValidatePeriod(entity, book, month); err != nil {
		return nil, err
	}
	rows, err := c.Query(ctx, `SELECT payload,received_at,to_char(closed_through,'YYYY-MM') FROM held_events
 WHERE entity=$1 AND book=$2 AND accounting_date >= $3::text::date AND accounting_date < $3::text::date + interval '1 month'
 ORDER BY received_at,source,event_id`, entity, book, month+"-01")
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, pgx.RowToStructByPos[HeldEvent])
}
