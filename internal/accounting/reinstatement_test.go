package accounting

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"strings"
	"testing"

	"github.com/6igtree/opensubledger/internal/money"
	"github.com/jackc/pgx/v5"
)

func TestReinstatement(t *testing.T) {
	ctx, c, c2 := testDB(t)
	a := connectAs(t, ctx, c, RoleApprover)
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	read := func(name string) []byte {
		t.Helper()
		data, err := os.ReadFile("../../examples/series/" + name)
		must(err)
		return data
	}
	p, err := Parse(read("policy.yaml"))
	must(err)
	must(Apply(ctx, c, p))
	e, err := DecodeEvent(read("original.json"))
	must(err)
	_, err = post(ctx, c, e)
	must(err)
	x, err := DecodeEvent(read("restore.json"))
	must(err)
	request := func(ev Event) (Reinstatement, error) {
		raw, err := json.Marshal(ev)
		must(err)
		return RequestReinstatement(ctx, c, p.Book, raw)
	}
	if _, err = request(x); err == nil {
		t.Fatal("active series")
	}
	_, err = Submit(ctx, c, read("cancel-remaining.json"))
	must(err)
	if _, err = post(ctx, c, x); err == nil {
		t.Fatal("reserved source")
	}
	bad := x
	bad.References = x.References[:1]
	if _, err = request(bad); err == nil {
		t.Fatal("missing evidence")
	}
	r, err := request(x)
	must(err)
	if r.Status != "PENDING" {
		t.Fatal(r)
	}
	// Empty optional members are the same request.
	raw, err := json.Marshal(x)
	must(err)
	same, err := RequestReinstatement(ctx, c, p.Book, append(raw[:len(raw)-1], `,"dimensions":{},"taxes":[]}`...))
	must(err)
	if same.Digest != r.Digest {
		t.Fatal(same)
	}
	bad = x
	bad.Amounts = amounts("fee", "70000")
	if _, err = request(bad); !errors.Is(err, ErrOperationUsed) {
		t.Fatal(err)
	}
	closeReq := Request{p.Entity, p.Book, "2026-12", "dec"}
	blocked := func() {
		t.Helper()
		if _, err := closeReq.Prepare(ctx, c); !errors.Is(err, ErrPendingReinstatement) {
			t.Fatal(err)
		}
	}
	blocked()
	if _, err = PostReinstatement(ctx, c, p.Entity, x.ID); err == nil {
		t.Fatal("unapproved")
	}
	if _, err = DecideReinstatement(ctx, c, p.Entity, x.ID, r.Digest, "alice", true); err == nil {
		t.Fatal("application approved")
	}
	if _, err = DecideReinstatement(ctx, a, p.Entity, x.ID, "wrong", "alice", true); !errors.Is(err, ErrDigest) {
		t.Fatal(err)
	}
	for _, id := range []string{"reject", "competitor", x.ID, x.ID} {
		ev := x
		ev.ID = id
		q, err := request(ev)
		must(err)
		_, err = DecideReinstatement(ctx, a, p.Entity, id, q.Digest, "alice", id != "reject")
		must(err)
	}
	blocked()
	if _, err = DecideReinstatement(ctx, a, p.Entity, x.ID, r.Digest, "alice", false); !errors.Is(err, ErrDecided) {
		t.Fatal(err)
	}
	errs := make(chan error, 2)
	for _, db := range []*pgx.Conn{c, c2} {
		go func() { _, err := PostReinstatement(ctx, db, p.Entity, x.ID); errs <- err }()
	}
	must(<-errs)
	must(<-errs)
	for id, want := range map[string]string{"reject": "REJECTED", "competitor": "STALE", x.ID: "POSTED"} {
		q, err := GetReinstatement(ctx, c, p.Entity, id)
		must(err)
		if q.Status != want || q.Reviewer != "alice" {
			t.Fatal(q)
		}
		if want != "POSTED" {
			if _, err = PostReinstatement(ctx, c, p.Entity, id); err == nil {
				t.Fatal(id)
			}
		}
	}
	_, err = Replay(ctx, c, p.Entity, p.Book, e.Source, "cancel")
	must(err)
	_, err = Replay(ctx, c, p.Entity, p.Book, x.Source, x.ID)
	must(err)
	h, err := Series(ctx, c, p.Entity, p.Book, e.Source, e.ID, "service_revenue")
	must(err)
	if len(h) != 3 || h[2].Balance != "80000" || h[1].ID != r.ReversalID {
		t.Fatal(h)
	}
	// A second cancellation never revives an old approval.
	cancel := changeFee(e, "old-notice", "reverse", "80000")
	cancel.Amounts = nil
	stale, err := post(ctx, c, cancel)
	must(err)
	if b := only(t, stale); b.Status != StatusHeld || b.Hold.Reason != "SERIES_GENERATION_CONFLICT" {
		t.Fatal(b)
	}
	dismissAttempt(t, ctx, c, p, cancel.Source, cancel.ID, 1)
	cancel.ID = "cancel2"
	cancel.References = append(cancel.References, Reference{Relation: "relates_to", Type: "event", Source: reinstatementSource, ID: x.ID})
	second, err := post(ctx, c, cancel)
	must(err)
	if only(t, second).Status != StatusCompleted {
		t.Fatal(second)
	}
	for id, want := range map[string]string{"cancel": "-100000", "cancel2": "-80000"} {
		d, err := Replay(ctx, c, p.Entity, p.Book, e.Source, id)
		must(err)
		if d.Recognitions[0].Effect != want {
			t.Fatal(d)
		}
	}
	if _, err = PostReinstatement(ctx, c, p.Entity, "competitor"); err == nil {
		t.Fatal("revived stale approval")
	}
	future := x
	future.ID, future.OccurredAt = "future", "2027-01-03T10:00:00+09:00"
	q, err := request(future)
	must(err)
	_, err = DecideReinstatement(ctx, a, p.Entity, future.ID, q.Digest, "alice", true)
	must(err)
	p.Version, p.EffectiveFrom = 2, "2027-01-01"
	must(Apply(ctx, c, p))
	q2, err := request(future)
	must(err)
	if q2.Status != "STALE" || q2.Digest != q.Digest {
		t.Fatal(q2)
	}
	if _, err = PostReinstatement(ctx, c, p.Entity, future.ID); err == nil {
		t.Fatal("obsolete policy")
	}
	_, err = closeReq.Prepare(ctx, c)
	must(err)
}

