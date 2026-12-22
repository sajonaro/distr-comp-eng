# End to end: an Excel model on DCE

You are a pricing or capital actuary. Your model lives in an Excel workbook, and its data in
CSV exports from the policy and claims systems. You want the one-year loss distribution, the
99.5% SCR and an exceedance curve, from 400,000 simulated years, without running them on your
laptop. This is the whole round trip.

![how to use](how-to-use.svg)

## 1. Your inputs: a folder on the Windows share

```
\\share\scr-2026q4\
    model.xlsx              the model: settings and one row of assumptions per line of business
    data\policies.csv       current portfolio: policy_id, line, sum_insured, annual_premium
    data\exposure.csv       policy counts by past year: year, line, policies
    data\claims.csv         claims history: claim_id, accident_year, line, amount
```

[`inputs/`](inputs) has a ready-made example. `make_inputs.py` generates it from known "true"
parameters, so you can see the calibration recover them.

`model.xlsx` has three sheets:

- **Settings:** currency, target year, claims inflation, number of simulated years, random seed,
  and the common shock that correlates the lines.
- **Lines:** per line of business, frequency, severity mean and CV (leave a cell **blank to fit it
  from the data**, fill it in to override the fit), the share of the common shock, and per-risk
  excess-of-loss reinsurance (`xl_limit` xs `xl_retention`).
- **Read me:** what each field means. Yellow cells are the ones you edit.

On the kind cluster the share is a Samba server, and its files are in `.data/smb-share/`:

```bash
make smb            # once: the SMB CSI driver and the share
make e2e-upload     # copy inputs/ to the share as folder scr-2026q4 (make e2e does this too)
```

## 2. Run it

One command submits the run, follows it, and downloads the results:

```
$ dce run apps/actuarial/e2e/dagrun.yaml                  # make e2e = upload inputs + this
submitted scr-2026q4-fe60: 10 tasks
[    2s] Running   0/10 done   running: prepare
[   14s] Running   1/10 done   running: simulate-0 simulate-1 simulate-2 simulate-3 simulate-4 simulate-5 +2
[   44s] Running   8/10 done   running: simulate-7
[   48s] Running   9/10 done   running: report
[   60s] Succeeded 10/10 done

scr-2026q4-fe60: 400,000 simulated years, EUR m
                             gross   net of XL
VaR 99.5%                    25.58       22.54
SCR (VaR 99.5% - mean)       10.80        8.06
...
results: results/scr-2026q4-fe60/results.xlsx, results/scr-2026q4-fe60/summary.txt, ...
```

If a step fails for good, `dce run` exits 1 and shows which step, why, and its last log lines.
The run is a Kubernetes object, so this works too:

```bash
kubectl -n dce create -f apps/actuarial/e2e/dagrun.yaml
kubectl -n dce get dagruns -w
kubectl -n dce describe dagrun <name>     # its history: Started, Cancelled, Succeeded...
```

[`dagrun.yaml`](dagrun.yaml) is the pipeline: three steps, each a container.

| step | reads | writes | why it is a step of its own |
|---|---|---|---|
| `prepare` | the share folder | `calibration.json`, `portfolio.json` | runs once; the fitted parameters can be checked |
| `simulate` × 8 | `portfolio.json` | `years.arrow`: one row per simulated year | the years are independent, so 8 pods share them |
| `report` | every `years.arrow`, `calibration.json` | `results.xlsx`, `summary.txt` (also copied to the share) | it needs every shard |

The code behind them is plain Python in [`actuarial/`](../actuarial): `inputs` (the workbook and
CSVs), `calibration`, `montecarlo`, `results` (the workbook you get back), and `tasks`, which only
connects those to DCE's files.

### The same run with the simulation in Go

```bash
make e2e-go      # or: dce run apps/actuarial/e2e/dagrun-go.yaml
```

[`dagrun-go.yaml`](dagrun-go.yaml) differs in two lines: the `simulate` node runs the image
`dce-actuarial-go:dev` with command `/simulate`, a Go binary built from
[`simulate-go/`](../simulate-go/main.go). It reads the same `portfolio.json` and writes the same
`years.arrow` through the Go SDK ([sdk/go](../../../sdk/go/dce.go)), so `prepare` and `report` don't change. Go draws its own
random numbers, so its results match the Python run within Monte Carlo error, not to the cent:

| | Python | Go |
|---|---|---|
| gross SCR | 10.80 | 10.73 |
| net SCR | 8.06 | 8.03 |
| run time (kind, laptop) | 60 s | 55 s |

## 3. Your results, next to your inputs

```
\\share\scr-2026q4\results\scr-2026q4-h7jz6\results.xlsx
\\share\scr-2026q4\results\scr-2026q4-h7jz6\summary.txt
```

`results.xlsx` has four sheets:

- **Summary:** mean, standard deviation, VaR at 90 / 99 / 99.5 / 99.9%, TVaR 99.5% and SCR,
  gross and net of reinsurance, plus the diversification and reinsurance benefits.
- **EP curve:** the 1-in-10 to 1-in-1000-year losses, with a chart.
- **By line:** standalone 99.5% VaR per line.
- **Calibration:** per line, the fitted value next to the value used, and which ones you overrode.

```
scr-2026q4-h7jz6: 400,000 simulated years, EUR m
                             gross   net of XL
mean                         14.78       14.47
VaR 99.5%                    25.58       22.54
SCR (VaR 99.5% - mean)       10.80        8.06
diversification benefit 23.7%, reinsurance cuts SCR by 25.4%
```

`dce run` also downloaded them to `./results/<run>/`; for an older run, `dce get <run>`.

## 4. Change an assumption, run again

Lower the property retention from 1,000,000 to 500,000 in `model.xlsx` on the share (in kind:
`.data/smb-share/scr-2026q4/model.xlsx`), then `dce run apps/actuarial/e2e/dagrun.yaml` again. Not
`make e2e`: it re-uploads the original inputs. Same seed and same data, so the gross results
are identical and only the reinsurance effect moves:

| | first run | retention 500k |
|---|---|---|
| gross SCR | 10.80 | 10.80 |
| net SCR | 8.06 | 7.92 |
| SCR reduction from reinsurance | 25.4% | 26.6% |

Both runs' results stay on the share side by side.

## Limits of the example

- The workbook holds **inputs, not formulas that DCE evaluates**: DCE reads the values Excel saved.
  Anything computed in the workbook must have been recalculated and saved in Excel.
- Calibration is deliberately simple: Poisson frequency from claims per policy-year, lognormal
  severity by moments of inflation-trended claims. No IBNR, large-loss split or credibility.
- VaR is reported at fixed levels (90 / 99 / 99.5 / 99.9%).
