"""The three DCE tasks of the Excel model. Each is `dce-task actuarial.tasks:<name>`.

    prepare      model.xlsx + data/*.csv  ->  calibration.json, portfolio.json
    simulate     portfolio.json           ->  years.arrow        (fan-out: one shard each)
    report       every years.arrow        ->  results.xlsx, summary.txt, risk.json
                 + calibration.json            (and a copy on the share, if publish_to is set)

The model itself lives in inputs, calibration, montecarlo and results; this module only
connects it to DCE's files. simulate has a Go twin (apps/actuarial/simulate-go) that reads
and writes the same files, so either can run the shards.
"""

from __future__ import annotations

import datetime as dt
import shutil
from pathlib import Path

import numpy as np
import pyarrow as pa

from actuarial import calibration, inputs, montecarlo, results
from dce_sdk import Ctx

PUBLISHED = ("results.xlsx", "summary.txt")


def prepare(ctx: Ctx) -> None:
    """Read the actuary's folder, fit what the workbook leaves blank."""
    folder = Path(ctx.params["folder"])
    model = inputs.read_workbook(folder / "model.xlsx")
    rows = calibration.fit(model, inputs.read_data(folder))
    ctx.write_json("calibration", rows)
    ctx.write_json("portfolio", calibration.portfolio(model, rows))
    for r in rows:
        used = r["used"]
        ctx.log(f"{r['line']:<10} freq {used['frequency']:8.1f}  sev mean {used['severity_mean']:>10,.0f}"
                f"  cv {used['severity_cv']:.2f}  overrides {r['overridden'] or '-'}")


def shard_size(total: int, shards: int) -> int:
    return -(-total // shards)  # ceil: the shards together cover at least `total` years


def simulate(ctx: Ctx) -> None:
    """One shard of the simulated years. Seeded by (seed, shard): a retry reproduces it exactly."""
    portfolio = ctx.read_json("portfolio")
    shard, shards = int(ctx.params.get("shard", 0)), int(ctx.params.get("shards", 1))
    n = shard_size(portfolio["simulated_years"], shards)
    years = montecarlo.simulate_years(portfolio, n, np.random.default_rng([portfolio["seed"], shard]))
    ctx.write("years", years)
    ctx.log(f"shard {shard}/{shards}: {n:,} years, mean gross {years['gross'].to_numpy().mean():,.0f}")


def report(ctx: Ctx) -> None:
    """Risk measures over all shards, written as results.xlsx and summary.txt."""
    shards = ctx.read_all("years")
    risk = montecarlo.summarize(pa.concat_tables(shards))
    portfolio = ctx.read_json("portfolio")
    currency = portfolio["currency"]
    ctx.write_json("risk", risk)
    about = {"run": ctx.run_name, "simulated years": risk["n_years"], "shards": len(shards),
             "seed": portfolio["seed"], "computed": dt.datetime.now(dt.UTC).strftime("%Y-%m-%d %H:%M UTC")}
    results.write_workbook(ctx.path("results.xlsx"), risk, ctx.read_json("calibration"), currency, about)
    text = results.summary_text(ctx.run_name, risk, currency)
    ctx.write_text("summary.txt", text)
    ctx.log("\n" + text)
    if "publish_to" in ctx.params:
        publish(ctx.out, Path(ctx.params["publish_to"]) / ctx.run_name)


def publish(src: Path, dest: Path) -> None:
    """Copy the results next to the inputs, e.g. on the Windows share. copyfile, not copy2:
    SMB mounts refuse the metadata copy2 would set."""
    dest.mkdir(parents=True, exist_ok=True)
    for name in PUBLISHED:
        shutil.copyfile(src / name, dest / name)