// reversedSeries applies the reinstatement example and fully reverses its
// original recognition. It returns the restore request's event.
func reversedSeries(t *testing.T) (context.Context, *pgx.Conn, *pgx.Conn, Policy, Event, Event) {
	t.Helper()
	ctx, c, _ := testDB(t)
	read := func(name string) []byte {
		t.Helper()
		data, err := os.ReadFile("../../examples/series/" + name)
		if err != nil {
			t.Fatal(err)
		}
		return data
	}
	p, err := Parse(read("policy.yaml"))
	if err == nil {
		err = Apply(ctx, c, p)
	}
	var e, x Event
	if err == nil {
		e, err = DecodeEvent(read("original.json"))
	}
	if err == nil {
		_, err = post(ctx, c, e)
	}
	if err == nil {
		_, err = Submit(ctx, c, read("cancel.json"))
	}
	if err == nil {
		x, err = DecodeEvent(read("restore.json"))
	}
	if err != nil {
		t.Fatal(err)
	}
	return ctx, c, connectAs(t, ctx, c, RoleApprover), p, e, x
}

// An approval found wrong before posting is withdrawn by an approver with a
// reason. The approval stays recorded; the request can no longer be posted
// and no longer blocks the close.
func TestReinstatementWithdrawal(t *testing.T) {
	ctx, c, a, p, _, x := reversedSeries(t)
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	raw, err := json.Marshal(x)
	must(err)
	r, err := RequestReinstatement(ctx, c, p.Book, raw)
	must(err)
	withdraw := func(db *pgx.Conn, digest, reason string) (string, error) {
		return WithdrawReinstatement(ctx, db, p.Entity, x.ID, digest, "alice", reason)
	}
	if _, err = withdraw(a, r.Digest, "wrong evidence"); !errors.Is(err, ErrNotWithdrawable) {
		t.Fatal("withdrew a pending request", err)
	}
	_, err = DecideReinstatement(ctx, a, p.Entity, x.ID, r.Digest, "alice", true)
	must(err)
	closeReq := Request{p.Entity, p.Book, "2026-12", "dec"}
	if _, err = closeReq.Prepare(ctx, c); !errors.Is(err, ErrPendingReinstatement) {
		t.Fatal(err)
	}
	if _, err = withdraw(c, r.Digest, "wrong evidence"); err == nil || !strings.Contains(err.Error(), "permission denied") {
		t.Fatal("the application withdrew an approval", err)
	}
	_, err = c.Exec(ctx, `INSERT INTO reinstatement_withdrawals(entity,operation_id,reviewer,reason,decided_by) VALUES($1,$2,'alice','r','app')`, p.Entity, x.ID)
	if err == nil || !strings.Contains(err.Error(), "permission denied") {
		t.Fatal("the application wrote a withdrawal", err)
	}
	if _, err = withdraw(a, "wrong", "wrong evidence"); !errors.Is(err, ErrDigest) {
		t.Fatal(err)
	}
	for range 2 {
		state, err := withdraw(a, r.Digest, "the evidence supports 70,000")
		must(err)
		if state != "WITHDRAWN" {
			t.Fatal(state)
		}
	}
	if _, err = withdraw(a, r.Digest, "another reason"); !errors.Is(err, ErrNotWithdrawable) {
		t.Fatal(err)
	}
	w, err := GetReinstatement(ctx, c, p.Entity, x.ID)
	must(err)
	if w.Status != "WITHDRAWN" || w.Reviewer != "alice" || w.DecidedAt == nil || w.Withdrawal == nil ||
		w.Withdrawal.Reason != "the evidence supports 70,000" || w.Withdrawal.DecidedBy == "" {
		t.Fatalf("%+v", w)
	}
	if _, err = PostReinstatement(ctx, c, p.Entity, x.ID); err == nil {
		t.Fatal("posted a withdrawn request")
	}
	_, err = closeReq.Prepare(ctx, c)
	must(err)
	// A corrected request takes a new operation ID.
	fixed := x
	fixed.ID, fixed.Amounts = "restore-2", amounts("fee", "70000")
	raw, err = json.Marshal(fixed)
	must(err)
	q, err := RequestReinstatement(ctx, c, p.Book, raw)
	must(err)
	if q.Status != "PENDING" || q.ReversalID != r.ReversalID {
		t.Fatalf("%+v", q)
	}
}

