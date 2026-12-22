// Command embed is a small delivery application with its accounting in the
// same database. It completes a delivery, receives a payment and closes the
// month. It runs the ledger's Temporal worker in the same process.
package main

import (
	"context"
	_ "embed"
	"errors"
	"fmt"
	"io"
	"log"
	"os"
	"time"

	"github.com/6igtree/opensubledger"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"go.temporal.io/sdk/client"
)

//go:embed policy.yaml
var policy []byte

// app has separate connections for daily work and for approvals.
type app struct {
	ledger   *opensubledger.Ledger
	approver *opensubledger.Approver
}

// completeDelivery changes the business table and posts revenue and cost, or
// does neither.
func (a app) completeDelivery(ctx context.Context, id string, at time.Time) error {
	return a.ledger.Transact(ctx, func(tx *opensubledger.Tx) error {
		var customer, carrier, fare, cost string
		err := tx.QueryRow(ctx, `UPDATE deliveries SET completed_at=$2 WHERE id=$1 AND completed_at IS NULL
 RETURNING customer,carrier,fare::text,cost::text`, id, at).Scan(&customer, &carrier, &fare, &cost)
		if err != nil {
			return err
		}
		results, err := tx.Submit(ctx, opensubledger.Event{
			Entity: "acme", Source: "dispatch", ID: "completed-" + id, Type: "delivery.completed",
			OccurredAt: at, Currency: "JPY", TransactionID: id,
			Amounts:  map[string]opensubledger.Amount{"fare": {Value: fare}, "cost": {Value: cost}},
			Parties:  []opensubledger.Party{{Role: "customer", ID: customer}, {Role: "carrier", ID: carrier}},
			Coverage: &opensubledger.Coverage{Items: []string{"delivery:" + id}},
		})
		if err != nil {
			return err
		}
		// The delivery stands even if accounting needs attention.
		if !results[0].Completed() {
			log.Printf("delivery %s needs accounting review: %+v", id, results[0].Books)
		}
		return nil
	})
}

// receivePayment settles part of a delivery's receivable.
func (a app) receivePayment(ctx context.Context, paymentID, delivery, customer, amount string, at time.Time) error {
	_, err := a.ledger.Submit(ctx, opensubledger.Event{
		Entity: "acme", Source: "bank", ID: paymentID, Type: "payment.received",
		OccurredAt: at, Currency: "JPY", TransactionID: delivery,
		Amounts:     map[string]opensubledger.Amount{"received": {Value: amount}},
		Parties:     []opensubledger.Party{{Role: "customer", ID: customer}},
		Coverage:    &opensubledger.Coverage{Items: []string{"payment:" + paymentID}},
		Allocations: []opensubledger.Allocation{{Item: "delivery:" + delivery, Purpose: "sales", Amount: amount}},
	})
	return err
}

// closeMonth runs the whole close. A real application shows the review to a
// person it has signed in, and calls Decide when they approve.
func (a app) closeMonth(ctx context.Context, month string) (opensubledger.CloseState, error) {
	id, err := a.ledger.RequestClose(ctx, "acme", "primary", month)
	if err != nil {
		return "", err
	}
	c, err := a.waitWhile(ctx, id, "")
	if err != nil {
		return "", err
	}
	if err := a.approver.Decide(ctx, id, c.Digest, "accountant-1", true); err != nil {
		return "", err
	}
	c, err = a.waitWhile(ctx, id, opensubledger.CloseApproved)
	return c.State, err
}

// waitWhile polls until the close exists and has left a state.
func (a app) waitWhile(ctx context.Context, id string, state opensubledger.CloseState) (opensubledger.Close, error) {
	for {
		c, err := a.ledger.Close(ctx, id)
		if err == nil && c.State != state || err != nil && !errors.Is(err, opensubledger.ErrNotFound) {
			return c, err
		}
		select {
		case <-ctx.Done():
			return c, ctx.Err()
		case <-time.After(100 * time.Millisecond):
		}
	}
}

