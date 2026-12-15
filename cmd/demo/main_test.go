package main

import (
	"encoding/csv"
	"maps"
	"os"
	"reflect"
	"strconv"
	"testing"
)

func TestMarketplace(t *testing.T) {
	f, err := os.Open("../../examples/journal.csv")
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	all, err := csv.NewReader(f).ReadAll()
	if err != nil {
		t.Fatal(err)
	}
	balances := map[string]int{}
	for _, tc := range []struct {
		month string
		want  map[string]int
	}{
		{"2026-12", map[string]int{"psp_receivable": 10000, "merchant_payable": -9000, "commission": -1000}},
		{"2027-01", map[string]int{"bank": 700, "fee": 300, "commission": -800, "merchant_claim": 1800, "psp_refund_due": -2000}},
		{"2027-02", map[string]int{"bank": 850, "fee": 450, "commission": -1300}},
	} {
		rows, err := monthRows(all[1:], tc.month)
		if err != nil {
			t.Fatal(err)
		}
		for _, r := range rows {
			d, _ := strconv.Atoi(r[5])
			c, _ := strconv.Atoi(r[6])
			balances[r[4]] += d - c
			if balances[r[4]] == 0 {
				delete(balances, r[4])
			}
		}
		if !maps.Equal(balances, tc.want) {
			t.Fatalf("%s: %v", tc.month, balances)
		}
	}
	dec, err := monthRows(all[1:], "2026-12")
	if err != nil || !reflect.DeepEqual(dec, all[1:4]) {
		t.Fatal("December differs from original sale")
	}
}

func TestRejectInvalidJournal(t *testing.T) {
	for _, pair := range [][2]string{{"0", "9"}, {"1", "11"}, {"0", "0"}, {"0", "-10"}, {"0", "x"}} {
		if check([][]string{{"2026-12-15", "a", "order", "", "bank", "10", "0"}, {"2026-12-15", "a", "order", "", "revenue", pair[0], pair[1]}}) == nil {
			t.Fatal(pair)
		}
	}
}
