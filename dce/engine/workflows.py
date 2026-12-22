"""The control plane: DBOS workflows checkpointed in Postgres.

    run_dag(run_id)                      parent workflow, one per DagRun
      ├─ enqueue run_task(run:prepare)   child workflows on the "dce-cpu" or "dce-gpu" queue
      ├─ recv("task-done") ...           children message the parent when they finish
      └─ enqueue run_task(run:simulate-0) ...

    run_task(run:simulate-0)             one per concrete task
      attempt 1: launch ─ wait ─ failed? durable sleep (backoff)
      attempt 2: launch ─ wait ─ succeeded -> return the attempt's output directory

Every step (launch, wait) and every message and sleep is recorded in Postgres. Kill the
driver at any point: on restart DBOS replays each workflow, returns recorded results instead
of re-running steps, and carries on from the first step that did not finish. Attempts keep
running meanwhile. Data never passes through here: a task writes files into its attempt's
directory, and the scheduler hands that directory to downstream tasks.

Parallelism is capped twice: cluster.max_parallel per run (here), and per device across all
runs by the queues' global concurrency (DCE_MAX_PODS, DCE_MAX_GPU_PODS).
"""

from __future__ import annotations

from typing import Any, Callable

from dbos import DBOS, SetWorkflowID

from dce import contract
from dce.api import DagSpec, Task, expand
from dce.engine import executor

QUEUES = {"cpu": "dce-cpu", "gpu": "dce-gpu"}
DONE_TOPIC = "task-done"
PAUSE_S = 5.0          # how often a task of a cancelled run checks whether it was resumed
SAFETY_NET_S = 60      # without a task-done message for this long, ask the children directly
FINISHED = {"SUCCESS", "ERROR", "CANCELLED", "MAX_RECOVERY_ATTEMPTS_EXCEEDED"}


class TaskFailed(RuntimeError):
    pass


class TaskCancelled(RuntimeError):
    pass


class DagFailed(RuntimeError):
    pass


def task_wf_id(run_id: str, task: str) -> str:
    return f"{run_id}:{task}"


# --------------------------------------------------------------------------- steps
# Step retries cover a flaky backend (API server hiccups), not a failing task: a task failure
# is a normal return value ({"phase": "failed", ...}) that run_task reasons about.


@DBOS.step(retries_allowed=True, max_attempts=5, interval_seconds=1.0)
def launch(run_id: str, task: dict[str, Any], attempt: int) -> dict[str, str]:
    """{"job": handle} or {"blocked": "cancelled" | "gone"}: see Executor.launch."""
    return executor.current().launch(run_id, Task.model_validate(task), attempt)


@DBOS.step(retries_allowed=True, max_attempts=10, interval_seconds=2.0)
def wait(job: str) -> dict[str, Any]:
    return executor.current().wait(job)


@DBOS.step()
def finished_children(run_id: str, tasks: list[str]) -> list[dict[str, Any]]:
    """Safety net for a lost task-done message: ask each child workflow directly."""
    done = []
    for t in tasks:
        handle = DBOS.retrieve_workflow(task_wf_id(run_id, t))
        status = handle.get_status().status
        if status in FINISHED:
            ok = status == "SUCCESS"
            done.append({"task": t, "ok": ok, "dir": handle.get_result()["dir"] if ok else None,
                         "error": None if ok else status})
    return done


# --------------------------------------------------------------------------- task


def _launch_when_allowed(run_id: str, t: Task, attempt: int, publish: Callable[[str], None]) -> str:
    """Start the attempt. While the run is cancelled, wait (durably) instead of failing, so a
    resume carries on with this very attempt. Raises TaskCancelled once the run is deleted."""
    while True:
        launched = launch(run_id, t.model_dump(), attempt)
        if "job" in launched:
            return launched["job"]
        if launched["blocked"] == "gone":
            raise TaskCancelled(f"{t.name}: run deleted")
        publish("paused")
        DBOS.sleep(PAUSE_S)


