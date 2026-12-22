package engine

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/dbos-inc/dbos-transact-golang/dbos"
	_ "github.com/dbos-inc/dbos-transact-golang/dbos/driver/sqlite"

	"github.com/sajonaro/distr-comp-eng/internal/api"
	"github.com/sajonaro/distr-comp-eng/internal/contract"
	"github.com/sajonaro/distr-comp-eng/internal/spec"
)

// fakeExecutor runs attempts in memory, like Kubernetes would: a job exists from Launch until
// StopRun deletes it, and Wait on a deleted job reports Lost. Each attempt of a task takes
// the next phase of its script (default: succeeded), once released if hold is set.
type fakeExecutor struct {
	mu       sync.Mutex
	script   map[string][]string // task -> "succeeded" | "failed" | "panic", per attempt
	block    Block               // what Launch answers, if set
	hold     chan struct{}       // when set, Wait blocks until it is closed
	jobs     map[string]bool     // existing jobs
	launched []spec.Task
}

func newFake(script map[string][]string) *fakeExecutor {
	if script == nil {
		script = map[string][]string{}
	}
	return &fakeExecutor{script: script, jobs: map[string]bool{}}
}

func (f *fakeExecutor) Launch(_ context.Context, runID string, t spec.Task, attempt int) (Launched, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.block != "" {
		return Launched{Blocked: f.block}, nil
	}
	job := fmt.Sprintf("%s-%s-a%d", runID, t.Name, attempt)
	f.jobs[job] = true
	f.launched = append(f.launched, t)
	return Launched{Job: job}, nil
}

