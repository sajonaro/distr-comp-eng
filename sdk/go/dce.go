// Package dce is the DCE task contract for Go.
//
// A DCE task is any program that reads its inputs from the directories in $DCE_INPUTS, writes
// into $DCE_OUT and exits 0 (see internal/contract in the DCE repo). This package makes that short:
//
//	func main() {
//		dce.Run(func(ctx *dce.Ctx) error {
//			var portfolio Portfolio
//			if err := ctx.ReadJSON("portfolio", &portfolio); err != nil {   // <input>/portfolio.json
//				return err
//			}
//			shard, err := dce.ParamOr(ctx, "shard", 0)                    // fan-out sets shard, shards
//			...
//			return ctx.WriteArrow("years", record)                        // $DCE_OUT/years.arrow
//		})
//	}
//
// Data goes in Arrow IPC files (<key>.arrow), small results in JSON (<key>.json).
package dce

import (
	"bytes"
	"encoding/json"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

// The contract's environment variables. internal/contract defines them; sdk/contract.json is the
// test fixture that keeps this package in step.
const (
	EnvRunID   = "DCE_RUN_ID"
	EnvRunName = "DCE_RUN_NAME"
	EnvTask    = "DCE_TASK"
	EnvAttempt = "DCE_ATTEMPT"
	EnvDevice  = "DCE_DEVICE"
	EnvInputs  = "DCE_INPUTS"
	EnvParams  = "DCE_PARAMS"
	EnvOut     = "DCE_OUT"
)

// Input is one upstream task and the directory holding its outputs.
type Input struct {
	Name string
	Dir  string
}

// Ctx is one task attempt, as the contract describes it.
type Ctx struct {
	RunID   string
	RunName string // the DagRun's name; RunID is the short internal id
	Task    string
	Attempt int
	Device  string                     // "cpu" or "gpu"
	Params  map[string]json.RawMessage // the node's params; fan-out adds shard and shards
	Inputs  []Input                    // in dependency order
	Out     string                     // this attempt's output directory

	start time.Time
}

// FromEnv reads the contract from the process environment.
func FromEnv() (*Ctx, error) {
	env := map[string]string{}
	for _, kv := range os.Environ() {
		if k, v, ok := strings.Cut(kv, "="); ok {
			env[k] = v
		}
	}
	return FromMap(env)
}

// FromMap reads the contract from env; missing values get local-run defaults.
func FromMap(env map[string]string) (*Ctx, error) {
	get := func(k, fallback string) string {
		if v, ok := env[k]; ok {
			return v
		}
		return fallback
	}
	attempt, err := strconv.Atoi(get(EnvAttempt, "1"))
	if err != nil {
		return nil, fmt.Errorf("%s: %w", EnvAttempt, err)
	}
	c := &Ctx{RunID: get(EnvRunID, "local"), RunName: get(EnvRunName, "local"), Task: get(EnvTask, "local"),
		Attempt: attempt, Device: get(EnvDevice, "cpu"), Out: get(EnvOut, "out"), start: time.Now()}
	if err := json.Unmarshal([]byte(get(EnvParams, "{}")), &c.Params); err != nil {
		return nil, fmt.Errorf("%s: %w", EnvParams, err)
	}
	if c.Inputs, err = orderedInputs(get(EnvInputs, "{}")); err != nil {
		return nil, fmt.Errorf("%s: %w", EnvInputs, err)
	}
	return c, nil
}

// orderedInputs decodes a JSON object of strings, keeping its key order (a Go map would not).
func orderedInputs(s string) ([]Input, error) {
	dec := json.NewDecoder(bytes.NewReader([]byte(s)))
	if _, err := dec.Token(); err != nil { // {
		return nil, err
	}
	var inputs []Input
	for dec.More() {
		key, err := dec.Token()
		if err != nil {
			return nil, err
		}
		var dir string
		if err := dec.Decode(&dir); err != nil {
			return nil, err
		}
		inputs = append(inputs, Input{Name: key.(string), Dir: dir})
	}
	return inputs, nil
}

// Param decodes the node's param `name` into a T. ok is false if the node has no such param.
func Param[T any](c *Ctx, name string) (value T, ok bool, err error) {
	raw, ok := c.Params[name]
	if !ok {
		return value, false, nil
	}
	return value, true, json.Unmarshal(raw, &value)
}

// ParamOr is Param with a default for a missing param.
func ParamOr[T any](c *Ctx, name string, fallback T) (T, error) {
	v, ok, err := Param[T](c, name)
	if !ok {
		return fallback, err
	}
	return v, err
}

// ---------------------------------------------------------------------------------- inputs

// Input returns the directory of upstream task `dep`.
func (c *Ctx) Input(dep string) (string, error) {
	for _, in := range c.Inputs {
		if in.Name == dep {
			return in.Dir, nil
		}
	}
	return "", fmt.Errorf("no input %q; inputs: %v", dep, c.inputNames())
}

// Find returns the path of `filename` in the one input that has it.
func (c *Ctx) Find(filename string) (string, error) {
	hits := c.FindAll(filename)
	if len(hits) != 1 {
		return "", fmt.Errorf("%s: found in %d inputs, expected 1 (use Input(dep)); inputs: %v",
			filename, len(hits), c.inputNames())
	}
	return hits[0], nil
}

// FindAll returns `filename` from every input that has it (a fan-in), in dependency order.
func (c *Ctx) FindAll(filename string) []string {
	var hits []string
	for _, in := range c.Inputs {
		p := filepath.Join(in.Dir, filename)
		if _, err := os.Stat(p); err == nil {
			hits = append(hits, p)
		}
	}
	return hits
}

func (c *Ctx) inputNames() []string {
	names := make([]string, len(c.Inputs))
	for i, in := range c.Inputs {
		names[i] = in.Name
	}
	return names
}

// ReadJSON decodes <key>.json from the one input that has it.
func (c *Ctx) ReadJSON(key string, v any) error {
	p, err := c.Find(key + ".json")
	if err != nil {
		return err
	}
	b, err := os.ReadFile(p)
	if err != nil {
		return err
	}
	return json.Unmarshal(b, v)
}

// --------------------------------------------------------------------------------- outputs

// Path returns where output file `name` goes, creating the output directory on first use.
func (c *Ctx) Path(name string) (string, error) {
	if err := os.MkdirAll(c.Out, 0o755); err != nil {
		return "", err
	}
	return filepath.Join(c.Out, name), nil
}

// WriteJSON writes v to <key>.json.
func (c *Ctx) WriteJSON(key string, v any) error {
	b, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return err
	}
	return c.WriteFile(key+".json", b)
}

// WriteFile writes any output file.
func (c *Ctx) WriteFile(name string, data []byte) error {
	p, err := c.Path(name)
	if err != nil {
		return err
	}
	return os.WriteFile(p, data, 0o644)
}

// Log prints a line prefixed with the run, task, attempt and elapsed time.
func (c *Ctx) Log(format string, args ...any) {
	log.Printf("[%s/%s#%d %6.2fs] %s", c.RunID, c.Task, c.Attempt, time.Since(c.start).Seconds(),
		fmt.Sprintf(format, args...))
}

// --------------------------------------------------------------------------------- running

// Run runs one task under the contract and exits: 0 if fn returns nil, else 1 (a failed attempt,
// which DCE may retry). Use it as the whole of main.
func Run(fn func(*Ctx) error) {
	os.Exit(run(fn))
}

func run(fn func(*Ctx) error) int {
	log.SetFlags(0)
	c, err := FromEnv()
	if err != nil {
		log.Printf("dce: bad task environment: %v", err)
		return 1
	}
	c.Log("start on %s, inputs %v", c.Device, c.inputNames())
	if err := fn(c); err != nil {
		c.Log("FAILED: %v", err)
		return 1
	}
	c.Log("done")
	return 0
}
