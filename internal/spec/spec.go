// Package spec is the DAG model: the spec of a DagRun, and its expansion into the concrete
// tasks the engine runs.
//
//	cluster:
//	  image: my-team/models:1.4            # default image for every node
//	  max_parallel: 4                      # tasks of this run in flight at once
//	  defaults: {cpu: 500m, memory: 512Mi, retries: 2, timeout_s: 600}
//	  data: {host_path: /dce-data}         # where task outputs live (or {claim: my-rwx-pvc})
//	  mounts:                              # extra volumes at /dce/mnt/<name>, read-only
//	    share: {claim: windows-share}
//	nodes:
//	  - name: load
//	    image: busybox:1.36
//	    command: 'cp /dce/mnt/share/portfolio.json "$DCE_OUT/"'
//	  - name: sim
//	    command: [dce-task, models.sim:run]  # any image, any language
//	    deps: [load]
//	    fan_out: 8                           # -> sim-0 .. sim-7
//	    device: gpu                          # GPU node + GPU queue, env DCE_DEVICE=gpu
//
// A task is a container; its whole contract is files plus an exit code (package contract).
package spec

import (
	"bytes"
	"encoding/json"
	"fmt"
	"regexp"
)

// Device is where a task runs: on any node, or on a GPU node through the GPU queue.
type Device string

const (
	CPU Device = "cpu"
	GPU Device = "gpu"
)

// Defaults of a spec when it leaves a field out.
const (
	DefaultMaxParallel = 4
	DefaultRetries     = 2
	DefaultTimeoutS    = 600
	DefaultBackoffS    = 2.0
	MaxFanOut          = 256
)

var nameRE = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]{0,30}[a-z0-9])?$`)

// Volume is a node directory (host_path) or a PersistentVolumeClaim (claim).
type Volume struct {
	HostPath string `json:"host_path,omitempty"`
	Claim    string `json:"claim,omitempty"`
	// ReadOnly defaults to true. Ignored for the data volume: tasks always write their own
	// output directory, and only that.
	ReadOnly *bool `json:"read_only,omitempty"`
}

// Writable reports whether a mount of v may be written to.
func (v Volume) Writable() bool { return v.ReadOnly != nil && !*v.ReadOnly }

// Defaults apply to every node that leaves the field out.
type Defaults struct {
	CPU      Quantity `json:"cpu,omitempty"`
	Memory   Quantity `json:"memory,omitempty"`
	Retries  *int     `json:"retries,omitempty"`
	TimeoutS int      `json:"timeout_s,omitempty"`
	BackoffS *float64 `json:"backoff_s,omitempty"`
}

// Cluster is the run-wide part of a spec.
type Cluster struct {
	Image       string            `json:"image,omitempty"`
	MaxParallel int               `json:"max_parallel,omitempty"`
	Defaults    Defaults          `json:"defaults,omitzero"`
	Data        *Volume           `json:"data,omitempty"`
	Mounts      map[string]Volume `json:"mounts,omitempty"`
}

// Node is one step of the DAG; with fan_out it becomes several tasks.
type Node struct {
	Name     string         `json:"name"`
	Command  Command        `json:"command"`
	Image    string         `json:"image,omitempty"`
	Deps     []string       `json:"deps,omitempty"`
	Params   map[string]any `json:"params,omitempty"`
	FanOut   int            `json:"fan_out,omitempty"`
	Device   Device         `json:"device,omitempty"`
	GPUs     int            `json:"gpus,omitempty"`
	CPU      Quantity       `json:"cpu,omitempty"`
	Memory   Quantity       `json:"memory,omitempty"`
	Retries  *int           `json:"retries,omitempty"`
	TimeoutS int            `json:"timeout_s,omitempty"`
}

// Dag is a whole spec: what a DagRun asks for, named after it.
type Dag struct {
	Name    string  `json:"name"`
	Cluster Cluster `json:"cluster,omitzero"`
	Nodes   []Node  `json:"nodes"`
}

// Command is what a task runs: a list of arguments, or a string run through `sh -c`.
type Command struct {
	Args  []string
	Shell string
}

// Argv is the container command.
func (c Command) Argv() []string {
	if c.Shell != "" {
		return []string{"sh", "-c", c.Shell}
	}
	return c.Args
}

func (c Command) MarshalJSON() ([]byte, error) {
	if c.Shell != "" {
		return json.Marshal(c.Shell)
	}
	return json.Marshal(c.Args)
}

func (c *Command) UnmarshalJSON(b []byte) error {
	if bytes.HasPrefix(bytes.TrimSpace(b), []byte(`"`)) {
		return json.Unmarshal(b, &c.Shell)
	}
	if err := json.Unmarshal(b, &c.Args); err != nil {
		return fmt.Errorf("command: a string or a list of strings")
	}
	return nil
}

// Quantity is a Kubernetes resource quantity, written as a string ("500m", "1Gi") or a
// number (2).
type Quantity string

func (q *Quantity) UnmarshalJSON(b []byte) error {
	var n json.Number
	if err := json.Unmarshal(b, &n); err == nil {
		*q = Quantity(n)
		return nil
	}
	return json.Unmarshal(b, (*string)(q))
}

// Decode reads the spec of a DagRun (cluster, nodes, cancel) strictly: an unknown field is
// an error, not silently dropped. The DAG is named after the run.
func Decode(name string, raw []byte) (Dag, error) {
	var s struct {
		Cancel  bool    `json:"cancel"`
		Cluster Cluster `json:"cluster"`
		Nodes   []Node  `json:"nodes"`
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&s); err != nil {
		return Dag{}, err
	}
	d := Dag{Name: name, Cluster: s.Cluster, Nodes: s.Nodes}
	return d, d.Validate()
}

func (c Cluster) maxParallel() int {
	if c.MaxParallel == 0 {
		return DefaultMaxParallel
	}
	return c.MaxParallel
}
