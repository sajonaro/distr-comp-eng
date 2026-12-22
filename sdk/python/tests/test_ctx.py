import json

import pyarrow as pa
import pytest

from dce_sdk import Ctx


def test_from_env_reads_the_contract(tmp_path):
    ctx = Ctx.from_env({"DCE_RUN_ID": "r1", "DCE_TASK": "t", "DCE_ATTEMPT": "2", "DCE_DEVICE": "gpu",
                        "DCE_PARAMS": '{"n": 3}', "DCE_INPUTS": json.dumps({"a": str(tmp_path)}),
                        "DCE_OUT": str(tmp_path / "out")})
    assert (ctx.attempt, ctx.device, ctx.params, ctx.inputs["a"]) == (2, "gpu", {"n": 3}, tmp_path)


def test_read_is_zero_copy(tmp_path):
    up = Ctx("r", "up", 1, "cpu", {}, {}, tmp_path / "up")
    up.write("t", pa.table({"x": list(range(1_000_000))}))
    down = Ctx("r", "down", 1, "cpu", {}, {"up": tmp_path / "up"}, tmp_path / "down")
    before = pa.total_allocated_bytes()
    t = down.read("t")
    assert t.num_rows == 1_000_000
    assert pa.total_allocated_bytes() - before < 4096  # memory-mapped, not copied


def test_find_refuses_ambiguity(tmp_path):
    for d in ("a", "b"):
        Ctx("r", d, 1, "cpu", {}, {}, tmp_path / d).write_json("x", {"from": d})
    ctx = Ctx("r", "c", 1, "cpu", {}, {"a": tmp_path / "a", "b": tmp_path / "b"}, tmp_path / "c")
    with pytest.raises(FileNotFoundError, match="2 inputs"):
        ctx.read_json("x")
    assert ctx.read_json("x", dep="b") == {"from": "b"}


def test_load_resolves_module_function_and_rejects_the_rest():
    from dce_sdk import load
    assert load("json:dumps") is json.dumps
    for bad in ("json", "json:nope", "no_such_module:x"):
        with pytest.raises(SystemExit):
            load(bad)
