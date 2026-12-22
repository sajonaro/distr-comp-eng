"""JobExecutor: runs each task attempt as one Kubernetes Job (implements engine.Executor).

Durability:
  * Job names are deterministic, f"{run}-{task}-a{attempt}". If the driver dies after
    creating a Job but before recording it, the replayed step gets 409 AlreadyExists and
    carries on with the same Job.
  * Nothing lives only in the driver: after a crash it re-reads Job status. Pods keep
    computing while the driver is down.
  * Every Job is owned by its DagRun, so deleting the DagRun makes the garbage collector
    delete its Jobs, even one created a moment later with the dead owner's uid.
  * Cancel (spec.cancel) is closed against the race with a check on both sides of
    create: see launch().
The pod itself is the task contract (dce.contract) plus resources, volumes and GPU placement.
"""

from __future__ import annotations

import time
from typing import Any

from kubernetes.client.rest import ApiException

from dce import contract
from dce.api import Task, Volume
from dce.config import settings
from dce.kube import client, dagruns

MANAGED = {"app.kubernetes.io/managed-by": "dce"}


def job_name(run_id: str, task: str, attempt: int) -> str:
    return f"{run_id}-{task}-a{attempt}"


# DCE_GPU keys -> pod spec fields, for clusters whose GPU nodes need them
GPU_PLACEMENT = {"node_selector": "nodeSelector", "tolerations": "tolerations", "runtime_class": "runtimeClassName"}


def _source(v: Volume) -> dict[str, Any]:
    if v.host_path:
        return {"hostPath": {"path": v.host_path, "type": "DirectoryOrCreate"}}
    return {"persistentVolumeClaim": {"claimName": v.claim}}


def _labels(run_id: str, t: Task, attempt: int) -> dict[str, str]:
    return MANAGED | {"dce/run": run_id, "dce/task": t.name, "dce/attempt": str(attempt), "dce/device": t.device}


def _resources(t: Task) -> dict[str, dict[str, str]]:
    """requests == limits: a task gets exactly what it asked for, and memory overuse becomes a
    visible OOMKilled instead of noisy neighbours. GPUs are extended resources: limits only."""
    req = {k: v for k, v in (("cpu", t.cpu), ("memory", t.memory)) if v}
    gpus = {settings.gpu["resource"]: str(t.gpus)} if t.device == "gpu" else {}
    return {"requests": req, "limits": req | gpus}


def _placement(t: Task) -> dict[str, Any]:
    if t.device != "gpu":
        return {}
    return {pod_key: settings.gpu[key] for key, pod_key in GPU_PLACEMENT.items() if settings.gpu.get(key)}


def _volumes(run_id: str, t: Task, attempt: int) -> tuple[list[dict[str, Any]], list[dict[str, Any]]]:
    """The data volume twice (all of it read-only, this attempt's directory writable), plus
    every cluster mount. The kubelet creates the subPath directory before the container starts."""
    volumes = [{"name": "data", **_source(t.data)}]
    mounts = [{"name": "data", "mountPath": contract.DATA, "readOnly": True},
              {"name": "data", "mountPath": contract.OUT, "subPath": contract.attempt_dir(run_id, t.name, attempt)}]
    for name, v in sorted(t.mounts.items()):
        volumes.append({"name": f"mnt-{name}", **_source(v)})
        mounts.append({"name": f"mnt-{name}", "mountPath": f"{contract.MOUNTS}/{name}", "readOnly": v.read_only})
    return volumes, mounts


def _container(run_id: str, t: Task, attempt: int, image: str, mounts: list[dict[str, Any]]) -> dict[str, Any]:
    env = contract.task_env(run_id=run_id, run_name=t.run_object or run_id, task=t.name, attempt=attempt,
                            device=t.device, params=t.params, inputs=t.inputs)
    return {"name": "task", "image": image, "imagePullPolicy": settings.pull_policy, "command": t.command,
            "env": [{"name": k, "value": v} for k, v in env.items()],
            "resources": _resources(t), "volumeMounts": mounts}


