package accounting

import (
	"bytes"
	"context"
	"encoding/csv"
	"io"
	"time"

	"github.com/jackc/pgx/v5"
)

// Amounts are decimal strings in the book currency. Sums may exceed int64
// even when every line fits.
type Balance struct {
	Account string `json:"account"`
	Debit   string `json:"debit"`
	Credit  string `json:"credit"`
	Net     string `json:"net_debit"`
}

// OpenItem is a tracked line with a remainder, addressed for allocation by
// any of its coverage keys and its purpose.
type OpenItem struct {
	Source    string   `json:"source"`
	EventID   string   `json:"event_id"`
	Purpose   string   `json:"purpose"`
	Keys      []string `json:"keys"`
	Account   string   `json:"account"`
	Party     string   `json:"party"`
	Side      string   `json:"side"`
	Original  string   `json:"original"`
	Remaining string   `json:"remaining"`
}
type Report struct {
	Entity   string     `json:"entity"`
	Book     string     `json:"book"`
	Month    string     `json:"month"`
	Currency string     `json:"currency"`
	Closed   bool       `json:"closed"`
	Balances []Balance  `json:"balances"`
	Items    []OpenItem `json:"open_items"`
}

func compute(ctx context.Context, tx pgx.Tx, entity, book string, start time.Time) (Report, error) {
	r := Report{Entity: entity, Book: book, Month: start.Format("2006-01")}
	end := start.AddDate(0, 1, 0)
	if err := tx.QueryRow(ctx, "SELECT currency FROM accounting_books WHERE entity=$1 AND book=$2", entity, book).Scan(&r.Currency); err != nil {
		return Report{}, err
	}
	rows, err := tx.Query(ctx, `SELECT account,
 osl_amount(coalesce(sum(amount) FILTER (WHERE side='debit'),0),$4),
 osl_amount(coalesce(sum(amount) FILTER (WHERE side='credit'),0),$4),
 osl_amount(sum(CASE WHEN side='debit' THEN amount ELSE -amount END),$4)
 FROM osl_lines WHERE entity=$1 AND book=$2 AND accounting_date<$3 GROUP BY account ORDER BY account COLLATE "C"`, entity, book, end, r.Currency)
	if err != nil {
		return Report{}, err
	}
	if r.Balances, err = pgx.CollectRows(rows, pgx.RowToStructByPos[Balance]); err != nil {
		return Report{}, err
	}
	rows, err = tx.Query(ctx, `SELECT l.source,l.event_id,l.purpose,l.keys,l.account,l.party,l.side,
 osl_amount(l.amount,l.currency),osl_amount(l.amount-x.applied,l.currency)
 FROM osl_lines l CROSS JOIN LATERAL (SELECT coalesce(sum(a.amount),0) applied FROM allocations a
  JOIN journal_entries j ON j.id=a.entry_id
  WHERE (a.target_entry_id,a.target_line_no)=(l.entry_id,l.line_no) AND j.accounting_date<$3) x
 WHERE l.entity=$1 AND l.book=$2 AND l.accounting_date<$3 AND l.item='open' AND l.amount>x.applied
 ORDER BY l.accounting_date,l.source,l.event_id,l.ordinal,l.line_no`, entity, book, end)
	if err != nil {
		return Report{}, err
	}
	r.Items, err = pgx.CollectRows(rows, pgx.RowToStructByPos[OpenItem])
	return r, err
}

func readMonth(ctx context.Context, db DB, entity, book, month string, read func(pgx.Tx, time.Time, bool) error) error {
	if err := ValidatePeriod(entity, book, month); err != nil {
		return err
	}
	start, _ := time.Parse("2006-01", month)
	return pgx.BeginTxFunc(ctx, db, pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly}, func(tx pgx.Tx) error {
		var closed bool
		err := tx.QueryRow(ctx, `SELECT EXISTS(SELECT FROM accounting_closes WHERE entity=b.entity AND book=b.book AND period=$3)
 FROM accounting_books b WHERE b.entity=$1 AND b.book=$2`, entity, book, start).Scan(&closed)
		if err != nil {
			return err
		}
		return read(tx, start, closed)
	})
}

// MonthEnd reports cumulative balances and open items at month end. Closed
// months return the snapshot frozen at close.
func MonthEnd(ctx context.Context, db DB, entity, book, month string) (Report, error) {
	var r Report
	err := readMonth(ctx, db, entity, book, month, func(tx pgx.Tx, start time.Time, closed bool) error {
		if closed {
			return tx.QueryRow(ctx, "SELECT report FROM accounting_snapshots WHERE entity=$1 AND book=$2 AND period=$3", entity, book, start).Scan(&r)
		}
		var err error
		r, err = compute(ctx, tx, entity, book, start)
		return err
	})
	return r, err
}

// JournalCSV writes the month's journal lines with their decision versions.
// Closed months return the bytes frozen at close.
func JournalCSV(ctx context.Context, db DB, entity, book, month string, w io.Writer) error {
	return readMonth(ctx, db, entity, book, month, func(tx pgx.Tx, start time.Time, closed bool) error {
		if !closed {
			return writeJournal(ctx, tx, entity, book, start, w)
		}
		var data []byte
		if err := tx.QueryRow(ctx, "SELECT journal_csv FROM accounting_snapshots WHERE entity=$1 AND book=$2 AND period=$3", entity, book, start).Scan(&data); err != nil {
			return err
		}
		_, err := io.Copy(w, bytes.NewReader(data))
		return err
	})
}

func writeJournal(ctx context.Context, tx pgx.Tx, entity, book string, start time.Time, w io.Writer) error {
	rows, err := tx.Query(ctx, `SELECT ARRAY[to_char(accounting_date,'YYYY-MM-DD'),source,event_id,purpose,rule_id,policy_version::text,
 account,side,osl_amount(amount,currency),currency,coalesce(party,'')]
 FROM osl_lines WHERE entity=$1 AND book=$2 AND accounting_date>=$3 AND accounting_date<$4
 ORDER BY accounting_date,source,event_id,ordinal,line_no`, entity, book, start, start.AddDate(0, 1, 0))
	if err != nil {
		return err
	}
	defer rows.Close()
	out := csv.NewWriter(w)
	if err := out.Write([]string{"date", "source", "event_id", "purpose", "rule", "policy_version", "account", "side", "amount", "currency", "party"}); err != nil {
		return err
	}
	for rows.Next() {
		var record []string
		if err := rows.Scan(&record); err != nil {
			return err
		}
		if err := out.Write(record); err != nil {
			return err
		}
	}
	if err := rows.Err(); err != nil {
		return err
	}
	out.Flush()
	return out.Error()
}
