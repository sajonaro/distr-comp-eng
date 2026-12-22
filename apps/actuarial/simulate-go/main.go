// simulate: the Monte Carlo shard of the Excel model, in Go. A drop-in for the Python task
// actuarial.tasks:simulate: same input (portfolio.json), same output (years.arrow, one row per
// simulated year: gross, net, then one gross column per line of business).
//
// The Go SDK (sdk/go) handles the task contract: params, finding portfolio.json among the
// inputs, writing into $DCE_OUT, and the exit code. Each shard seeds its generator with
// (seed, shard), so a retried shard reproduces itself.
package main

import (
	"math"
	"math/rand/v2"

	"github.com/apache/arrow-go/v18/arrow"
	"github.com/apache/arrow-go/v18/arrow/array"
	"github.com/apache/arrow-go/v18/arrow/memory"
	dce "github.com/sajonaro/distr-comp-eng/sdk/go"
	"gonum.org/v1/gonum/stat/distuv"
)

// Line is one line of business, as written by actuarial.calibration.portfolio.
type Line struct {
	Name        string  `json:"name"`
	Freq        float64 `json:"freq"`
	SevMean     float64 `json:"sev_mean"`
	SevCV       float64 `json:"sev_cv"`
	Shock       float64 `json:"shock"`
	XLRetention float64 `json:"xl_retention"`
	XLLimit     float64 `json:"xl_limit"`
}

type Portfolio struct {
	SimulatedYears int     `json:"simulated_years"`
	Seed           uint64  `json:"seed"`
	ShockVar       float64 `json:"common_shock_var"`
	Lines          []Line  `json:"lines"`
}

// Years holds the simulated years of one shard, column by column.
type Years struct {
	Gross, Net []float64
	ByLine     [][]float32
}

// lognormal converts a mean and a coefficient of variation to LogNormal parameters.
func lognormal(mean, cv float64, src rand.Source) distuv.LogNormal {
	s2 := math.Log1p(cv * cv)
	return distuv.LogNormal{Mu: math.Log(mean) - s2/2, Sigma: math.Sqrt(s2), Src: src}
}

// simulate draws n years. The common shock Z ~ Gamma(mean 1, var v) scales every line's
// claim frequency in the same year.
func simulate(p Portfolio, n int, src rand.Source) Years {
	y := Years{Gross: make([]float64, n), Net: make([]float64, n), ByLine: make([][]float32, len(p.Lines))}
	shock := distuv.Gamma{Alpha: 1 / p.ShockVar, Beta: 1 / p.ShockVar, Src: src}
	sev := make([]distuv.LogNormal, len(p.Lines))
	for j, ln := range p.Lines {
		sev[j] = lognormal(ln.SevMean, ln.SevCV, src)
		y.ByLine[j] = make([]float32, n)
	}
	for i := range n {
		z := 1.0
		if p.ShockVar > 0 {
			z = shock.Rand()
		}
		for j, ln := range p.Lines {
			count := distuv.Poisson{Lambda: ln.Freq * (1 - ln.Shock + ln.Shock*z), Src: src}.Rand()
			var gross, recovery float64
			for range int(count) {
				x := sev[j].Rand()
				gross += x
				recovery += math.Min(math.Max(x-ln.XLRetention, 0), ln.XLLimit)
			}
			y.Gross[i] += gross
			y.Net[i] += gross - recovery
			y.ByLine[j][i] = float32(gross)
		}
	}
	return y
}

// record turns the shard into an Arrow record batch, the format the Python report reads.
func record(lines []Line, y Years) arrow.RecordBatch {
	fields := []arrow.Field{{Name: "gross", Type: arrow.PrimitiveTypes.Float64},
		{Name: "net", Type: arrow.PrimitiveTypes.Float64}}
	for _, ln := range lines {
		fields = append(fields, arrow.Field{Name: ln.Name, Type: arrow.PrimitiveTypes.Float32})
	}
	b := array.NewRecordBuilder(memory.NewGoAllocator(), arrow.NewSchema(fields, nil))
	defer b.Release()
	b.Field(0).(*array.Float64Builder).AppendValues(y.Gross, nil)
	b.Field(1).(*array.Float64Builder).AppendValues(y.Net, nil)
	for j := range lines {
		b.Field(2+j).(*array.Float32Builder).AppendValues(y.ByLine[j], nil)
	}
	return b.NewRecordBatch()
}

func simulateShard(ctx *dce.Ctx) error {
	var p Portfolio
	if err := ctx.ReadJSON("portfolio", &p); err != nil {
		return err
	}
	shard, err := dce.ParamOr(ctx, "shard", 0)
	if err != nil {
		return err
	}
	shards, err := dce.ParamOr(ctx, "shards", 1)
	if err != nil {
		return err
	}
	n := (p.SimulatedYears + shards - 1) / shards // ceil, as in Python
	y := simulate(p, n, rand.NewPCG(p.Seed, uint64(shard)))
	rec := record(p.Lines, y)
	defer rec.Release()
	if err := ctx.WriteArrow("years", rec); err != nil {
		return err
	}
	ctx.Log("shard %d/%d: %d years, mean gross %.0f", shard, shards, n, mean(y.Gross))
	return nil
}

func mean(x []float64) float64 {
	s := 0.0
	for _, v := range x {
		s += v
	}
	return s / float64(len(x))
}

func main() {
	dce.Run(simulateShard) // exit 0 on success, 1 on error: a failed attempt DCE may retry
}
