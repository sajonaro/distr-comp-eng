"""DagRun objects (deploy/chart/crds/dagruns.yaml): the Kubernetes face of a run."""

from __future__ import annotations

import hashlib
from datetime import datetime, timezone
from typing import Any, Iterator

from kubernetes import watch
from kubernetes.client.rest import ApiException

from dce.config import settings
from dce.kube import client

GROUP, VERSION, PLURAL = "dce.dev", "v1alpha1", "dagruns"
API_VERSION = f"{GROUP}/{VERSION}"


def run_id_for(uid: str) -> str:
    """Short run id derived from the DagRun's uid: names Jobs and the DBOS workflow. A deleted
    and re-created DagRun of the same name gets a new uid, hence a fresh run."""
    return "r" + hashlib.sha1(uid.encode()).hexdigest()[:6]


def run_id(dr: dict[str, Any]) -> str:
    return run_id_for(dr["metadata"]["uid"])


def _args() -> tuple[str, str, str, str]:
    return GROUP, VERSION, settings.namespace, PLURAL


def list_all() -> list[dict[str, Any]]:
    return client.custom().list_namespaced_custom_object(*_args())["items"]


def changes(timeout_s: int) -> Iterator[str]:
    """Names of DagRuns as they are added, changed or deleted, for up to timeout_s seconds."""
    stream = watch.Watch().stream(client.custom().list_namespaced_custom_object, *_args(),
                                  timeout_seconds=timeout_s)
    for event in stream:
        yield event["object"]["metadata"]["name"]


def event(dr: dict[str, Any], reason: str, message: str, warning: bool = False) -> None:
    """A Kubernetes Event on the DagRun: its history in `kubectl describe dagrun`."""
    now = datetime.now(timezone.utc).isoformat()
    meta = dr["metadata"]
    client.core().create_namespaced_event(settings.namespace, {
        "metadata": {"generateName": f"{meta['name']}."},
        "involvedObject": {"apiVersion": API_VERSION, "kind": "DagRun", "name": meta["name"],
                           "namespace": settings.namespace, "uid": meta["uid"]},
        "reason": reason, "message": message[:1024], "type": "Warning" if warning else "Normal",
        "source": {"component": "dce-driver"}, "firstTimestamp": now, "lastTimestamp": now, "count": 1,
    })


def get(name: str) -> dict[str, Any] | None:
    try:
        return client.custom().get_namespaced_custom_object(*_args(), name)
    except ApiException as e:
        if e.status == 404:
            return None
        raise


def create(name: str, spec: dict[str, Any]) -> dict[str, Any]:
    body = {"apiVersion": API_VERSION, "kind": "DagRun", "metadata": {"name": name}, "spec": spec}
    return client.custom().create_namespaced_custom_object(*_args(), body)


def patch(name: str, body: dict[str, Any], status: bool = False) -> None:
    api = client.custom()
    fn = api.patch_namespaced_custom_object_status if status else api.patch_namespaced_custom_object
    try:
        fn(*_args(), name, body)
    except ApiException as e:
        if e.status != 404:  # deleted meanwhile: nothing to update
            raise


def gate(name: str) -> tuple[str, dict[str, Any] | None]:
    """May this run start pods now? ("ok", ownerReference to the DagRun), ("cancelled", None)
    while spec.cancel is set, or ("gone", None) once the DagRun is deleted or being deleted."""
    dr = get(name)
    if dr is None or dr["metadata"].get("deletionTimestamp"):
        return "gone", None
    if dr.get("spec", {}).get("cancel"):
        return "cancelled", None
    return "ok", {"apiVersion": API_VERSION, "kind": "DagRun", "name": name,
                  "uid": dr["metadata"]["uid"], "blockOwnerDeletion": False}
