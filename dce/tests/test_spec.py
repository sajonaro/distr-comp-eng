import pytest
import yaml
from pathlib import Path

from dce import contract
from dce.api import DagSpec, expand
from dce.config import settings
from dce.kube import jobs

ROOT = Path(__file__).parents[2]
EXAMPLES = sorted(p for p in ROOT.joinpath("apps").rglob("*.yaml"))
DATA = {"host_path": "/dce-data"}


def one_task(node: dict, cluster: dict | None = None):
    (t,) = expand(DagSpec.model_validate(
        {"name": "x", "cluster": {"data": DATA} | (cluster or {}), "nodes": [{"name": "a", "image": "img:1"} | node]}))
    return t


def pod_of(t, attempt: int = 1) -> dict:
    return jobs.job_manifest("r1", t, attempt)["spec"]["template"]["spec"]


@pytest.mark.parametrize("path", EXAMPLES, ids=lambda p: p.name)
def test_examples_are_valid_dagruns(path):
    m = yaml.safe_load(path.read_text())
    assert (m["apiVersion"], m["kind"]) == ("dce.dev/v1alpha1", "DagRun")
    name = m["metadata"].get("name") or m["metadata"]["generateName"].rstrip("-")
    expand(DagSpec.model_validate({"name": name, **m["spec"]}))


def test_fan_out_expansion_and_order():
    spec = DagSpec.model_validate({
        "name": "x",
        "nodes": [
            {"name": "agg", "command": "true", "deps": ["sim"]},
            {"name": "sim", "command": "true", "deps": ["load"], "fan_out": 3},
            {"name": "load", "command": "true"},
        ],
    })
    tasks = expand(spec)
    names = [t.name for t in tasks]
    assert names.index("load") < names.index("sim-0") < names.index("agg")
    agg = next(t for t in tasks if t.name == "agg")
    assert agg.deps == ["sim-0", "sim-1", "sim-2"]
    assert next(t for t in tasks if t.name == "sim-2").params == {"shard": 2, "shards": 3}


def test_cycle_unknown_dep_and_bad_names_rejected():
    with pytest.raises(ValueError, match="cycle"):
        DagSpec.model_validate({"name": "x", "nodes": [
            {"name": "a", "command": "true", "deps": ["b"]},
            {"name": "b", "command": "true", "deps": ["a"]},
        ]})
    with pytest.raises(ValueError, match="unknown"):
        DagSpec.model_validate({"name": "x", "nodes": [{"name": "a", "command": "true", "deps": ["z"]}]})
    with pytest.raises(ValueError):
        DagSpec.model_validate({"name": "x", "nodes": [{"name": "Bad_Name", "command": "true"}]})
    with pytest.raises(ValueError, match="exactly one"):
        DagSpec.model_validate({"name": "x", "cluster": {"data": {}}, "nodes": [{"name": "a", "command": "true"}]})


def test_defaults_and_overrides():
    spec = DagSpec.model_validate({
        "name": "x",
        "cluster": {"defaults": {"cpu": "1", "retries": 5}, "image": "img:1"},
        "nodes": [{"name": "a", "command": "true"},
                  {"name": "b", "command": ["/b"], "retries": 0, "cpu": "2", "image": "go:1"}],
    })
    a, b = expand(spec)
    assert (a.cpu, a.retries, a.image, a.command) == ("1", 5, "img:1", ["sh", "-c", "true"])
    assert (b.cpu, b.retries, b.image, b.command) == ("2", 0, "go:1", ["/b"])


def test_job_is_owned_by_its_dagrun_and_never_retried_by_k8s():
    owner = {"apiVersion": "dce.dev/v1alpha1", "kind": "DagRun", "name": "scr",
             "uid": "u-1", "blockOwnerDeletion": False}
    m = jobs.job_manifest("r1", one_task({"command": "true"}), 2, owner)
    assert m["metadata"]["name"] == "r1-a-a2"
    assert m["metadata"]["ownerReferences"] == [owner]
    assert m["spec"]["backoffLimit"] == 0