// writeUnder records an event with its decision, recognition and journal by
// SQL, as a writer with INSERT could, the recognition under the given id.
func writeUnder(ctx context.Context, db *pgx.Conn, p Policy, d Decision, e Event, raw []byte, id int64) error {
	cur, _ := money.Lookup(p.Currency)
	minor := func(s string) int64 { n, _ := money.Parse(cur, s); return n.Minor }
	r := d.Recognitions[0]
	var entry int64
	return pgx.BeginFunc(ctx, db, func(tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `INSERT INTO accounting_events(entity,source,event_id,payload,raw) VALUES($1,$2,$3,$4,$5)`, e.Entity, e.Source, e.ID, e, raw)
		if err == nil {
			err = attempt{book: p.Book, date: d.AccountingDate, number: 1, version: d.PolicyVersion}.insert(ctx, tx, e, StatusCompleted, nil, nil)
		}
		if err == nil {
			_, err = tx.Exec(ctx, `INSERT INTO accounting_decisions(entity,book,source,event_id,policy_version,evaluator,outcome,attempt,accounting_date,plan)
 VALUES($1,$2,$3,$4,$5,$6,$7,1,$8::text::date,$9)`, e.Entity, p.Book, e.Source, e.ID, d.PolicyVersion, d.Evaluator, d.Outcome, d.AccountingDate, d.Recognitions)
		}
		if err == nil {
			_, err = tx.Exec(ctx, `INSERT INTO accounting_recognitions(id,entity,book,source,event_id,ordinal,purpose,rule_id,coverage_mode,namespace,currency,amount,kind,effect)
 OVERRIDING SYSTEM VALUE VALUES($1,$2,$3,$4,$5,0,$6,$7,$8,$9,$10,$11,$12,$13)`,
				id, e.Entity, p.Book, e.Source, e.ID, r.Purpose, r.Rule, r.Coverage.Mode, r.Coverage.Namespace, r.Currency, minor(r.Amount), r.Kind, signedMinor(r.Effect, minor))
		}
		if err == nil {
			err = tx.QueryRow(ctx, "INSERT INTO journal_entries(recognition_id,entity,book,currency) VALUES($1,$2,$3,$4) RETURNING id", id, e.Entity, p.Book, r.Currency).Scan(&entry)
		}
		for n, l := range r.Lines {
			if err == nil {
				_, err = tx.Exec(ctx, `INSERT INTO journal_lines VALUES($1,$2,$3,$4,$5,$6,$7,$8,NULL,NULL,NULL)`, entry, n, e.Entity, p.Book, l.Account, l.Side, minor(l.Amount), l.Field)
			}
		}
		return err
	})
}

