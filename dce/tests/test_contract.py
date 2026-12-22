"""The task contract is defined once (dce/contract.py); the Python SDK must read the same names."""

import json

import dce_sdk
from dce import contract


def test_sdk_reads_the_names_the_driver_sets():
    for name in ("RUN_ID", "RUN_NAME", "TASK", "ATTEMPT", "DEVICE", "INPUTS", "PARAMS", "OUT_ENV"):
        assert getattr(dce_sdk, name) == getattr(contract, name), name


def test_env_round_trips_through_the_sdk():
    env = contract.task_env(run_id="r1", run_name="scr-1", task="agg", attempt=2, device="gpu",
                            params={"n": 3, "mode": "fast"}, inputs={"sim-0": "r1/sim-0/attempt-1"})
    assert env["DCE_IN_SIM_0"] == "/dce/data/r1/sim-0/attempt-1"
    assert (env["DCE_PARAM_N"], env["DCE_PARAM_MODE"]) == ("3", "fast")
    ctx = dce_sdk.Ctx.from_env(env)
    assert (ctx.run_id, ctx.run_name, ctx.task, ctx.attempt, ctx.device) == ("r1", "scr-1", "agg", 2, "gpu")
    assert ctx.params == {"n": 3, "mode": "fast"}
    assert str(ctx.inputs["sim-0"]) == "/dce/data/r1/sim-0/attempt-1"
    assert str(ctx.out) == contract.OUT and json.loads(env["DCE_INPUTS"]) == {"sim-0": str(ctx.inputs["sim-0"])}


def test_sdk_fixture_is_current():
    """sdk/contract.json is what the Go and C# SDK tests read: it must match the contract."""
    from contract_fixture import FIXTURE, render
    assert FIXTURE.read_text() == render(), "run: uv run python dce/tests/contract_fixture.py"
