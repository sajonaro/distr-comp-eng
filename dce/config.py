"""Driver settings: read once from the environment, in one place.

    DCE_NAMESPACE        namespace of DagRuns and Jobs                     (dce)
    DCE_DB_URL           DBOS system database (Postgres)                   (postgresql://dce:dce@localhost:5432/dce)
    DCE_DATA             default data volume, JSON Volume                  (none: DagRuns must set cluster.data)
    DCE_DRIVER_DATA      where the driver sees that volume, to serve files (/dce/data)
    DCE_DEFAULT_IMAGE    image for nodes that set none                     (none: nodes or cluster.image must)
    DCE_IMAGE_REWRITE    JSON {prefix: replacement}, e.g. local image names -> a registry
    DCE_PULL_POLICY      imagePullPolicy of task pods                      (IfNotPresent)
    DCE_GPU              JSON: resource, node_selector, tolerations, runtime_class
    DCE_MAX_PODS         dce-cpu queue size, across all runs               (8)
    DCE_MAX_GPU_PODS     dce-gpu queue size, across all runs               (1)
    DCE_POLL_S           how often a running Job is checked                (2)
    DCE_RESYNC_S         how often every unfinished DagRun is reconciled   (5)
    DCE_JOB_TTL_S        how long finished Jobs (and their logs) are kept  (3600)
    DCE_THREADS          DBOS executor threads: one per attempt in flight  (256)
"""

from __future__ import annotations

import json
import os
from dataclasses import dataclass, field, fields
from pathlib import Path
from typing import Any, Callable, Mapping

from dce.api import Volume


def _setting(default: Any, parse: Callable[[str], Any] = str) -> Any:
    """A field read from DCE_<NAME> with `parse`, else `default`."""
    factory = (lambda: dict(default)) if isinstance(default, dict) else (lambda: default)
    return field(default_factory=factory, metadata={"parse": parse})


def _json(s: str) -> Any:
    return json.loads(s) if s else {}


GPU = {"resource": "nvidia.com/gpu"}


def _volume(s: str) -> Volume | None:
    return Volume.model_validate_json(s) if s else None


@dataclass
class Settings:
    namespace: str = _setting("dce")
    db_url: str = _setting("postgresql://dce:dce@localhost:5432/dce")
    data: Volume | None = _setting(None, _volume)
    driver_data: Path = _setting(Path("/dce/data"), Path)
    default_image: str | None = _setting(None, lambda s: s or None)
    image_rewrite: dict[str, str] = _setting({}, _json)
    pull_policy: str = _setting("IfNotPresent")
    gpu: dict[str, Any] = _setting(GPU, lambda s: GPU | _json(s))
    max_pods: int = _setting(8, int)
    max_gpu_pods: int = _setting(1, int)
    poll_s: float = _setting(2.0, float)
    resync_s: float = _setting(5.0, float)
    job_ttl_s: int = _setting(3600, int)
    threads: int = _setting(256, int)

    @classmethod
    def from_env(cls, env: Mapping[str, str] = os.environ) -> "Settings":
        s = cls()
        for f in fields(cls):
            raw = env.get(f"DCE_{f.name.upper()}")
            if raw is not None:
                setattr(s, f.name, f.metadata["parse"](raw))
        return s

    def image(self, image: str | None) -> str | None:
        """The image a pod actually runs: the node's or the default, after rewrites."""
        image = image or self.default_image
        prefix = next((p for p in self.image_rewrite if image and image.startswith(p)), None)
        return self.image_rewrite[prefix] + image[len(prefix):] if prefix else image


settings = Settings.from_env()