// A series is ordered by id. A writer that supplies an earlier id cannot
// append a re-recognition or a reversal out of order, so an approval pinned
// to an earlier reversal never looks current again.
func TestReinstatementSeriesOrder(t *testing.T) {
	ctx, c, a, p, e, x := reversedSeries(t)
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	competitor := x
	competitor.ID = "competitor"
	for _, ev := range []Event{x, competitor} {
		raw, err := json.Marshal(ev)
		must(err)
		r, err := RequestReinstatement(ctx, c, p.Book, raw)
		must(err)
		_, err = DecideReinstatement(ctx, a, p.Entity, ev.ID, r.Digest, "alice", true)
		must(err)
	}
	early := func(err error) {
		t.Helper()
		if err == nil || !strings.Contains(err.Error(), "appended in order") {
			t.Fatal("appended under an earlier id", err)
		}
	}
	rx, err := GetReinstatement(ctx, c, p.Entity, x.ID)
	must(err)
	var raw []byte
	must(c.QueryRow(ctx, "SELECT raw FROM reinstatement_requests WHERE entity=$1 AND operation_id=$2", p.Entity, x.ID).Scan(&raw))
	early(writeUnder(ctx, c, p, rx.Decision, rx.Event, raw, 0))
	_, err = PostReinstatement(ctx, c, p.Entity, x.ID)
	must(err)
	cancel := changeFee(e, "cancel2", "reverse", "80000")
	cancel.References = append(cancel.References, Reference{Relation: "relates_to", Type: "event", Source: reinstatementSource, ID: x.ID})
	d, err := p.Evaluate(cancel)
	must(err)
	raw, err = json.Marshal(cancel)
	must(err)
	early(writeUnder(ctx, c, p, d, cancel, raw, 0))
	_, err = post(ctx, c, cancel)
	must(err)
	q, err := GetReinstatement(ctx, c, p.Entity, competitor.ID)
	must(err)
	if q.Status != "STALE" {
		t.Fatal(q.Status)
	}
	if _, err = PostReinstatement(ctx, c, p.Entity, competitor.ID); err == nil {
		t.Fatal("revived an approval from an earlier cycle")
	}
}
