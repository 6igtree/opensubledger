package accounting

import (
	"errors"
	"testing"
)

func TestDeferralRecognition(t *testing.T) {
	ctx, c, c2 := testDB(t)
	p := paymentPolicy(t)
	requireSuccess(t, Apply(ctx, c, p))
	events := paymentExample(t, "prepaid")
	_, err := post(ctx, c, events[0])
	requireSuccess(t, err)
	d := Deferral{p.Entity, p.Book, "jan", "2027-01-20", "service", "service:43", "10000"}
	done := make(chan error, 2)
	for _, db := range []DB{c, c2} {
		go func() {
			v, err := d.Schedule(ctx, db)
			if err == nil && v.Status != "PENDING" {
				err = errors.New("expected pending")
			}
			done <- err
		}()
	}
	requireSuccess(t, <-done)
	requireSuccess(t, <-done)
	for _, field := range []string{"id", "amount", "purpose", "date", "precision"} {
		bad := d
		switch field {
		case "id":
			bad.ID = "other"
		case "amount":
			bad.Amount = "9999"
		case "purpose":
			bad.ID, bad.Purpose = "other", "unknown"
		case "date":
			bad.DueDate = "2027-02-29"
		case "precision":
			bad.Amount = "10000.1"
		}
		if _, err := bad.Schedule(ctx, c); err == nil {
			t.Fatal(field)
		}
	}
	requireSuccess(t, closeForTest(ctx, c, p.Entity, p.Book, "2026-12"))
	if err := closeForTest(ctx, c, p.Entity, p.Book, "2027-01"); !errors.Is(err, ErrDueDeferral) {
		t.Fatal(err)
	}
	check, err := CheckClose(ctx, c, p.Entity, p.Book, "2027-01")
	requireSuccess(t, err)
	g := check.Blockers["DEFERRED_RECOGNITION"]
	if !check.InOrder || check.Reconciled || g.Count != 1 || len(g.Items) != 1 {
		t.Fatal(check)
	}
	s, err := post(ctx, c, events[1])
	requireSuccess(t, err)
	if only(t, s).Status != StatusCompleted {
		t.Fatal(s)
	}
	check, err = CheckClose(ctx, c, p.Entity, p.Book, "2027-01")
	requireSuccess(t, err)
	if !check.Reconciled || len(check.Blockers) != 0 {
		t.Fatal(check)
	}
	requireSuccess(t, closeForTest(ctx, c, p.Entity, p.Book, "2027-01"))
	review, err := LoadReview(ctx, c, "test-2027-01")
	requireSuccess(t, err)
	if review.Summary.Digest != check.Summary.Digest {
		t.Fatal(review)
	}
	v, err := d.Schedule(ctx, c)
	requireSuccess(t, err)
	if v.Status != "RECOGNIZED" || v.EventID != events[1].ID || v.ActualAmount != "10000" {
		t.Fatal(v)
	}
	if _, err = DismissDeferral(ctx, connectAs(t, ctx, c, RoleApprover), p.Entity, p.Book, d.ID, "alice", "ignore"); !errors.Is(err, ErrDecided) {
		t.Fatal(err)
	}
	d.Item, d.ID = "other", "late"
	if _, err = d.Schedule(ctx, c); err == nil {
		t.Fatal("scheduled in closed month")
	}
}

func TestDeferralMismatch(t *testing.T) {
	for _, field := range []string{"amount", "date", "multiple items"} {
		t.Run(field, func(t *testing.T) {
			ctx, c, _ := testDB(t)
			p := paymentPolicy(t)
			requireSuccess(t, Apply(ctx, c, p))
			e := paymentExample(t, "service")[0]
			d := Deferral{p.Entity, p.Book, "dec", "2026-12-15", "service", "service:42", "10000"}
			switch field {
			case "amount":
				d.Amount = "9999"
			case "date":
				d.DueDate = "2026-12-31"
			case "multiple items":
				e.Coverage.Items = append(e.Coverage.Items, "service:43")
			}
			_, err := d.Schedule(ctx, c)
			requireSuccess(t, err)
			_, err = post(ctx, c, e)
			requireSuccess(t, err)
			list, err := Deferrals(ctx, c, p.Entity, p.Book)
			requireSuccess(t, err)
			if len(list) != 1 || list[0].Status != "MISMATCH" || list[0].ActualAmount != "10000" {
				t.Fatal(list)
			}
			if err = closeForTest(ctx, c, p.Entity, p.Book, "2026-12"); !errors.Is(err, ErrDueDeferral) {
				t.Fatal(err)
			}
			if _, err = DismissDeferral(ctx, c, p.Entity, p.Book, d.ID, "alice", "ignore"); err == nil {
				t.Fatal("app dismissed")
			}
			a := connectAs(t, ctx, c, RoleApprover)
			for range 2 {
				_, err = DismissDeferral(ctx, a, p.Entity, p.Book, d.ID, "alice", "verified erroneous schedule")
				requireSuccess(t, err)
			}
			before := list[0]
			list, err = Deferrals(ctx, c, p.Entity, p.Book)
			requireSuccess(t, err)
			after := list[0]
			if after.Status != "DISMISSED" || after.PriorStatus != "MISMATCH" || after.RecognitionID == nil || before.RecognitionID == nil ||
				*after.RecognitionID != *before.RecognitionID || after.Source != e.Source || after.EventID != e.ID || after.AccountingDate != "2026-12-15" || after.ActualAmount != "10000" {
				t.Fatal(after)
			}
			if _, err = DismissDeferral(ctx, a, p.Entity, p.Book, d.ID, "alice", "changed"); !errors.Is(err, ErrDecided) {
				t.Fatal(err)
			}
			requireSuccess(t, closeForTest(ctx, c, p.Entity, p.Book, "2026-12"))
			assertCounts(t, ctx, c, 1, 1)
		})
	}
}

