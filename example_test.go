package opensubledger_test

import (
	"fmt"
	"log"
	"os"
	"time"

	"github.com/6igtree/opensubledger"
)

func ExamplePreview() {
	policy, err := os.ReadFile("examples/accounting/policy.yaml")
	if err != nil {
		log.Fatal(err)
	}
	book, err := opensubledger.Preview(policy, opensubledger.Event{
		Entity: "demo", Source: "shop", ID: "e2", Type: "transaction.recognized",
		OccurredAt: time.Date(2026, 12, 15, 1, 0, 0, 0, time.UTC),
		Currency:   "JPY",
		Amounts:    map[string]opensubledger.Amount{"gross": {Value: "10000"}, "merchant_net": {Value: "9000"}, "commission": {Value: "1000"}},
		Coverage:   &opensubledger.Coverage{Items: []string{"order:456"}},
		Attributes: map[string]string{"model": "agency"},
	})
	if err != nil {
		log.Fatal(err)
	}
	for _, line := range book.Entries[0].Lines {
		fmt.Println(book.AccountingDate, line.Account, line.Side, line.Amount)
	}
	// Output:
	// 2026-12-15 psp debit 10000
	// 2026-12-15 ap credit 9000
	// 2026-12-15 commission credit 1000
}
