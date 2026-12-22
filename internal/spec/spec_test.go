package spec

import (
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"sigs.k8s.io/yaml"
)

func decode(t *testing.T, raw string) Dag {
	t.Helper()
	d, err := Decode("x", []byte(raw))
	if err != nil {
		t.Fatal(err)
	}
	return d
}

func expand(t *testing.T, d Dag) []Task {
	t.Helper()
	tasks, err := Expand(d)
	if err != nil {
		t.Fatal(err)
	}
	return tasks
}

func names(tasks []Task) []string {
	n := make([]string, len(tasks))
	for i, t := range tasks {
		n[i] = t.Name
	}
	return n
}

// Every DagRun in apps/ must be a valid spec.
func TestExamplesAreValidDagRuns(t *testing.T) {
	paths, _ := filepath.Glob("../../apps/*/e2e/*.yaml")
	if len(paths) == 0 {
		t.Fatal("no example DagRuns found")
	}
	for _, path := range paths {
		t.Run(filepath.Base(path), func(t *testing.T) {
			b, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			var m struct {
				APIVersion string          `json:"apiVersion"`
				Kind       string          `json:"kind"`
				Spec       json.RawMessage `json:"spec"`
			}
			if err := yaml.Unmarshal(b, &m); err != nil {
				t.Fatal(err)
			}
			if m.APIVersion != "dce.dev/v1alpha1" || m.Kind != "DagRun" {
				t.Fatalf("%s %s is not a DagRun", m.APIVersion, m.Kind)
			}
			if _, err := Decode("example", m.Spec); err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestFanOutExpansionAndOrder(t *testing.T) {
	tasks := expand(t, decode(t, `{"nodes": [
		{"name": "agg", "command": "true", "deps": ["sim"]},
		{"name": "sim", "command": "true", "deps": ["load"], "fan_out": 3},
		{"name": "load", "command": "true"}]}`))
	order := names(tasks)
	if !(slices.Index(order, "load") < slices.Index(order, "sim-0") && slices.Index(order, "sim-2") < slices.Index(order, "agg")) {
		t.Errorf("not topological: %v", order)
	}
	agg := tasks[slices.Index(order, "agg")]
	if !slices.Equal(agg.Deps, []string{"sim-0", "sim-1", "sim-2"}) {
		t.Errorf("agg deps: %v", agg.Deps)
	}
	if p := tasks[slices.Index(order, "sim-2")].Params; p["shard"] != 2 || p["shards"] != 3 {
		t.Errorf("sim-2 params: %v", p)
	}
}

func TestDefaultsAndOverrides(t *testing.T) {
	tasks := expand(t, decode(t, `{
		"cluster": {"image": "img:1", "defaults": {"cpu": 1, "retries": 5}},
		"nodes": [{"name": "a", "command": "true"},
		          {"name": "b", "command": ["/b"], "retries": 0, "cpu": "2", "image": "go:1", "device": "gpu"}]}`))
	a, b := tasks[0], tasks[1]
	if a.CPU != "1" || a.Retries != 5 || a.Image != "img:1" || !slices.Equal(a.Command, []string{"sh", "-c", "true"}) {
		t.Errorf("a: %+v", a)
	}
	if b.CPU != "2" || b.Retries != 0 || b.Image != "go:1" || !slices.Equal(b.Command, []string{"/b"}) {
		t.Errorf("b: explicit values must win, even 0 retries: %+v", b)
	}
	if a.Device != CPU || b.Device != GPU || b.GPUs != 1 || a.TimeoutS != DefaultTimeoutS || a.BackoffS != DefaultBackoffS {
		t.Errorf("defaults: a %+v, b %+v", a, b)
	}
}

func TestInvalidSpecsAreRejectedWithWhere(t *testing.T) {
	for name, tc := range map[string]struct{ raw, want string }{
		"cycle": {`{"nodes": [{"name": "a", "command": "true", "deps": ["b"]},
		                      {"name": "b", "command": "true", "deps": ["a"]}]}`, "cycle: a -> b -> a"},
		"unknown dep":   {`{"nodes": [{"name": "a", "command": "true", "deps": ["z"]}]}`, `nodes[0].deps: "a" depends on unknown node "z"`},
		"bad name":      {`{"nodes": [{"name": "Bad_Name", "command": "true"}]}`, "nodes[0].name"},
		"duplicate":     {`{"nodes": [{"name": "a", "command": "x"}, {"name": "a", "command": "y"}]}`, "used twice"},
		"volume":        {`{"cluster": {"data": {}}, "nodes": [{"name": "a", "command": "true"}]}`, "cluster.data: a volume needs exactly one"},
		"device":        {`{"nodes": [{"name": "a", "command": "true", "device": "tpu"}]}`, "nodes[0].device"},
		"fan_out":       {`{"nodes": [{"name": "a", "command": "true", "fan_out": 1000}]}`, "nodes[0].fan_out"},
		"no command":    {`{"nodes": [{"name": "a"}]}`, "nodes[0].command: missing"},
		"unknown field": {`{"nodes": [{"name": "a", "command": "true", "fanout": 3}]}`, `unknown field "fanout"`},
		"no nodes":      {`{}`, "nodes: at least one node"},
		"retries":       {`{"nodes": [{"name": "a", "command": "true", "retries": -1}]}`, "nodes[0].retries: must be 0 or more"},
		"quantity":      {`{"nodes": [{"name": "a", "command": "true", "memory": "lots"}]}`, `nodes[0].memory: "lots" is not a quantity`},
		"backoff":       {`{"cluster": {"defaults": {"backoff_s": -1}}, "nodes": [{"name": "a", "command": "true"}]}`, "cluster.defaults.backoff_s"},
		"param names":   {`{"nodes": [{"name": "a", "command": "true", "params": {"a-b": 1, "a_b": 2}}]}`, "both DCE_PARAM_A_B"},
	} {
		t.Run(name, func(t *testing.T) {
			_, err := Decode("x", []byte(tc.raw))
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Errorf("error %v, want it to contain %q", err, tc.want)
			}
		})
	}
}

func TestEveryProblemIsReportedAtOnce(t *testing.T) {
	_, err := Decode("x", []byte(`{"nodes": [{"name": "A", "command": "true", "device": "tpu"}]}`))
	if err == nil || !strings.Contains(err.Error(), "name") || !strings.Contains(err.Error(), "device") {
		t.Errorf("want both problems, got %v", err)
	}
}

func TestCommandRoundTripsThroughJSON(t *testing.T) {
	for _, c := range []Command{{Shell: "echo hi"}, {Args: []string{"/run", "--fast"}}} {
		b, err := json.Marshal(c)
		if err != nil {
			t.Fatal(err)
		}
		var back Command
		if err := json.Unmarshal(b, &back); err != nil || !slices.Equal(back.Argv(), c.Argv()) {
			t.Errorf("%s came back as %+v (%v)", b, back, err)
		}
	}
}

func TestVolumesAreReadOnlyUnlessSaidOtherwise(t *testing.T) {
	d := decode(t, `{"cluster": {"mounts": {"in": {"claim": "a"}, "out": {"claim": "b", "read_only": false}}},
		"nodes": [{"name": "a", "command": "true"}]}`)
	if d.Cluster.Mounts["in"].Writable() || !d.Cluster.Mounts["out"].Writable() {
		t.Errorf("mounts: %+v", d.Cluster.Mounts)
	}
}
