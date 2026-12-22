import pytest

from dce.api import Volume
from dce.config import settings
from dce.kube import controller, dagruns


def test_run_id_is_short_stable_and_per_uid():
    a = dagruns.run_id_for("0b6c4f1e-aaaa")
    assert a == dagruns.run_id_for("0b6c4f1e-aaaa") and len(a) == 7 and a.startswith("r")
    assert a != dagruns.run_id_for("0b6c4f1e-bbbb")  # re-created DagRun = new run


def test_dag_from_uses_metadata_name_and_default_data_volume(monkeypatch):
    monkeypatch.setattr(settings, "data", Volume(host_path="/dce-data"))
    dr = {"metadata": {"name": "scr-1"},
          "spec": {"cancel": False, "nodes": [{"name": "a", "command": "true", "image": "img:1"}]}}
    dag = controller.dag_from(dr)
    assert dag.name == "scr-1" and dag.cluster.data.host_path == "/dce-data"
    with pytest.raises(ValueError, match="unknown"):
        controller.dag_from({"metadata": {"name": "x"},
                             "spec": {"nodes": [{"name": "a", "command": "true", "deps": ["z"]}]}})


def test_dagrun_without_images_is_rejected(monkeypatch):
    monkeypatch.setattr(settings, "data", Volume(host_path="/dce-data"))
    monkeypatch.setattr(settings, "default_image", None)
    with pytest.raises(ValueError, match="no image for a"):
        controller.dag_from({"metadata": {"name": "x"}, "spec": {"nodes": [{"name": "a", "command": "true"}]}})


def test_status_condenses_the_run_view():
    view = {"run_id": "r123456", "phase": "Succeeded", "error": None,
            "created_at": 1_700_000_000_000, "updated_at": 1_700_000_060_000,
            "result": {"sinks": ["report"], "outputs": {"load": "r/load/attempt-1", "report": "r/report/attempt-2"}},
            "tasks": {"load": {"state": "succeeded", "device": "cpu", "phase": "succeeded",
                               "attempts": [{}], "dir": "r/load/attempt-1"},
                      "report": {"state": "succeeded", "device": "gpu", "phase": "succeeded",
                                 "attempts": [{}, {}], "dir": "r/report/attempt-2"}}}
    st = controller.status_of(view)
    assert st["phase"] == "Succeeded" and st["progress"] == "2/2" and st["runId"] == "r123456"
    assert st["tasks"]["report"] == {"phase": "succeeded", "device": "gpu", "attempt": 2, "dir": "r/report/attempt-2"}
    assert st["outputs"] == {"report": "r/report/attempt-2"}
    assert st["finishedAt"].startswith("2023-11-14") and "message" not in st


@pytest.mark.parametrize("phase, cancel, done", [
    (None, False, False), ("Running", False, False), ("Succeeded", False, True), ("Failed", False, True),
    ("Cancelled", True, True), ("Cancelled", False, False),  # cancel false again: resume it
])
def test_settled_dagruns_are_left_alone(phase, cancel, done):
    dr = {"spec": {"cancel": cancel}, "status": {"phase": phase} if phase else {}}
    assert controller.settled(dr) is done
