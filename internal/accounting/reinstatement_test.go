package accounting

import (
	"encoding/json"
	"errors"
	"os"
	"testing"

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
	_, err = Submit(ctx, c, read("cancel.json"))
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
	_, err = Replay(ctx, c, p.Entity, p.Book, x.Source, x.ID)
	must(err)
	h, err := Series(ctx, c, p.Entity, p.Book, e.Source, e.ID, "service_revenue")
	must(err)
	if len(h) != 3 || h[2].Balance != "80000" || h[1].ID != r.ReversalID {
		t.Fatal(h)
	}
	// A second cancellation never revives an old approval.
	_, err = post(ctx, c, changeFee(e, "cancel2", "reverse", "80000"))
	must(err)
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
