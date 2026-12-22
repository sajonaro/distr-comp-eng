"""Operations on runs, independent of how they are requested (DagRun objects, HTTP, tests).

    start(run_id, dag, name)   start the durable run_dag workflow (idempotent per run_id)
    cancel(run_id)             cancel it and its task workflows, stop their attempts
    resume(run_id)             resume a cancelled run from its checkpoints
    view(run_id)               everything known about a run: phase, tasks, attempts, result
    active_ids()               ids of runs still in progress
"""

from __future__ import annotations

from typing import Any

from dbos import DBOS, SetWorkflowID

from dce.api import DagSpec
from dce.engine import executor
from dce.engine.workflows import QUEUES, run_dag, task_wf_id

ACTIVE = ("PENDING", "ENQUEUED")
PHASE = {"SUCCESS": "Succeeded", "ERROR": "Failed", "MAX_RECOVERY_ATTEMPTS_EXCEEDED": "Failed",
         "CANCELLED": "Cancelled"}
TERMINAL = ("Succeeded", "Failed", "Cancelled")
STOPPED_BY_CANCEL = ("running", "backoff", "paused")


def _event(wf_id: str, key: str) -> Any:
    return DBOS.get_event(wf_id, key, timeout_seconds=0)


def exists(run_id: str) -> bool:
    return DBOS.get_workflow_status(run_id) is not None


def start(run_id: str, dag: DagSpec, name: str) -> None:
    with SetWorkflowID(run_id):
        DBOS.start_workflow(run_dag, run_id, dag.model_dump(), name)


def cancel(run_id: str) -> None:
    DBOS.cancel_workflow(run_id, cancel_children=True)
    executor.current().stop_run(run_id)


def resume(run_id: str) -> None:
    for w in DBOS.list_workflows(parent_workflow_id=run_id):
        if w.status == "CANCELLED":
            DBOS.resume_workflow(w.workflow_id, queue_name=w.queue_name or QUEUES["cpu"])
    DBOS.resume_workflow(run_id)


def active_ids() -> list[str]:
    return [w.workflow_id for w in DBOS.list_workflows(name=run_dag.__qualname__, status=list(ACTIVE),
                                                        load_input=False, load_output=False)]


def output_dir(run_id: str, task: str) -> str | None:
    """The committed output directory of a task (relative to the data volume), once it succeeded."""
    return (_event(task_wf_id(run_id, task), "state") or {}).get("dir")


def _task(run_id: str, name: str, scheduled: str, device: str, cancelled: bool) -> dict[str, Any]:
    detail = _event(task_wf_id(run_id, name), "state") if scheduled != "pending" else None
    t = {"state": scheduled, "device": device, **(detail or {})}
    if cancelled and t.get("phase", scheduled) in STOPPED_BY_CANCEL:
        t["phase"] = "cancelled"  # stopped before it could publish its own state
    return t


def _phase(status: str, tasks: dict[str, Any]) -> str:
    if status in ACTIVE:
        return "Running" if any(t["state"] != "pending" for t in tasks.values()) else "Pending"
    return PHASE.get(status, status)


def view(run_id: str) -> dict[str, Any]:
    """Phase, per-task state and attempts (from the workflows' events), and the result.
    phase is None when the run was never started."""
    wf = DBOS.get_workflow_status(run_id)
    if wf is None:
        return {"run_id": run_id, "phase": None, "error": None, "result": None,
                "created_at": None, "updated_at": None, "tasks": {}}
    dag = _event(run_id, "dag") or {"tasks": {}}
    devices = dag.get("devices", {})
    tasks = {name: _task(run_id, name, scheduled, devices.get(name, "cpu"), wf.status == "CANCELLED")
             for name, scheduled in dag["tasks"].items()}
    return {"run_id": run_id, "phase": _phase(wf.status, tasks),
            "error": str(wf.error) if wf.error else None, "result": wf.output,
            "created_at": wf.created_at, "updated_at": wf.updated_at, "tasks": tasks}
