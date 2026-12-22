"""The three DCE tasks run through the real contract (Ctx in, files out), as the pipeline
runs them, including the Go simulation in place of the Python one."""

import json
import os
import shutil
import subprocess
import sys
from pathlib import Path

import numpy as np
import pyarrow as pa
import pytest
from openpyxl import load_workbook

from actuarial import tasks
from dce_sdk import Ctx

INPUTS = Path(__file__).parent.parent / "e2e" / "inputs"
GO_SRC = Path(__file__).parent.parent / "simulate-go"
SHARDS = 3
YEARS = 6_000


@pytest.fixture
def run(tmp_path):
    """Run one task the way dce-task does: a Ctx over directories under tmp_path."""
    def _run(fn, task, inputs=(), **params):
        ctx = Ctx("r0", task, 1, "cpu", params, {d: tmp_path / d for d in inputs}, tmp_path / task,
                  run_name="scr-test")
        fn(ctx)
        return ctx.out
    return _run


@pytest.fixture
def prepared(run, tmp_path):
    folder = tmp_path / "share"
    shutil.copytree(INPUTS, folder)
    out = run(tasks.prepare, "prepare", folder=str(folder))
    portfolio = json.loads((out / "portfolio.json").read_text())
    (out / "portfolio.json").write_text(json.dumps(portfolio | {"simulated_years": YEARS}))  # keep it quick
    return folder


def simulate_python(run):
    return [f"simulate-{i}" for i in range(SHARDS)
            if run(tasks.simulate, f"simulate-{i}", ["prepare"], shard=i, shards=SHARDS)]


def test_pipeline_end_to_end(run, prepared, tmp_path):
    shards = simulate_python(run)
    out = run(tasks.report, "report", ["prepare", *shards], publish_to=str(prepared / "results"))
    risk = json.loads((out / "risk.json").read_text())
    assert risk["n_years"] == YEARS
    assert load_workbook(out / "results.xlsx").sheetnames == ["Summary", "EP curve", "By line", "Calibration"]
    assert "SCR (VaR 99.5% - mean)" in (out / "summary.txt").read_text()
    assert sorted(p.name for p in (prepared / "results" / "scr-test").iterdir()) == ["results.xlsx", "summary.txt"]


def test_a_retried_shard_writes_the_same_file(run, prepared, tmp_path):
    first = run(tasks.simulate, "simulate-0", ["prepare"], shard=0, shards=SHARDS) / "years.arrow"
    copy = tmp_path / "first.arrow"
    shutil.copyfile(first, copy)
    again = run(tasks.simulate, "simulate-0", ["prepare"], shard=0, shards=SHARDS) / "years.arrow"
    read = lambda p: pa.ipc.open_file(pa.memory_map(str(p))).read_all()  # noqa: E731
    assert read(copy).equals(read(again))


def dce_task(target, tmp_path, task, **params):
    """Run the installed `dce-task` the way a pod does: only the contract's env vars."""
    env = os.environ | {"DCE_RUN_ID": "r0", "DCE_RUN_NAME": "scr-test", "DCE_TASK": task,
                        "DCE_ATTEMPT": "1", "DCE_DEVICE": "cpu", "DCE_INPUTS": "{}",
                        "DCE_PARAMS": json.dumps(params), "DCE_OUT": str(tmp_path / task)}
    cli = Path(sys.executable).parent / "dce-task"
    return subprocess.run([str(cli), target], env=env, capture_output=True, text=True)


def test_dce_task_runs_a_task_from_the_env_contract(tmp_path):
    folder = tmp_path / "share"
    shutil.copytree(INPUTS, folder)
    done = dce_task("actuarial.tasks:prepare", tmp_path, "prepare", folder=str(folder))
    assert done.returncode == 0, done.stdout + done.stderr
    assert "[r0/prepare#1" in done.stdout and done.stdout.rstrip().endswith("done")
    assert json.loads((tmp_path / "prepare" / "portfolio.json").read_text())["simulated_years"] > 0


def test_dce_task_exits_nonzero_when_the_task_fails(tmp_path):
    failed = dce_task("actuarial.tasks:prepare", tmp_path, "prepare", folder=str(tmp_path / "missing"))
    assert failed.returncode == 1
    assert "FAILED" in failed.stdout and "Traceback" in failed.stderr


def test_dce_task_refuses_a_target_it_cannot_load(tmp_path):
    bad = dce_task("actuarial.tasks:no_such_task", tmp_path, "prepare")
    assert bad.returncode != 0 and "cannot load" in bad.stderr


@pytest.mark.skipif(shutil.which("go") is None, reason="needs the Go toolchain")
def test_go_shards_are_a_drop_in_for_python(run, prepared, tmp_path):
    binary = tmp_path / "simulate-go"
    subprocess.run(["go", "build", "-o", str(binary), "."], cwd=GO_SRC, check=True)
    go_shards = []
    for i in range(SHARDS):
        env = os.environ | {"DCE_INPUTS": json.dumps({"prepare": str(tmp_path / "prepare")}),
                            "DCE_PARAMS": json.dumps({"shard": i, "shards": SHARDS}),
                            "DCE_OUT": str(tmp_path / f"go-{i}")}
        subprocess.run([str(binary)], env=env, check=True)
        go_shards.append(f"go-{i}")
    go = json.loads((run(tasks.report, "report-go", ["prepare", *go_shards]) / "risk.json").read_text())
    py = json.loads((run(tasks.report, "report-py", ["prepare", *simulate_python(run)]) / "risk.json").read_text())
    assert go["n_years"] == py["n_years"] == YEARS
    # different random numbers, same model: equal within Monte Carlo error
    assert go["gross"]["mean"] == pytest.approx(py["gross"]["mean"], rel=0.03)
    assert go["net"]["mean"] == pytest.approx(py["net"]["mean"], rel=0.03)
    assert np.isclose(go["gross"]["std"], py["gross"]["std"], rtol=0.1)
