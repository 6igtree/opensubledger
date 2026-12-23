package accounting

import (
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5"
)

// An event is identified by its normalized form: neither empty members nor
// the writing of times and amounts make it another event.
func TestEventIdentity(t *testing.T) {
	ctx, c, _ := testDB(t)
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	must(Apply(ctx, c, paymentPolicy(t)))
	const base = `{"entity":"services","source":"product","eventId":"svc-empty","type":"service.completed",
"occurredAt":"2026-12-15T10:00:00+09:00","currency":"JPY","parties":[{"role":"customer","partyId":"customer:7"}],
"coverage":{"items":{"keys":["service:empty"]}},"attributes":{"terms":"postpaid"}`
	plain := json.RawMessage(base + `,"amounts":{"price":{"value":"10000"}}}`)
	empty := json.RawMessage(base + `,"amounts":{"price":{"value":"10000"}},"references":[],"dimensions":{},"taxes":[]}`)
	rewritten := json.RawMessage(strings.Replace(base, "10:00:00+09:00", "01:00:00.000Z", 1) + `,"amounts":{"price":{"value":"10000.00"}}}`)
	first, err := SubmitJSON(ctx, c, empty)
	must(err)
	for _, batch := range [][]json.RawMessage{{empty}, {plain}, {rewritten, empty}} {
		again, err := SubmitJSON(ctx, c, batch...)
		must(err)
		if len(again) != len(batch) || again[0].Accepted == nil || again[0].Accepted.Books[0].Attempt != 1 || !again[0].Accepted.ReceivedAt.Equal(first[0].Accepted.ReceivedAt) {
			t.Fatalf("%+v", again)
		}
	}
	var quarantined int
	must(c.QueryRow(ctx, "SELECT count(*) FROM event_quarantine").Scan(&quarantined))
	if quarantined != 0 {
		t.Fatal("quarantined an identical event", quarantined)
	}
}

// The columns of facts and quarantined events come from their normalized
// bytes, whatever a writer with INSERT supplies.
func TestEventColumnsFromPayload(t *testing.T) {
	ctx, c, _ := testDB(t)
	approver := connectAs(t, ctx, c, RoleApprover)
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	p := paymentPolicy(t)
	must(Apply(ctx, c, p))
	refused := func(sql, want string, args ...any) {
		t.Helper()
		tx, err := c.Begin(ctx)
		must(err)
		defer tx.Rollback(ctx)
		if _, err := tx.Exec(ctx, sql, args...); err == nil || !strings.Contains(err.Error(), want) {
			t.Fatalf("%s: %v", want, err)
		}
	}
	normalized := `convert_to(jsonb_build_object('entity','services','source','direct','eventId',$1::text,'type','t','occurredAt',$2::text)::text,'UTF8')`
	insert := `INSERT INTO accounting_events(entity,source,event_id,normalization,normalized) VALUES('services','direct','x',1,` + normalized + `)`
	refused(insert, "payload does not describe", "other", "2026-12-01T00:00:00Z")
	refused(insert, "at most microseconds", "x", "2026-12-31T23:59:59.9999999Z")
	refused(insert, "normalized instant", "x", "2026-12-31T23:59:59+09:00")
	refused(`INSERT INTO accounting_events(entity,source,event_id,normalization,normalized,digest) VALUES('services','direct','x',1,`+normalized+`,'sha256:00')`,
		`column "digest"`, "x", "2026-12-01T00:00:00Z")
	// Supplied type, time and transaction give way to the payload's.
	tx, err := c.Begin(ctx)
	must(err)
	_, err = tx.Exec(ctx, `INSERT INTO accounting_events(entity,source,event_id,event_type,occurred_at,transaction_id,payload,normalization,normalized)
 VALUES('services','direct','x','other','2030-01-01T00:00:00Z','forged','{"type":"forged"}',1,`+normalized+`)`, "x", "2026-12-01T00:00:00Z")
	must(err)
	var typ, at, digest, payloadType string
	var stored []byte
	var txn *string
	must(tx.QueryRow(ctx, `SELECT event_type,to_char(occurred_at AT TIME ZONE 'UTC','YYYY-MM-DD HH24:MI'),transaction_id,digest,normalized,payload->>'type'
 FROM accounting_events WHERE event_id='x'`).Scan(&typ, &at, &txn, &digest, &stored, &payloadType))
	tx.Rollback(ctx)
	if typ != "t" || at != "2026-12-01 00:00" || payloadType != "t" || txn != nil || digest != fmt.Sprintf("sha256:%x", sha256.Sum256(stored)) {
		t.Fatal(typ, at, txn, digest)
	}

	// A row stored by SQL under the digest of other content keeps the
	// digest of its own: dismissing it never covers the other content.
	orig := paymentExample(t, "service")[0]
	_, err = post(ctx, c, orig)
	must(err)
	x, y := orig, orig
	x.Amounts, y.Amounts = amounts("price", "10001"), amounts("price", "99999")
	var claimed string
	xs, err := x.MarshalJSON()
	must(err)
	ys, err := y.MarshalJSON()
	must(err)
	claimed = fmt.Sprintf("sha256:%x", sha256.Sum256(ys))
	_, err = c.Exec(ctx, `INSERT INTO event_quarantine(entity,source,event_id,digest,occurred_at,payload,normalization,normalized)
 VALUES($1,$2,$3,$4,'2030-01-01T00:00:00Z',$5,1,$6)`, orig.Entity, orig.Source, orig.ID, claimed, y, xs)
	must(err)
	var honest bool
	must(c.QueryRow(ctx, "SELECT occurred_at=$1::text::timestamptz AND digest=$2 FROM event_quarantine",
		orig.OccurredAt, fmt.Sprintf("sha256:%x", sha256.Sum256(xs))).Scan(&honest))
	list, err := Quarantine(ctx, c, p.Entity, p.Book, "2026-12")
	must(err)
	if !honest || len(list) != 1 || list[0].Digest == claimed || list[0].Incoming.Amounts["price"].Value != "10001" {
		t.Fatalf("%v %+v", honest, list)
	}
	// The same content through the application is the same conflict.
	if _, err = post(ctx, c, x); !errors.Is(err, ErrConflictingEvent) {
		t.Fatal(err)
	}
	_, err = DismissConflict(ctx, approver, orig.Entity, orig.Source, orig.ID, list[0].Digest, "tester", "checked 10001")
	must(err)
	if _, err = post(ctx, c, y); !errors.Is(err, ErrConflictingEvent) {
		t.Fatal(err)
	}
	list, err = Quarantine(ctx, c, p.Entity, p.Book, "2026-12")
	must(err)
	if len(list) != 2 || list[1].Digest != claimed || list[1].Reviewer != "" {
		t.Fatalf("%+v", list)
	}
	if _, err := (Request{p.Entity, p.Book, "2026-12", "dec"}).Prepare(ctx, c); !errors.Is(err, ErrQuarantine) {
		t.Fatal("a dismissal covered content nobody reviewed", err)
	}
}

