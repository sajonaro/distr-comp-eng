package engine

import (
	"context"
	"errors"
	"fmt"

	"github.com/dbos-inc/dbos-transact-golang/dbos"

	"github.com/sajonaro/distr-comp-eng/internal/api"
	"github.com/sajonaro/distr-comp-eng/internal/spec"
)

// The operations on runs below read and write DBOS through the engine's own DBOS context:
// DBOS client calls take a dbos.Context, not a request's context.

// Start starts a run's workflow. Idempotent per run ID.
func (e *Engine) Start(runID, run string, d spec.Dag) error {
	_, err := dbos.RunWorkflow(e.dbos, e.runDag, dagInput{RunID: runID, Run: run, Dag: d}, dbos.WithWorkflowID(runID))
	return err
}

// Phase is the phase of a run; "" if it was never started.
func (e *Engine) Phase(runID string) (api.RunPhase, error) {
	st, err := e.status(runID)
	if errors.Is(err, dbos.ErrNonExistentWorkflow) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	if phase, ended := endedPhase(st.Status); ended {
		return phase, nil
	}
	dag, _, err := event[dagView](e, runID, dagEvent)
	if err != nil {
		return "", err
	}
	for _, t := range dag.Tasks {
		if t.State != api.TaskPending {
			return api.RunRunning, nil
		}
	}
	return api.RunPending, nil
}

// Cancel stops a run: its workflows, then every attempt still going. Calling it again on a
// cancelled run stops attempts a failed call left behind.
func (e *Engine) Cancel(ctx context.Context, runID string) error {
	if err := dbos.CancelWorkflow(e.dbos, runID, dbos.WithCancelChildren()); err != nil {
		return err
	}
	return e.exec.StopRun(ctx, runID)
}

// Resume carries a cancelled run on from its checkpoints. Its cancelled tasks go back on
// their own queues.
func (e *Engine) Resume(runID string) error {
	children, err := dbos.ListWorkflows(e.dbos, dbos.WithFilterParentWorkflowID(runID),
		dbos.WithFilterStatus(dbos.WorkflowStatusCancelled),
		dbos.WithFilterLoadInput(false), dbos.WithFilterLoadOutput(false))
	if err != nil {
		return err
	}
	for _, w := range children {
		if _, err := dbos.ResumeWorkflow[TaskResult](e.dbos, w.ID); err != nil {
			return fmt.Errorf("resume %s: %w", w.ID, err)
		}
	}
	_, err = dbos.ResumeWorkflow[api.Result](e.dbos, runID)
	return err
}

// ActiveIDs is the IDs of runs still in progress.
func (e *Engine) ActiveIDs() ([]string, error) {
	runs, err := dbos.ListWorkflows(e.dbos, dbos.WithFilterName(runDagName),
		dbos.WithFilterStatus(dbos.WorkflowStatusPending, dbos.WorkflowStatusEnqueued),
		dbos.WithFilterLoadInput(false), dbos.WithFilterLoadOutput(false))
	if err != nil {
		return nil, err
	}
	ids := make([]string, len(runs))
	for i, w := range runs {
		ids[i] = w.ID
	}
	return ids, nil
}

// OutputDir is the committed output directory of a task, relative to the data volume;
// "" until the task succeeded.
func (e *Engine) OutputDir(runID, task string) (string, error) {
	st, _, err := event[api.TaskState](e, TaskWorkflowID(runID, task), stateEvent)
	return st.Dir, err
}