def job_manifest(run_id: str, t: Task, attempt: int, owner: dict[str, Any] | None = None) -> dict[str, Any]:
    if t.data is None:
        raise ValueError("no data volume: set cluster.data or the driver's DCE_DATA")
    image = settings.image(t.image)
    if image is None:
        raise ValueError(f"task {t.name}: no image (set the node's image, cluster.image or DCE_DEFAULT_IMAGE)")
    labels = _labels(run_id, t, attempt)
    volumes, mounts = _volumes(run_id, t, attempt)
    pod = {"restartPolicy": "Never", **_placement(t), "volumes": volumes,
           "containers": [_container(run_id, t, attempt, image, mounts)]}
    return {
        "apiVersion": "batch/v1", "kind": "Job",
        "metadata": {"name": job_name(run_id, t.name, attempt), "labels": labels,
                     "ownerReferences": [owner] if owner else []},
        "spec": {
            "backoffLimit": 0,                     # one pod per Job: DBOS decides on retries
            "activeDeadlineSeconds": t.timeout_s,  # counts Pending time too
            "ttlSecondsAfterFinished": settings.job_ttl_s,
            "template": {"metadata": {"labels": labels}, "spec": pod},
        },
    }


def _pod_failure(job: str) -> dict[str, Any]:
    """Why did the pod die? Exit code / OOMKilled / Evicted, plus the log tail."""
    core = client.core()
    pods = core.list_namespaced_pod(settings.namespace, label_selector=f"job-name={job}").items
    if not pods:
        return {"pod": None}
    pod = max(pods, key=lambda p: p.metadata.creation_timestamp)
    info: dict[str, Any] = {"pod": pod.metadata.name, "pod_phase": pod.status.phase,
                            "pod_reason": pod.status.reason}
    for cs in pod.status.container_statuses or []:
        term = cs.state.terminated or (cs.last_state.terminated if cs.last_state else None)
        if term:
            info |= {"exit_code": term.exit_code, "container_reason": term.reason}
    try:
        logs = core.read_namespaced_pod_log(pod.metadata.name, settings.namespace, tail_lines=8)
        info["log_tail"] = logs.splitlines()[-8:]
    except ApiException:
        pass
    return info


def job_outcome(job: str) -> dict[str, Any] | None:
    """None while running; otherwise a dict describing how the attempt ended."""
    try:
        j = client.batch().read_namespaced_job_status(job, settings.namespace)
    except ApiException as e:
        if e.status == 404:
            return {"phase": "failed", "reason": "JobDeleted",
                    "message": "job disappeared (deleted by someone?)"}
        raise
    st = j.status
    times = {
        "started": st.start_time.isoformat() if st.start_time else None,
        "finished": st.completion_time.isoformat() if st.completion_time else None,
        "pods_failed": st.failed or 0,
    }
    for c in st.conditions or []:
        if c.status != "True":
            continue
        if c.type == "Complete":
            return {"phase": "succeeded", **times}
        if c.type == "Failed":  # BackoffLimitExceeded, DeadlineExceeded, PodFailurePolicy...
            return {"phase": "failed", "reason": c.reason, "message": c.message,
                    **times, **_pod_failure(job)}
    return None


class JobExecutor:
    """engine.Executor on Kubernetes: one Job per attempt, owned by the run's DagRun."""

    def launch(self, run_id: str, task: Task, attempt: int) -> dict[str, str]:
        """Checked on both sides of create. Cancel sets spec.cancel (A), then deletes the run's
        Jobs (B). If A lands before our second check we delete our own Job; if after, our Job
        already existed when B ran, so B deletes it. Either way no Job survives."""
        state, owner = dagruns.gate(task.run_object)
        if owner is None:
            return {"blocked": state}
        manifest = job_manifest(run_id, task, attempt, owner)
        name = manifest["metadata"]["name"]
        try:
            client.batch().create_namespaced_job(settings.namespace, manifest)
        except ApiException as e:
            if e.status != 409:  # 409: created before a crash, adopt it
                raise
        state, _ = dagruns.gate(task.run_object)
        if state != "ok":
            self._delete(name)
            return {"blocked": state}
        return {"job": name}

    def wait(self, job: str) -> dict[str, Any]:
        while (outcome := job_outcome(job)) is None:
            time.sleep(settings.poll_s)
        return outcome

    def stop_run(self, run_id: str) -> None:
        client.batch().delete_collection_namespaced_job(
            settings.namespace, label_selector=f"dce/run={run_id}", propagation_policy="Background")

    @staticmethod
    def _delete(job: str) -> None:
        try:
            client.batch().delete_namespaced_job(job, settings.namespace, propagation_policy="Background")
        except ApiException as e:
            if e.status != 404:
                raise
