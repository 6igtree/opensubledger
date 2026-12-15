package main

import (
	"context"
	"github.com/6igtree/opensubledger/internal/accounting"
	"github.com/6igtree/opensubledger/internal/closing"
	"go.temporal.io/sdk/activity"
	"go.temporal.io/sdk/client"
	"go.temporal.io/sdk/worker"
	"os"
	"testing"
)

// Only the disposable Compose project runs this test binary. Exit after
// PostgreSQL commits but before the SDK can acknowledge the activity.
func TestCrashAfterCommit(t *testing.T) {
	if os.Getenv("OSL_CRASH_TEST") != "isolated" {
		t.Skip("run scripts/test-temporal.sh")
	}
	c, err := client.Dial(client.Options{HostPort: os.Getenv("TEMPORAL_ADDRESS")})
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	a := closing.Activities{URL: os.Getenv("OPENSUBLEDGER_DATABASE_URL")}
	w := worker.New(c, closing.Queue, worker.Options{})
	w.RegisterWorkflow(closing.MonthlyClose)
	w.RegisterActivityWithOptions(a.Prepare, activity.RegisterOptions{Name: closing.ActivityName})
	w.RegisterActivityWithOptions(func(ctx context.Context, r accounting.Request, d closing.Decision) (string, error) {
		outcome, err := a.Decide(ctx, r, d)
		if err == nil && outcome == "CLOSED" {
			os.Exit(77)
		}
		return outcome, err
	}, activity.RegisterOptions{Name: closing.DecisionName})
	if err = w.Run(worker.InterruptCh()); err != nil {
		t.Fatal(err)
	}
}