// View is a run's phase, its tasks with their attempts, and its result.
func (e *Engine) View(runID string) (api.RunView, error) {
	v := api.RunView{RunID: runID, Tasks: []api.TaskView{}}
	st, err := e.status(runID)
	if errors.Is(err, dbos.ErrNonExistentWorkflow) {
		return v, nil
	}
	if err != nil {
		return v, err
	}
	v.CreatedAt, v.UpdatedAt = st.CreatedAt, st.UpdatedAt
	if st.Error != nil {
		v.Error = st.Error.Error()
	}
	if st.Status == dbos.WorkflowStatusSuccess {
		if v.Result, err = e.result(runID); err != nil {
			return v, err
		}
	}
	dag, _, err := event[dagView](e, runID, dagEvent)
	if err != nil {
		return v, err
	}
	started, err := e.startedTasks(runID)
	if err != nil {
		return v, err
	}
	cancelled := st.Status == dbos.WorkflowStatusCancelled
	v.Phase = api.RunPending
	for _, t := range dag.Tasks {
		tv, err := e.taskView(runID, t, started[TaskWorkflowID(runID, t.Name)], cancelled)
		if err != nil {
			return v, err
		}
		v.Tasks = append(v.Tasks, tv)
		if t.State != api.TaskPending {
			v.Phase = api.RunRunning
		}
	}
	if phase, ended := endedPhase(st.Status); ended {
		v.Phase = phase
	}
	return v, nil
}

// taskView is a task as the scheduler sees it, with its own state once its workflow started.
// A task still queued behind the pod limits shows as pending.
func (e *Engine) taskView(runID string, t scheduledTask, started, runCancelled bool) (api.TaskView, error) {
	tv := api.TaskView{Name: t.Name, State: t.State, Device: string(t.Device)}
	if started {
		st, ok, err := event[api.TaskState](e, TaskWorkflowID(runID, t.Name), stateEvent)
		if err != nil {
			return tv, err
		}
		if ok {
			tv.TaskState = st
		}
	}
	switch {
	case tv.Phase != "":
	case t.State == api.TaskRunning && !started:
		tv.Phase = api.TaskPending
	default:
		tv.Phase = t.State
	}
	if runCancelled && tv.Phase.Active() {
		tv.Phase = api.TaskCancelled // stopped before it could publish its own state
	}
	return tv, nil
}

// startedTasks is the IDs of a run's task workflows that left their queue, in one query.
func (e *Engine) startedTasks(runID string) (map[string]bool, error) {
	tasks, err := dbos.ListWorkflows(e.dbos, dbos.WithFilterParentWorkflowID(runID),
		dbos.WithFilterLoadInput(false), dbos.WithFilterLoadOutput(false))
	if err != nil {
		return nil, err
	}
	started := make(map[string]bool, len(tasks))
	for _, w := range tasks {
		started[w.ID] = w.Status != dbos.WorkflowStatusEnqueued && w.Status != dbos.WorkflowStatusDelayed
	}
	return started, nil
}

// endedPhase maps a finished workflow's status to its run phase.
func endedPhase(status dbos.WorkflowStatusType) (api.RunPhase, bool) {
	switch status {
	case dbos.WorkflowStatusSuccess:
		return api.RunSucceeded, true
	case dbos.WorkflowStatusError, dbos.WorkflowStatusMaxRecoveryAttemptsExceeded:
		return api.RunFailed, true
	case dbos.WorkflowStatusCancelled:
		return api.RunCancelled, true
	}
	return "", false
}

func (e *Engine) status(runID string) (dbos.WorkflowStatus, error) {
	h, err := dbos.RetrieveWorkflow[api.Result](e.dbos, runID)
	if err != nil {
		return dbos.WorkflowStatus{}, err
	}
	return h.GetStatus()
}

func (e *Engine) result(runID string) (*api.Result, error) {
	h, err := dbos.RetrieveWorkflow[api.Result](e.dbos, runID)
	if err != nil {
		return nil, err
	}
	r, err := h.GetResult()
	return &r, err
}

// event reads a workflow's event without waiting for it; ok is false while it is not set.
func event[T any](e *Engine, workflowID, key string) (T, bool, error) {
	v, err := dbos.GetEvent[T](e.dbos, workflowID, key, 0)
	if errors.Is(err, dbos.ErrTimeout) {
		return v, false, nil
	}
	return v, err == nil, err
}
