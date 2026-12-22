package opensubledger_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"os/exec"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/6igtree/opensubledger"
	"github.com/6igtree/opensubledger/spec"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"go.temporal.io/sdk/client"
	sdklog "go.temporal.io/sdk/log"
	"go.temporal.io/sdk/testsuite"
)

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

// open initializes a schema with a business table and returns connections
// for the application, the approver and the administrator.
func open(t *testing.T) (context.Context, *pgx.Conn, *pgx.Conn, *pgx.Conn) {
	t.Helper()
	url := os.Getenv("OPENSUBLEDGER_TEST_URL")
	if url == "" {
		t.Skip("set OPENSUBLEDGER_TEST_URL")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	t.Cleanup(cancel)
	schema := fmt.Sprintf("api_test_%d", time.Now().UnixNano())
	connect := func(setup string) *pgx.Conn {
		c, err := pgx.Connect(ctx, url)
		must(t, err)
		t.Cleanup(func() { c.Close(context.Background()) })
		_, err = c.Exec(ctx, setup)
		must(t, err)
		return c
	}
	admin := connect("CREATE SCHEMA " + schema + "; SET search_path TO " + schema)
	t.Cleanup(func() {
		c, err := pgx.Connect(context.Background(), url)
		if err == nil {
			c.Exec(context.Background(), "DROP SCHEMA "+schema+" CASCADE")
			c.Close(context.Background())
		}
	})
	must(t, opensubledger.Init(ctx, admin))
	_, err := admin.Exec(ctx, "CREATE TABLE deliveries(id text PRIMARY KEY); GRANT SELECT, INSERT ON deliveries TO osl_app")
	must(t, err)
	return ctx, connect("SET search_path TO " + schema + "; SET ROLE osl_app"), connect("SET search_path TO " + schema + "; SET ROLE osl_approver"), admin
}

func policy(t *testing.T) []byte {
	t.Helper()
	p, err := os.ReadFile("examples/accounting/policy.yaml")
	must(t, err)
	return p
}

func delivery(id string) opensubledger.Event {
	return opensubledger.Event{Entity: "demo", Source: "dispatch", ID: id, Type: "delivery.completed",
		OccurredAt: time.Date(2026, 12, 15, 10, 0, 0, 123456789, time.FixedZone("JST", 9*60*60)), Currency: "JPY",
		Amounts:       map[string]opensubledger.Amount{"fare": {Value: "20000"}, "cost": {Value: "15000"}},
		Coverage:      &opensubledger.Coverage{Items: []string{"delivery:" + id}},
		Attributes:    map[string]string{"fare_status": "finalized", "cost_status": "finalized"},
		TransactionID: "order:" + id}
}

func count(t *testing.T, ctx context.Context, c *pgx.Conn, table string) (n int) {
	t.Helper()
	must(t, c.QueryRow(ctx, "SELECT count(*) FROM "+table).Scan(&n))
	return n
}

func TestTransact(t *testing.T) {
	ctx, app, _, _ := open(t)
	l := opensubledger.New(app, nil)
	must(t, l.RegisterPolicy(ctx, policy(t)))
	complete := func(e opensubledger.Event, after error) error {
		return l.Transact(ctx, func(tx *opensubledger.Tx) error {
			if _, err := tx.Exec(ctx, "INSERT INTO deliveries VALUES($1)", e.ID); err != nil {
				return err
			}
			if _, err := tx.Submit(ctx, e); err != nil {
				return err
			}
			return after
		})
	}
	stop := errors.New("business rule")
	if err := complete(delivery("d1"), stop); err != stop {
		t.Fatal(err)
	}
	if n := count(t, ctx, app, "deliveries") + count(t, ctx, app, "accounting_events"); n != 0 {
		t.Fatal("rollback left", n)
	}
	must(t, complete(delivery("d1"), nil))
	got, err := l.Event(ctx, "demo", "dispatch", "d1")
	must(t, err)
	if !got.Completed() || len(got.Books[0].Entries) != 2 || got.Books[0].Entries[0].Lines[0].Amount != "20000" || got.TransactionID != "order:d1" {
		t.Fatalf("%+v", got)
	}

	// The time read back is the same instant, so the same fact.
	again := delivery("d1")
	again.OccurredAt = got.OccurredAt.In(time.FixedZone("CET", 3600))
	_, err = l.Submit(ctx, again)
	must(t, err)

	// A conflict rolls the caller back but is still recorded, once.
	changed := delivery("d1")
	changed.Amounts = map[string]opensubledger.Amount{"fare": {Value: "23000"}, "cost": {Value: "15000"}}
	for range 2 {
		err := l.Transact(ctx, func(tx *opensubledger.Tx) error {
			if _, err := tx.Exec(ctx, "INSERT INTO deliveries VALUES('d2')"); err != nil {
				return err
			}
			_, err := tx.Submit(ctx, changed)
			return err
		})
		if !errors.Is(err, opensubledger.ErrConflict) {
			t.Fatal(err)
		}
	}
	if count(t, ctx, app, "deliveries") != 1 || count(t, ctx, app, "event_quarantine") != 1 {
		t.Fatal("conflict not recorded once after the rollback")
	}
	check, err := l.CheckClose(ctx, "demo", "primary", "2026-12")
	must(t, err)
	if check.Ready || len(check.Blockers) == 0 {
		t.Fatalf("%+v", check)
	}
	if _, err = l.RequestClose(ctx, "demo", "primary", "2026-12"); !errors.Is(err, opensubledger.ErrCloseBlocked) {
		t.Fatal(err)
	}
}

// temporalAddress returns a Temporal server for tests: the one in
// TEMPORAL_TEST_ADDRESS, or on CI a development server it downloads.
func temporalAddress(t *testing.T) string {
	t.Helper()
	if a := os.Getenv("TEMPORAL_TEST_ADDRESS"); a != "" {
		return a
	}
	if os.Getenv("CI") == "" {
		t.Skip("set TEMPORAL_TEST_ADDRESS")
	}
	s, err := testsuite.StartDevServer(context.Background(), testsuite.DevServerOptions{LogLevel: "error"})
	must(t, err)
	t.Cleanup(func() { s.Stop() })
	return s.FrontendHostPort()
}

func TestClose(t *testing.T) {
	ctx, app, approverConn, _ := open(t)
	c, err := client.Dial(client.Options{HostPort: temporalAddress(t), Logger: sdklog.NewStructuredLogger(slog.New(slog.DiscardHandler))})
	must(t, err)
	defer c.Close()
	l, a := opensubledger.New(app, c), opensubledger.NewApprover(approverConn, c)
	must(t, l.RegisterPolicy(ctx, policy(t)))
	_, err = l.Submit(ctx, delivery("d1"))
	must(t, err)

	// The worker has its own pool, as a separate process would.
	var schema string
	must(t, app.QueryRow(ctx, "SELECT current_schema()").Scan(&schema))
	config, err := pgxpool.ParseConfig(os.Getenv("OPENSUBLEDGER_TEST_URL"))
	must(t, err)
	config.ConnConfig.RuntimeParams["search_path"], config.ConnConfig.RuntimeParams["role"] = schema, "osl_app"
	pool, err := pgxpool.NewWithConfig(ctx, config)
	must(t, err)
	defer pool.Close()
	workerCtx, stop := context.WithCancel(ctx)
	stopped := make(chan error, 1)
	go func() { stopped <- opensubledger.RunWorker(workerCtx, c, pool) }()
	defer func() {
		stop()
		must(t, <-stopped)
	}()

	request := func() string {
		t.Helper()
		id, err := l.RequestClose(ctx, "demo", "primary", "2026-12")
		must(t, err)
		return id
	}
	await := func(id string, want opensubledger.CloseState) opensubledger.Close {
		t.Helper()
		for {
			c, err := l.Close(ctx, id)
			if err == nil && c.State == want {
				return c
			}
			if err != nil && !errors.Is(err, opensubledger.ErrNotFound) {
				t.Fatalf("waiting for %s: %+v %v", want, c, err)
			}
			time.Sleep(50 * time.Millisecond)
		}
	}
	id := request()
	first := await(id, opensubledger.ClosePending)
	if first.Debit != "35000" || first.Digest == "" || first.ExpiresAt.IsZero() {
		t.Fatalf("%+v", first)
	}
	if again := request(); again != id {
		t.Fatal("a second request started another close")
	}
	if err := a.Decide(ctx, id, "other", "r1", true); !errors.Is(err, opensubledger.ErrReviewChanged) {
		t.Fatal(err)
	}
	if err := a.Decide(ctx, "none", first.Digest, "r1", true); !errors.Is(err, opensubledger.ErrNotFound) {
		t.Fatal(err)
	}
	if err := opensubledger.NewApprover(app, c).Decide(ctx, id, first.Digest, "r1", true); err == nil {
		t.Fatal("the application role approved a close")
	}

	// Something is registered between the review and the approval.
	_, err = l.Submit(ctx, delivery("d2"))
	must(t, err)
	must(t, a.Decide(ctx, id, first.Digest, "r1", true))
	await(id, opensubledger.CloseStale)
	if err := a.Decide(ctx, id, first.Digest, "r1", false); !errors.Is(err, opensubledger.ErrDecided) {
		t.Fatal(err)
	}

	id = request()
	must(t, a.Decide(ctx, id, await(id, opensubledger.ClosePending).Digest, "r1", false))
	await(id, opensubledger.CloseRejected)
	id = request()
	must(t, a.Decide(ctx, id, await(id, opensubledger.ClosePending).Digest, "r1", true))
	if done := await(id, opensubledger.Closed); done.Reviewer != "r1" || done.DecidedAt == nil {
		t.Fatalf("%+v", done)
	}
	if _, err := l.RequestClose(ctx, "demo", "primary", "2026-12"); !errors.Is(err, opensubledger.ErrCloseOrder) {
		t.Fatal(err)
	}
	b, err := l.Balances(ctx, "demo", "primary", "2026-12")
	must(t, err)
	if !b.Closed {
		t.Fatal(b)
	}
	var csv strings.Builder
	must(t, l.WriteJournal(ctx, &csv, "demo", "primary", "2026-12"))
	if strings.Count(csv.String(), "\n") != 9 {
		t.Fatal(csv.String())
	}

	// Late for the closed month: stored, held and listed.
	late, err := l.Submit(ctx, delivery("d3"))
	must(t, err)
	if late[0].Completed() || late[0].Books[0].Status != opensubledger.Held || late[0].Books[0].Reason != "CLOSED_PERIOD" {
		t.Fatalf("%+v", late)
	}
	unresolved, err := l.Unresolved(ctx, "demo", "primary", "2027-01")
	must(t, err)
	if len(unresolved) != 1 || unresolved[0].ID != "d3" {
		t.Fatalf("%+v", unresolved)
	}
	trace, err := l.Transaction(ctx, "demo", "primary", "order:d2")
	must(t, err)
	if len(trace) != 1 || trace[0].ID != "d2" {
		t.Fatalf("%+v", trace)
	}
}

func TestErrors(t *testing.T) {
	ctx, app, _, _ := open(t)
	l := opensubledger.New(app, nil)
	must(t, l.RegisterPolicy(ctx, policy(t)))
	bad, stranger, unhandled := delivery("d1"), delivery("d1"), delivery("d1")
	bad.Amounts["fare"] = opensubledger.Amount{Value: "1e4"}
	undated := delivery("d1")
	undated.OccurredAt = time.Time{}
	stranger.Entity, unhandled.Type = "stranger", "nobody.handles"
	submit := func(events ...opensubledger.Event) error { _, err := l.Submit(ctx, events...); return err }
	overlapping := strings.Replace(strings.Replace(string(policy(t)), "version: 1", "version: 2", 1), "2026-01-01", "2026-02-01", 1)
	overlapping = strings.Replace(overlapping, "recognition:", "recognition:\n  - {purpose: service_revenue_v2, coverage: item, namespace: orders}", 1) +
		"  - id: second\n    event: consulting.accepted\n    purpose: service_revenue_v2\n    postings:\n      - {account: ar, side: debit, amount: fee}\n      - {account: revenue, side: credit, amount: fee}\n"
	for name, tc := range map[string]struct{ err, want error }{
		"no events":      {submit(), opensubledger.ErrInvalidEvent},
		"invalid amount": {submit(bad), opensubledger.ErrInvalidEvent},
		"zero time":      {submit(undated), opensubledger.ErrInvalidEvent},
		"mixed entities": {submit(delivery("d1"), stranger), opensubledger.ErrInvalidEvent},
		"unknown entity": {submit(stranger), opensubledger.ErrUnknownEntity},
		"unhandled":      {submit(unhandled), opensubledger.ErrUnhandled},
		"policy":         {l.RegisterPolicy(ctx, []byte("entity: x")), opensubledger.ErrInvalidPolicy},
		"event":          {func() error { _, err := l.Event(ctx, "demo", "dispatch", "none"); return err }(), opensubledger.ErrNotFound},
		"book":           {func() error { _, err := l.Balances(ctx, "demo", "none", "2026-12"); return err }(), opensubledger.ErrNotFound},
		"check book":     {func() error { _, err := l.CheckClose(ctx, "demo", "none", "2026-12"); return err }(), opensubledger.ErrNotFound},
		"close book":     {func() error { _, err := l.RequestClose(ctx, "demo", "none", "2026-12"); return err }(), opensubledger.ErrNotFound},
		"close":          {func() error { _, err := l.Close(ctx, "none"); return err }(), opensubledger.ErrNotFound},
	} {
		if !errors.Is(tc.err, tc.want) {
			t.Errorf("%s: got %v, want %v", name, tc.err, tc.want)
		}
	}
	err := l.RegisterPolicy(ctx, []byte(overlapping))
	o, ok := errors.AsType[*opensubledger.OverlapError](err)
	if !ok || len(o.Purposes) == 0 || o.Error() == "" {
		t.Fatal(err)
	}
	must(t, l.RegisterPolicy(ctx, []byte(overlapping), o.Purposes...))

	tx, err := app.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.Serializable})
	must(t, err)
	defer tx.Rollback(ctx)
	if _, err := l.SubmitTx(ctx, tx, delivery("d1")); !errors.Is(err, opensubledger.ErrIsolation) {
		t.Fatal(err)
	}
}

