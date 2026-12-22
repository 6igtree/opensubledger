package opensubledger

import (
	"context"

	"github.com/6igtree/opensubledger/internal/closing"
	"github.com/6igtree/opensubledger/internal/dependencies"
	"go.temporal.io/sdk/activity"
	"go.temporal.io/sdk/client"
	"go.temporal.io/sdk/worker"
)

// RunWorker runs the ledger's Temporal workflows until ctx ends or a worker
// fails: monthly closes, events waiting for an earlier one, backfills and
// expired closes. db needs the role osl_app.
//
// Run at least one per database, in the application or in a process of its
// own; more are safe. Use one Temporal namespace per ledger database, because
// workflow IDs and task queues do not name the database.
func RunWorker(ctx context.Context, c client.Client, db DB) error {
	failed := make(chan error, 2)
	options := func(activities int) worker.Options {
		return worker.Options{MaxConcurrentActivityExecutionSize: activities, OnFatalError: func(err error) {
			select {
			case failed <- err:
			default:
			}
		}}
	}
	resume := worker.New(c, dependencies.Queue, options(2))
	resume.RegisterWorkflow(dependencies.Sweep)
	resume.RegisterActivityWithOptions(dependencies.Activities{DB: db}.Resume, activity.RegisterOptions{Name: dependencies.ActivityName})
	if err := resume.Start(); err != nil {
		return err
	}
	defer resume.Stop()
	if err := dependencies.Start(ctx, c); err != nil {
		return err
	}
	closes := worker.New(c, closing.Queue, options(4))
	closes.RegisterWorkflow(closing.MonthlyClose)
	a := closing.Activities{DB: db}
	closes.RegisterActivityWithOptions(a.Prepare, activity.RegisterOptions{Name: closing.ActivityName})
	closes.RegisterActivityWithOptions(a.Confirm, activity.RegisterOptions{Name: closing.ConfirmName})
	if err := closes.Start(); err != nil {
		return err
	}
	defer closes.Stop()
	select {
	case <-ctx.Done():
		return nil
	case err := <-failed:
		return err
	}
}
