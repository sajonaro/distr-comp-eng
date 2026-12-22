// Package contract is the task contract: everything a task container can rely on, and
// nothing more. A task is any image plus a command. DCE starts it with:
//
//	DCE_IN_<DEP>     read-only directory holding the outputs of upstream task <dep>
//	DCE_INPUTS       all of them as JSON {dep: dir}, in dependency order
//	DCE_OUT          writable, empty directory for this attempt's outputs
//	DCE_PARAMS       the node's params as JSON; also one DCE_PARAM_<KEY> per key
//	DCE_DEVICE       "cpu" or "gpu"
//	DCE_RUN_ID, DCE_RUN_NAME, DCE_TASK, DCE_ATTEMPT, DCE_DATA
//	/dce/mnt/<name>  each volume of cluster.mounts
//
// and treats exit code 0 as success: the attempt's DCE_OUT is then committed and handed to
// downstream tasks. Any other exit is a failed attempt; its directory is never read.
//
// The executor builds pods from this package and the SDKs (sdk/) read the same names; the
// fixture sdk/contract.json, written by this package's tests, keeps them in step.
package contract

import (
	"encoding/json"
	"fmt"
	"maps"
	"regexp"
	"slices"
	"strconv"
	"strings"
)

// Paths inside a task container.
const (
	DataDir   = "/dce/data" // the data volume, read-only: inputs live under it
	OutDir    = "/dce/out"  // this attempt's output directory, writable
	MountsDir = "/dce/mnt"  // extra volumes, /dce/mnt/<name>
)

// Environment variables of a task container.
const (
	RunID       = "DCE_RUN_ID"
	RunName     = "DCE_RUN_NAME"
	TaskName    = "DCE_TASK"
	Attempt     = "DCE_ATTEMPT"
	Device      = "DCE_DEVICE"
	Inputs      = "DCE_INPUTS"
	Params      = "DCE_PARAMS"
	Out         = "DCE_OUT"
	Data        = "DCE_DATA"
	InputPrefix = "DCE_IN_"
	ParamPrefix = "DCE_PARAM_"
)

// Input is one upstream task and its committed output directory, relative to the data volume.
type Input struct {
	Task string `json:"task"`
	Dir  string `json:"dir"`
}

// Call is everything that varies between task attempts.
type Call struct {
	RunID, RunName, Task string
	Attempt              int
	Device               string
	Params               map[string]any
	Inputs               []Input
}

// Var is one environment variable.
type Var struct{ Name, Value string }

// AttemptDir is one attempt's output directory, relative to the data volume. It is fresh per
// attempt, so a failed attempt's half-written files are never seen by anyone.
func AttemptDir(runID, task string, attempt int) string {
	return fmt.Sprintf("%s/%s/attempt-%d", runID, task, attempt)
}

var nonAlnum = regexp.MustCompile(`[^A-Za-z0-9]`)

// EnvKey turns a task or param name into an environment variable suffix: sim-0 -> SIM_0.
func EnvKey(name string) string { return strings.ToUpper(nonAlnum.ReplaceAllString(name, "_")) }

// Env is the contract as environment variables, in a stable order: the fixed ones, then
// one per input in dependency order, then one per param by name.
func Env(c Call) ([]Var, error) {
	params, err := json.Marshal(c.Params)
	if err != nil {
		return nil, fmt.Errorf("params: %w", err)
	}
	if c.Params == nil {
		params = []byte("{}")
	}
	env := []Var{
		{RunID, c.RunID}, {RunName, c.RunName}, {TaskName, c.Task},
		{Attempt, strconv.Itoa(c.Attempt)}, {Device, c.Device},
		{Out, OutDir}, {Data, DataDir},
		{Inputs, inputsJSON(c.Inputs)}, {Params, string(params)},
	}
	for _, in := range c.Inputs {
		env = append(env, Var{InputPrefix + EnvKey(in.Task), DataDir + "/" + in.Dir})
	}
	for _, k := range slices.Sorted(maps.Keys(c.Params)) {
		v, err := paramValue(c.Params[k])
		if err != nil {
			return nil, fmt.Errorf("param %s: %w", k, err)
		}
		env = append(env, Var{ParamPrefix + EnvKey(k), v})
	}
	return env, nil
}

// inputsJSON is {dep: path} with the keys in dependency order, which a Go map would lose.
func inputsJSON(inputs []Input) string {
	var b strings.Builder
	b.WriteByte('{')
	for i, in := range inputs {
		if i > 0 {
			b.WriteString(", ")
		}
		k, _ := json.Marshal(in.Task)
		v, _ := json.Marshal(DataDir + "/" + in.Dir)
		fmt.Fprintf(&b, "%s: %s", k, v)
	}
	b.WriteByte('}')
	return b.String()
}

// paramValue is a string param as it is, anything else as JSON.
func paramValue(v any) (string, error) {
	if s, ok := v.(string); ok {
		return s, nil
	}
	b, err := json.Marshal(v)
	return string(b), err
}
