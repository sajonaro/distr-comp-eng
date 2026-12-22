"""DagRun controller: keeps the engine's runs in line with DagRun objects.

    new DagRun              -> validate, engine.runs.start (run id derived from the uid)
    spec.cancel: true       -> engine.runs.cancel
    spec.cancel: false      -> engine.runs.resume, if it was cancelled
    DagRun deleted          -> engine.runs.cancel (its Jobs are owned by it: the GC deletes them)
    always                  -> write progress into .status; record changes as Kubernetes Events

Level-triggered, like any Kubernetes controller: each pass compares what the DagRuns ask for
with what the engine is doing, and fixes the difference. A watch on DagRuns starts a pass as
soon as one changes; a resync every DCE_RESYNC_S also refreshes the progress of running ones.
It holds no state of its own, so a restarted driver just carries on.
"""

from __future__ import annotations

import threading
from datetime import datetime, timezone
from typing import Any

from dbos import DBOS
from pydantic import ValidationError

from dce.api import DagSpec, expand
from dce.config import settings
from dce.engine import runs
from dce.kube import dagruns

WATCH_TIMEOUT_S = 300  # the API server ends watches anyway; reconnect at least this often


def _iso(ms: int | None) -> str | None:
    return datetime.fromtimestamp(ms / 1000, timezone.utc).isoformat(timespec="seconds") if ms else None


def dag_from(dr: dict[str, Any]) -> DagSpec:
    """The DagSpec a DagRun asks for, with the driver's defaults applied. Raises ValueError
    (incl. pydantic's ValidationError) with a message meant for the DagRun's author."""
    spec = {k: v for k, v in dr.get("spec", {}).items() if k != "cancel"}
    dag = DagSpec.model_validate({"name": dr["metadata"]["name"], **spec})
    dag.cluster.data = dag.cluster.data or settings.data
    if dag.cluster.data is None:
        raise ValueError("spec has no cluster.data and the driver has no DCE_DATA")
    no_image = [t.name for t in expand(dag) if settings.image(t.image) is None]
    if no_image:
        raise ValueError(f"no image for {', '.join(no_image)}: set the node's image or cluster.image")
    return dag


def error_text(e: Exception) -> str:
    if isinstance(e, ValidationError):
        return "; ".join((".".join(map(str, x["loc"])) + ": " if x["loc"] else "") + x["msg"] for x in e.errors())
    return str(e)


def status_of(v: dict[str, Any]) -> dict[str, Any]:
    """engine.runs.view condensed into a DagRun .status."""
    tasks = {n: {k: x for k, x in (("phase", t.get("phase", t["state"])), ("device", t["device"]),
                                   ("attempt", len(t.get("attempts", [])) or None), ("dir", t.get("dir")))
                 if x is not None}
             for n, t in v["tasks"].items()}
    done = sum(1 for t in tasks.values() if t["phase"] == "succeeded")
    result = v["result"] or {}
    status = {
        "runId": v["run_id"], "phase": v["phase"] or "Pending",
        "progress": f"{done}/{len(tasks)}" if tasks else None,
        "message": (v["error"] or "")[:300] or None,
        "startedAt": _iso(v["created_at"]),
        "finishedAt": _iso(v["updated_at"]) if v["phase"] in runs.TERMINAL else None,
        "tasks": tasks or None,
        "outputs": {s: result["outputs"][s] for s in result.get("sinks", [])} or None,
    }
    return {k: x for k, x in status.items() if x is not None}


def settled(dr: dict[str, Any]) -> bool:
    """Nothing left to do: finished, or cancelled and meant to stay so."""
    phase = (dr.get("status") or {}).get("phase")
    return phase in ("Succeeded", "Failed") or (phase == "Cancelled" and bool(dr.get("spec", {}).get("cancel")))


def _start(dr: dict[str, Any], rid: str) -> bool:
    """Start the run, or reject its spec in .status and an Event. True if it started."""
    name = dr["metadata"]["name"]
    try:
        dag = dag_from(dr)
    except ValueError as e:
        message = error_text(e)
        dagruns.patch(name, {"status": {"runId": rid, "phase": "Failed", "message": message[:300]}}, status=True)
        dagruns.event(dr, "Rejected", message, warning=True)
        return False
    runs.start(rid, dag, name)
    dagruns.event(dr, "Started", f"run {rid}: {len(expand(dag))} tasks")
    return True


def _apply_cancel(dr: dict[str, Any], rid: str, phase: str | None) -> None:
    cancel = bool(dr.get("spec", {}).get("cancel"))
    if cancel and phase in ("Pending", "Running"):
        runs.cancel(rid)
        dagruns.event(dr, "Cancelled", "spec.cancel is true: stopped every attempt")
    elif not cancel and phase == "Cancelled":
        runs.resume(rid)
        dagruns.event(dr, "Resumed", "spec.cancel is false again: resumed from checkpoints")


def reconcile(dr: dict[str, Any]) -> None:
    if dr["metadata"].get("deletionTimestamp") or settled(dr):
        return
    rid, old = dagruns.run_id(dr), dr.get("status") or {}
    if not runs.exists(rid) and not _start(dr, rid):
        return
    _apply_cancel(dr, rid, runs.view(rid)["phase"])
    new = status_of(runs.view(rid))
    if any(old.get(k) != x for k, x in new.items()):
        dagruns.patch(dr["metadata"]["name"], {"status": new}, status=True)
    if new["phase"] != old.get("phase") and new["phase"] in ("Succeeded", "Failed"):
        dagruns.event(dr, new["phase"], new.get("message") or f"{new.get('progress')} tasks succeeded",
                      warning=new["phase"] == "Failed")


def reconcile_all() -> None:
    objects = dagruns.list_all()
    for dr in objects:
        try:
            reconcile(dr)
        except Exception as e:  # one bad run must not stop the others
            DBOS.logger.warning(f"reconcile {dr['metadata']['name']}: {e!r}")
    live = {dagruns.run_id(dr) for dr in objects}
    for rid in set(runs.active_ids()) - live:  # its DagRun was deleted: deleting means cancel
        runs.cancel(rid)
        DBOS.logger.info(f"run {rid}: DagRun deleted, cancelled")


def _watch(wake: threading.Event, stop: threading.Event) -> None:
    """Wake the reconcile loop whenever a DagRun changes."""
    while not stop.is_set():
        try:
            for _ in dagruns.changes(WATCH_TIMEOUT_S):
                wake.set()
                if stop.is_set():
                    return
        except Exception as e:  # API server restart, expired watch: reconnect after a pause
            DBOS.logger.warning(f"watch DagRuns: {e!r}")
            stop.wait(settings.resync_s)


def _loop(wake: threading.Event, stop: threading.Event) -> None:
    while not stop.is_set():
        wake.clear()
        try:
            reconcile_all()
        except Exception as e:  # API server hiccup: try again next pass
            DBOS.logger.warning(f"reconcile: {e!r}")
        wake.wait(settings.resync_s)


def start(stop: threading.Event) -> None:
    wake = threading.Event()
    threading.Thread(target=_watch, args=(wake, stop), name="dagrun-watch", daemon=True).start()
    threading.Thread(target=_loop, args=(wake, stop), name="dagrun-controller", daemon=True).start()
