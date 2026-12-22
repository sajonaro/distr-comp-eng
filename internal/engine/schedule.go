package engine

import (
	"github.com/sajonaro/distr-comp-eng/internal/api"
	"github.com/sajonaro/distr-comp-eng/internal/contract"
	"github.com/sajonaro/distr-comp-eng/internal/spec"
)

// schedule is runDag's bookkeeping: which tasks are pending, running, done, and where their
// outputs are. Plain data, rebuilt the same way on replay from the recorded messages; every
// method walks the tasks in topological order, never in map order.
type schedule struct {
	order       []string
	tasks       map[string]spec.Task
	state       map[string]api.TaskPhase
	outputs     map[string]string // task -> output dir of its successful attempt
	failed      []string
	maxParallel int
}

// newSchedule starts with every task pending. tasks must be in topological order.
func newSchedule(tasks []spec.Task, maxParallel int) *schedule {
	s := &schedule{
		tasks:       make(map[string]spec.Task, len(tasks)),
		state:       make(map[string]api.TaskPhase, len(tasks)),
		outputs:     map[string]string{},
		maxParallel: maxParallel,
	}
	for _, t := range tasks {
		s.order = append(s.order, t.Name)
		s.tasks[t.Name] = t
		s.state[t.Name] = api.TaskPending
	}
	return s
}

// running is the tasks in flight.
func (s *schedule) running() []string {
	var running []string
	for _, name := range s.order {
		if s.state[name] == api.TaskRunning {
			running = append(running, name)
		}
	}
	return running
}

// ready is the tasks whose dependencies all succeeded, up to max_parallel in flight, each
// with its inputs filled in. None once a task failed: the run fails fast.
func (s *schedule) ready() []spec.Task {
	if len(s.failed) > 0 {
		return nil
	}
	room := s.maxParallel - len(s.running())
	var ready []spec.Task
	for _, name := range s.order {
		if len(ready) >= room {
			break
		}
		if t := s.tasks[name]; s.state[name] == api.TaskPending && s.depsSucceeded(t) {
			t.Inputs = s.inputs(t)
			ready = append(ready, t)
		}
	}
	return ready
}

func (s *schedule) depsSucceeded(t spec.Task) bool {
	for _, dep := range t.Deps {
		if s.state[dep] != api.TaskSucceeded {
			return false
		}
	}
	return true
}

func (s *schedule) inputs(t spec.Task) []contract.Input {
	inputs := make([]contract.Input, len(t.Deps))
	for i, dep := range t.Deps {
		inputs[i] = contract.Input{Task: dep, Dir: s.outputs[dep]}
	}
	return inputs
}

func (s *schedule) start(name string) { s.state[name] = api.TaskRunning }

// finish records a task's result. A second report of the same task is ignored: the message
// and the safety net may both deliver it.
func (s *schedule) finish(r TaskResult) {
	if s.state[r.Task] != api.TaskRunning {
		return
	}
	if r.OK {
		s.state[r.Task] = api.TaskSucceeded
		s.outputs[r.Task] = r.Dir
		return
	}
	s.state[r.Task] = api.TaskFailed
	s.failed = append(s.failed, r.Task)
}

func (s *schedule) skipPending() {
	for _, name := range s.order {
		if s.state[name] == api.TaskPending {
			s.state[name] = api.TaskSkipped
		}
	}
}

// sinks is the tasks nothing depends on: the run's results.
func (s *schedule) sinks() []string {
	needed := map[string]bool{}
	for _, name := range s.order {
		for _, dep := range s.tasks[name].Deps {
			needed[dep] = true
		}
	}
	var sinks []string
	for _, name := range s.order {
		if !needed[name] {
			sinks = append(sinks, name)
		}
	}
	return sinks
}

// view is the schedule as the "dag" event publishes it.
func (s *schedule) view(name string) dagView {
	v := dagView{Name: name, Tasks: make([]scheduledTask, len(s.order))}
	for i, n := range s.order {
		v.Tasks[i] = scheduledTask{Name: n, State: s.state[n], Device: s.tasks[n].Device}
	}
	return v
}

// dagView is a run's tasks in topological order, with their scheduling state.
type dagView struct {
	Name  string          `json:"name"`
	Tasks []scheduledTask `json:"tasks"`
}

type scheduledTask struct {
	Name   string        `json:"name"`
	State  api.TaskPhase `json:"state"`
	Device spec.Device   `json:"device"`
}
