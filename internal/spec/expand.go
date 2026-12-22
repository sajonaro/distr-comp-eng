package spec

import (
	"cmp"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"

	"k8s.io/apimachinery/pkg/api/resource"

	"github.com/sajonaro/distr-comp-eng/internal/contract"
)

// Task is a concrete unit after fan-out expansion: one Kubernetes Job per attempt.
type Task struct {
	Name     string            `json:"name"`
	Image    string            `json:"image,omitempty"`
	Command  []string          `json:"command"`
	Deps     []string          `json:"deps,omitempty"`
	Params   map[string]any    `json:"params,omitempty"`
	Device   Device            `json:"device"`
	GPUs     int               `json:"gpus"`
	CPU      string            `json:"cpu,omitempty"`
	Memory   string            `json:"memory,omitempty"`
	Retries  int               `json:"retries"`
	TimeoutS int               `json:"timeout_s"`
	BackoffS float64           `json:"backoff_s"`
	Data     *Volume           `json:"data,omitempty"`
	Mounts   map[string]Volume `json:"mounts,omitempty"`

	// Set by the scheduler when the task becomes ready: the committed output directory of
	// each upstream task, in dependency order, and the name of the run (the DagRun).
	Inputs []contract.Input `json:"inputs,omitempty"`
	Run    string           `json:"run,omitempty"`
}

// MaxParallel is how many tasks of the run may be in flight at once.
func (d Dag) MaxParallel() int { return d.Cluster.maxParallel() }

// Validate reports every problem of the spec at once, each prefixed with where it is.
func (d Dag) Validate() error {
	var p problems
	d.Cluster.validate(&p)
	if len(d.Nodes) == 0 {
		p.add("nodes", "at least one node")
	}
	seen := map[string]bool{}
	for i, n := range d.Nodes {
		at := fmt.Sprintf("nodes[%d]", i)
		n.validate(at, &p)
		if seen[n.Name] {
			p.add(at+".name", "%q is used twice", n.Name)
		}
		seen[n.Name] = true
	}
	for i, n := range d.Nodes {
		for _, dep := range n.Deps {
			if !seen[dep] {
				p.add(fmt.Sprintf("nodes[%d].deps", i), "%q depends on unknown node %q", n.Name, dep)
			}
		}
	}
	if len(p) == 0 {
		if _, err := Expand(d); err != nil {
			p = append(p, err)
		}
	}
	return errors.Join(p...)
}

// problems collects what is wrong with a spec.
type problems []error

func (p *problems) add(path, format string, args ...any) {
	*p = append(*p, fmt.Errorf("%s: %s", path, fmt.Sprintf(format, args...)))
}

func (c Cluster) validate(p *problems) {
	if c.MaxParallel < 0 {
		p.add("cluster.max_parallel", "must be at least 1")
	}
	if c.Data != nil {
		c.Data.validate("cluster.data", p)
	}
	for _, name := range slices.Sorted(maps.Keys(c.Mounts)) {
		if !nameRE.MatchString(name) {
			p.add("cluster.mounts", "%q must be lowercase letters, digits and dashes", name)
		}
		c.Mounts[name].validate("cluster.mounts."+name, p)
	}
	def := c.Defaults
	validateLimits("cluster.defaults", def.CPU, def.Memory, def.Retries, def.TimeoutS, p)
	if def.BackoffS != nil && *def.BackoffS < 0 {
		p.add("cluster.defaults.backoff_s", "must be 0 or more")
	}
}

func (n Node) validate(at string, p *problems) {
	if !nameRE.MatchString(n.Name) {
		p.add(at+".name", "%q must be lowercase letters, digits and dashes, at most 32", n.Name)
	}
	if len(n.Command.Argv()) == 0 {
		p.add(at+".command", "missing")
	}
	if n.FanOut < 0 || n.FanOut > MaxFanOut {
		p.add(at+".fan_out", "must be between 1 and %d", MaxFanOut)
	}
	if n.Device != "" && n.Device != CPU && n.Device != GPU {
		p.add(at+".device", "%q is not cpu or gpu", n.Device)
	}
	if n.GPUs < 0 {
		p.add(at+".gpus", "must be at least 1")
	}
	validateLimits(at, n.CPU, n.Memory, n.Retries, n.TimeoutS, p)
	envNames := map[string]string{}
	for _, k := range slices.Sorted(maps.Keys(n.Params)) {
		if other, ok := envNames[contract.EnvKey(k)]; ok {
			p.add(at+".params", "%q and %q are both %s%s", other, k, contract.ParamPrefix, contract.EnvKey(k))
		}
		envNames[contract.EnvKey(k)] = k
	}
}

