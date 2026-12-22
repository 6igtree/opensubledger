// Package closing coordinates a single accounting period lock via Temporal.
package closing

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/6igtree/opensubledger/internal/accounting"
	"github.com/jackc/pgx/v5"
	enumspb "go.temporal.io/api/enums/v1"
	"go.temporal.io/sdk/client"
	"go.temporal.io/sdk/temporal"
	"go.temporal.io/sdk/workflow"
)

const lifetime = 7 * 24 * time.Hour
const Queue = "opensubledger-closing"
const ActivityName = "PrepareClose"
const ConfirmName = "ConfirmClose"

// Signal only wakes the workflow up after an approval. The approval itself
// is the record the approver role wrote in the database.
const Signal = "close-decision"

// Poll is how often a waiting close looks for an approval whose signal was
// lost. 15 minutes keep a 7-day run well below Temporal's history limits.
const Poll = 15 * time.Minute

type Activities struct{ URL string }

type Preparation struct {
	accounting.Request
	Deadline time.Time
}

type Period struct{ Entity, Book, Month string }

func (p Period) ID() string { return "close/" + p.Entity + "/" + p.Book + "/" + p.Month }

func Start(ctx context.Context, c client.Client, p Period) (client.WorkflowRun, error) {
	if err := accounting.ValidatePeriod(p.Entity, p.Book, p.Month); err != nil {
		return nil, err
	}
	return c.ExecuteWorkflow(ctx, client.StartWorkflowOptions{
		ID: p.ID(), TaskQueue: Queue,
		WorkflowIDConflictPolicy: enumspb.WORKFLOW_ID_CONFLICT_POLICY_USE_EXISTING,
		// A later submission checks the live database again, even after a restore.
		WorkflowIDReusePolicy:    enumspb.WORKFLOW_ID_REUSE_POLICY_ALLOW_DUPLICATE,
		WorkflowExecutionTimeout: lifetime,
	}, MonthlyClose, p)
}

func MonthlyClose(ctx workflow.Context, p Period) error {
	if err := accounting.ValidatePeriod(p.Entity, p.Book, p.Month); err != nil {
		return temporal.NewNonRetryableApplicationError(err.Error(), "InvalidPeriod", nil)
	}
	ctx = workflow.WithActivityOptions(ctx, workflow.ActivityOptions{
		StartToCloseTimeout: 30 * time.Second, ScheduleToCloseTimeout: 10 * time.Minute,
		RetryPolicy: &temporal.RetryPolicy{InitialInterval: time.Second, BackoffCoefficient: 2, MaximumInterval: 30 * time.Second, MaximumAttempts: 8},
	})
	r := accounting.Request{Entity: p.Entity, Book: p.Book, Month: p.Month, RunID: workflow.GetInfo(ctx).WorkflowExecution.RunID}
	var closed bool
	if err := workflow.ExecuteActivity(ctx, ActivityName, Preparation{r, workflow.GetInfo(ctx).WorkflowStartTime.Add(lifetime)}).Get(ctx, &closed); err != nil || closed {
		return err
	}
	ch := workflow.GetSignalChannel(ctx, Signal)
	for {
		wait, cancel := workflow.WithCancel(ctx)
		s := workflow.NewSelector(ctx)
		s.AddReceive(ch, func(c workflow.ReceiveChannel, _ bool) { c.Receive(ctx, nil) })
		s.AddFuture(workflow.NewTimer(wait, Poll), func(workflow.Future) {})
		s.Select(ctx)
		cancel()
		var outcome string
		if err := workflow.ExecuteActivity(ctx, ConfirmName, r.RunID).Get(ctx, &outcome); err != nil {
			return err
		}
		switch outcome {
		case "PENDING":
		case "CLOSED":
			return nil
		default:
			return temporal.NewNonRetryableApplicationError("period not closed: "+outcome, outcome, nil)
		}
	}
}

// Keep connection details and ledger data out of workflow history.
func (a Activities) withDB(ctx context.Context, fn func(*pgx.Conn) error) error {
	c, err := pgx.Connect(ctx, a.URL)
	if err != nil {
		return errors.New("accounting database unavailable")
	}
	defer c.Close(ctx)
	err = fn(c)
	switch {
	case errors.Is(err, accounting.ErrDueDeferral):
		return temporal.NewNonRetryableApplicationError(err.Error(), "DueDeferral", nil)
	case errors.Is(err, accounting.ErrUnresolved):
		return temporal.NewNonRetryableApplicationError(err.Error(), "UnresolvedEvents", nil)
	case errors.Is(err, accounting.ErrPendingReinstatement):
		return temporal.NewNonRetryableApplicationError(err.Error(), "PendingReinstatement", nil)
	case errors.Is(err, accounting.ErrQuarantine):
		return temporal.NewNonRetryableApplicationError(err.Error(), "UnresolvedConflicts", nil)
	case errors.Is(err, pgx.ErrNoRows), errors.Is(err, accounting.ErrReconcile), errors.Is(err, accounting.ErrPeriodOrder):
		return temporal.NewNonRetryableApplicationError("book or review missing, or reconciliation failed", "InvalidClose", nil)
	case err != nil:
		return fmt.Errorf("close database operation failed")
	}
	return nil
}
func (a Activities) Prepare(ctx context.Context, r Preparation) (bool, error) {
	var closed bool
	err := a.withDB(ctx, func(c *pgx.Conn) error { var err error; closed, err = r.PrepareUntil(ctx, c, r.Deadline); return err })
	return closed, err
}

// Confirm closes the month if the run was approved; PENDING otherwise.
func (a Activities) Confirm(ctx context.Context, runID string) (string, error) {
	var result string
	err := a.withDB(ctx, func(c *pgx.Conn) error {
		var err error
		result, err = accounting.Confirm(ctx, c, runID)
		return err
	})
	return result, err
}
