// Command demo checks the fixed marketplace example and prints one month.
package main

import (
	"encoding/csv"
	"fmt"
	"log"
	"os"
	"strconv"
	"time"
)

func check(rows [][]string) error {
	sums := map[string]int64{}
	dates := map[string]string{}
	for i, r := range rows {
		if len(r) != 7 {
			return fmt.Errorf("row %d: expected seven fields", i+2)
		}
		date, id := r[0], r[1]
		_, err := time.Parse("2006-01-02", date)
		if err != nil || id == "" || r[2] == "" || r[4] == "" || (dates[id] != "" && dates[id] != date) {
			return fmt.Errorf("row %d: invalid entry", i+2)
		}
		if r[3] != "" && (dates[r[3]] == "" || r[3] == id || dates[r[3]] > date) {
			return fmt.Errorf("row %d: invalid reference", i+2)
		}
		dates[id] = date
		// Bound each demo amount to 32 bits for safe aggregation of this small fixture.
		d, e1 := strconv.ParseUint(r[5], 10, 32)
		c, e2 := strconv.ParseUint(r[6], 10, 32)
		if e1 != nil || e2 != nil || (d == 0) == (c == 0) {
			return fmt.Errorf("row %d: expected one positive amount", i+2)
		}
		sums[id] += int64(d) - int64(c)
	}
	for id, sum := range sums {
		if sum != 0 {
			return fmt.Errorf("%s: imbalance %d JPY", id, sum)
		}
	}
	return nil
}

func monthRows(rows [][]string, month string) ([][]string, error) {
	if _, err := time.Parse("2006-01", month); err != nil {
		return nil, err
	}
	if err := check(rows); err != nil {
		return nil, err
	}
	var out [][]string
	for _, r := range rows {
		if r[0][:7] == month {
			out = append(out, r)
		}
	}
	if len(out) == 0 {
		return nil, fmt.Errorf("no example for %s", month)
	}
	return out, nil
}

func main() {
	log.SetFlags(0)
	if len(os.Args) != 2 {
		log.Fatal("usage: go run ./cmd/demo YYYY-MM")
	}
	f, err := os.Open("examples/journal.csv")
	if err != nil {
		log.Fatal(err)
	}
	defer f.Close()
	rows, err := csv.NewReader(f).ReadAll()
	if err != nil {
		log.Fatal(err)
	}
	if len(rows) < 2 {
		log.Fatal("empty example")
	}
	out, err := monthRows(rows[1:], os.Args[1])
	if err != nil {
		log.Fatal(err)
	}
	if err := csv.NewWriter(os.Stdout).WriteAll(append([][]string{rows[0]}, out...)); err != nil {
		log.Fatal(err)
	}
}