func validateLimits(at string, cpu, memory Quantity, retries *int, timeoutS int, p *problems) {
	for _, f := range []struct {
		name string
		q    Quantity
	}{{"cpu", cpu}, {"memory", memory}} {
		if _, err := resource.ParseQuantity(string(f.q)); f.q != "" && err != nil {
			p.add(at+"."+f.name, "%q is not a quantity like 500m or 2Gi", f.q)
		}
	}
	if retries != nil && *retries < 0 {
		p.add(at+".retries", "must be 0 or more")
	}
	if timeoutS < 0 {
		p.add(at+".timeout_s", "must be at least 1")
	}
}

func (v Volume) validate(at string, p *problems) {
	if (v.HostPath == "") == (v.Claim == "") {
		p.add(at, "a volume needs exactly one of host_path or claim")
	}
}

// Expand turns fan-outs into tasks and returns them in a topological order.
func Expand(d Dag) ([]Task, error) {
	shards := map[string][]string{}
	for _, n := range d.Nodes {
		shards[n.Name] = n.shardNames()
	}
	tasks := map[string]Task{}
	var names []string
	for _, n := range d.Nodes {
		var deps []string
		for _, dep := range n.Deps {
			deps = append(deps, shards[dep]...)
		}
		for i, name := range shards[n.Name] {
			tasks[name] = n.task(name, i, deps, d.Cluster)
			names = append(names, name)
		}
	}
	return toposort(names, tasks)
}

func (n Node) shardNames() []string {
	if n.FanOut == 0 {
		return []string{n.Name}
	}
	names := make([]string, n.FanOut)
	for i := range names {
		names[i] = fmt.Sprintf("%s-%d", n.Name, i)
	}
	return names
}

// task is shard i of the node, with the cluster's image and defaults filled in.
func (n Node) task(name string, shard int, deps []string, c Cluster) Task {
	params := make(map[string]any, len(n.Params)+2)
	for k, v := range n.Params {
		params[k] = v
	}
	if n.FanOut > 0 {
		params["shard"], params["shards"] = shard, n.FanOut
	}
	def := c.Defaults
	return Task{
		Name:     name,
		Image:    cmp.Or(n.Image, c.Image),
		Command:  n.Command.Argv(),
		Deps:     deps,
		Params:   params,
		Device:   cmp.Or(n.Device, CPU),
		GPUs:     max(n.GPUs, 1),
		CPU:      string(cmp.Or(n.CPU, def.CPU)),
		Memory:   string(cmp.Or(n.Memory, def.Memory)),
		Retries:  *cmp.Or(n.Retries, def.Retries, new(DefaultRetries)),
		TimeoutS: cmp.Or(n.TimeoutS, def.TimeoutS, DefaultTimeoutS),
		BackoffS: *cmp.Or(def.BackoffS, new(DefaultBackoffS)),
		Data:     c.Data,
		Mounts:   c.Mounts,
	}
}

func toposort(names []string, tasks map[string]Task) ([]Task, error) {
	const visiting, done = 1, 2
	state := map[string]int{}
	order := make([]Task, 0, len(names))
	var visit func(name string, path []string) error
	visit = func(name string, path []string) error {
		switch state[name] {
		case done:
			return nil
		case visiting:
			return fmt.Errorf("cycle: %s", strings.Join(append(path, name), " -> "))
		}
		state[name] = visiting
		for _, dep := range tasks[name].Deps {
			if err := visit(dep, append(slices.Clip(path), name)); err != nil {
				return err
			}
		}
		state[name] = done
		order = append(order, tasks[name])
		return nil
	}
	for _, name := range names {
		if err := visit(name, nil); err != nil {
			return nil, err
		}
	}
	return order, nil
}
