package closing

import (
	"context"
	"errors"
	"github.com/6igtree/opensubledger/internal/accounting"
	"sync/atomic"
	"testing"
	"time"

	"go.temporal.io/sdk/activity"
	"go.temporal.io/sdk/temporal"
	"go.temporal.io/sdk/testsuite"
)

func TestMonthlyClose(t *testing.T) {
	for _, tc := range []struct {
		name, month string
		attempts    int32
		success     bool
	}{
		{"transient", "2026-12", 3, true},
		{"unknown book", "2026-12", 1, false},
		{"exhausted", "2026-12", 8, false},
		{"invalid month", "2026-13", 0, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var suite testsuite.WorkflowTestSuite
			env := suite.NewTestWorkflowEnvironment()
			p := Period{"demo", "main", tc.month}
			var attempts atomic.Int32
			env.RegisterActivityWithOptions(func(_ context.Context, got accounting.Request) (bool, error) {
				if got.Month != p.Month || got.Book != p.Book || got.Entity != p.Entity || got.RunID == "" {
					return false, temporal.NewNonRetryableApplicationError("wrong input", "InvalidPeriod", nil)
				}
				n := attempts.Add(1)
				if tc.name == "unknown book" {
					return false, temporal.NewNonRetryableApplicationError("missing", "UnknownBook", nil)
				}
				if tc.success && n == tc.attempts {
					return false, nil
				}
				return false, errors.New("temporarily unavailable")
			}, activity.RegisterOptions{Name: ActivityName})
			env.RegisterActivityWithOptions(func(_ context.Context, r accounting.Request, d Decision) (string, error) {
				if d.Action != "approve" || d.Reviewer != "alice" {
					return "", errors.New("unexpected decision")
				}
				return "CLOSED", nil
			}, activity.RegisterOptions{Name: DecisionName})
			env.RegisterDelayedCallback(func() { env.SignalWorkflow(Signal, Decision{Reviewer: "alice", Action: "approve"}) }, time.Minute)
			env.ExecuteWorkflow(MonthlyClose, p)
			if !env.IsWorkflowCompleted() || (env.GetWorkflowError() == nil) != tc.success || attempts.Load() != tc.attempts {
				t.Fatalf("attempts=%d error=%v", attempts.Load(), env.GetWorkflowError())
			}
		})
	}
}

func TestPeriodID(t *testing.T) {
	p := Period{"demo", "primary", "2026-12"}
	if p.ID() != "close/demo/primary/2026-12" {
		t.Fatal(p.ID())
	}
	if _, err := Start(context.Background(), nil, Period{"demo/other", "primary", "2026-12"}); err == nil {
		t.Fatal("accepted ambiguous ID")
	}
}
