"""sdk/contract.json is the environment the driver gives one task attempt, written by the
driver's tests (internal/contract). The SDK must read it back exactly."""

import json
from pathlib import Path

from dce_sdk import Ctx

FIXTURE = json.loads((Path(__file__).parents[2] / "contract.json").read_text())


def test_ctx_reads_the_drivers_environment():
    ctx, want = Ctx.from_env(FIXTURE["env"]), FIXTURE["expect"]
    assert (ctx.run_id, ctx.run_name, ctx.task, ctx.attempt, ctx.device) == (
        want["run_id"], want["run_name"], want["task"], want["attempt"], want["device"])
    assert ctx.params == want["params"]
    assert [[dep, str(path)] for dep, path in ctx.inputs.items()] == want["inputs"]  # dependency order
    assert str(ctx.out) == want["out"]
