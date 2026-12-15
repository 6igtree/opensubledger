// Package ledger provides balanced two-sided entries for a single JPY book.
package ledger

import (
	"encoding/csv"
	"io"
	"strconv"
)

type Entry struct {
	Date, Event, Subject, Party, Reference, Debit, Credit string
	Yen                                                   int64
}

// WriteCSV represents both sides with a single positive amount.
func WriteCSV(w io.Writer, entries []Entry) error {
	c := csv.NewWriter(w)
	if err := c.Write([]string{"date", "event", "subject", "party", "reference", "debit", "credit", "amount_jpy"}); err != nil {
		return err
	}
	for _, e := range entries {
		if err := c.Write([]string{e.Date, e.Event, e.Subject, e.Party, e.Reference, e.Debit, e.Credit, strconv.FormatInt(e.Yen, 10)}); err != nil {
			return err
		}
	}
	c.Flush()
	return c.Error()
}
