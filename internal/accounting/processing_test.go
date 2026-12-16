package accounting

import (
	"errors"
	"reflect"
	"strings"
	"testing"
)

// Each book processes an event independently: a book whose policy cannot
// decide it fails alone, keeps the attempt, and is retried explicitly once
// fixed, without touching the other book.
func TestPerBookProcessing(t *testing.T) {
	ctx, c, _ := testDB(t)
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	primary := policy(t)
	must(Apply(ctx, c, primary))
	broken := policy(t)
	broken.Book = "secondary"
	broken.Rules[0].Postings[0].Amount = "net_fare" // not in the event
	must(Apply(ctx, c, broken))

	e := event(t, "delivery")
	s, err := post(ctx, c, e)
	must(err)
	a, b := s.Book("primary"), s.Book("secondary")
	if a.Status != StatusCompleted || b.Status != StatusFailed || b.Failure.Stage != "evaluate" ||
		!strings.Contains(b.Failure.Message, "net_fare") || b.PolicyVersion != 1 || b.Decision != nil {
		t.Fatalf("%+v", s.Books)
	}
	before := *a

	// A retry before the fix fails again and is kept as a new attempt.
	unfixed, err := Retry(ctx, c, e.Entity, "secondary", e.Source, e.ID, "unfixed", 0)
	if b := unfixed.Result; err != nil || unfixed.Replayed || b.Status != StatusFailed || b.Attempt != 2 {
		t.Fatal(unfixed, err)
	}
	// FAILED attempts do not block a corrected version.
	fixed := policy(t)
	fixed.Book, fixed.Version, fixed.EffectiveFrom = "secondary", 2, "2026-12-01"
	must(Apply(ctx, c, fixed))
	if _, err := Retry(ctx, c, e.Entity, "secondary", e.Source, e.ID, "fixed", 0); !errors.Is(err, ErrVersionChange) {
		t.Fatal("switched policy version silently", err)
	}
	var first RetryResult
	for n := range 2 {
		r, err := Retry(ctx, c, e.Entity, "secondary", e.Source, e.ID, "fixed-v2", 2)
		b := r.Result
		if err != nil || r.Replayed != (n == 1) || b.Status != StatusCompleted || b.Attempt != 3 || len(b.Earlier) != 2 || b.Decision.PolicyVersion != 2 {
			t.Fatal(r, err)
		}
		if n == 0 {
			first = r
		} else if r.Replayed = false; !reflect.DeepEqual(r, first) {
			t.Fatal("replay differs from the operation's result", r, first)
		}
	}
	// Replaying an earlier operation returns what it recorded, not the
	// event's current state.
	again, err := Retry(ctx, c, e.Entity, "secondary", e.Source, e.ID, "unfixed", 0)
	if again.Replayed = false; err != nil || !reflect.DeepEqual(again, unfixed) {
		t.Fatal("replayed the latest state", again, unfixed, err)
	}
	s, err = Lookup(ctx, c, e.Entity, e.Source, e.ID)
	must(err)
	if s.Book("secondary").Status != StatusCompleted || !reflect.DeepEqual(*s.Book("primary"), before) {
		t.Fatal("retry changed another book", s.Book("primary"), before)
	}
	// The same operation ID with any other input is refused.
	for _, v := range []int{0, 1} {
		if _, err := Retry(ctx, c, e.Entity, "secondary", e.Source, e.ID, "fixed-v2", v); !errors.Is(err, ErrOperationUsed) {
			t.Fatal("accepted a different version under a used operation ID", v, err)
		}
	}
	if _, err := Retry(ctx, c, e.Entity, "primary", e.Source, e.ID, "again", 0); !errors.Is(err, ErrNotRetryable) {
		t.Fatal("retried a completed decision", err)
	}
	other := event(t, "marketplace")
	if _, err := Retry(ctx, c, other.Entity, "secondary", other.Source, other.ID, "fixed-v2", 0); !errors.Is(err, ErrOperationUsed) {
		t.Fatal("reused an operation ID", err)
	}

	// Direct SQL cannot append after a completed attempt or skip one.
	for _, n := range []int{4, 5} {
		_, err := c.Exec(ctx, `INSERT INTO event_processing(entity,source,event_id,book,attempt,status,failure,accounting_date,policy_version,operation_id)
 VALUES($1,$2,$3,'secondary',$4,'FAILED','{}','2026-12-15',2,'direct')`, e.Entity, e.Source, e.ID, n)
		if err == nil || !strings.Contains(err.Error(), "only the latest failed attempt") {
			t.Fatal(n, err)
		}
	}
}

// A violation of a commit-time check in one book fails that book; the
// other book's decision commits.
func TestPerBookCommitChecks(t *testing.T) {
	ctx, c, _ := testDB(t)
	for _, bk := range []string{"primary", "secondary"} {
		p := policy(t)
		p.Book = bk
		if err := Apply(ctx, c, p); err != nil {
			t.Fatal(err)
		}
	}
	// Stand-in for a defect that writes a journal the plan does not contain.
	err := asOwner(ctx, c, `CREATE FUNCTION skew() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN NEW.amount := NEW.amount+1; RETURN NEW; END $$;
CREATE TRIGGER skew BEFORE INSERT ON journal_lines FOR EACH ROW WHEN (NEW.book='secondary' AND NEW.line_no=0) EXECUTE FUNCTION skew();`)
	if err != nil {
		t.Fatal(err)
	}
	s, err := post(ctx, c, event(t, "delivery"))
	if err != nil {
		t.Fatal(err)
	}
	a, b := s.Book("primary"), s.Book("secondary")
	if a.Status != StatusCompleted || b.Status != StatusFailed || b.Failure.Stage != "record" || b.Failure.Code != "P0001" ||
		!strings.Contains(b.Failure.Message, "unbalanced or incomplete journal") {
		t.Fatalf("%+v %+v", a, b)
	}
	var decisions, lines int
	if err := c.QueryRow(ctx, "SELECT (SELECT count(*) FROM accounting_decisions WHERE book='secondary'),(SELECT count(*) FROM journal_lines WHERE book='secondary')").Scan(&decisions, &lines); err != nil || decisions != 0 || lines != 0 {
		t.Fatal("partially recorded", decisions, lines, err)
	}
}
