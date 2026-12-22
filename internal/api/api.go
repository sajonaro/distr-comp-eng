// Package api is the vocabulary the driver and its clients share: run and task phases, and
// what the HTTP API returns. It has no dependencies, so the CLI links nothing of the driver.
package api

import "time"

// TaskPhase is where a task is: scheduled, running, waiting, or ended.
type TaskPhase string

const (
	TaskPending   TaskPhase = "pending"   // waiting for its dependencies
	TaskRunning   TaskPhase = "running"   // an attempt is in flight
	TaskBackoff   TaskPhase = "backoff"   // waiting before its next attempt
	TaskPaused    TaskPhase = "paused"    // its run is cancelled; it starts once resumed
	TaskSucceeded TaskPhase = "succeeded" // an attempt succeeded: its output is committed
	TaskFailed    TaskPhase = "failed"    // every attempt failed
	TaskSkipped   TaskPhase = "skipped"   // never started: another task failed
	TaskCancelled TaskPhase = "cancelled" // its run was cancelled or deleted
)

// Active reports whether the task holds or awaits an attempt.
func (p TaskPhase) Active() bool { return p == TaskRunning || p == TaskBackoff || p == TaskPaused }

// RunPhase is where a run is, as DagRuns and the CLI show it.
type RunPhase string

const (
	RunPending   RunPhase = "Pending"
	RunRunning   RunPhase = "Running"
	RunSucceeded RunPhase = "Succeeded"
	RunFailed    RunPhase = "Failed"
	RunCancelled RunPhase = "Cancelled"
)

// Ended reports whether a run in this phase is over.
func (p RunPhase) Ended() bool { return p == RunSucceeded || p == RunFailed || p == RunCancelled }

// Outcome is how an attempt ended. Everything but Phase is detail shown to users as it is.
type Outcome struct {
	Phase           TaskPhase `json:"phase"`
	Reason          string    `json:"reason,omitempty"`
	Message         string    `json:"message,omitempty"`
	Started         string    `json:"started,omitempty"`
	Finished        string    `json:"finished,omitempty"`
	Pod             string    `json:"pod,omitempty"`
	PodPhase        string    `json:"pod_phase,omitempty"`
	PodReason       string    `json:"pod_reason,omitempty"`
	ExitCode        *int32    `json:"exit_code,omitempty"`
	ContainerReason string    `json:"container_reason,omitempty"`
	LogTail         []string  `json:"log_tail,omitempty"`
}

// Attempt is one try of a task: its job, and how it went.
type Attempt struct {
	Number int    `json:"attempt"`
	Job    string `json:"job"`
	Outcome
}

// TaskState is what a task publishes about itself.
type TaskState struct {
	Phase    TaskPhase `json:"phase"`
	Attempts []Attempt `json:"attempts,omitempty"`
	Dir      string    `json:"dir,omitempty"` // its committed output, relative to the data volume
}

// TaskView is one task of a run: its scheduling state, device, and own state.
type TaskView struct {
	Name   string    `json:"name"`
	State  TaskPhase `json:"state"`
	Device string    `json:"device"`
	TaskState
}

// Result is what a run produced when every task succeeded.
type Result struct {
	Name    string            `json:"name"`
	Tasks   int               `json:"tasks"`
	Sinks   []string          `json:"sinks"`   // the tasks nothing depends on
	Outputs map[string]string `json:"outputs"` // task -> committed output dir
}

// RunView is everything known about a run.
type RunView struct {
	RunID     string     `json:"run_id"`
	Phase     RunPhase   `json:"phase,omitempty"` // "" while the run was never started
	Error     string     `json:"error,omitempty"`
	Result    *Result    `json:"result,omitempty"`
	CreatedAt time.Time  `json:"created_at,omitzero"`
	UpdatedAt time.Time  `json:"updated_at,omitzero"`
	Tasks     []TaskView `json:"tasks"`
}

// Run is GET /runs/{run}: a RunView named after its DagRun.
type Run struct {
	RunView
	Run string `json:"run"`
}

// RunSummary is one item of GET /runs.
type RunSummary struct {
	Run      string   `json:"run"`
	Created  string   `json:"created"`
	Phase    RunPhase `json:"phase,omitempty"`
	Progress string   `json:"progress,omitempty"`
	RunID    string   `json:"run_id,omitempty"`
}

// Submitted is the answer to POST /runs.
type Submitted struct {
	Run   string   `json:"run"`
	Tasks []string `json:"tasks"`
}

// File is one output file of a task.
type File struct {
	Name  string `json:"name"`
	Bytes int64  `json:"bytes"`
}

// Error is the body of every error answer.
type Error struct {
	Error string `json:"error"`
}
