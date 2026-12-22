"""The driver process: DBOS engine + JobExecutor + DagRun controller + a small HTTP API.

    uvicorn dce.server:app --host 0.0.0.0 --port 8000

The Kubernetes API is the real interface (a run is a DagRun object). This HTTP API is a
convenience for the `dce` CLI: it creates and patches DagRuns, and serves task output
files from the data volume, which kubectl cannot. No state lives in memory.
"""

from __future__ import annotations

import secrets
import threading
from contextlib import asynccontextmanager
from pathlib import Path
from typing import Any

from dbos import DBOS
from fastapi import FastAPI, HTTPException
from fastapi.responses import FileResponse
from kubernetes.client.rest import ApiException

from dce.api import expand
from dce.config import settings
from dce.engine import executor, runs
from dce.engine.workflows import QUEUES
from dce.kube import controller, dagruns
from dce.kube.jobs import JobExecutor

DBOS(config={
    "name": "dce-driver",
    "system_database_url": settings.db_url,
    "max_executor_threads": settings.threads,  # each attempt in flight holds one while it is watched
})
executor.use(JobExecutor())


@asynccontextmanager
async def lifespan(_: FastAPI):
    DBOS.launch()  # <- recovers workflows that were mid-flight when the last driver died
    await DBOS.register_queue_async(QUEUES["cpu"], global_concurrency=settings.max_pods)
    await DBOS.register_queue_async(QUEUES["gpu"], global_concurrency=settings.max_gpu_pods)
    stop = threading.Event()
    controller.start(stop)
    yield
    stop.set()
    DBOS.destroy()


app = FastAPI(title="dce driver", lifespan=lifespan)


def _dagrun(name: str) -> dict[str, Any]:
    dr = dagruns.get(name)
    if dr is None:
        raise HTTPException(404, f"no DagRun {name!r}")
    return dr


@app.get("/healthz")
def healthz() -> dict[str, str]:
    return {"ok": "yes"}


@app.post("/runs", status_code=201)
def submit(manifest: dict[str, Any]) -> dict[str, Any]:
    """Create a DagRun from a DagRun manifest. A random suffix makes every submit a new run."""
    if manifest.get("kind") != "DagRun":
        raise HTTPException(422, f"expected a DagRun manifest ({dagruns.API_VERSION}, kind DagRun)")
    meta = manifest.get("metadata", {})
    base = meta.get("name") or meta.get("generateName", "").rstrip("-") or "run"
    name = f"{base[:40]}-{secrets.token_hex(2)}"
    try:  # validate now, so the CLI gets the error instead of a Failed DagRun
        dag = controller.dag_from({"metadata": {"name": name}, "spec": manifest.get("spec", {})})
    except ValueError as e:
        raise HTTPException(422, controller.error_text(e)) from None
    try:
        dagruns.create(name, manifest["spec"])
    except ApiException as e:
        raise HTTPException(e.status or 500, e.body) from None
    return {"run": name, "tasks": [t.name for t in expand(dag)]}


@app.get("/runs")
def list_runs() -> list[dict[str, Any]]:
    objects = sorted(dagruns.list_all(), key=lambda d: d["metadata"]["creationTimestamp"], reverse=True)
    return [{"run": d["metadata"]["name"], "created": d["metadata"]["creationTimestamp"],
             **{k: (d.get("status") or {}).get(k) for k in ("phase", "progress", "runId")}} for d in objects]


@app.get("/runs/{name}")
def run_status(name: str) -> dict[str, Any]:
    dr = _dagrun(name)
    v = runs.view(dagruns.run_id(dr))
    st = dr.get("status") or {}
    return v | {"run": name, "phase": v["phase"] or st.get("phase") or "Pending",
                "error": v["error"] or st.get("message")}


def _task_dir(name: str, task: str) -> Path:
    rel = runs.output_dir(dagruns.run_id(_dagrun(name)), task)
    if rel is None:
        raise HTTPException(404, f"{task} has no output (not succeeded yet?)")
    d = settings.driver_data / rel
    if not d.is_dir():
        raise HTTPException(404, f"{d} is not visible to the driver (data on another volume?)")
    return d


@app.get("/runs/{name}/tasks/{task}/files")
def task_files(name: str, task: str) -> list[dict[str, Any]]:
    d = _task_dir(name, task)
    return [{"name": str(p.relative_to(d)), "bytes": p.stat().st_size}
            for p in sorted(d.rglob("*")) if p.is_file()]


@app.get("/runs/{name}/tasks/{task}/files/{path:path}")
def task_file(name: str, task: str, path: str) -> FileResponse:
    d = _task_dir(name, task)
    p = (d / path).resolve()
    if not p.is_relative_to(d.resolve()) or not p.is_file():
        raise HTTPException(404, "no such file")
    return FileResponse(p)


@app.post("/runs/{name}/cancel")
def cancel(name: str) -> dict[str, str]:
    _dagrun(name)
    dagruns.patch(name, {"spec": {"cancel": True}})
    return {"run": name, "cancel": "requested"}


@app.post("/runs/{name}/resume")
def resume(name: str) -> dict[str, str]:
    _dagrun(name)
    dagruns.patch(name, {"spec": {"cancel": False}})
    return {"run": name, "resume": "requested"}
