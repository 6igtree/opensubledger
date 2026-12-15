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

const Queue = "opensubledger-closing-v2"
const ActivityName = "PrepareClose"
const DecisionName = "DecideClose"
const Signal = "close-decision"

type Decision struct {
	Reviewer string
	Action   string
}
type Activities struct{ URL string }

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
		WorkflowExecutionTimeout: 7 * 24 * time.Hour,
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
	if err := workflow.ExecuteActivity(ctx, ActivityName, r).Get(ctx, &closed); err != nil || closed {
		return err
	}
	ch := workflow.GetSignalChannel(ctx, Signal)
	var d Decision
	for {
		ch.Receive(ctx, &d)
		if accounting.ValidReviewer(d.Reviewer) && (d.Action == "approve" || d.Action == "reject") {
			break
		}
	}
	var outcome string
	if err := workflow.ExecuteActivity(ctx, DecisionName, r, d).Get(ctx, &outcome); err != nil {
		return err
	}
	if outcome != "CLOSED" {
		return temporal.NewNonRetryableApplicationError("period not closed: "+outcome, outcome, nil)
	}
	return nil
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
	case errors.Is(err, pgx.ErrNoRows), errors.Is(err, accounting.ErrReconcile), errors.Is(err, accounting.ErrPeriodOrder):
		return temporal.NewNonRetryableApplicationError("book or review missing, or reconciliation failed", "InvalidClose", nil)
	case err != nil:
		return fmt.Errorf("close database operation failed")
	}
	return nil
}
func (a Activities) Prepare(ctx context.Context, r accounting.Request) (bool, error) {
	var closed bool
	err := a.withDB(ctx, func(c *pgx.Conn) error { var err error; closed, err = r.Prepare(ctx, c); return err })
	return closed, err
}
func (a Activities) Decide(ctx context.Context, r accounting.Request, d Decision) (string, error) {
	var result string
	err := a.withDB(ctx, func(c *pgx.Conn) error {
		var err error
		result, err = r.Decide(ctx, c, d.Reviewer, d.Action == "approve")
		return err
	})
	return result, err
}
