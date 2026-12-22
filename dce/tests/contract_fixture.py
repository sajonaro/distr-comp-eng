"""sdk/contract.json: the environment the driver gives one task attempt, generated from
dce/contract.py. Every SDK's tests read it, so an SDK can't drift from the contract.

    uv run python dce/tests/contract_fixture.py      # rewrite it after changing the contract
"""

import json
from pathlib import Path

from dce import contract

FIXTURE = Path(__file__).parents[2] / "sdk" / "contract.json"
CALL = {"run_id": "r1a2b3c", "run_name": "scr-2026q4-ab12", "task": "report", "attempt": 2, "device": "gpu",
        "params": {"shard": 3, "shards": 8, "mode": "fast", "levels": [0.99, 0.995]},
        "inputs": {"simulate-0": "r1a2b3c/simulate-0/attempt-1", "prepare": "r1a2b3c/prepare/attempt-2"}}


def render() -> str:
    env = contract.task_env(**CALL)
    expect = {"run_id": CALL["run_id"], "run_name": CALL["run_name"], "task": CALL["task"],
              "attempt": CALL["attempt"], "device": CALL["device"], "params": CALL["params"],
              "inputs": [[dep, f"{contract.DATA}/{rel}"] for dep, rel in CALL["inputs"].items()],
              "out": contract.OUT}
    return json.dumps({"env": env, "expect": expect}, indent=2) + "\n"


if __name__ == "__main__":
    FIXTURE.write_text(render())
