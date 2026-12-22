"""The task contract: everything a task container can rely on, and nothing more.

A task is any image plus a command. DCE starts it with:

    DCE_IN_<DEP>     read-only directory holding the outputs of upstream task <dep>
    DCE_INPUTS       all of them as JSON {dep: dir}, in dependency order
    DCE_OUT          writable, empty directory for this attempt's outputs
    DCE_PARAMS       the node's params as JSON; also one DCE_PARAM_<KEY> per key
    DCE_DEVICE       "cpu" or "gpu"
    DCE_RUN_ID, DCE_RUN_NAME, DCE_TASK, DCE_ATTEMPT, DCE_DATA
    /dce/mnt/<name>  each volume of cluster.mounts

and treats exit code 0 as success: the attempt's DCE_OUT is then committed and handed to
downstream tasks. Any other exit is a failed attempt; its directory is never read.

Executors (dce.kube.jobs) build pods from this module, and the SDKs (sdk/python) read the
same names, so this file is the one place the contract is defined.
"""

from __future__ import annotations

import json
import re
from typing import Any

DATA = "/dce/data"      # the data volume, read-only: inputs live under it
OUT = "/dce/out"        # this attempt's output directory, writable
MOUNTS = "/dce/mnt"     # extra volumes, /dce/mnt/<name>

RUN_ID, RUN_NAME, TASK, ATTEMPT = "DCE_RUN_ID", "DCE_RUN_NAME", "DCE_TASK", "DCE_ATTEMPT"
DEVICE, INPUTS, PARAMS = "DCE_DEVICE", "DCE_INPUTS", "DCE_PARAMS"
OUT_ENV, DATA_ENV = "DCE_OUT", "DCE_DATA"
INPUT_PREFIX, PARAM_PREFIX = "DCE_IN_", "DCE_PARAM_"


def attempt_dir(run_id: str, task: str, attempt: int) -> str:
    """One attempt's output directory, relative to the data volume. Fresh per attempt, so
    a failed attempt's half-written files are never seen by anyone."""
    return f"{run_id}/{task}/attempt-{attempt}"


def env_key(name: str) -> str:
    """sim-0 -> SIM_0: a task or param name as an env var suffix."""
    return re.sub(r"[^A-Za-z0-9]", "_", name).upper()


def task_env(*, run_id: str, run_name: str, task: str, attempt: int, device: str,
             params: dict[str, Any], inputs: dict[str, str]) -> dict[str, str]:
    """The contract as environment variables. `inputs` maps each upstream task to its
    committed directory relative to the data volume."""
    paths = {dep: f"{DATA}/{rel}" for dep, rel in inputs.items()}
    env = {
        RUN_ID: run_id, RUN_NAME: run_name, TASK: task, ATTEMPT: str(attempt), DEVICE: device,
        OUT_ENV: OUT, DATA_ENV: DATA, INPUTS: json.dumps(paths), PARAMS: json.dumps(params),
    }
    env |= {INPUT_PREFIX + env_key(dep): path for dep, path in paths.items()}
    env |= {PARAM_PREFIX + env_key(k): v if isinstance(v, str) else json.dumps(v) for k, v in params.items()}
    return env
