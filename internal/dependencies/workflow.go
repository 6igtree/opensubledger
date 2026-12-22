// Package dependencies coordinates cross-batch retries. The queue and the
// completion of each attempt live in the accounting database.
package dependencies

import (
	"context"
	"errors"
	"time"

	"github.com/6igtree/opensubledger/internal/accounting"
	"github.com/jackc/pgx/v5"
	enumspb "go.temporal.io/api/enums/v1"
	"go.temporal.io/sdk/client"
	"go.temporal.io/sdk/temporal"
	"go.temporal.io/sdk/workflow"
)

const ActivityName = "ResumeDependencies"
const Queue = "opensubledger-dependencies"

func Start(ctx context.Context, c client.Client) error {
	_, err := c.ExecuteWorkflow(ctx, client.StartWorkflowOptions{
		ID: Queue, TaskQueue: Queue, WorkflowIDConflictPolicy: enumspb.WORKFLOW_ID_CONFLICT_POLICY_USE_EXISTING,
	}, Sweep)
	return err
}

func Sweep(ctx workflow.Context) error {
	ctx = workflow.WithActivityOptions(ctx, workflow.ActivityOptions{
		StartToCloseTimeout: time.Minute,
		RetryPolicy:         &temporal.RetryPolicy{InitialInterval: time.Second, MaximumInterval: time.Minute, MaximumAttempts: 4},
	})
	for range 500 {
		var n int
		err := workflow.ExecuteActivity(ctx, ActivityName).Get(ctx, &n)
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if err != nil {
			workflow.GetLogger(ctx).Error("dependency sweep failed", "error", err)
		}
		if err != nil || n == 0 {
			if err := workflow.Sleep(ctx, 15*time.Second); err != nil {
				return err
			}
		}
	}
	return workflow.NewContinueAsNewError(ctx, Sweep)
}

type Activities struct{ URL string }

func (a Activities) Resume(ctx context.Context) (int, error) {
	db, err := pgx.Connect(ctx, a.URL)
	if err != nil {
		return 0, errors.New("dependency database connection failed")
	}
	defer db.Close(context.Background())
	recovered, closeErr := accounting.RecoverExpiredCloses(ctx, db)
	n, err := accounting.ResumeDependencies(ctx, db)
	if err != nil || closeErr != nil {
		return 0, errors.New("dependency database operation failed")
	}
	return n + recovered, nil
}
