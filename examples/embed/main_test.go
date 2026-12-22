package main

import (
	"context"
	"os"
	"strings"
	"testing"
)

func TestRun(t *testing.T) {
	url := os.Getenv("OPENSUBLEDGER_TEST_URL")
	if url == "" {
		t.Skip("set OPENSUBLEDGER_TEST_URL")
	}
	var out strings.Builder
	if err := run(context.Background(), url, &out); err != nil {
		t.Fatal(err)
	}
	want := `ap        -15000
ar          8000
bank       12000
expense    15000
revenue   -20000
open: buyer:1 ar 8000 of 20000
open: carrier:1 ap 15000 of 15000
2026-12: CLOSED
`
	if out.String() != want {
		t.Fatalf("got:\n%s", out.String())
	}
}
