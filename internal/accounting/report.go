package accounting

import (
	"context"
	"encoding/csv"

	"bytes"
	"errors"
	"io"
	"time"

	"github.com/jackc/pgx/v5"
)

type Balance struct {
	Account string `json:"account"`
	// Numeric sums may exceed int64 even when every individual journal fits.
	Debit  string `json:"debit_jpy"`
	Credit string `json:"credit_jpy"`
	Net    string `json:"net_debit_jpy"`
}
type OpenItem struct {
	Subject   string `json:"subject"`
	Purpose   string `json:"purpose"`
	Account   string `json:"account"`
	Party     string `json:"party"`
	Side      string `json:"side"`
	Original  int64  `json:"original_jpy"`
	Remaining int64  `json:"remaining_jpy"`
}
type Report struct {
	Entity   string     `json:"entity"`
	Book     string     `json:"book"`
	Month    string     `json:"month"`
	Closed   bool       `json:"closed"`
	Balances []Balance  `json:"balances"`
	Items    []OpenItem `json:"open_items"`
}

func compute(ctx context.Context, tx pgx.Tx, entity, book string, start time.Time) (Report, error) {
	r := Report{Entity: entity, Book: book, Month: start.Format("2006-01")}
	end := start.AddDate(0, 1, 0)
	rows, err := tx.Query(ctx, `SELECT account,
 sum(CASE WHEN side='debit' THEN yen ELSE 0 END)::text,
 sum(CASE WHEN side='credit' THEN yen ELSE 0 END)::text,
 sum(CASE WHEN side='debit' THEN yen ELSE -yen END)::text
 FROM osl_lines WHERE entity=$1 AND book=$2 AND accounting_date<$3 GROUP BY account ORDER BY account`, entity, book, end)
	if err != nil {
		return Report{}, err
	}
	r.Balances, err = pgx.CollectRows(rows, pgx.RowToStructByPos[Balance])
	if err != nil {
		return Report{}, err
	}
	rows, err = tx.Query(ctx, `WITH applied AS (
 SELECT subject,purpose,account,sum(yen) AS amount FROM osl_allocations
 WHERE entity=$1 AND book=$2 AND accounting_date<$3 GROUP BY subject,purpose,account
 )
 SELECT subject,purpose,account,party,side,yen,(yen-coalesce(amount,0))::bigint
 FROM osl_lines LEFT JOIN applied USING(subject,purpose,account)
 WHERE entity=$1 AND book=$2 AND accounting_date<$3 AND item='open' AND yen>coalesce(amount,0)
 ORDER BY subject,purpose,account`, entity, book, end)
	if err != nil {
		return Report{}, err
	}
	r.Items, err = pgx.CollectRows(rows, pgx.RowToStructByPos[OpenItem])
	return r, err
}

func readMonth(ctx context.Context, c *pgx.Conn, entity, book, month string, read func(pgx.Tx, time.Time, bool) error) error {
	if err := ValidatePeriod(entity, book, month); err != nil {
		return err
	}
	start, _ := time.Parse("2006-01", month)
	return pgx.BeginTxFunc(ctx, c, pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly}, func(tx pgx.Tx) error {
		var closed, saved bool
		err := tx.QueryRow(ctx, `SELECT c.period IS NOT NULL,s.period IS NOT NULL
 FROM accounting_books b LEFT JOIN accounting_closes c ON c.entity=b.entity AND c.book=b.book AND c.period=$3
 LEFT JOIN accounting_snapshots s ON s.entity=c.entity AND s.book=c.book AND s.period=c.period
 WHERE b.entity=$1 AND b.book=$2`, entity, book, start).Scan(&closed, &saved)
		if err != nil {
			return err
		}
		if closed && !saved {
			return errors.New("legacy close has no snapshot")
		}
		return read(tx, start, closed)
	})
}

func MonthEnd(ctx context.Context, c *pgx.Conn, entity, book, month string) (Report, error) {
	var r Report
	err := readMonth(ctx, c, entity, book, month, func(tx pgx.Tx, start time.Time, closed bool) error {
		if closed {
			return tx.QueryRow(ctx, "SELECT report FROM accounting_snapshots WHERE entity=$1 AND book=$2 AND period=$3", entity, book, start).Scan(&r)
		}
		var err error
		r, err = compute(ctx, tx, entity, book, start)
		return err
	})
	return r, err
}

// JournalCSV includes only the selected month's activity, retaining the source
// and policy version for each line. Closed periods reject further postings.
func JournalCSV(ctx context.Context, c *pgx.Conn, entity, book, month string, w io.Writer) error {
	return readMonth(ctx, c, entity, book, month, func(tx pgx.Tx, start time.Time, closed bool) error {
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
	rows, err := tx.Query(ctx, `SELECT ARRAY[to_char(accounting_date,'YYYY-MM-DD'),source,event_id,subject,purpose,rule_id,version::text,account,side,yen::text,coalesce(party,'')]
 FROM osl_lines WHERE entity=$1 AND book=$2 AND accounting_date>=$3 AND accounting_date<$4
 ORDER BY accounting_date,source,event_id,ordinal,line_no`, entity, book, start, start.AddDate(0, 1, 0))
	if err != nil {
		return err
	}
	defer rows.Close()
	csvout := csv.NewWriter(w)
	if err := csvout.Write([]string{"date", "source", "event_id", "subject", "purpose", "rule", "version", "account", "side", "yen", "party"}); err != nil {
		return err
	}
	for rows.Next() {
		var record []string
		err := rows.Scan(&record)
		if err != nil {
			return err
		}
		if err := csvout.Write(record); err != nil {
			return err
		}
	}
	if err := rows.Err(); err != nil {
		return err
	}
	csvout.Flush()
	return csvout.Error()
}
