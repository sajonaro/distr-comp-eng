package contract

import (
	"bytes"
	"encoding/json"
	"flag"
	"os"
	"testing"
)

var update = flag.Bool("update", false, "rewrite sdk/contract.json")

const fixturePath = "../../sdk/contract.json"

// The attempt sdk/contract.json describes. Inputs are deliberately not in alphabetical order:
// SDKs must keep the dependency order.
var call = Call{
	RunID: "r1a2b3c", RunName: "scr-2026q4-ab12", Task: "report", Attempt: 2, Device: "gpu",
	Params: map[string]any{"shard": 3, "shards": 8, "mode": "fast", "levels": []float64{0.99, 0.995}},
	Inputs: []Input{
		{Task: "simulate-0", Dir: "r1a2b3c/simulate-0/attempt-1"},
		{Task: "prepare", Dir: "r1a2b3c/prepare/attempt-2"},
	},
}

func TestEnv(t *testing.T) {
	env := envMap(t, call)
	want := map[string]string{
		"DCE_OUT":           "/dce/out",
		"DCE_ATTEMPT":       "2",
		"DCE_IN_SIMULATE_0": "/dce/data/r1a2b3c/simulate-0/attempt-1",
		"DCE_PARAM_SHARD":   "3",
		"DCE_PARAM_MODE":    "fast",
		"DCE_PARAM_LEVELS":  "[0.99,0.995]",
		"DCE_INPUTS": `{"simulate-0": "/dce/data/r1a2b3c/simulate-0/attempt-1", ` +
			`"prepare": "/dce/data/r1a2b3c/prepare/attempt-2"}`,
	}
	for k, v := range want {
		if env[k] != v {
			t.Errorf("%s = %q, want %q", k, env[k], v)
		}
	}
}

func TestEnvWithoutParamsOrInputs(t *testing.T) {
	env := envMap(t, Call{RunID: "r1", Task: "a", Attempt: 1, Device: "cpu"})
	if env[Params] != "{}" || env[Inputs] != "{}" {
		t.Errorf("params %q, inputs %q: want {} for both", env[Params], env[Inputs])
	}
}

func TestAttemptDirAndEnvKey(t *testing.T) {
	if got := AttemptDir("r1", "sim-0", 3); got != "r1/sim-0/attempt-3" {
		t.Errorf("AttemptDir = %q", got)
	}
	if got := EnvKey("sim-0.x"); got != "SIM_0_X" {
		t.Errorf("EnvKey = %q", got)
	}
}

// TestFixture keeps sdk/contract.json, which every SDK's tests read, equal to Env.
// After changing the contract: go test ./internal/contract -update
func TestFixture(t *testing.T) {
	got := fixture(t)
	if *update {
		if err := os.WriteFile(fixturePath, got, 0o644); err != nil {
			t.Fatal(err)
		}
		return
	}
	want, err := os.ReadFile(fixturePath)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, want) {
		t.Fatal("sdk/contract.json is stale: go test ./internal/contract -update")
	}
}

func fixture(t *testing.T) []byte {
	inputs := make([][2]string, len(call.Inputs))
	for i, in := range call.Inputs {
		inputs[i] = [2]string{in.Task, DataDir + "/" + in.Dir}
	}
	f := map[string]any{
		"env": envMap(t, call),
		"expect": map[string]any{
			"run_id": call.RunID, "run_name": call.RunName, "task": call.Task,
			"attempt": call.Attempt, "device": call.Device, "params": call.Params,
			"inputs": inputs, "out": OutDir,
		},
	}
	b, err := json.MarshalIndent(f, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	return append(b, '\n')
}

func envMap(t *testing.T, c Call) map[string]string {
	t.Helper()
	vars, err := Env(c)
	if err != nil {
		t.Fatal(err)
	}
	m := make(map[string]string, len(vars))
	for _, v := range vars {
		m[v.Name] = v.Value
	}
	return m
}