func TestDeferralDuringReview(t *testing.T) {
	ctx, c, c2 := testDB(t)
	p := paymentPolicy(t)
	requireSuccess(t, Apply(ctx, c, p))
	r := Request{p.Entity, p.Book, "2026-12", "dec-review"}
	_, err := r.Prepare(ctx, c)
	requireSuccess(t, err)
	_, err = approve(ctx, c, r.RunID, true)
	requireSuccess(t, err)
	d := Deferral{p.Entity, p.Book, "dec", "2026-12-31", "service", "service:42", "10000"}
	_, err = d.Schedule(ctx, c2)
	requireSuccess(t, err)
	_, err = DismissDeferral(ctx, connectAs(t, ctx, c2, RoleApprover), p.Entity, p.Book, d.ID, "alice", "duplicate forecast")
	requireSuccess(t, err)
	if outcome, err := Confirm(ctx, c, r.RunID); err != nil || outcome != "STALE" {
		t.Fatal(outcome, err)
	}
	requireSuccess(t, closeForTest(ctx, c, p.Entity, p.Book, "2026-12"))
}

func TestDeferralCloseRace(t *testing.T) {
	ctx, c, c2 := testDB(t)
	p := paymentPolicy(t)
	requireSuccess(t, Apply(ctx, c, p))
	r := Request{p.Entity, p.Book, "2026-12", "race"}
	_, err := r.Prepare(ctx, c)
	requireSuccess(t, err)
	_, err = approve(ctx, c, r.RunID, true)
	requireSuccess(t, err)
	d := Deferral{p.Entity, p.Book, "dec", "2026-12-31", "service", "service:42", "10000"}
	done := make(chan error, 1)
	go func() { _, err := d.Schedule(ctx, c2); done <- err }()
	outcome, err := Confirm(ctx, c, r.RunID)
	requireSuccess(t, err)
	err = <-done
	if !(outcome == "STALE" && err == nil || outcome == "CLOSED" && err != nil) {
		t.Fatal(outcome, err)
	}
}

func TestCloseCheckScope(t *testing.T) {
	ctx, c, _ := testDB(t)
	p := paymentPolicy(t)
	requireSuccess(t, Apply(ctx, c, p))
	r := Request{p.Entity, p.Book, "2026-12", "future"}
	_, err := r.Prepare(ctx, c)
	requireSuccess(t, err)
	_, err = approve(ctx, c, r.RunID, true)
	requireSuccess(t, err)
	d := Deferral{p.Entity, p.Book, "jan", "2027-01-31", "service", "service:43", "10000"}
	_, err = d.Schedule(ctx, c)
	requireSuccess(t, err)
	_, err = postAll(ctx, c, paymentExample(t, "collection")...)
	requireSuccess(t, err)
	check, err := CheckClose(ctx, c, p.Entity, p.Book, "2027-01")
	requireSuccess(t, err)
	if !check.InOrder || check.Reconciled || len(check.Blockers) != 2 || check.Blockers["ALLOCATION_TARGET_PENDING"].Count != 2 || check.Blockers["DEFERRED_RECOGNITION"].Count != 1 {
		t.Fatal(check)
	}
	// The dry run and future obligations must leave the December approval intact.
	if outcome, err := Confirm(ctx, c, r.RunID); err != nil || outcome != "CLOSED" {
		t.Fatal(outcome, err)
	}
	check, err = CheckClose(ctx, c, p.Entity, p.Book, "2027-02")
	requireSuccess(t, err)
	if check.InOrder || check.Blockers["DEFERRED_RECOGNITION"].Count != 1 {
		t.Fatal(check)
	}
}

func TestPendingDismissalDoesNotAcquireLaterRecognition(t *testing.T) {
	ctx, c, _ := testDB(t)
	p := paymentPolicy(t)
	requireSuccess(t, Apply(ctx, c, p))
	d := Deferral{p.Entity, p.Book, "old", "2026-12-15", "service", "service:42", "10000"}
	_, err := d.Schedule(ctx, c)
	requireSuccess(t, err)
	_, err = DismissDeferral(ctx, connectAs(t, ctx, c, RoleApprover), p.Entity, p.Book, d.ID, "alice", "replace schedule")
	requireSuccess(t, err)
	d.ID = "replacement"
	_, err = d.Schedule(ctx, c)
	requireSuccess(t, err)
	_, err = post(ctx, c, paymentExample(t, "service")[0])
	requireSuccess(t, err)
	list, err := Deferrals(ctx, c, p.Entity, p.Book)
	requireSuccess(t, err)
	if len(list) != 2 || list[1].Status != "RECOGNIZED" {
		t.Fatal(list)
	}
	old := list[0]
	if old.Status != "DISMISSED" || old.PriorStatus != "PENDING" || old.RecognitionID != nil || old.Source != "" || old.EventID != "" || old.AccountingDate != "" || old.ActualAmount != "" {
		t.Fatal(old)
	}
}
