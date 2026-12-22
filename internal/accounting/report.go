package accounting

import (
	"bytes"
	"context"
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
// its purpose and either a coverage key or an adjustment event key.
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

// compute reads the month-end report from the definition the close shares.
func compute(ctx context.Context, tx pgx.Tx, entity, book string, start time.Time) (Report, error) {
	var r Report
	err := tx.QueryRow(ctx, "SELECT osl_month_report($1,$2,$3)", entity, book, start).Scan(&r)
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

// JournalCSV writes the month's journal lines with their decision versions,
// generated in SQL (format version osl_csv_format). Closed months return the
// bytes frozen at close.
func JournalCSV(ctx context.Context, db DB, entity, book, month string, w io.Writer) error {
	return readMonth(ctx, db, entity, book, month, func(tx pgx.Tx, start time.Time, closed bool) error {
		query := "SELECT osl_journal_csv($1,$2,$3)"
		if closed {
			query = "SELECT journal_csv FROM accounting_snapshots WHERE entity=$1 AND book=$2 AND period=$3"
		}
		var data []byte
		if err := tx.QueryRow(ctx, query, entity, book, start).Scan(&data); err != nil {
			return err
		}
		_, err := io.Copy(w, bytes.NewReader(data))
		return err
	})
}
