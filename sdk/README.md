# DCE SDKs

A DCE step is any program that honours the task contract ([dce/contract.py](../dce/contract.py)):
read params and input directories from environment variables, write into `$DCE_OUT`, exit 0.
No SDK is required; each of these only makes that short in its language.

| | package | run a step | read | write |
|---|---|---|---|---|
| **Python** | [python/](python/) `dce-sdk` | `command: [dce-task, pkg.module:fn]`, `def fn(ctx)` | `ctx.read("years")`, `ctx.read_all(...)`, `ctx.read_json(...)` | `ctx.write(...)`, `ctx.write_json(...)`, `ctx.path(...)` |
| **Go** | [go/](go/) `go get github.com/sajonaro/distr-comp-eng/sdk/go@v0.1.0` | `func main() { dce.Run(fn) }`, `fn(ctx *dce.Ctx) error` | `ctx.ReadArrow(...)`, `ctx.ReadArrowAll(...)`, `ctx.ReadJSON(...)` | `ctx.WriteArrow(...)`, `ctx.WriteJSON(...)`, `ctx.Path(...)` |
| **C#, F#** | [dotnet/](dotnet/) `Dce.Sdk` | `return DceTask.Run(ctx => ...)` from `Main` | `ctx.ReadArrow(...)`, `ctx.ReadArrowAll(...)`, `ctx.ReadJson<T>(...)` | `ctx.WriteArrow(...)`, `ctx.WriteJson(...)`, `ctx.PathFor(...)` |

All three give the same `Ctx`: run id and name, task, attempt, device, params (`Param`/`ParamOr`),
inputs in dependency order (`Input(dep)`, `Find`, `FindAll` for a fan-in), the output directory,
and a log line prefixed with run, task, attempt and elapsed time. An exception or error from
your function becomes exit code 1: a failed attempt, which DCE may retry.

Data is Apache Arrow IPC (`<key>.arrow`), which every language reads; small results are JSON
(`<key>.json`, snake_case). That is why a Go step can feed a Python one: see
[apps/actuarial/simulate-go](../apps/actuarial/simulate-go/main.go), which uses the Go SDK.

## Staying in step with the contract

[contract.json](contract.json) is the exact environment the driver gives one attempt, generated
from `dce/contract.py` (`uv run python dce/tests/contract_fixture.py`). The Python tests fail if it
is stale, and the Go and C# tests parse it, so no SDK can drift from the driver.

```bash
make test        # Python SDK (and the fixture check)
make test-sdks   # Go (needs Go) and C# (runs in the .NET SDK container)
```
