"""dce-sdk: the DCE task contract for Python.

A DCE task is any program that reads its inputs from $DCE_IN_<DEP>, writes into $DCE_OUT and
exits 0 (see internal/contract in the DCE repo). This package makes that short in Python: write
a plain function taking a Ctx, and run it with `dce-task module:function`.

    # mypkg/double.py
    from dce_sdk import Ctx

    def run(ctx: Ctx) -> None:
        t = ctx.read("numbers")                     # <the input that has it>/numbers.arrow, memory-mapped
        ctx.write("doubled", t.set_column(0, "x", pc.multiply(t["x"], 2)))

    # in the DagRun:   command: [dce-task, mypkg.double:run]

Data is Apache Arrow IPC (`<key>.arrow`): one format every language reads, and readers
memory-map it instead of parsing. Small structured results go in `<key>.json`.
"""

from __future__ import annotations

import importlib
import json
import os
import sys
import time
import traceback
from dataclasses import dataclass, field
from pathlib import Path
from typing import Any, Callable

import pyarrow as pa
import pyarrow.ipc as ipc

__all__ = ["Ctx", "load", "main"]

# The contract's names, as the driver sets them (internal/contract); tests/test_contract.py
# reads them back from sdk/contract.json.
RUN_ID, RUN_NAME, TASK, ATTEMPT = "DCE_RUN_ID", "DCE_RUN_NAME", "DCE_TASK", "DCE_ATTEMPT"
DEVICE, INPUTS, PARAMS, OUT_ENV = "DCE_DEVICE", "DCE_INPUTS", "DCE_PARAMS", "DCE_OUT"


@dataclass
class Ctx:
    """One task attempt, as the contract describes it."""

    run_id: str
    task: str
    attempt: int
    device: str
    params: dict[str, Any]
    inputs: dict[str, Path]  # upstream task -> its output dir, in dependency order
    out: Path
    run_name: str = "local"  # the run's name (the DagRun's); run_id is the short internal id
    t0: float = field(default_factory=time.perf_counter)

    @classmethod
    def from_env(cls, env: dict[str, str] | None = None) -> "Ctx":
        env = dict(os.environ if env is None else env)
        return cls(
            run_id=env.get(RUN_ID, "local"),
            task=env.get(TASK, "local"),
            attempt=int(env.get(ATTEMPT, "1")),
            device=env.get(DEVICE, "cpu"),
            params=json.loads(env.get(PARAMS, "{}")),
            inputs={k: Path(v) for k, v in json.loads(env.get(INPUTS, "{}")).items()},
            out=Path(env.get(OUT_ENV, "out")),
            run_name=env.get(RUN_NAME, "local"),
        )

    # ------------------------------------------------------------------ inputs
    def find(self, filename: str, dep: str | None = None) -> Path:
        """Path of `filename` in input `dep`, or in the one input that has it."""
        if dep is not None:
            return self.inputs[dep] / filename
        hits = [d / filename for d in self.inputs.values() if (d / filename).exists()]
        if len(hits) != 1:
            raise FileNotFoundError(f"{filename}: found in {len(hits)} inputs, expected 1 "
                                    f"(pass dep=...); inputs: {list(self.inputs)}")
        return hits[0]

    def read(self, key: str, dep: str | None = None) -> pa.Table:
        """Memory-map `<key>.arrow`: no parsing, no copy; pages load as you touch them."""
        return _mmap(self.find(f"{key}.arrow", dep))

    def read_all(self, key: str) -> list[pa.Table]:
        """`<key>.arrow` from every input that has it (fan-in), in dependency order."""
        return [_mmap(d / f"{key}.arrow") for d in self.inputs.values() if (d / f"{key}.arrow").exists()]

    def read_json(self, key: str, dep: str | None = None) -> Any:
        return json.loads(self.find(f"{key}.json", dep).read_text())

    # ----------------------------------------------------------------- outputs
    def path(self, name: str) -> Path:
        """Where output file `name` goes (the output directory is created on first use)."""
        self.out.mkdir(parents=True, exist_ok=True)
        return self.out / name

    def write(self, key: str, table: pa.Table) -> Path:
        with self.table_writer(key, table.schema) as w:
            w.write_table(table)
        return self.out / f"{key}.arrow"

    def table_writer(self, key: str, schema: pa.Schema) -> ipc.RecordBatchFileWriter:
        """Stream record batches to `<key>.arrow`, for outputs bigger than memory:
            with ctx.table_writer("rows", schema) as w:
                for batch in batches: w.write_batch(batch)"""
        return ipc.new_file(str(self.path(f"{key}.arrow")), schema)

    def write_json(self, key: str, obj: Any) -> Path:
        return self.write_text(f"{key}.json", json.dumps(obj, indent=2))

    def write_text(self, name: str, text: str) -> Path:
        p = self.path(name)
        p.write_text(text)
        return p

    def log(self, msg: str) -> None:
        print(f"[{self.run_id}/{self.task}#{self.attempt} {time.perf_counter() - self.t0:6.2f}s] {msg}",
              flush=True)


def _mmap(path: Path) -> pa.Table:
    return ipc.open_file(pa.memory_map(str(path))).read_all()


TaskFn = Callable[[Ctx], None]


def load(target: str) -> TaskFn:
    """'pkg.module:function' -> the function."""
    module, sep, attr = target.partition(":")
    if not sep or not module or not attr:
        raise SystemExit(f"dce-task: expected module:function, got {target!r}")
    try:
        fn = getattr(importlib.import_module(module), attr)
    except (ImportError, AttributeError) as e:
        raise SystemExit(f"dce-task: cannot load {target!r}: {e}") from None
    if not callable(fn):
        raise SystemExit(f"dce-task: {target!r} is not callable")
    return fn


def main() -> int:
    """`dce-task module:function`: run one task function under the contract. Exit 0 = success."""
    if len(sys.argv) != 2:
        raise SystemExit("usage: dce-task module:function")
    fn = load(sys.argv[1])
    ctx = Ctx.from_env()
    ctx.log(f"start {sys.argv[1]} on {ctx.device}, inputs={list(ctx.inputs)} params={ctx.params}")
    try:
        fn(ctx)
    except Exception:
        traceback.print_exc()
        ctx.log("FAILED")
        return 1
    ctx.log("done")
    return 0


if __name__ == "__main__":
    sys.exit(main())
