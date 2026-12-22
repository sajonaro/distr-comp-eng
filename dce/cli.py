"""dce: the command line for DCE. Runs are DagRun objects, so kubectl works too
(`kubectl create -f dagrun.yaml`, `kubectl get dagruns`); this adds following a run and
fetching its output files, which kubectl can't.

    dce run dagrun.yaml            submit, follow, then download the results to ./results/<run>/
    dce submit dagrun.yaml         submit only; prints the run name
    dce ls                         runs, newest first
    dce status RUN | dce watch RUN every task, attempts, failures
    dce get RUN [TASK]             download a task's files (default: the final tasks')
    dce files RUN TASK | dce cat RUN TASK FILE
    dce cancel RUN | dce resume RUN

The driver's address comes from DCE_URL (default http://localhost:18080, the kind setup).
"""

from __future__ import annotations

import argparse
import json
import os
import sys
import time
import urllib.error
import urllib.request
from pathlib import Path
from typing import Any

import yaml

URL = os.environ.get("DCE_URL", "http://localhost:18080")
POLL_S = 2  # how often follow / watch ask the driver
TERMINAL = {"Succeeded", "Failed", "Cancelled"}
ICON = {"pending": "·", "running": "▶", "backoff": "↻", "succeeded": "✔", "failed": "✘", "skipped": "-",
        "cancelled": "⊘", "paused": "‖"}


def call(method: str, path: str, body: Any = None, raw: bool = False) -> Any:
    req = urllib.request.Request(
        URL + path, method=method,
        data=json.dumps(body).encode() if body is not None else None,
        headers={"content-type": "application/json"})
    try:
        with urllib.request.urlopen(req, timeout=60) as r:
            return r.read() if raw else json.load(r)
    except urllib.error.HTTPError as e:
        sys.exit(f"{e.code}: {e.read().decode()}")
    except urllib.error.URLError as e:
        sys.exit(f"cannot reach the DCE driver at {URL} ({e.reason}); set DCE_URL")


def submit(path: str) -> dict[str, Any]:
    with open(path) as f:
        r = call("POST", "/runs", yaml.safe_load(f))
    print(f"submitted {r['run']}: {len(r['tasks'])} tasks")
    return r


def phase_of(t: dict[str, Any]) -> str:
    return t.get("phase", t["state"])


def render(run: dict[str, Any]) -> str:
    out = [f"run {run['run']}  ({run['run_id']})  [{run['phase']}]"]
    for name, t in run["tasks"].items():
        phase, atts = phase_of(t), t.get("attempts", [])
        line = f"  {ICON.get(phase, '?')} {name:<12} {t.get('device', 'cpu'):<4} {phase:<10}"
        if atts:
            last = atts[-1]
            line += f" attempt {last['attempt']}  job {last['job']}"
            fails = [a for a in atts if a.get("phase") == "failed"]
            if fails:
                f = fails[-1]
                line += f"   (last failure: {f.get('container_reason') or f.get('reason')}, exit {f.get('exit_code')})"
        out.append(line)
    if run.get("error"):
        out.append(f"  error: {run['error']}")
    return "\n".join(out)


def follow(name: str) -> dict[str, Any]:
    """One line whenever something changes, until the run ends."""
    t0, last = time.time(), None
    while True:
        run = call("GET", f"/runs/{name}")
        phases = {n: phase_of(t) for n, t in run["tasks"].items()}
        done = sum(p == "succeeded" for p in phases.values())
        active = [n for n, p in phases.items() if p in ("running", "backoff", "paused")]
        retries = [n for n, t in run["tasks"].items() if len(t.get("attempts", [])) > 1]
        line = (f"{run['phase']:<9} {done}/{len(phases) or '?'} done"
                + (f"   running: {_short(active)}" if active else "")
                + (f"   retried: {_short(retries)}" if retries else ""))
        if line != last:
            print(f"[{time.time() - t0:5.0f}s] {line}", flush=True)
            last = line
        if run["phase"] in TERMINAL:
            return run
        time.sleep(POLL_S)


def _short(names: list[str], n: int = 6) -> str:
    return " ".join(names[:n]) + (f" +{len(names) - n}" if len(names) > n else "")


