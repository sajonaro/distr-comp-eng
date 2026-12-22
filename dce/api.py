"""The DAG model: the spec of a DagRun, and its expansion into concrete tasks.

    cluster:
      image: my-team/models:1.4            # default image for every node
      max_parallel: 4                      # tasks of this run in flight at once
      defaults: {cpu: 500m, memory: 512Mi, retries: 2, timeout_s: 600}
      data: {host_path: /dce-data}         # where task outputs live (or {claim: my-rwx-pvc})
      mounts:                              # extra volumes at /dce/mnt/<name>, read-only
        share: {claim: windows-share}      #   e.g. an SMB share through the SMB CSI driver
    nodes:
      - name: load
        image: busybox:1.36
        command: 'cp /dce/mnt/share/portfolio.json "$DCE_OUT/"'
      - name: sim
        command: [dce-task, models.sim:run]   # any image, any language
        deps: [load]
        fan_out: 8                         # -> sim-0 .. sim-7
        device: gpu                        # GPU node + GPU queue, env DCE_DEVICE=gpu

A task is a container; its whole contract is files plus an exit code (dce/contract.py).
`expand()` turns a spec into the flat, topologically ordered list of tasks the driver runs.
"""

from __future__ import annotations

import re
from typing import Any, Literal

from pydantic import BaseModel, Field, field_validator, model_validator

NAME_RE = re.compile(r"^[a-z0-9]([a-z0-9-]{0,30}[a-z0-9])?$")

Device = Literal["cpu", "gpu"]


class Volume(BaseModel):
    """A node directory (host_path) or a PersistentVolumeClaim (claim): NFS, SMB, CephFS, EBS..."""

    host_path: str | None = None
    claim: str | None = None
    read_only: bool = True  # ignored for `data`: tasks always write their own output dir

    @model_validator(mode="after")
    def _one(self) -> "Volume":
        if (self.host_path is None) == (self.claim is None):
            raise ValueError("a volume needs exactly one of host_path or claim")
        return self


class Defaults(BaseModel):
    cpu: str | None = None
    memory: str | None = None
    retries: int = 2
    timeout_s: int = 600
    backoff_s: float = 2.0


class Cluster(BaseModel):
    image: str | None = None  # None -> each node sets its own (or the driver's DCE_DEFAULT_IMAGE)
    max_parallel: int = Field(default=4, ge=1)
    defaults: Defaults = Defaults()
    data: Volume | None = None  # None -> the driver's default (env DCE_DATA)
    mounts: dict[str, Volume] = {}

    @field_validator("mounts")
    @classmethod
    def _names(cls, v: dict[str, Volume]) -> dict[str, Volume]:
        for name in v:
            if not NAME_RE.match(name):
                raise ValueError(f"mount name {name!r} must be lowercase alnum/dash")
        return v


class NodeSpec(BaseModel):
    name: str
    command: list[str] | str  # a string runs through `sh -c`
    image: str | None = None
    deps: list[str] = []
    params: dict[str, Any] = {}
    fan_out: int | None = Field(default=None, ge=1, le=256)
    device: Device = "cpu"
    gpus: int = Field(default=1, ge=1)  # only used when device == gpu
    cpu: str | None = None
    memory: str | None = None
    retries: int | None = None
    timeout_s: int | None = None

    @field_validator("name")
    @classmethod
    def _name(cls, v: str) -> str:
        if not NAME_RE.match(v):
            raise ValueError(f"node name {v!r} must be lowercase alnum/dash, <= 32 chars")
        return v


class DagSpec(BaseModel):
    name: str
    cluster: Cluster = Cluster()
    nodes: list[NodeSpec]

    @model_validator(mode="after")
    def _check(self) -> "DagSpec":
        names = [n.name for n in self.nodes]
        if len(set(names)) != len(names):
            raise ValueError("duplicate node names")
        known = set(names)
        for n in self.nodes:
            for d in n.deps:
                if d not in known:
                    raise ValueError(f"node {n.name!r} depends on unknown node {d!r}")
        expand(self)  # raises on cycles
        return self


class Task(BaseModel):
    """A concrete unit after fan-out expansion. One Task = one k8s Job per attempt."""

    name: str
    image: str | None
    command: list[str]
    deps: list[str]
    params: dict[str, Any]
    device: Device
    gpus: int
    cpu: str | None
    memory: str | None
    retries: int
    timeout_s: int
    backoff_s: float
    data: Volume | None
    mounts: dict[str, Volume]
    # Filled in by the scheduler when the task becomes ready: upstream task -> the output dir
    # (relative to the data volume) of that task's attempt that succeeded.
    inputs: dict[str, str] = {}
    run_object: str = ""  # name of the owning DagRun, set by the scheduler


def expand(spec: DagSpec) -> list[Task]:
    """Expand fan-outs and return tasks in a topological order."""
    shards: dict[str, list[str]] = {
        n.name: [f"{n.name}-{i}" for i in range(n.fan_out)] if n.fan_out else [n.name]
        for n in spec.nodes
    }
    c, d = spec.cluster, spec.cluster.defaults
    tasks: dict[str, Task] = {}
    for n in spec.nodes:
        deps = [s for dep in n.deps for s in shards[dep]]
        command = ["sh", "-c", n.command] if isinstance(n.command, str) else n.command
        for i, tname in enumerate(shards[n.name]):
            params = dict(n.params)
            if n.fan_out:
                params |= {"shard": i, "shards": n.fan_out}
            tasks[tname] = Task(
                name=tname, image=n.image or c.image, command=command, deps=deps, params=params,
                device=n.device, gpus=n.gpus,
                cpu=n.cpu or d.cpu, memory=n.memory or d.memory,
                retries=d.retries if n.retries is None else n.retries,
                timeout_s=n.timeout_s or d.timeout_s, backoff_s=d.backoff_s,
                data=c.data, mounts=c.mounts,
            )
    return _toposort(tasks)


def _toposort(tasks: dict[str, Task]) -> list[Task]:
    order: list[Task] = []
    state: dict[str, int] = {}  # 1 = visiting, 2 = done

    def visit(name: str, path: list[str]) -> None:
        if state.get(name) == 2:
            return
        if state.get(name) == 1:
            raise ValueError("cycle: " + " -> ".join(path + [name]))
        state[name] = 1
        for dep in tasks[name].deps:
            visit(dep, path + [name])
        state[name] = 2
        order.append(tasks[name])

    for name in tasks:
        visit(name, [])
    return order
