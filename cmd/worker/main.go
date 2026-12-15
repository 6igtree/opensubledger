package main

import (
	"log"
	"os"

	"github.com/6igtree/opensubledger/internal/closing"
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
	w := worker.New(c, closing.Queue, worker.Options{MaxConcurrentActivityExecutionSize: 4})
	w.RegisterWorkflow(closing.MonthlyClose)
	activities := closing.Activities{URL: url}
	w.RegisterActivityWithOptions(activities.Decide, activity.RegisterOptions{Name: closing.DecisionName})
	w.RegisterActivityWithOptions(activities.Prepare, activity.RegisterOptions{Name: closing.ActivityName})
	if err := w.Run(worker.InterruptCh()); err != nil {
		log.Fatal(err)
	}
}
