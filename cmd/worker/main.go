package main

import (
	"context"
	"log"
	"os"

	"github.com/6igtree/opensubledger/internal/closing"
	"github.com/6igtree/opensubledger/internal/dependencies"
	"go.temporal.io/sdk/activity"
	"go.temporal.io/sdk/client"
	"go.temporal.io/sdk/worker"
)

func main() {
	url := os.Getenv("OPENSUBLEDGER_DATABASE_URL")
	if url == "" {
		log.Fatal("set OPENSUBLEDGER_DATABASE_URL")
	}
	c, err := client.Dial(client.Options{HostPort: os.Getenv("TEMPORAL_ADDRESS")})
	if err != nil {
		log.Fatal(err)
	}
	defer c.Close()
	dw := worker.New(c, dependencies.Queue, worker.Options{MaxConcurrentActivityExecutionSize: 2})
	dw.RegisterWorkflow(dependencies.Sweep)
	dw.RegisterActivityWithOptions(dependencies.Activities{URL: url}.Resume, activity.RegisterOptions{Name: dependencies.ActivityName})
	if err := dw.Start(); err != nil {
		log.Fatal(err)
	}
	defer dw.Stop()
	if err := dependencies.Start(context.Background(), c); err != nil {
		log.Fatal(err)
	}
	w := worker.New(c, closing.Queue, worker.Options{MaxConcurrentActivityExecutionSize: 4})
	w.RegisterWorkflow(closing.MonthlyClose)
	activities := closing.Activities{URL: url}
	w.RegisterActivityWithOptions(activities.Confirm, activity.RegisterOptions{Name: closing.ConfirmName})
	w.RegisterActivityWithOptions(activities.Prepare, activity.RegisterOptions{Name: closing.ActivityName})
	if err := w.Run(worker.InterruptCh()); err != nil {
		log.Fatal(err)
	}
}
