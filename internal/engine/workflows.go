// Package engine is the control plane: DBOS workflows checkpointed in Postgres.
//
//	runDag(run)                       parent workflow, one per DagRun
//	  ├─ enqueue runTask(run:prepare)  child workflows on the "dce-cpu" or "dce-gpu" queue
//	  ├─ Recv("task-done") ...         children message the parent when they finish
//	  └─ enqueue runTask(run:simulate-0) ...
//
//	runTask(run:simulate-0)           one per concrete task
//	  attempt 1: launch ─ wait ─ failed? durable sleep (backoff)
//	  attempt 2: launch ─ wait ─ succeeded -> the attempt's output directory
//
// Every step (launch, wait), message and sleep is recorded in Postgres. Kill the driver at
// any point: on restart DBOS replays each workflow, returns recorded results instead of
// re-running steps, and carries on from the first step that did not finish. Attempts keep
// running meanwhile. Data never passes through here: a task writes files into its attempt's
// directory, and the scheduler hands that directory to downstream tasks.
//
// Parallelism is capped twice: cluster.max_parallel per run, and per device across all runs
// by the queues' global concurrency (Limits). A queue slot is held by a task from its first
// launch to its end, backoff included.
package engine

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"strings"
	"time"

	"github.com/dbos-inc/dbos-transact-golang/dbos"

	"github.com/sajonaro/distr-comp-eng/internal/api"
	"github.com/sajonaro/distr-comp-eng/internal/contract"
	"github.com/sajonaro/distr-comp-eng/internal/spec"
)

// WorkflowVersion names the workflow code. DBOS recovers a workflow only on a driver of the
// same version: bump it when the workflows change incompatibly, and let runs finish first.
const WorkflowVersion = "dce-0.2"

// Names of the workflows, the message topic and the events.
const (
	runDagName  = "dce.run_dag"
	runTaskName = "dce.run_task"
	doneTopic   = "task-done"
	stateEvent  = "state" // of a task workflow: api.TaskState
	dagEvent    = "dag"   // of a run workflow: dagView
)

// The queues, one per device.
var queues = []struct {
	device spec.Device
	name   string
}{{spec.CPU, "dce-cpu"}, {spec.GPU, "dce-gpu"}}

const (
	pauseInterval = 5 * time.Second  // how often a paused task checks whether it was resumed
	safetyNet     = 60 * time.Second // without a task-done message for this long, ask the tasks
	maxRelaunches = 3                // launches of one attempt whose job keeps disappearing
)

// errRunGone: the run was deleted while one of its tasks was about to start.
var errRunGone = errors.New("run deleted")

// Limits are the queue sizes: tasks in flight across all runs, per device.
type Limits struct{ MaxPods, MaxGPUPods int }

func (l Limits) of(d spec.Device) int {
	if d == spec.GPU {
		return l.MaxGPUPods
	}
	return l.MaxPods
}

// Engine runs DAGs as DBOS workflows, and their attempts on an Executor.
type Engine struct {
	dbos   dbos.Context
	exec   Executor
	limits Limits
	queues map[spec.Device]dbos.Queue
	log    *slog.Logger
}

// New registers the workflows on a DBOS context that is not launched yet.
func New(ctx dbos.Context, exec Executor, limits Limits, log *slog.Logger) *Engine {
	e := &Engine{dbos: ctx, exec: exec, limits: limits, queues: map[spec.Device]dbos.Queue{}, log: log}
	dbos.RegisterWorkflow(ctx, e.runDag, dbos.WithWorkflowName(runDagName))
	dbos.RegisterWorkflow(ctx, e.runTask, dbos.WithWorkflowName(runTaskName))
	return e
}

// Launch registers the queues and starts DBOS, which recovers the workflows that were in
// flight when the last driver stopped.
func (e *Engine) Launch() error {
	for _, q := range queues {
		queue, err := dbos.RegisterQueue(e.dbos, q.name,
			dbos.WithGlobalConcurrency(e.limits.of(q.device)), dbos.WithQueueOnConflict(dbos.QueueConflictAlwaysUpdate))
		if err != nil {
			return fmt.Errorf("queue %s: %w", q.name, err)
		}
		e.queues[q.device] = queue
	}
	return dbos.Launch(e.dbos)
}

// TaskWorkflowID is the workflow ID of one task of a run.
func TaskWorkflowID(runID, task string) string { return runID + ":" + task }

// ------------------------------------------------------------------------------- task

type taskInput struct {
	RunID string    `json:"run_id"`
	Task  spec.Task `json:"task"`
}

// TaskResult is what a task workflow returns, and messages to its run when it ends.
type TaskResult struct {
	Task  string `json:"task"`
	OK    bool   `json:"ok"`
	Dir   string `json:"dir,omitempty"`
	Error string `json:"error,omitempty"`
}