def test_contract_env_and_mounts():
    t = one_task({"command": ["/run"], "deps": [], "params": {"n": 3, "mode": "fast"}},
                 {"mounts": {"share": {"claim": "win-share"}, "scratch": {"host_path": "/tmp/x", "read_only": False}}})
    t.inputs = {"sim-0": "r1/sim-0/attempt-2"}
    pod = pod_of(t, attempt=3)
    c = pod["containers"][0]
    env = {e["name"]: e["value"] for e in c["env"]}
    assert env["DCE_OUT"] == contract.OUT
    assert env["DCE_IN_SIM_0"] == "/dce/data/r1/sim-0/attempt-2"
    assert env["DCE_PARAM_N"] == "3" and env["DCE_PARAM_MODE"] == "fast"
    assert env["DCE_DEVICE"] == "cpu"
    mounts = {m["mountPath"]: m for m in c["volumeMounts"]}
    assert mounts["/dce/data"]["readOnly"] is True
    assert mounts["/dce/out"]["subPath"] == "r1/a/attempt-3"  # fresh dir per attempt
    assert mounts["/dce/mnt/share"]["readOnly"] is True
    assert mounts["/dce/mnt/scratch"]["readOnly"] is False
    vols = {v["name"]: v for v in pod["volumes"]}
    assert vols["data"]["hostPath"]["path"] == "/dce-data"
    assert vols["mnt-share"]["persistentVolumeClaim"]["claimName"] == "win-share"


def test_gpu_task_asks_for_gpus_and_gpu_nodes(monkeypatch):
    monkeypatch.setattr(settings, "gpu", {"resource": "nvidia.com/gpu", "node_selector": {"gpu": "yes"},
                                          "tolerations": [{"key": "gpu", "operator": "Exists"}],
                                          "runtime_class": "nvidia"})
    pod = pod_of(one_task({"command": "true", "device": "gpu", "gpus": 2, "cpu": "1"}))
    c = pod["containers"][0]
    assert c["resources"]["limits"] == {"cpu": "1", "nvidia.com/gpu": "2"}
    assert pod["nodeSelector"] == {"gpu": "yes"} and pod["runtimeClassName"] == "nvidia"
    assert {"name": "DCE_DEVICE", "value": "gpu"} in c["env"]
    cpu_pod = pod_of(one_task({"command": "true"}))
    assert "nodeSelector" not in cpu_pod and "nvidia.com/gpu" not in cpu_pod["containers"][0]["resources"]["limits"]


def test_no_data_volume_is_an_error():
    (t,) = expand(DagSpec.model_validate({"name": "x", "nodes": [{"name": "a", "command": "true"}]}))
    with pytest.raises(ValueError, match="data volume"):
        jobs.job_manifest("r1", t, 1)


def test_image_comes_from_node_cluster_or_default_and_can_be_rewritten(monkeypatch):
    monkeypatch.setattr(settings, "default_image", None)
    monkeypatch.setattr(settings, "image_rewrite", {"dce-": "registry:5000/dce/dce-"})
    assert pod_of(one_task({"command": "true", "image": "dce-actuarial:dev"}))["containers"][0]["image"] \
        == "registry:5000/dce/dce-actuarial:dev"
    assert pod_of(one_task({"command": "true", "image": "busybox:1.36"}))["containers"][0]["image"] == "busybox:1.36"
    (t,) = expand(DagSpec.model_validate({"name": "x", "cluster": {"data": DATA},
                                          "nodes": [{"name": "a", "command": "true"}]}))
    with pytest.raises(ValueError, match="no image"):
        jobs.job_manifest("r1", t, 1)
    monkeypatch.setattr(settings, "default_image", "base:1")
    assert jobs.job_manifest("r1", t, 1)["spec"]["template"]["spec"]["containers"][0]["image"] == "base:1"