@DBOS.workflow()
def run_task(run_id: str, task: dict[str, Any], parent_id: str) -> dict[str, Any]:
    t = Task.model_validate(task)
    attempts: list[dict[str, Any]] = []
    result: dict[str, Any] = {"task": t.name, "ok": False, "dir": None, "error": None}

    def publish(phase: str) -> None:
        DBOS.set_event("state", {"phase": phase, "attempts": attempts, "dir": result["dir"]})

    try:
        for attempt in range(1, t.retries + 2):
            job = _launch_when_allowed(run_id, t, attempt, publish)
            attempts.append({"attempt": attempt, "job": job, "phase": "running"})
            publish("running")
            attempts[-1] |= wait(job)
            if attempts[-1]["phase"] == "succeeded":
                result |= {"ok": True, "dir": contract.attempt_dir(run_id, t.name, attempt)}
                publish("succeeded")
                return {"task": t.name, "attempts": attempt, "job": job, "dir": result["dir"]}
            DBOS.logger.warning(f"{job} failed: {attempts[-1].get('reason')} {attempts[-1].get('container_reason')}")
            if attempt <= t.retries:
                publish("backoff")
                DBOS.sleep(t.backoff_s * 2 ** (attempt - 1))  # durable: survives restarts
        result["error"] = f"{t.name}: gave up after {len(attempts)} attempt(s)"
        publish("failed")
        raise TaskFailed(result["error"])
    except TaskCancelled as e:
        result["error"] = str(e)
        publish("cancelled")
        raise
    finally:
        # Tell the scheduler, success or not. Recorded like a step: sent exactly once.
        DBOS.send(parent_id, result, topic=DONE_TOPIC)


# --------------------------------------------------------------------------- dag


class Schedule:
    """run_dag's bookkeeping: which tasks are pending, running, done, and where outputs are.
    Plain data, rebuilt deterministically on replay from the recorded messages."""

    def __init__(self, tasks: list[Task], max_parallel: int):
        self.tasks = {t.name: t for t in tasks}
        self.state = {name: "pending" for name in self.tasks}
        self.outputs: dict[str, str] = {}   # task -> output dir of its successful attempt
        self.failed: list[str] = []
        self.max_parallel = max_parallel

    @property
    def running(self) -> list[str]:
        return sorted(n for n, s in self.state.items() if s == "running")

    def ready(self) -> list[Task]:
        """Tasks whose dependencies all succeeded, up to max_parallel in flight. None once a
        task failed: the run fails fast."""
        if self.failed:
            return []
        ready = [t for n, t in self.tasks.items()
                 if self.state[n] == "pending" and all(self.state[d] == "succeeded" for d in t.deps)]
        return ready[: max(0, self.max_parallel - len(self.running))]

    def start(self, name: str) -> None:
        self.state[name] = "running"

    def finish(self, msg: dict[str, Any]) -> None:
        if self.state.get(msg["task"]) != "running":
            return  # duplicate: message and safety net both reported it
        self.state[msg["task"]] = "succeeded" if msg["ok"] else "failed"
        if msg["ok"]:
            self.outputs[msg["task"]] = msg["dir"]
        else:
            self.failed.append(msg["task"])

    def skip_pending(self) -> None:
        self.state = {n: "skipped" if s == "pending" else s for n, s in self.state.items()}

    def sinks(self) -> list[str]:
        return [n for n in self.tasks if not any(n in t.deps for t in self.tasks.values())]

    def view(self, name: str) -> dict[str, Any]:
        return {"name": name, "tasks": self.state,
                "deps": {n: t.deps for n, t in self.tasks.items()},
                "devices": {n: t.device for n, t in self.tasks.items()}}


def _messages(run_id: str, running: list[str]) -> list[dict[str, Any]]:
    msg = DBOS.recv(DONE_TOPIC, timeout_seconds=SAFETY_NET_S)
    return [msg] if msg else finished_children(run_id, running)


@DBOS.workflow()
def run_dag(run_id: str, spec: dict[str, Any], run_object: str) -> dict[str, Any]:
    """run_object: the name users know the run by (for Kubernetes, the DagRun)."""
    dag = DagSpec.model_validate(spec)
    s = Schedule(expand(dag), dag.cluster.max_parallel)
    queues = {device: DBOS.retrieve_queue(q) for device, q in QUEUES.items()}

    while True:
        for t in s.ready():
            ready = t.model_copy(update={"inputs": {d: s.outputs[d] for d in t.deps}, "run_object": run_object})
            with SetWorkflowID(task_wf_id(run_id, t.name)):
                queues[t.device].enqueue(run_task, run_id, ready.model_dump(), run_id)
            s.start(t.name)
        DBOS.set_event("dag", s.view(dag.name))
        if not s.running:
            break
        for msg in _messages(run_id, s.running):
            s.finish(msg)

    if s.failed:
        s.skip_pending()
        DBOS.set_event("dag", s.view(dag.name))
        raise DagFailed(f"failed tasks: {s.failed}")
    return {"name": dag.name, "tasks": len(s.tasks), "sinks": s.sinks(), "outputs": s.outputs}