// Event must carry every member of the published schema, and no other.
func TestEventMatchesSchema(t *testing.T) {
	var doc map[string]any
	must(t, json.Unmarshal(spec.AccountingEventV1, &doc))
	at := func(v any, path ...string) any {
		for _, p := range path {
			v = v.(map[string]any)[p]
		}
		return v
	}
	properties := func(v any) []string {
		var names []string
		for k := range at(v, "properties").(map[string]any) {
			names = append(names, k)
		}
		return names
	}
	coverage := []string{}
	for _, form := range at(doc, "properties", "coverage", "oneOf").([]any) {
		coverage = append(coverage, properties(form)...)
	}
	for _, tc := range []struct {
		value any
		want  []string
	}{
		{opensubledger.Event{}, slices.DeleteFunc(properties(doc), func(s string) bool { return s == "schema" })},
		{opensubledger.Period{}, properties(at(doc, "properties", "source_period"))},
		{opensubledger.Party{}, properties(at(doc, "properties", "parties", "items"))},
		{opensubledger.Allocation{}, properties(at(doc, "properties", "allocations", "items"))},
		{opensubledger.Coverage{}, coverage},
		{opensubledger.Amount{}, properties(at(doc, "$defs", "amount"))},
		{opensubledger.Tax{}, properties(at(doc, "$defs", "tax"))},
		{opensubledger.Reference{}, properties(at(doc, "$defs", "reference"))},
	} {
		typ := reflect.TypeOf(tc.value)
		var got []string
		for i := range typ.NumField() {
			name, _, _ := strings.Cut(typ.Field(i).Tag.Get("json"), ",")
			got = append(got, name)
		}
		slices.Sort(got)
		slices.Sort(tc.want)
		if !slices.Equal(got, tc.want) {
			t.Errorf("%s: got %v, schema has %v", typ, got, tc.want)
		}
	}
}

// The example is a module of its own, so it proves that the package can be
// imported from outside. go test ./... does not visit it.
func TestExampleModule(t *testing.T) {
	cmd := exec.Command("go", "vet", "./...")
	if os.Getenv("OPENSUBLEDGER_TEST_URL") != "" {
		cmd = exec.Command("go", "test", "-count=1", "./...")
		cmd.Env = append(os.Environ(), "TEMPORAL_TEST_ADDRESS="+temporalAddress(t))
	}
	cmd.Dir = "examples/embed"
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
}
