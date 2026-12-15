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

const Queue = "opensubledger-closing"
const ActivityName = "CloseAccountingPeriod"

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
		WorkflowExecutionTimeout: 15 * time.Minute,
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
	return workflow.ExecuteActivity(ctx, ActivityName, p).Get(ctx, nil)
}

// Keep credentials on the worker. Never serialize connection errors into history.
func CloseActivity(url string) func(context.Context, Period) error {
	return func(ctx context.Context, p Period) error {
		c, err := pgx.Connect(ctx, url)
		if err != nil {
			return errors.New("accounting database unavailable")
		}
		defer c.Close(ctx)
		err = accounting.Close(ctx, c, p.Entity, p.Book, p.Month)
		if errors.Is(err, pgx.ErrNoRows) {
			return temporal.NewNonRetryableApplicationError("unknown accounting book", "UnknownBook", nil)
		}
		if err != nil {
			return fmt.Errorf("could not close %s", p.ID())
		}
		return nil
	}
}