func (f *fakeExecutor) Wait(ctx context.Context, job string) (api.Outcome, error) {
	f.mu.Lock()
	hold := f.hold
	f.mu.Unlock()
	if hold != nil {
		select {
		case <-hold:
		case <-ctx.Done():
			return api.Outcome{}, ctx.Err()
		}
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if !f.jobs[job] {
		return api.Outcome{Phase: Lost}, nil
	}
	task := job[strings.Index(job, "-")+1 : strings.LastIndex(job, "-a")]
	next := string(api.TaskSucceeded)
	if steps := f.script[task]; len(steps) > 0 {
		next, f.script[task] = steps[0], steps[1:]
	}
	if next == "panic" {
		panic("executor bug")
	}
	return api.Outcome{Phase: api.TaskPhase(next), Reason: "scripted"}, nil
}

func (f *fakeExecutor) StopRun(_ context.Context, runID string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	for job := range f.jobs {
		if strings.HasPrefix(job, runID+"-") {
			delete(f.jobs, job)
		}
	}
	return nil
}

func (f *fakeExecutor) set(fn func(*fakeExecutor)) {
	f.mu.Lock()
	defer f.mu.Unlock()
	fn(f)
}

func (f *fakeExecutor) inputsOf(task string) []contract.Input {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, t := range slices.Backward(f.launched) {
		if t.Name == task {
			return t.Inputs
		}
	}
	return nil
}

var quiet = slog.New(slog.NewTextHandler(io.Discard, nil))

// launch starts an engine on the SQLite database db. The test stops it at the end.
func launch(t *testing.T, db string, exec Executor) (*Engine, dbos.Context) {
	t.Helper()
	ctx, err := dbos.NewContext(context.Background(), dbos.Config{
		AppName: "dce-test", DatabaseURL: "sqlite:" + db, ApplicationVersion: WorkflowVersion, Logger: quiet,
	})
	if err != nil {
		t.Fatal(err)
	}
	e := New(ctx, exec, Limits{MaxPods: 4, MaxGPUPods: 1}, quiet)
	if err := e.Launch(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { dbos.Shutdown(ctx, 5*time.Second) })
	return e, ctx
}

func start(t *testing.T, exec Executor) *Engine {
	t.Helper()
	e, _ := launch(t, filepath.Join(t.TempDir(), "dbos.db"), exec)
	return e
}

func pipeline(t *testing.T, retries int) spec.Dag {
	t.Helper()
	raw := fmt.Sprintf(`{"cluster": {"data": {"host_path": "/d"}, "defaults": {"retries": %d, "backoff_s": 0.01}},
		"nodes": [
		  {"name": "prepare", "command": "true", "image": "img"},
		  {"name": "simulate", "command": "true", "image": "img", "deps": ["prepare"], "fan_out": 3},
		  {"name": "report", "command": "true", "image": "img", "deps": ["prepare", "simulate"]}]}`, retries)
	d, err := spec.Decode("scr", []byte(raw))
	if err != nil {
		t.Fatal(err)
	}
	return d
}

func run(t *testing.T, e *Engine, runID string, d spec.Dag) {
	t.Helper()
	if err := e.Start(runID, "scr-"+runID, d); err != nil {
		t.Fatal(err)
	}
}

// waitFor polls the run's view until cond holds.
func waitFor(t *testing.T, e *Engine, runID string, cond func(api.RunView) bool) api.RunView {
	t.Helper()
	deadline := time.Now().Add(30 * time.Second)
	for {
		v, err := e.View(runID)
		if err != nil {
			t.Fatal(err)
		}
		if cond(v) {
			return v
		}
		if time.Now().After(deadline) {
			t.Fatalf("timed out; last view: %+v", v)
		}
		time.Sleep(50 * time.Millisecond)
	}
}

func ended(v api.RunView) bool { return v.Phase.Ended() }

func taskPhase(name string, phase api.TaskPhase) func(api.RunView) bool {
	return func(v api.RunView) bool { return task(v, name).Phase == phase }
}

// launched: the task's first attempt was launched (not merely enqueued by the scheduler).
func launched(name string) func(api.RunView) bool {
	return func(v api.RunView) bool { return len(task(v, name).Attempts) > 0 }
}

func task(v api.RunView, name string) api.TaskView {
	for _, t := range v.Tasks {
		if t.Name == name {
			return t
		}
	}
	return api.TaskView{}
}

func TestRunSucceedsAndHandsOutputsDownstream(t *testing.T) {
	exec := newFake(nil)
	e := start(t, exec)
	if phase, _ := e.Phase("r1"); phase != "" {
		t.Fatalf("a run never started has no phase, got %q", phase)
	}
	run(t, e, "r1", pipeline(t, 0))
	v := waitFor(t, e, "r1", ended)
	if v.Phase != api.RunSucceeded || v.Result == nil || !slices.Equal(v.Result.Sinks, []string{"report"}) {
		t.Fatalf("view: %+v", v)
	}
	want := []contract.Input{
		{Task: "prepare", Dir: "r1/prepare/attempt-1"},
		{Task: "simulate-0", Dir: "r1/simulate-0/attempt-1"},
		{Task: "simulate-1", Dir: "r1/simulate-1/attempt-1"},
		{Task: "simulate-2", Dir: "r1/simulate-2/attempt-1"},
	}
	if got := exec.inputsOf("report"); !slices.Equal(got, want) {
		t.Errorf("report inputs = %v, want %v", got, want)
	}
	if dir, _ := e.OutputDir("r1", "report"); dir != "r1/report/attempt-1" {
		t.Errorf("OutputDir = %q", dir)
	}
}

func TestFailedAttemptIsRetried(t *testing.T) {
	e := start(t, newFake(map[string][]string{"simulate-1": {"failed"}}))
	run(t, e, "r2", pipeline(t, 1))
	v := waitFor(t, e, "r2", ended)
	sim := task(v, "simulate-1")
	if v.Phase != api.RunSucceeded || len(sim.Attempts) != 2 || sim.Attempts[0].Phase != api.TaskFailed {
		t.Fatalf("phase %s, simulate-1 attempts %+v", v.Phase, sim.Attempts)
	}
	if sim.Dir != "r2/simulate-1/attempt-2" {
		t.Errorf("dir of the successful attempt: %q", sim.Dir)
	}
}

func TestRunFailsFastAndSkipsTheRest(t *testing.T) {
	e := start(t, newFake(map[string][]string{"prepare": {"failed", "failed"}}))
	run(t, e, "r3", pipeline(t, 1))
	v := waitFor(t, e, "r3", ended)
	if v.Phase != api.RunFailed || !strings.Contains(v.Error, "prepare") {
		t.Fatalf("phase %s, error %q", v.Phase, v.Error)
	}
	if p := task(v, "prepare"); p.Phase != api.TaskFailed || len(p.Attempts) != 2 {
		t.Errorf("prepare: %+v", p)
	}
	if r := task(v, "report"); r.State != api.TaskSkipped {
		t.Errorf("report state %q, want skipped", r.State)
	}
}

func TestAPanicFailsTheTaskInsteadOfPassingIt(t *testing.T) {
	e := start(t, newFake(map[string][]string{"prepare": {"panic"}}))
	run(t, e, "r6", pipeline(t, 0))
	if v := waitFor(t, e, "r6", ended); v.Phase != api.RunFailed || task(v, "simulate-0").State != api.TaskSkipped {
		t.Fatalf("phase %s, simulate-0 %s", v.Phase, task(v, "simulate-0").State)
	}
}

// Cancel deletes the jobs of running attempts; resume must launch them again, not count
// them as failed: with no retries left, that would fail the run.
func TestCancelThenResumeRelaunchesStoppedAttempts(t *testing.T) {
	exec := newFake(nil)
	exec.hold = make(chan struct{})
	e := start(t, exec)
	run(t, e, "r4", pipeline(t, 0))
	waitFor(t, e, "r4", launched("prepare"))
	if err := e.Cancel(context.Background(), "r4"); err != nil {
		t.Fatal(err)
	}
	v := waitFor(t, e, "r4", ended)
	if v.Phase != api.RunCancelled || task(v, "prepare").Phase != api.TaskCancelled {
		t.Fatalf("after cancel: %s, prepare %s", v.Phase, task(v, "prepare").Phase)
	}
	if ids, _ := e.ActiveIDs(); slices.Contains(ids, "r4") {
		t.Error("a cancelled run is not active")
	}
	close(exec.hold)
	if err := e.Resume("r4"); err != nil {
		t.Fatal(err)
	}
	v = waitFor(t, e, "r4", ended)
	if p := task(v, "prepare"); v.Phase != api.RunSucceeded || len(p.Attempts) != 1 {
		t.Fatalf("after resume: %s (%s), prepare attempts %+v", v.Phase, v.Error, p.Attempts)
	}
}

func TestBlockedLaunchesPauseThenGiveUpWhenTheRunIsGone(t *testing.T) {
	exec := newFake(nil)
	exec.block = BlockCancelled
	e := start(t, exec)
	run(t, e, "r7", pipeline(t, 0))
	waitFor(t, e, "r7", taskPhase("prepare", api.TaskPaused))
	exec.set(func(f *fakeExecutor) { f.block = BlockGone })
	v := waitFor(t, e, "r7", ended)
	if v.Phase != api.RunFailed || task(v, "prepare").Phase != api.TaskCancelled {
		t.Fatalf("phase %s, prepare %s", v.Phase, task(v, "prepare").Phase)
	}
}

// The product's core promise: stop the driver mid-run, start a new one on the same database,
// and the run finishes, with each attempt launched once.
func TestARestartedDriverFinishesTheRun(t *testing.T) {
	db := filepath.Join(t.TempDir(), "dbos.db")
	first := newFake(nil)
	first.hold = make(chan struct{})
	e1, ctx1 := launch(t, db, first)
	run(t, e1, "r8", pipeline(t, 0))
	waitFor(t, e1, "r8", launched("prepare"))
	if err := dbos.Shutdown(ctx1, 5*time.Second); err != nil {
		t.Fatal(err)
	}

	second := newFake(nil)
	second.jobs = first.jobs // the job kept running while no driver was up
	e2, _ := launch(t, db, second)
	if v := waitFor(t, e2, "r8", ended); v.Phase != api.RunSucceeded {
		t.Fatalf("after restart: %s (%s)", v.Phase, v.Error)
	}
	for _, launched := range second.launched {
		if launched.Name == "prepare" {
			t.Error("prepare was launched again: the recorded launch must be replayed")
		}
	}
}

func TestStartIsIdempotentPerRunID(t *testing.T) {
	e := start(t, newFake(nil))
	run(t, e, "r5", pipeline(t, 0))
	run(t, e, "r5", pipeline(t, 0))
	waitFor(t, e, "r5", ended)
	runs, err := dbos.ListWorkflows(e.dbos, dbos.WithFilterName(runDagName))
	if err != nil || len(runs) != 1 {
		t.Fatalf("%d run workflows (%v), want 1", len(runs), err)
	}
}

func TestBackoffDoubles(t *testing.T) {
	for attempt, want := range map[int]time.Duration{1: 2 * time.Second, 2: 4 * time.Second, 3: 8 * time.Second} {
		if got := backoff(2, attempt); got != want {
			t.Errorf("backoff(2, %d) = %v, want %v", attempt, got, want)
		}
	}
}