// Instants hold at most microseconds, so the database and the application
// agree on the accounting date at midnight, and a conflict blocks the close
// of every month the book recorded the original in.
func TestEventInstantAtMonthEnd(t *testing.T) {
	ctx, c, _ := testDB(t)
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	p := paymentPolicy(t) // Asia/Tokyo
	must(Apply(ctx, c, p))
	e := paymentExample(t, "service")[0]
	e.ID, e.Coverage = "midnight", &Coverage{Items: []string{"service:midnight"}}
	e.OccurredAt = "2026-12-31T23:59:59.9999999+09:00"
	if _, err := post(ctx, c, e); !errors.Is(err, ErrInvalidEvent) {
		t.Fatal("accepted sub-microsecond time", err)
	}
	e.OccurredAt = "2026-12-31T23:59:59.999999+09:00"
	s, err := post(ctx, c, e)
	must(err)
	var local string
	must(c.QueryRow(ctx, "SELECT to_char(occurred_at AT TIME ZONE 'Asia/Tokyo','YYYY-MM-DD HH24:MI:SS.US') FROM accounting_events WHERE event_id='midnight'").Scan(&local))
	if s.Books[0].AccountingDate != "2026-12-31" || local != "2026-12-31 23:59:59.999999" {
		t.Fatal(s.Books[0].AccountingDate, local)
	}
	changed := e
	changed.Amounts = amounts("price", "1")
	if _, err = post(ctx, c, changed); !errors.Is(err, ErrConflictingEvent) {
		t.Fatal(err)
	}
	inScope := func(id, month string) bool {
		t.Helper()
		var found bool
		must(c.QueryRow(ctx, "SELECT EXISTS(SELECT FROM osl_quarantine_scope($1,$2,$3::text::date) WHERE event_id=$4)", p.Entity, p.Book, month+"-01", id).Scan(&found))
		return found
	}
	if !inScope("midnight", "2026-12") {
		t.Fatal("the conflict of a December journal does not block December")
	}

	// A writer cannot choose an earlier date without an approval.
	err = pgx.BeginFunc(ctx, c, func(tx pgx.Tx) error {
		_, err := tx.Exec(ctx, factSQL("services", "direct", "late", "service.completed", "2027-01-02T01:00:00Z")+`;
INSERT INTO event_processing(entity,source,event_id,book,attempt,status,hold,accounting_date,policy_version)
 VALUES('services','direct','late','primary',1,'HELD','{"reason":"test"}','2026-12-31',1)`)
		return err
	})
	if err == nil || !strings.Contains(err.Error(), "incorrect accounting date") {
		t.Fatal(err)
	}
}
