package dce

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/apache/arrow-go/v18/arrow"
	"github.com/apache/arrow-go/v18/arrow/array"
	"github.com/apache/arrow-go/v18/arrow/memory"
)

// The environment the driver sets, written by the driver's tests (internal/contract).
type fixture struct {
	Env    map[string]string `json:"env"`
	Expect struct {
		RunID   string         `json:"run_id"`
		RunName string         `json:"run_name"`
		Task    string         `json:"task"`
		Attempt int            `json:"attempt"`
		Device  string         `json:"device"`
		Params  map[string]any `json:"params"`
		Inputs  [][2]string    `json:"inputs"`
		Out     string         `json:"out"`
	} `json:"expect"`
}

func load(t *testing.T) fixture {
	b, err := os.ReadFile("../contract.json")
	if err != nil {
		t.Fatal(err)
	}
	var f fixture
	if err := json.Unmarshal(b, &f); err != nil {
		t.Fatal(err)
	}
	return f
}

func TestReadsTheContractTheDriverSets(t *testing.T) {
	f := load(t)
	c, err := FromMap(f.Env)
	if err != nil {
		t.Fatal(err)
	}
	e := f.Expect
	if c.RunID != e.RunID || c.RunName != e.RunName || c.Task != e.Task || c.Attempt != e.Attempt ||
		c.Device != e.Device || c.Out != e.Out {
		t.Fatalf("got %+v, want %+v", c, e)
	}
	if len(c.Inputs) != len(e.Inputs) {
		t.Fatalf("inputs: got %v, want %v", c.Inputs, e.Inputs)
	}
	for i, in := range e.Inputs { // dependency order, not alphabetical
		if c.Inputs[i] != (Input{Name: in[0], Dir: in[1]}) {
			t.Fatalf("input %d: got %v, want %v", i, c.Inputs[i], in)
		}
	}
	if shard, _ := ParamOr(c, "shard", -1); shard != 3 {
		t.Fatalf("shard: %d", shard)
	}
	if levels, ok, err := Param[[]float64](c, "levels"); !ok || err != nil || levels[1] != 0.995 {
		t.Fatalf("levels: %v %v %v", levels, ok, err)
	}
	if missing, _ := ParamOr(c, "nope", "default"); missing != "default" {
		t.Fatal("missing param must use the default")
	}
}


func TestArrowAndJSONRoundTripBetweenTasks(t *testing.T) {
	root := t.TempDir()
	up := &Ctx{Out: filepath.Join(root, "up")}
	b := array.NewFloat64Builder(memory.NewGoAllocator())
	b.AppendValues([]float64{1, 2, 3}, nil)
	col := b.NewArray()
	schema := arrow.NewSchema([]arrow.Field{{Name: "x", Type: arrow.PrimitiveTypes.Float64}}, nil)
	rec := array.NewRecordBatch(schema, []arrow.Array{col}, 3)
	if err := up.WriteArrow("years", rec); err != nil {
		t.Fatal(err)
	}
	if err := up.WriteJSON("portfolio", map[string]int{"seed": 7}); err != nil {
		t.Fatal(err)
	}
	if err := up.WriteArrow("empty"); err == nil {
		t.Fatal("writing no batches must fail")
	}

	down := &Ctx{Inputs: []Input{{"up", up.Out}}}
	got, err := down.ReadArrow("years")
	if err != nil || len(got) != 1 || got[0].NumRows() != 3 {
		t.Fatalf("read back: %v %v", got, err)
	}
	if v := got[0].Column(0).(*array.Float64).Value(2); v != 3 {
		t.Fatalf("value: %v", v)
	}
	var pf struct{ Seed int }
	if err := down.ReadJSON("portfolio", &pf); err != nil || pf.Seed != 7 {
		t.Fatalf("json: %v %v", pf, err)
	}
}

func TestFindRefusesAmbiguityAndFanInKeepsOrder(t *testing.T) {
	root := t.TempDir()
	var inputs []Input
	for _, name := range []string{"b", "a"} {
		c := &Ctx{Out: filepath.Join(root, name)}
		if err := c.WriteJSON("x", name); err != nil {
			t.Fatal(err)
		}
		inputs = append(inputs, Input{name, c.Out})
	}
	c := &Ctx{Inputs: inputs}
	if _, err := c.Find("x.json"); err == nil {
		t.Fatal("two inputs have x.json: Find must refuse")
	}
	if all := c.FindAll("x.json"); filepath.Base(filepath.Dir(all[0])) != "b" {
		t.Fatalf("fan-in order: %v", all)
	}
	if dir, err := c.Input("a"); err != nil || filepath.Base(dir) != "a" {
		t.Fatalf("input a: %v %v", dir, err)
	}
}

func TestRunTurnsErrorsIntoExitCodes(t *testing.T) {
	t.Setenv(EnvOut, t.TempDir())
	if code := run(func(*Ctx) error { return nil }); code != 0 {
		t.Fatalf("success: exit %d", code)
	}
	if code := run(func(*Ctx) error { return errors.New("boom") }); code != 1 {
		t.Fatalf("failure: exit %d", code)
	}
	t.Setenv(EnvParams, "{not json")
	if code := run(func(*Ctx) error { return nil }); code != 1 {
		t.Fatalf("bad environment: exit %d", code)
	}
}