def explain_failure(run: dict[str, Any]) -> None:
    print(f"\nrun {run['run']} {run['phase']}: {run.get('error') or ''}")
    for name, t in run["tasks"].items():
        if phase_of(t) != "failed":
            continue
        f = (t.get("attempts") or [{}])[-1]
        print(f"  ✘ {name}: {f.get('container_reason') or f.get('reason')}, exit {f.get('exit_code')}, "
              f"{len(t.get('attempts', []))} attempt(s)")
        for log in f.get("log_tail") or []:
            print(f"      | {log}")
    print(f"details: dce status {run['run']}")


def download(name: str, task: str, out: Path) -> list[Path]:
    """Save every output file of one task under out/; print the small text ones."""
    saved = []
    for f in call("GET", f"/runs/{name}/tasks/{task}/files"):
        data = call("GET", f"/runs/{name}/tasks/{task}/files/{f['name']}", raw=True)
        p = out / f["name"]
        p.parent.mkdir(parents=True, exist_ok=True)
        p.write_bytes(data)
        saved.append(p)
        if p.suffix in (".txt", ".md") and len(data) <= 16 * 1024:
            print(f"\n{data.decode().rstrip()}")
    return saved


def sinks(run: dict[str, Any]) -> list[str]:
    return (run.get("result") or {}).get("sinks", [])


# ------------------------------------------------------------------------------ commands


def cmd_run(a: argparse.Namespace) -> None:
    name = submit(a.file)["run"]
    run = follow(name)
    if run["phase"] != "Succeeded":
        explain_failure(run)
        sys.exit(1)
    files = [f for s in sinks(run) for f in download(name, s, Path(a.out) / name)]
    print(f"\nresults: {', '.join(map(str, files)) or '(the final tasks wrote no files)'}")


def cmd_ls(a: argparse.Namespace) -> None:
    for x in call("GET", "/runs"):
        print(f"{x['run']:<28} {x['phase'] or '-':<10} {x['progress'] or '':<7} {x['created']}")


def cmd_watch(a: argparse.Namespace) -> None:
    while (run := call("GET", f"/runs/{a.run}"))["phase"] not in TERMINAL:
        print("\033[2J\033[H" + render(run), flush=True)
        time.sleep(POLL_S)
    print("\033[2J\033[H" + render(run))


def cmd_get(a: argparse.Namespace) -> None:
    for task in [a.task] if a.task else sinks(call("GET", f"/runs/{a.run}")):
        for f in download(a.run, task, Path(a.out) / a.run):
            print(f)


def cmd_files(a: argparse.Namespace) -> None:
    for f in call("GET", f"/runs/{a.run}/tasks/{a.task}/files"):
        print(f"{f['bytes']:>14,}  {f['name']}")


COMMANDS = {
    "run": (cmd_run, "submit, follow, download the final tasks' files", ["file", "--out"]),
    "submit": (lambda a: submit(a.file), "submit only; prints the run name", ["file"]),
    "ls": (cmd_ls, "runs, newest first", []),
    "status": (lambda a: print(render(call("GET", f"/runs/{a.run}"))), "every task, attempts, failures", ["run"]),
    "watch": (cmd_watch, "status, refreshed until the run ends", ["run"]),
    "get": (cmd_get, "download a task's files (default: the final tasks')", ["run", "task?", "--out"]),
    "files": (cmd_files, "list a task's output files", ["run", "task"]),
    "cat": (lambda a: sys.stdout.buffer.write(call("GET", f"/runs/{a.run}/tasks/{a.task}/files/{a.file}", raw=True)),
            "print one output file", ["run", "task", "file"]),
    "cancel": (lambda a: print(call("POST", f"/runs/{a.run}/cancel")), "cancel a run", ["run"]),
    "resume": (lambda a: print(call("POST", f"/runs/{a.run}/resume")), "resume a cancelled run", ["run"]),
}


def parser() -> argparse.ArgumentParser:
    p = argparse.ArgumentParser(prog="dce", description="DCE command line (driver: $DCE_URL)")
    sub = p.add_subparsers(dest="cmd", required=True)
    for name, (fn, help_, args) in COMMANDS.items():
        c = sub.add_parser(name, help=help_)
        c.set_defaults(fn=fn)
        for arg in args:
            if arg == "--out":
                c.add_argument("--out", default="results", help="where files go (default ./results/<run>/)")
            else:
                c.add_argument(arg.rstrip("?"), nargs="?" if arg.endswith("?") else None)
    return p


def main() -> None:
    a = parser().parse_args()
    a.fn(a)


if __name__ == "__main__":
    main()
