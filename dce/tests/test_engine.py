"""Pure parts of the engine: settings from the environment, and the scheduler's bookkeeping."""

from dce.api import DagSpec, expand
from dce.config import Settings
from dce.engine.workflows import Schedule


def test_settings_read_dce_env_vars_and_keep_defaults():
    s = Settings.from_env({"DCE_MAX_PODS": "3", "DCE_DATA": '{"claim": "nfs"}', "DCE_GPU": '{"runtime_class": "nvidia"}',
                           "DCE_IMAGE_REWRITE": '{"dce-": "reg:5000/dce-"}'})
    assert s.max_pods == 3 and s.data.claim == "nfs" and s.poll_s == 2.0
    assert s.gpu == {"resource": "nvidia.com/gpu", "runtime_class": "nvidia"}
    assert s.image("dce-actuarial:dev") == "reg:5000/dce-actuarial:dev" and s.image("busybox") == "busybox"
    assert Settings.from_env({}).gpu is not Settings.from_env({}).gpu  # no shared mutable default


def schedule(max_parallel=2) -> Schedule:
    spec = DagSpec.model_validate({"name": "x", "nodes": [
        {"name": "prepare", "command": "true"},
        {"name": "sim", "command": "true", "deps": ["prepare"], "fan_out": 3},
        {"name": "report", "command": "true", "deps": ["prepare", "sim"]}]})
    return Schedule(expand(spec), max_parallel)


def test_schedule_runs_tasks_when_their_deps_succeeded_within_max_parallel():
    s = schedule()
    assert [t.name for t in s.ready()] == ["prepare"]
    s.start("prepare")
    s.finish({"task": "prepare", "ok": True, "dir": "r/prepare/attempt-1"})
    ready = [t.name for t in s.ready()]
    assert ready == ["sim-0", "sim-1"]  # max_parallel 2
    for name in ready:
        s.start(name)
    assert s.ready() == [] and s.running == ["sim-0", "sim-1"]
    s.finish({"task": "sim-0", "ok": True, "dir": "d0"})
    s.finish({"task": "sim-0", "ok": True, "dir": "d0"})  # duplicate report: ignored
    assert [t.name for t in s.ready()] == ["sim-2"] and s.outputs["sim-0"] == "d0"


def test_schedule_fails_fast_and_skips_the_rest():
    s = schedule(max_parallel=8)
    s.start("prepare")
    s.finish({"task": "prepare", "ok": False, "dir": None})
    assert s.ready() == [] and s.failed == ["prepare"]
    s.skip_pending()
    assert s.state == {"prepare": "failed", **{f"sim-{i}": "skipped" for i in range(3)}, "report": "skipped"}
    assert s.sinks() == ["report"]
