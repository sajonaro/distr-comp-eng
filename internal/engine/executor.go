package engine

import (
	"context"

	"github.com/sajonaro/distr-comp-eng/internal/api"
	"github.com/sajonaro/distr-comp-eng/internal/spec"
)

// Executor runs task attempts somewhere. The workflows decide what runs and when, and retry;
// an Executor runs one attempt. kube.JobExecutor runs each attempt as a Kubernetes Job;
// another backend (local processes, a warm pod pool, a batch service) implements these three
// methods and changes nothing else.
//
// Launch and Wait must be idempotent for the same (run, task, attempt): after a driver crash
// the workflow replays and calls them again.
type Executor interface {
	// Launch starts one attempt, or reports why it may not start now.
	Launch(ctx context.Context, runID string, t spec.Task, attempt int) (Launched, error)
	// Wait blocks until the attempt ends, and returns Lost if its job no longer exists.
	Wait(ctx context.Context, job string) (api.Outcome, error)
	// StopRun stops every attempt of a run that is still going (cancel).
	StopRun(ctx context.Context, runID string) error
}

// Lost is the outcome of an attempt whose job disappeared before it ended: stopped by a
// cancel that was then resumed, or removed while the driver was down. The engine launches
// the same attempt again.
const Lost api.TaskPhase = "lost"

// Block is why an attempt may not start.
type Block string

const (
	// BlockCancelled: the run is cancelled. The engine waits and asks again, so a resume
	// carries on with this very attempt.
	BlockCancelled Block = "cancelled"
	// BlockGone: the run no longer exists. The engine gives up on the task.
	BlockGone Block = "gone"
)

// Launched is the result of Launch: a job handle, or a Block.
type Launched struct {
	Job     string `json:"job,omitempty"`
	Blocked Block  `json:"blocked,omitempty"`
}
