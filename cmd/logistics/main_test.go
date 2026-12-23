package main

import (
	"bytes"
	"context"
	"fmt"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/6igtree/opensubledger/internal/accounting"
	"github.com/jackc/pgx/v5"
)

const example = "../../examples/logistics/combined.jsonl"

func TestReports(t *testing.T) {
	for _, tc := range []struct{ month, want string }{
		{"2026-12", "d1,s,c,,20000,15000,0\nd2,s,c,,5000,3000,0\n"},
		{"2027-01", "d1,s,c,inv1,0,0,1000\nd2,s,c,inv1,1000,0,0\n"},
		{"2027-02", "d1,s,c,inv1,0,0,0\nd2,s,c,inv1,0,0,0\n"},
	} {
		var b bytes.Buffer
		if err := run([]string{"balances", tc.month, example}, &b); err != nil {
			t.Fatal(err)
		}
		if !strings.HasSuffix(b.String(), tc.want) {
			t.Fatal(b.String())
		}
	}
	var b bytes.Buffer
	if err := run([]string{"journal", "2027-01", example}, &b); err != nil {
		t.Fatal(err)
	}
	want := `date,event,subject,party,reference,debit,credit,amount_jpy
2027-01-10,f,d1,s,b1,bank,accounts_receivable,19000
2027-01-10,f,d2,s,b1,bank,accounts_receivable,4000
2027-01-15,g,d1,s,adj1,delivery_revenue,accounts_receivable,1000
2027-01-15,g,d1,s,adj1,delivery_revenue,refund_due,1000
2027-01-20,h,d1,c,b2,accounts_payable,bank,15000
2027-01-20,h,d2,c,b2,accounts_payable,bank,3000
`
	if b.String() != want {
		t.Fatal(b.String())
	}
}

func TestPostgres(t *testing.T) {
	url := os.Getenv("OPENSUBLEDGER_TEST_URL")
	if url == "" {
		t.Skip("set OPENSUBLEDGER_TEST_URL for PostgreSQL")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	name := fmt.Sprintf("osl_test_%d", time.Now().UnixNano())
	connect := func() *pgx.Conn {
		c, err := pgx.Connect(ctx, url)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := c.Exec(ctx, "SET search_path TO "+name); err != nil {
			t.Fatal(err)
		}
		return c
	}
	c := connect()
	defer c.Close(ctx)
	if _, err := c.Exec(ctx, "CREATE SCHEMA "+name); err != nil {
		t.Fatal(err)
	}
	defer c.Exec(context.Background(), "DROP SCHEMA "+name+" CASCADE")
	if _, err := c.Exec(ctx, schema); err != nil {
		t.Fatal(err)
	}
	t.Run("transaction report", func(t *testing.T) { testTrace(t, ctx, c) })
	raw, err := os.ReadFile(example)
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(string(raw), "\n")
	dec := strings.Join(lines[:5], "\n")
	later := strings.Join(lines[5:], "\n")
	count := func(want int) {
		var n int
		if err := c.QueryRow(ctx, "SELECT count(*) FROM logistics_closes").Scan(&n); err != nil || n != want {
			t.Fatalf("count %d want %d: %v", n, want, err)
		}
	}
	if err := save(ctx, c, strings.NewReader(dec+"\n{}")); err == nil {
		t.Fatal("accepted bad trailing event")
	}
	count(0)
	c2 := connect()
	defer c2.Close(ctx)
	errs := make(chan error, 2)
	for _, conn := range []*pgx.Conn{c, c2} {
		go func() { errs <- save(ctx, conn, strings.NewReader(dec)) }()
	}
	for range 2 {
		if err := <-errs; err != nil {
			t.Fatal(err)
		}
	}
	count(1)
	if err := save(ctx, c2, strings.NewReader(strings.Replace(dec, "20000", "21000", 1))); err == nil {
		t.Fatal("changed closed input")
	}
	if err := save(ctx, c2, strings.NewReader(later)); err != nil {
		t.Fatal(err)
	}
	if err := save(ctx, c, bytes.NewReader(raw)); err != nil {
		t.Fatal(err)
	}
	count(3)
	reader := connect()
	defer reader.Close(ctx)
	for _, month := range []string{"2026-12", "2027-01", "2027-02"} {
		for _, kind := range []string{"journal", "balances"} {
			var got, want bytes.Buffer
			if err := readClose(ctx, reader, kind, month, &got); err != nil {
				t.Fatal(err)
			}
			if err := run([]string{kind, month, example}, &want); err != nil {
				t.Fatal(err)
			}
			if !bytes.Equal(got.Bytes(), want.Bytes()) {
				t.Fatalf("%s %s differs", month, kind)
			}
		}
	}
}

func testTrace(t *testing.T, ctx context.Context, c *pgx.Conn) {
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	read := func(name string) []byte {
		b, err := os.ReadFile("../../examples/payment-events/" + name)
		must(err)
		return b
	}
	must(accounting.Init(ctx, c))
	p, err := accounting.Parse(read("policy.yaml"))
	must(err)
	data, err := os.ReadFile("../../examples/event-types.yaml")
	must(err)
	types, err := accounting.ParseEventTypes(data)
	must(err)
	must(accounting.ApplyEventTypes(ctx, c, types...))
	must(accounting.Apply(ctx, c, p))
	for _, f := range []string{"service.jsonl", "collection.jsonl"} {
		raws, err := accounting.SplitEvents(read(f))
		must(err)
		_, err = accounting.SubmitJSON(ctx, c, raws...)
		must(err)
	}
	// The deposit precedes its capture in the sample; the worker resumes it.
	_, err = accounting.ResumeDependencies(ctx, c)
	must(err)
	// A deposit the book cannot decide fails in the book and
	// still appears in the history with its reason.
	_, err = accounting.SubmitJSON(ctx, c, []byte(`{"entity":"services","source":"bank","eventId":"stray",
"type":"bank.deposit_confirmed","occurredAt":"2027-01-20T10:00:00+09:00","currency":"JPY","amounts":{"gross":{"value":"100"},"net":{"value":"100"},"fee":{"value":"0"}},
"parties":[{"role":"processor","partyId":"psp:1"}],"coverage":{"items":{"keys":["deposit:stray"]}},
"settlements":[{"itemKey":"capture:unknown","amount":"100"}],"transactionId":"order:42"}`))
	must(err)
	for _, tc := range []struct {
		book  string
		want  []string
		count int
	}{
		{"primary", []string{"決済失敗で債権の金額に変更なし", "unsuccessful-attempt", "9,700 円", "適用版 v1", "処理失敗", "試行 1・適用版 v1"}, 6},
		{"other", []string{"該当する履歴がありません"}, 0},
	} {
		w := httptest.NewRecorder()
		r := httptest.NewRequest("GET", "/trace?entity=services&book="+tc.book+"&transaction=order:42", nil)
		must(transactionReport(ctx, c, w, r))
		if w.Code != 200 || strings.Count(w.Body.String(), "<article>") != tc.count {
			t.Fatalf("unexpected report for %s: status %d", tc.book, w.Code)
		}
		for _, want := range tc.want {
			if !strings.Contains(w.Body.String(), want) {
				t.Errorf("missing %q", want)
			}
		}
	}
}
