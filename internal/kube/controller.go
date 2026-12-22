package kube

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"k8s.io/apimachinery/pkg/watch"

	"github.com/sajonaro/distr-comp-eng/internal/api"
	"github.com/sajonaro/distr-comp-eng/internal/config"
	"github.com/sajonaro/distr-comp-eng/internal/spec"
)

// watchTimeout: the API server ends watches anyway; reconnect at least this often.
const watchTimeout = 5 * time.Minute

const maxMessage = 300

// Runs is what the controller needs from the engine.
type Runs interface {
	Start(runID, run string, d spec.Dag) error
	Phase(runID string) (api.RunPhase, error)
	Cancel(ctx context.Context, runID string) error
	Resume(runID string) error
	View(runID string) (api.RunView, error)
	ActiveIDs() ([]string, error)
}

// Controller keeps the engine's runs in line with DagRun objects.
//
//	new DagRun            -> validate, start the run (its id derived from the uid)
//	spec.cancel: true     -> cancel the run
//	spec.cancel: false    -> resume it, if it was cancelled
//	DagRun deleted        -> cancel the run (its Jobs are owned by it: the GC deletes them)
//	always                -> write progress into .status; record changes as Kubernetes Events
//
// Level-triggered, like any Kubernetes controller: each pass compares what the DagRuns ask
// for with what the engine is doing, and fixes the difference. A watch on DagRuns starts a
// pass as soon as one changes; a resync also refreshes the progress of running ones. It
// holds no state of its own, so a restarted driver just carries on.
type Controller struct {
	runs     Runs
	dagRuns  *DagRuns
	settings config.Settings
	log      *slog.Logger
}

// NewController reconciles the DagRuns of the settings' namespace.
func NewController(runs Runs, dagRuns *DagRuns, s config.Settings, log *slog.Logger) *Controller {
	return &Controller{runs: runs, dagRuns: dagRuns, settings: s, log: log}
}

// Run reconciles until ctx is done.
func (c *Controller) Run(ctx context.Context) {
	wake := make(chan struct{}, 1)
	go c.watch(ctx, wake)
	resync := time.NewTicker(c.settings.Resync)
	defer resync.Stop()
	for {
		if err := c.reconcileAll(ctx); err != nil {
			c.log.Warn("reconcile", "err", err)
		}
		select {
		case <-ctx.Done():
			return
		case <-wake:
		case <-resync.C:
		}
	}
}

// watch wakes the loop whenever a DagRun changes. A watch that fails, or ends with nothing
// to report, is opened again after a pause, never in a tight loop.
func (c *Controller) watch(ctx context.Context, wake chan<- struct{}) {
	for ctx.Err() == nil {
		if !c.watchOnce(ctx, wake) {
			sleep(ctx, c.settings.Resync)
		}
	}
}

// watchOnce follows one watch to its end; it reports whether any change came through.
func (c *Controller) watchOnce(ctx context.Context, wake chan<- struct{}) bool {
	w, err := c.dagRuns.Watch(ctx, watchTimeout)
	if err != nil {
		c.log.Warn("watch DagRuns", "err", err)
		return false
	}
	defer w.Stop()
	changed := false
	for ev := range w.ResultChan() {
		if ev.Type == watch.Error {
			c.log.Warn("watch DagRuns", "event", ev.Object)
			return false
		}
		changed = true
		select {
		case wake <- struct{}{}:
		default: // a pass is already due
		}
	}
	return changed
}

