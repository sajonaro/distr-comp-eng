"""What the engine needs from whatever runs task attempts.

The DBOS workflows (engine/workflows.py) decide what runs and when, and retry; an
Executor actually runs one attempt somewhere. dce.kube.jobs.JobExecutor runs each
attempt as a Kubernetes Job. Another backend (local processes, a warm pod pool, a
batch service) implements these three methods and changes nothing else.

Both calls must be idempotent for the same (run_id, task, attempt): after a driver
crash the workflow replays and calls them again.
"""

from __future__ import annotations

from typing import Any, Protocol

from dce.api import Task


class Executor(Protocol):
    def launch(self, run_id: str, task: Task, attempt: int) -> dict[str, str]:
        """Start one attempt. Returns {"job": handle}, or {"blocked": "cancelled"} while the
        run is cancelled (the engine waits and asks again), or {"blocked": "gone"} once the
        run no longer exists (the engine gives up)."""

    def wait(self, job: str) -> dict[str, Any]:
        """Block until the attempt ends: {"phase": "succeeded" | "failed", ...details}.
        Details (reason, exit_code, log_tail...) are shown to users as they are."""

    def stop_run(self, run_id: str) -> None:
        """Stop every attempt of a run that is still going (cancel)."""


_current: Executor | None = None


def use(executor: Executor) -> None:
    global _current
    _current = executor


def current() -> Executor:
    if _current is None:
        raise RuntimeError("no executor configured: call dce.engine.executor.use(...) at startup")
    return _current