// taskRun is one execution of runTask.
type taskRun struct {
	e        *Engine
	ctx      dbos.Context
	runID    string
	task     spec.Task
	attempts []api.Attempt
	dir      string
}

func (e *Engine) runTask(ctx dbos.Context, in taskInput) (res TaskResult, err error) {
	r := &taskRun{e: e, ctx: ctx, runID: in.RunID, task: in.Task}
	defer func() {
		if p := recover(); p != nil { // a bug must fail the task, never pass it
			res, err = TaskResult{}, fmt.Errorf("%s: panic: %v", in.Task.Name, p)
		}
		res = r.report(res, err)
	}()
	return r.run()
}

func (r *taskRun) run() (TaskResult, error) {
	t := r.task
	for attempt := 1; attempt <= t.Retries+1; attempt++ {
		outcome, err := r.try(attempt)
		if err != nil {
			return TaskResult{}, err
		}
		if outcome.Phase == api.TaskSucceeded {
			r.dir = contract.AttemptDir(r.runID, t.Name, attempt)
			r.publish(api.TaskSucceeded)
			return TaskResult{Task: t.Name, OK: true, Dir: r.dir}, nil
		}
		r.e.log.Warn("attempt failed", "task", t.Name, "attempt", attempt, "reason", outcome.Reason,
			"container", outcome.ContainerReason)
		if attempt <= t.Retries {
			r.publish(api.TaskBackoff)
			if _, err := dbos.Sleep(r.ctx, backoff(t.BackoffS, attempt)); err != nil { // durable
				return TaskResult{}, err
			}
		}
	}
	return TaskResult{}, fmt.Errorf("%s: gave up after %d attempt(s)", t.Name, len(r.attempts))
}

// try runs one attempt to its end. A job that disappears before it ends is launched again
// under the same name, a few times at most.
func (r *taskRun) try(attempt int) (api.Outcome, error) {
	for launches := 1; ; launches++ {
		job, err := r.launch(attempt)
		if err != nil {
			return api.Outcome{}, err
		}
		r.record(api.Attempt{Number: attempt, Job: job, Outcome: api.Outcome{Phase: api.TaskRunning}})
		r.publish(api.TaskRunning)
		outcome, err := dbos.RunAsStep(r.ctx, func(ctx context.Context) (api.Outcome, error) {
			return r.e.exec.Wait(ctx, job)
		}, dbos.WithStepName("wait"), dbos.WithStepMaxRetries(9), dbos.WithStepBaseInterval(2*time.Second))
		if err != nil {
			return api.Outcome{}, err
		}
		if outcome.Phase == Lost && launches < maxRelaunches {
			continue
		}
		if outcome.Phase == Lost {
			outcome.Phase = api.TaskFailed
		}
		r.record(api.Attempt{Number: attempt, Job: job, Outcome: outcome})
		return outcome, nil
	}
}

// record sets the state of an attempt: a new one, or the latest again.
func (r *taskRun) record(a api.Attempt) {
	if n := len(r.attempts); n > 0 && r.attempts[n-1].Number == a.Number {
		r.attempts[n-1] = a
		return
	}
	r.attempts = append(r.attempts, a)
}

// launch starts the attempt. While the run is cancelled it waits, durably, instead of
// failing, so a resume carries on with this very attempt.
func (r *taskRun) launch(attempt int) (string, error) {
	for {
		l, err := dbos.RunAsStep(r.ctx, func(ctx context.Context) (Launched, error) {
			return r.e.exec.Launch(ctx, r.runID, r.task, attempt)
		}, dbos.WithStepName("launch"), dbos.WithStepMaxRetries(4), dbos.WithStepBaseInterval(time.Second))
		switch {
		case err != nil:
			return "", err
		case l.Blocked == BlockGone:
			return "", errRunGone
		case l.Blocked == "":
			return l.Job, nil
		}
		r.publish(api.TaskPaused)
		if _, err := dbos.Sleep(r.ctx, pauseInterval); err != nil {
			return "", err
		}
	}
}

// publish sets the task's state event. It is for display only, so a failure is logged.
func (r *taskRun) publish(phase api.TaskPhase) {
	state := api.TaskState{Phase: phase, Attempts: r.attempts, Dir: r.dir}
	if err := dbos.SetEvent(r.ctx, stateEvent, state); err != nil && !errors.Is(err, dbos.ErrWorkflowCancelled) {
		r.e.log.Warn("publish task state", "task", r.task.Name, "err", err)
	}
}