func (c *Controller) reconcileAll(ctx context.Context) error {
	objects, err := c.dagRuns.List(ctx)
	if err != nil {
		return err
	}
	live := make(map[string]bool, len(objects))
	for i := range objects {
		dr := &objects[i]
		live[RunID(dr.UID)] = true
		if err := c.reconcile(ctx, dr); err != nil { // one bad run must not stop the others
			c.log.Warn("reconcile", "dagrun", dr.Name, "err", err)
		}
	}
	active, err := c.runs.ActiveIDs()
	if err != nil {
		return err
	}
	var errs []error
	for _, id := range active {
		if live[id] {
			continue
		}
		// Its DagRun was deleted: deleting means cancel.
		if err := c.runs.Cancel(ctx, id); err != nil {
			errs = append(errs, fmt.Errorf("cancel %s: %w", id, err))
			continue
		}
		c.log.Info("DagRun deleted: run cancelled", "run", id)
	}
	return errors.Join(errs...)
}

func (c *Controller) reconcile(ctx context.Context, dr *DagRun) error {
	if dr.DeletionTimestamp != nil || Settled(dr) {
		return nil
	}
	id := RunID(dr.UID)
	phase, err := c.runs.Phase(id)
	if err != nil {
		return err
	}
	if phase == "" {
		if started, err := c.start(ctx, dr, id); err != nil || !started {
			return err
		}
	}
	if acted, err := c.applyCancel(ctx, dr, id, phase); err != nil || acted {
		return err // the next pass reports the new state
	}
	view, err := c.runs.View(id)
	if err != nil {
		return err
	}
	return c.report(ctx, dr, StatusOf(view))
}

// start starts the run, or rejects its spec in .status and an Event.
func (c *Controller) start(ctx context.Context, dr *DagRun, id string) (bool, error) {
	d, err := DagFrom(dr, c.settings)
	if err != nil {
		msg := OneLine(err)
		st := DagRunStatus{RunID: id, Phase: api.RunFailed, Message: truncate(msg, maxMessage)}
		c.event(ctx, dr, "Rejected", msg, true)
		return false, c.dagRuns.SetStatus(ctx, dr.Name, st)
	}
	if err := c.runs.Start(id, dr.Name, d); err != nil {
		return false, err
	}
	tasks, _ := spec.Expand(d) // valid: DagFrom checked it
	c.event(ctx, dr, "Started", fmt.Sprintf("run %s: %d tasks", id, len(tasks)), false)
	return true, nil
}

// applyCancel cancels or resumes the run as spec.cancel says, and reports whether it did:
// the next pass then reports the new state.
func (c *Controller) applyCancel(ctx context.Context, dr *DagRun, id string, phase api.RunPhase) (bool, error) {
	switch {
	case dr.Spec.Cancel && (phase == api.RunPending || phase == api.RunRunning):
		if err := c.runs.Cancel(ctx, id); err != nil {
			return false, err
		}
		c.event(ctx, dr, "Cancelled", "spec.cancel is true: stopped every attempt", false)
		return true, nil
	case dr.Spec.Cancel && phase == api.RunCancelled && dr.Status.Phase != api.RunCancelled:
		// Cancelled, but not reported yet: stopping its attempts may have failed. Again.
		return false, c.runs.Cancel(ctx, id)
	case !dr.Spec.Cancel && phase == api.RunCancelled:
		if err := c.runs.Resume(id); err != nil {
			return false, err
		}
		c.event(ctx, dr, "Resumed", "spec.cancel is false again: resumed from checkpoints", false)
		return true, nil
	}
	return false, nil
}

// event records a Kubernetes Event on the DagRun. Events are history, not state: one that
// cannot be recorded is logged, and the reconcile goes on.
func (c *Controller) event(ctx context.Context, dr *DagRun, reason, message string, warning bool) {
	if err := c.dagRuns.Record(ctx, dr, reason, message, warning); err != nil {
		c.log.Warn("record event", "dagrun", dr.Name, "reason", reason, "err", err)
	}
}

