package engine

import (
	"slices"
	"testing"

	"github.com/sajonaro/distr-comp-eng/internal/api"
	"github.com/sajonaro/distr-comp-eng/internal/spec"
)

func newTestSchedule(t *testing.T, maxParallel int) *schedule {
	t.Helper()
	d, err := spec.Decode("x", []byte(`{"nodes": [
		{"name": "prepare", "command": "true"},
		{"name": "sim", "command": "true", "deps": ["prepare"], "fan_out": 3},
		{"name": "report", "command": "true", "deps": ["prepare", "sim"]}]}`))
	if err != nil {
		t.Fatal(err)
	}
	tasks, err := spec.Expand(d)
	if err != nil {
		t.Fatal(err)
	}
	return newSchedule(tasks, maxParallel)
}

func names(tasks []spec.Task) []string {
	n := make([]string, len(tasks))
	for i, t := range tasks {
		n[i] = t.Name
	}
	return n
}

func TestScheduleRunsTasksWhenTheirDepsSucceededWithinMaxParallel(t *testing.T) {
	s := newTestSchedule(t, 2)
	if got := names(s.ready()); !slices.Equal(got, []string{"prepare"}) {
		t.Fatalf("ready = %v", got)
	}
	s.start("prepare")
	s.finish(TaskResult{Task: "prepare", OK: true, Dir: "r/prepare/attempt-1"})
	ready := s.ready()
	if got := names(ready); !slices.Equal(got, []string{"sim-0", "sim-1"}) {
		t.Fatalf("ready = %v, want two: max_parallel 2", got)
	}
	if ready[0].Inputs[0].Dir != "r/prepare/attempt-1" {
		t.Errorf("inputs: %v", ready[0].Inputs)
	}
	for _, task := range ready {
		s.start(task.Name)
	}
	s.finish(TaskResult{Task: "sim-0", OK: true, Dir: "d0"})
	s.finish(TaskResult{Task: "sim-0", OK: true, Dir: "d0"}) // reported twice: ignored
	if got := names(s.ready()); !slices.Equal(got, []string{"sim-2"}) {
		t.Errorf("ready = %v", got)
	}
}

func TestScheduleFailsFastAndSkipsTheRest(t *testing.T) {
	s := newTestSchedule(t, 8)
	s.start("prepare")
	s.finish(TaskResult{Task: "prepare"})
	if s.ready() != nil || !slices.Equal(s.failed, []string{"prepare"}) {
		t.Fatalf("ready %v, failed %v", s.ready(), s.failed)
	}
	s.skipPending()
	for _, task := range s.view("x").Tasks {
		if want := map[bool]api.TaskPhase{true: api.TaskFailed, false: api.TaskSkipped}[task.Name == "prepare"]; task.State != want {
			t.Errorf("%s: %s, want %s", task.Name, task.State, want)
		}
	}
	if !slices.Equal(s.sinks(), []string{"report"}) {
		t.Errorf("sinks: %v", s.sinks())
	}
}