// report publishes how the task ended and tells its run, which waits for every task. A task
// cancelled with its run tells no one: the run is cancelled too. Sent once, like a step.
func (r *taskRun) report(res TaskResult, err error) TaskResult {
	switch {
	case errors.Is(err, dbos.ErrWorkflowCancelled):
		return res
	case errors.Is(err, errRunGone):
		res = TaskResult{Task: r.task.Name, Error: fmt.Sprintf("%s: %v", r.task.Name, err)}
		r.publish(api.TaskCancelled)
	case err != nil:
		res = TaskResult{Task: r.task.Name, Error: err.Error()}
		r.publish(api.TaskFailed)
	}
	if err := dbos.Send(r.ctx, r.runID, res, doneTopic); err != nil && !errors.Is(err, dbos.ErrWorkflowCancelled) {
		r.e.log.Warn("report task result", "task", r.task.Name, "err", err)
	}
	return res
}

// backoff before attempt+1: base, 2*base, 4*base ...
func backoff(baseS float64, attempt int) time.Duration {
	return time.Duration(baseS * math.Pow(2, float64(attempt-1)) * float64(time.Second))
}

// -------------------------------------------------------------------------------- dag

type dagInput struct {
	RunID string   `json:"run_id"`
	Run   string   `json:"run"` // the name users know the run by: the DagRun
	Dag   spec.Dag `json:"dag"`
}

func (e *Engine) runDag(ctx dbos.Context, in dagInput) (api.Result, error) {
	tasks, err := spec.Expand(in.Dag)
	if err != nil {
		return api.Result{}, err
	}
	s := newSchedule(tasks, in.Dag.MaxParallel())
	for {
		for _, t := range s.ready() {
			if err := e.enqueue(ctx, in, t); err != nil {
				return api.Result{}, err
			}
			s.start(t.Name)
		}
		e.publishDag(ctx, s.view(in.Dag.Name))
		running := s.running()
		if len(running) == 0 {
			break
		}
		results, err := e.nextResults(ctx, in.RunID, running)
		if err != nil {
			return api.Result{}, err
		}
		for _, r := range results {
			s.finish(r)
		}
	}
	if len(s.failed) > 0 {
		s.skipPending()
		e.publishDag(ctx, s.view(in.Dag.Name))
		return api.Result{}, fmt.Errorf("failed tasks: %s", strings.Join(s.failed, ", "))
	}
	return api.Result{Name: in.Dag.Name, Tasks: len(tasks), Sinks: s.sinks(), Outputs: s.outputs}, nil
}

func (e *Engine) enqueue(ctx dbos.Context, in dagInput, t spec.Task) error {
	t.Run = in.Run
	_, err := dbos.RunWorkflow(ctx, e.runTask, taskInput{RunID: in.RunID, Task: t},
		dbos.WithQueue(e.queues[t.Device]), dbos.WithWorkflowID(TaskWorkflowID(in.RunID, t.Name)))
	return err
}

func (e *Engine) publishDag(ctx dbos.Context, v dagView) {
	if err := dbos.SetEvent(ctx, dagEvent, v); err != nil && !errors.Is(err, dbos.ErrWorkflowCancelled) {
		e.log.Warn("publish run state", "run", v.Name, "err", err)
	}
}

// nextResults waits for a task-done message. Without one for a while it asks the running
// tasks' workflows directly: the safety net for a lost message.
func (e *Engine) nextResults(ctx dbos.Context, runID string, running []string) ([]TaskResult, error) {
	msg, err := dbos.Recv[TaskResult](ctx, doneTopic, safetyNet)
	switch {
	case err == nil && msg.Task != "":
		return []TaskResult{msg}, nil
	case err != nil && !errors.Is(err, dbos.ErrTimeout):
		return nil, err
	}
	return dbos.RunAsStep(ctx, func(context.Context) ([]TaskResult, error) {
		return e.finishedTasks(runID, running)
	}, dbos.WithStepName("finished_tasks"))
}

// finishedTasks asks DBOS how each task ended. It reads through the engine's own context:
// DBOS client calls take a dbos.Context, which a step's context is not.
func (e *Engine) finishedTasks(runID string, tasks []string) ([]TaskResult, error) {
	var done []TaskResult
	for _, name := range tasks {
		h, err := dbos.RetrieveWorkflow[TaskResult](e.dbos, TaskWorkflowID(runID, name))
		if err != nil {
			return nil, err
		}
		st, err := h.GetStatus()
		if err != nil {
			return nil, err
		}
		switch st.Status {
		case dbos.WorkflowStatusSuccess:
			r, err := h.GetResult()
			if err != nil {
				return nil, err
			}
			done = append(done, r)
		case dbos.WorkflowStatusError, dbos.WorkflowStatusCancelled, dbos.WorkflowStatusMaxRecoveryAttemptsExceeded:
			done = append(done, TaskResult{Task: name, Error: string(st.Status)})
		}
	}
	return done, nil
}
