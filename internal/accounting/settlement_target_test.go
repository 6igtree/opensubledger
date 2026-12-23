package accounting

import (
	"fmt"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5"
)

// orderPolicy recognizes two receivables per order, goods and shipping, on
// one account. What a payment settles depends on settles alone.
func orderPolicy(t *testing.T, book, settles string) Policy {
	t.Helper()
	p, err := Parse([]byte(orderPolicyYAML(book, settles)))
	requireSuccess(t, err)
	return p
}

func orderPolicyYAML(book, settles string) string {
	return fmt.Sprintf(`
entity: shop
book: %s
version: 1
effectiveFrom: "2026-01-01"
timezone: Asia/Tokyo
currency: JPY
accounts:
  - {code: ar, name: Receivable, type: asset, openItemManagement: true}
  - {code: revenue, name: Revenue, type: revenue}
  - {code: bank, name: Bank, type: asset}
recognition:
  - {purpose: goods, coverage: item, namespace: orders}
  - {purpose: shipping, coverage: item, namespace: orders}
  - {purpose: collection, coverage: item, namespace: bank}
rules:
  - id: goods
    event: order.shipped
    purpose: goods
    postings:
      - {account: ar, side: debit, amount: goods, item: open, party: customer}
      - {account: revenue, side: credit, amount: goods}
  - id: shipping
    event: order.shipped
    purpose: shipping
    conditions: {shipping: charged}
    postings:
      - {account: ar, side: debit, amount: shipping, item: open, party: customer}
      - {account: revenue, side: credit, amount: shipping}
  - id: received
    event: payment.received
    purpose: collection
    postings:
      - {account: bank, side: debit, amount: received}
      - {account: ar, side: credit, amount: received, item: settle, settles: [%s], party: customer}
`, book, settles)
}

func orderEvents() (charged, free, payment Event) {
	e := Event{Schema: "opensubledger.accounting-event.v1", Entity: "shop", Source: "shop", Currency: "JPY",
		OccurredAt: "2026-12-10T00:00:00Z", Parties: []PartyRole{{Role: "customer", ID: "buyer:1"}}}
	charged = e
	charged.ID, charged.Type, charged.Amounts = "o1", "order.shipped", amounts("goods", "1000", "shipping", "300")
	charged.Coverage, charged.Attributes = &Coverage{Items: []string{"order:1"}}, map[string]string{"shipping": "charged"}
	free = e
	free.ID, free.Type, free.Amounts = "o2", "order.shipped", amounts("goods", "1000")
	free.Coverage = &Coverage{Items: []string{"order:2"}}
	payment = e
	payment.Type, payment.OccurredAt = "payment.received", "2026-12-20T00:00:00Z"
	return charged, free, payment
}

func pay(e Event, id, item, amount string) Event {
	e.ID, e.Amounts, e.Coverage = id, amounts("received", amount), &Coverage{Items: []string{"payment:" + id}}
	e.Allocations = []Allocation{{Item: item, Amount: amount}}
	return e
}

// The same payment settles a different receivable in each book, as each
// book's policy says, and never guesses between two.
func TestPolicyDecidesWhatIsSettled(t *testing.T) {
	ctx, c, _ := testDB(t)
	for book, settles := range map[string]string{"goods": "goods", "shipping": "shipping", "either": "goods, shipping"} {
		requireSuccess(t, Apply(ctx, c, orderPolicy(t, book, settles)))
	}
	charged, free, payment := orderEvents()
	for _, e := range []Event{charged, free} {
		_, err := post(ctx, c, e)
		requireSuccess(t, err)
	}
	remaining := func(book string) string {
		t.Helper()
		r, err := MonthEnd(ctx, c, "shop", book, "2026-12")
		requireSuccess(t, err)
		var out []string
		for _, i := range r.Items {
			out = append(out, i.Purpose+" "+i.EventID+" "+i.Remaining)
		}
		return strings.Join(out, ", ")
	}

	s, err := post(ctx, c, pay(payment, "p1", "order:1", "300"))
	requireSuccess(t, err)
	if s.Book("goods").Status != StatusCompleted || s.Book("shipping").Status != StatusCompleted {
		t.Fatalf("%+v", s.Books)
	}
	if b := s.Book("either"); b.Status != StatusFailed || !strings.Contains(b.Failure.Message, "2 open ar items for order:1") {
		t.Fatalf("guessed between two receivables: %+v %+v", b, b.Failure)
	}
	// Only one purpose applies to the second order, so either is clear.
	// The shipping book has nothing to settle and waits.
	s, err = post(ctx, c, pay(payment, "p2", "order:2", "1000"))
	requireSuccess(t, err)
	if s.Book("goods").Status != StatusCompleted || s.Book("either").Status != StatusCompleted || s.Book("shipping").Status != StatusWaiting {
		t.Fatalf("%+v", s.Books)
	}
	if n, err := ResumeDependencies(ctx, c); err != nil || n != 0 {
		t.Fatal("resumed without a target", n, err)
	}
	for book, want := range map[string]string{
		"goods":    "goods o1 700, shipping o1 300",
		"shipping": "goods o1 1000, goods o2 1000",
		"either":   "goods o1 1000, shipping o1 300",
	} {
		if got := remaining(book); got != want {
			t.Errorf("%s: got %q, want %q", book, got, want)
		}
	}
	for _, book := range []string{"goods", "shipping"} {
		_, err = Replay(ctx, c, "shop", book, "shop", "p1")
		requireSuccess(t, err)
	}
}

