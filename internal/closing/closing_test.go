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
			approved := false
			env.RegisterActivityWithOptions(func(_ context.Context, run string) (string, error) {
				if !approved {
					return "PENDING", nil
				}
				return "CLOSED", nil
			}, activity.RegisterOptions{Name: ConfirmName})
			env.RegisterDelayedCallback(func() { approved = true; env.SignalWorkflow(Signal, nil) }, time.Minute)
			env.ExecuteWorkflow(MonthlyClose, p)
			if !env.IsWorkflowCompleted() || (env.GetWorkflowError() == nil) != tc.success || attempts.Load() != tc.attempts {
				t.Fatalf("attempts=%d error=%v", attempts.Load(), env.GetWorkflowError())
			}
		})
	}
}

// An approval whose signal never arrives is found by the timer; a
// signal before the approval only checks once more.
func TestApprovalWithoutSignal(t *testing.T) {
	var suite testsuite.WorkflowTestSuite
	env := suite.NewTestWorkflowEnvironment()
	env.RegisterActivityWithOptions(func(context.Context, accounting.Request) (bool, error) { return false, nil },
		activity.RegisterOptions{Name: ActivityName})
	var checks atomic.Int32
	approved := false
	env.RegisterActivityWithOptions(func(context.Context, string) (string, error) {
		checks.Add(1)
		if approved {
			return "CLOSED", nil
		}
		return "PENDING", nil
	}, activity.RegisterOptions{Name: ConfirmName})
	env.RegisterDelayedCallback(func() { env.SignalWorkflow(Signal, nil) }, time.Minute)
	env.RegisterDelayedCallback(func() { approved = true }, 2*time.Minute)
	start := env.Now()
	env.ExecuteWorkflow(MonthlyClose, Period{"demo", "main", "2026-12"})
	if !env.IsWorkflowCompleted() || env.GetWorkflowError() != nil || checks.Load() != 2 {
		t.Fatal(checks.Load(), env.GetWorkflowError())
	}
	// The signal at 1m found nothing; the timer started then confirmed.
	if elapsed := env.Now().Sub(start); elapsed < time.Minute+Poll {
		t.Fatal("closed before the timer", elapsed)
	}
}

// A rejected or stale run ends the workflow without closing.
func TestCloseNotApproved(t *testing.T) {
	var suite testsuite.WorkflowTestSuite
	env := suite.NewTestWorkflowEnvironment()
	env.RegisterActivityWithOptions(func(context.Context, accounting.Request) (bool, error) { return false, nil },
		activity.RegisterOptions{Name: ActivityName})
	env.RegisterActivityWithOptions(func(context.Context, string) (string, error) { return "STALE", nil },
		activity.RegisterOptions{Name: ConfirmName})
	env.ExecuteWorkflow(MonthlyClose, Period{"demo", "main", "2026-12"})
	var app *temporal.ApplicationError
	if !env.IsWorkflowCompleted() || !errors.As(env.GetWorkflowError(), &app) || app.Type() != "STALE" {
		t.Fatal(env.GetWorkflowError())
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