func run(ctx context.Context, url, temporalAddress string, w io.Writer) error {
	ctx, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	// The example uses one administrator login and switches roles. In
	// production give each pool its own login, without administrator rights.
	admin, err := pgx.Connect(ctx, url)
	if err != nil {
		return err
	}
	defer admin.Close(ctx)
	schema := fmt.Sprintf("embed_%d", time.Now().UnixNano())
	if _, err := admin.Exec(ctx, "CREATE SCHEMA "+schema+"; SET search_path TO "+schema); err != nil {
		return err
	}
	defer admin.Exec(context.Background(), "DROP SCHEMA "+schema+" CASCADE")
	if err := opensubledger.Init(ctx, admin); err != nil {
		return err
	}
	if _, err := admin.Exec(ctx, `CREATE TABLE deliveries (
 id text PRIMARY KEY, customer text NOT NULL, carrier text NOT NULL,
 fare bigint NOT NULL, cost bigint NOT NULL, completed_at timestamptz);
INSERT INTO deliveries VALUES ('d1','buyer:1','carrier:1',20000,15000);
GRANT SELECT, UPDATE ON deliveries TO osl_app`); err != nil {
		return err
	}
	pool := func(role string) (*pgxpool.Pool, error) {
		cfg, err := pgxpool.ParseConfig(url)
		if err != nil {
			return nil, err
		}
		cfg.ConnConfig.RuntimeParams["search_path"] = schema
		cfg.ConnConfig.RuntimeParams["role"] = role
		return pgxpool.NewWithConfig(ctx, cfg)
	}
	appPool, err := pool("osl_app")
	if err != nil {
		return err
	}
	defer appPool.Close()
	approverPool, err := pool("osl_approver")
	if err != nil {
		return err
	}
	defer approverPool.Close()
	tc, err := client.Dial(client.Options{HostPort: temporalAddress})
	if err != nil {
		return err
	}
	defer tc.Close()
	workerCtx, stopWorker := context.WithCancel(ctx)
	stopped := make(chan error, 1)
	go func() { stopped <- opensubledger.RunWorker(workerCtx, tc, appPool) }()
	defer func() {
		stopWorker()
		if err := <-stopped; err != nil {
			log.Print("worker: ", err)
		}
	}()
	a := app{opensubledger.New(appPool, tc), opensubledger.NewApprover(approverPool, tc)}

	if err := a.ledger.RegisterPolicy(ctx, policy); err != nil {
		return err
	}
	tokyo := time.FixedZone("JST", 9*60*60)
	if err := a.completeDelivery(ctx, "d1", time.Date(2026, 12, 10, 15, 30, 0, 0, tokyo)); err != nil {
		return err
	}
	if err := a.receivePayment(ctx, "p1", "d1", "buyer:1", "12000", time.Date(2026, 12, 20, 11, 0, 0, 0, tokyo)); err != nil {
		return err
	}
	b, err := a.ledger.Balances(ctx, "acme", "primary", "2026-12")
	if err != nil {
		return err
	}
	for _, x := range b.Accounts {
		fmt.Fprintf(w, "%-8s %7s\n", x.Account, x.Net)
	}
	for _, o := range b.OpenItems {
		fmt.Fprintf(w, "open: %s %s %s of %s\n", o.Party, o.Account, o.Remaining, o.Original)
	}
	state, err := a.closeMonth(ctx, "2026-12")
	if err != nil {
		return err
	}
	fmt.Fprintln(w, "2026-12:", state)
	return nil
}

func main() {
	log.SetFlags(0)
	url := os.Getenv("DATABASE_URL")
	if url == "" {
		log.Fatal("set DATABASE_URL to an administrator login of a disposable PostgreSQL database")
	}
	if err := run(context.Background(), url, os.Getenv("TEMPORAL_ADDRESS"), os.Stdout); err != nil {
		log.Fatal(err)
	}
}