// report writes the status if it changed, and an Event when the run ends.
func (c *Controller) report(ctx context.Context, dr *DagRun, st DagRunStatus) error {
	if sameStatus(dr.Status, st) {
		return nil
	}
	if err := c.dagRuns.SetStatus(ctx, dr.Name, st); err != nil {
		return err
	}
	if st.Phase == dr.Status.Phase || (st.Phase != api.RunSucceeded && st.Phase != api.RunFailed) {
		return nil
	}
	c.event(ctx, dr, string(st.Phase), cmp.Or(st.Message, st.Progress+" tasks succeeded"), st.Phase == api.RunFailed)
	return nil
}

// DagFrom is the DAG a DagRun asks for, with the driver's defaults applied. Its error is
// meant for the DagRun's author.
func DagFrom(dr *DagRun, s config.Settings) (spec.Dag, error) {
	d := spec.Dag{Name: dr.Name, Cluster: dr.Spec.Cluster, Nodes: dr.Spec.Nodes}
	if d.Cluster.Data == nil {
		d.Cluster.Data = s.Data
	}
	if d.Cluster.Data == nil {
		return d, errors.New("cluster.data is missing and the driver has no DCE_DATA")
	}
	if err := d.Validate(); err != nil {
		return d, err
	}
	tasks, err := spec.Expand(d)
	if err != nil {
		return d, err
	}
	var noImage []string
	gpu := false
	for _, t := range tasks {
		if s.Image(t.Image) == "" {
			noImage = append(noImage, t.Name)
		}
		gpu = gpu || t.Device == spec.GPU
	}
	if len(noImage) > 0 {
		return d, fmt.Errorf("no image for %s: set the node's image or cluster.image", strings.Join(noImage, ", "))
	}
	if gpu && s.MaxGPUPods == 0 {
		return d, errors.New("a node has device: gpu, but this driver runs no GPU tasks (DCE_MAX_GPU_PODS is 0)")
	}
	return d, nil
}

// StatusOf condenses a run's view into a DagRun status.
func StatusOf(v api.RunView) DagRunStatus {
	st := DagRunStatus{
		RunID:   v.RunID,
		Phase:   cmp.Or(v.Phase, api.RunPending),
		Message: truncate(v.Error, maxMessage),
	}
	if !v.CreatedAt.IsZero() {
		st.StartedAt = v.CreatedAt.UTC().Format(time.RFC3339)
	}
	if v.Phase.Ended() && !v.UpdatedAt.IsZero() {
		st.FinishedAt = v.UpdatedAt.UTC().Format(time.RFC3339)
	}
	if len(v.Tasks) > 0 {
		st.Tasks = make(map[string]TaskStatus, len(v.Tasks))
		done := 0
		for _, t := range v.Tasks {
			st.Tasks[t.Name] = TaskStatus{Phase: t.Phase, Device: t.Device, Attempt: len(t.Attempts), Dir: t.Dir}
			if t.Phase == api.TaskSucceeded {
				done++
			}
		}
		st.Progress = fmt.Sprintf("%d/%d", done, len(v.Tasks))
	}
	if v.Result != nil {
		st.Outputs = make(map[string]string, len(v.Result.Sinks))
		for _, sink := range v.Result.Sinks {
			st.Outputs[sink] = v.Result.Outputs[sink]
		}
	}
	return st
}

// Settled reports whether a DagRun needs nothing more: finished, or cancelled and meant to
// stay so.
func Settled(dr *DagRun) bool {
	switch dr.Status.Phase {
	case api.RunSucceeded, api.RunFailed:
		return true
	case api.RunCancelled:
		return dr.Spec.Cancel
	}
	return false
}

// OneLine is an error on one line, for a status message.
func OneLine(err error) string { return strings.ReplaceAll(err.Error(), "\n", "; ") }

// sameStatus compares statuses as the API server stores them: as JSON.
func sameStatus(a, b DagRunStatus) bool {
	ja, errA := json.Marshal(a)
	jb, errB := json.Marshal(b)
	return errA == nil && errB == nil && bytes.Equal(ja, jb)
}

func sleep(ctx context.Context, d time.Duration) {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
	case <-t.C:
	}
}
