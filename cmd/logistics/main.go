package main

import (
	"encoding/csv"
	"fmt"
	"io"
	"log"
	"os"
	"sort"
	"strconv"

	"github.com/6igtree/opensubledger/internal/ledger"
	"github.com/6igtree/opensubledger/internal/logistics"
)

func run(args []string, w io.Writer) error {
	if len(args) != 3 || (args[0] != "journal" && args[0] != "balances") {
		return fmt.Errorf("usage: logistics journal|balances YYYY-MM events.jsonl")
	}
	f, err := os.Open(args[2])
	if err != nil {
		return err
	}
	defer f.Close()
	snapshot, err := logistics.Replay(f, args[1])
	if err != nil {
		return err
	}
	if args[0] == "journal" {
		return ledger.WriteCSV(w, snapshot.Entries)
	}
	ids := make([]string, 0, len(snapshot.Items))
	for id := range snapshot.Items {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	rows := [][]string{{"delivery", "shipper", "carrier", "invoice", "receivable_jpy", "payable_jpy"}}
	for _, id := range ids {
		i := snapshot.Items[id]
		rows = append(rows, []string{id, i.Shipper, i.Carrier, i.Invoice, strconv.FormatInt(i.Receivable, 10), strconv.FormatInt(i.Payable, 10)})
	}
	return csv.NewWriter(w).WriteAll(rows)
}

func main() {
	if err := run(os.Args[1:], os.Stdout); err != nil {
		log.Fatal(err)
	}
}