// A writer that skips the application cannot settle a purpose the policy
// does not name, nor pick one of two.
func TestSettlementTargetGuard(t *testing.T) {
	for _, tc := range []struct{ settles, target string }{{"goods", "shipping"}, {"goods, shipping", "goods"}} {
		ctx, c, _ := testDB(t)
		p := orderPolicy(t, "main", tc.settles)
		requireSuccess(t, Apply(ctx, c, p))
		charged, _, payment := orderEvents()
		_, err := post(ctx, c, charged)
		requireSuccess(t, err)
		e := pay(payment, "p1", "order:1", "300")
		d, err := p.Evaluate(e)
		requireSuccess(t, err)
		err = pgx.BeginFunc(ctx, c, func(tx pgx.Tx) error {
			if _, err := tx.Exec(ctx, "INSERT INTO accounting_events(entity,source,event_id,payload,raw) VALUES($1,$2,$3,$4,'')", e.Entity, e.Source, e.ID, e); err != nil {
				return err
			}
			if err := (attempt{book: "main", number: 1, date: d.AccountingDate, version: 1}).insert(ctx, tx, e, StatusCompleted, nil, nil); err != nil {
				return err
			}
			var entry int64
			if err := tx.QueryRow(ctx, `WITH decided AS (
  INSERT INTO accounting_decisions(entity,book,source,event_id,policy_version,evaluator,outcome,attempt,accounting_date,plan)
  VALUES('shop','main','shop','p1',1,$1,'RECOGNIZE',1,'2026-12-20',$2) RETURNING 1)
 SELECT count(*) FROM decided`, Evaluator, d.Recognitions).Scan(&entry); err != nil {
				return err
			}
			if err := tx.QueryRow(ctx, `INSERT INTO accounting_recognitions(entity,book,source,event_id,ordinal,purpose,rule_id,coverage_mode,namespace,currency,amount,kind,effect)
 VALUES('shop','main','shop','p1',0,'collection','received','item','bank','JPY',300,'initial',300) RETURNING id`).Scan(&entry); err != nil {
				return err
			}
			if err := tx.QueryRow(ctx, "INSERT INTO journal_entries(recognition_id,entity,book,currency) VALUES($1,'shop','main','JPY') RETURNING id", entry).Scan(&entry); err != nil {
				return err
			}
			if _, err := tx.Exec(ctx, `INSERT INTO journal_lines VALUES($1,0,'shop','main','bank','debit',300,'received',NULL,NULL,NULL),
 ($1,1,'shop','main','ar','credit',300,'received','buyer:1','settle',NULL)`, entry); err != nil {
				return err
			}
			_, err = tx.Exec(ctx, `INSERT INTO allocations(entry_id,line_no,ordinal,item,target_entry_id,target_line_no,amount)
 SELECT $1,1,0,'order:1',j.id,0,300 FROM journal_entries j JOIN accounting_recognitions r ON r.id=j.recognition_id WHERE r.purpose=$2`, entry, tc.target)
			return err
		})
		if err == nil || !strings.Contains(err.Error(), "allocation target order:1 does not match") {
			t.Fatal(tc, err)
		}
	}
}

func TestSettlesPolicy(t *testing.T) {
	for name, change := range map[string][2]string{
		"missing":       {", settles: [goods]", ""},
		"empty":         {"settles: [goods]", "settles: []"},
		"unknown":       {"settles: [goods]", "settles: [gone]"},
		"repeated":      {"settles: [goods]", "settles: [goods, goods]"},
		"on open line":  {"amount: goods, item: open,", "amount: goods, item: open, settles: [goods],"},
		"on plain line": {"{account: bank, side: debit, amount: received}", "{account: bank, side: debit, amount: received, settles: [goods]}"},
	} {
		source := orderPolicyYAML("main", "goods")
		if strings.Count(source, change[0]) != 1 {
			t.Fatal("no such text", name)
		}
		if _, err := Parse([]byte(strings.Replace(source, change[0], change[1], 1))); err == nil || !strings.Contains(err.Error(), "settle") {
			t.Error(name, err)
		}
	}
}
