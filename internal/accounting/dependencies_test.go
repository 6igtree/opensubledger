package accounting

import (
	"errors"
	"testing"

	"github.com/jackc/pgx/v5"
)

func TestDependencyChain(t *testing.T) {
	ctx, c, c2 := testDB(t)
	p := paymentPolicy(t)
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	must(Apply(ctx, c, p))
	jan := paymentExample(t, "collection")
	batch, err := postAll(ctx, c, jan...)
	must(err)
	for _, s := range batch {
		if only(t, s).Status != StatusWaiting {
			t.Fatal(s)
		}
	}
	if err := closeForTest(ctx, c, p.Entity, p.Book, "2027-01"); !errors.Is(err, ErrUnresolved) {
		t.Fatal(err)
	}
	if n, err := ResumeDependencies(ctx, c); err != nil || n != 0 {
		t.Fatal(n, err)
	}
	_, err = post(ctx, c, paymentExample(t, "service")[0])
	must(err)
	// The two activity executions race on the same waiting capture.
	x := jan[1]
	w := dependency{p.Entity, p.Book, x.Source, x.ID, 1}
	type result struct {
		changed bool
		err     error
	}
	done := make(chan result, 2)
	for _, db := range []*pgx.Conn{c, c2} {
		go func() { v, err := resumeDependency(ctx, db, w); done <- result{v, err} }()
	}
	a, b := <-done, <-done
	must(a.err)
	must(b.err)
	if a.changed == b.changed {
		t.Fatal("expected one winner")
	}
	// Simulate loss of the activity response after commit.
	if again, err := resumeDependency(ctx, c2, w); err != nil || again {
		t.Fatal(again, err)
	}
	for _, want := range []int{1, 0} {
		n, err := ResumeDependencies(ctx, c2)
		if err != nil || n != want {
			t.Fatal(n, err)
		}
	}
	for _, e := range jan {
		s, err := post(ctx, c, e)
		must(err)
		r := only(t, s)
		if r.Status != StatusCompleted || r.Attempt != 2 || r.Earlier[0].Status != StatusWaiting {
			t.Fatal(r)
		}
	}
	assertCounts(t, ctx, c, 3, 3)
	must(closeForTest(ctx, c, p.Entity, p.Book, "2026-12"))
	must(closeForTest(ctx, c, p.Entity, p.Book, "2027-01"))
}

func TestDependencyPolicyAndTimeout(t *testing.T) {
	for _, reason := range []string{"DEPENDENCY_POLICY_CHANGED", "DEPENDENCY_TIMEOUT", "both"} {
		t.Run(reason, func(t *testing.T) {
			ctx, c, c2 := testDB(t)
			must := func(err error) {
				t.Helper()
				if err != nil {
					t.Fatal(err)
				}
			}
			p := paymentPolicy(t)
			must(Apply(ctx, c, p))
			e := paymentExample(t, "collection")[1]
			_, err := post(ctx, c, e)
			must(err)
			if reason != "DEPENDENCY_TIMEOUT" {
				p.Version, p.EffectiveFrom = 2, "2027-01-01"
				must(Apply(ctx, c, p))
			}
			if reason != "DEPENDENCY_POLICY_CHANGED" {
				// Age only the test row in this isolated schema.
				_, err = c2.Exec(ctx, `RESET ROLE; ALTER TABLE event_processing DISABLE TRIGGER USER;
 UPDATE event_processing SET processed_at=now()-interval '25 hours';
 ALTER TABLE event_processing ENABLE TRIGGER USER; SET ROLE osl_app`)
				must(err)
			}
			n, err := ResumeDependencies(ctx, c)
			must(err)
			s, err := Lookup(ctx, c, p.Entity, e.Source, e.ID)
			must(err)
			want := reason
			if reason == "both" {
				want = "DEPENDENCY_POLICY_CHANGED"
			}
			if b := only(t, s); n != 1 || b.Status != StatusHeld || b.Hold.Reason != want {
				t.Fatal(n, b)
			}
			_, err = post(ctx, c, paymentExample(t, "service")[0])
			must(err)
			if n, err := ResumeDependencies(ctx, c); err != nil || n != 0 {
				t.Fatal(n, err)
			}
			if reason != "DEPENDENCY_TIMEOUT" {
				if _, err := Retry(ctx, c, e.Entity, p.Book, e.Source, e.ID, "implicit", 0); !errors.Is(err, ErrVersionChange) {
					t.Fatal(err)
				}
			}
			r, err := Retry(ctx, c, e.Entity, p.Book, e.Source, e.ID, "manual", p.Version)
			must(err)
			if r.Result.Status != StatusCompleted {
				t.Fatal(r)
			}
		})
	}
}

func TestAutomaticSeriesDependency(t *testing.T) {
	for _, op := range []string{"adjust", "reverse"} {
		t.Run(op, func(t *testing.T) {
			ctx, c, _ := testDB(t)
			p, e := seriesExample(t)
			if err := Apply(ctx, c, p); err != nil {
				t.Fatal(err)
			}
			x := changeFee(e, "early", op, "1000")
			if op == "reverse" {
				x.Amounts = nil
			}
			s, err := post(ctx, c, x)
			if err != nil || only(t, s).Status != StatusWaiting {
				t.Fatal(s, err)
			}
			if _, err = post(ctx, c, e); err != nil {
				t.Fatal(err)
			}
			n, err := ResumeDependencies(ctx, c)
			if n != 1 || err != nil {
				t.Fatal(n, err)
			}
			if _, err = Replay(ctx, c, e.Entity, p.Book, x.Source, x.ID); err != nil {
				t.Fatal(err)
			}
		})
	}
}
