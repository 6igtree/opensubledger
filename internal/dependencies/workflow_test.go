package dependencies

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"go.temporal.io/sdk/activity"
	"go.temporal.io/sdk/temporal"
	"go.temporal.io/sdk/testsuite"
)

func TestRetryAndPoll(t *testing.T) {
	var suite testsuite.WorkflowTestSuite
	env := suite.NewTestWorkflowEnvironment()
	var attempts atomic.Int32
	env.RegisterActivityWithOptions(func(context.Context) (int, error) {
		switch attempts.Add(1) {
		case 1:
			return 0, errors.New("connection lost")
		case 2:
			return 1, nil
		default:
			return 0, nil
		}
	}, activity.RegisterOptions{Name: ActivityName})
	env.RegisterDelayedCallback(env.CancelWorkflow, 20*time.Second)
	env.ExecuteWorkflow(Sweep)
	if !temporal.IsCanceledError(env.GetWorkflowError()) || attempts.Load() != 4 {
		t.Fatal(attempts.Load(), env.GetWorkflowError())
	}
}
