# dce: a lean distributed calculation engine

DCE runs a calculation as a set of steps on Kubernetes. Each step is a container, in any language;
independent steps run in parallel pods; data moves between steps as files. A **driver** schedules
the steps, retries the ones that fail and survives its own crashes, because every decision it
makes is checkpointed in Postgres through [DBOS](https://docs.dbos.dev).

Since 0.2 the driver and the `dce` CLI are Go: one static binary each. Steps stay in any language.

DCE knows nothing about the domain of a calculation: a step reads files and writes files. The
example in this repo is one such calculation, an actuary's model defined in Excel (assumptions in
`model.xlsx`, history in CSV files, on a Windows share) turned into a Solvency II-style capital
figure from 400,000 simulated years, with the results written back as `results.xlsx`.

## Example: a model defined in Excel files

![how to use](apps/actuarial/e2e/how-to-use.svg)

```bash
make up            # kind cluster, images, the "Windows share" (Samba), DCE
make e2e           # copy the example inputs to the share, run, download results.xlsx
make e2e GO=1      # the same run with the simulation written in Go
```

The example's pipeline has three steps, and each is a step for a reason:

| step | does | why it is a separate step |
|---|---|---|
| **prepare** | reads `model.xlsx` and the CSVs, fits what the workbook leaves blank | runs once; its fitted parameters can be checked before anything is simulated |
| **simulate** × 8 | 50,000 years each | the years are independent: 8 pods compute them at the same time |
| **report** | risk measures, exceedance curve, `results.xlsx`, copy to the share | it needs every simulated year |

The walkthrough from the actuary's side is [apps/actuarial/e2e/README.md](apps/actuarial/e2e/README.md).

## Components

![components](docs/diagrams/components.svg)

| part | what it is | where |
|---|---|---|
| **DagRun** | a run, as a Kubernetes object: `kubectl create`, `get`, `describe`, `delete` | [deploy/chart/crds](deploy/chart/crds/dagruns.yaml) |
| **Driver** | one Go binary with four parts: HTTP API for the CLI, DagRun controller, DBOS engine, Job executor | [cmd/dce-driver](cmd/dce-driver/main.go), [internal/](internal/) |
| **Postgres** | the driver's checkpoints. Control state only: no task data ever goes there | bundled by the chart, or your own |
| **Task pod** | one Kubernetes Job per attempt of a step, running the app's image | built by the executor |
| **App** | the model: its own code and image. DCE knows nothing about it | [apps/actuarial/](apps/actuarial/) |
| **SDKs** | optional helpers for the task contract, in Python, Go and C# (also F#) | [sdk/](sdk/) |
| **Data volume** | where steps write their outputs, as Arrow files | `hostPath`, or any ReadWriteMany PVC |
| **Share** | the user's folder, mounted into steps that need it | any PVC, here SMB |
| **CLI** | `dce run` submits, follows and downloads results. kubectl works too | [cmd/dce](cmd/dce/main.go) |

## How a run works

![internals](docs/diagrams/internals.svg)

1. `dce run dagrun.yaml` (or `kubectl create -f`) creates a **DagRun**.
2. The **controller** sees it through a watch, and starts a `runDag` DBOS workflow for it.
3. `runDag` starts every step whose inputs are ready, as a `runTask` workflow on the CPU or
   GPU queue, up to `max_parallel` for the run and `DCE_MAX_PODS` / `DCE_MAX_GPU_PODS` overall.
4. `runTask` asks the **executor** for a Job, waits for it, and on failure waits (backoff) and
   tries a new attempt, up to `retries`. A Job that disappears (a cancel later resumed) is
   launched again as the same attempt.
5. A step's output directory becomes its downstream steps' input. The controller writes progress
   into the DagRun's `.status`, and every start, cancel, resume and end as an Event.

Kill the driver at any point: the pods keep computing, and the new driver replays each workflow
from its checkpoints and carries on. `make kube A="delete pod -l app.kubernetes.io/component=driver --force"`
during a run shows it; `go test ./internal/engine` proves it without a cluster (DBOS on SQLite).

## Writing a step, in any language

A step is any image plus a command. Its whole contract with DCE is environment variables, files
and the exit code ([internal/contract](internal/contract/contract.go)):

| | |
|---|---|
| `$DCE_IN_<DEP>` | read-only directory with the outputs of upstream step `<dep>` (`simulate-0` → `DCE_IN_SIMULATE_0`); `$DCE_INPUTS` has them all as JSON |
| `$DCE_OUT` | empty, writable directory for this attempt's outputs |
| `$DCE_PARAMS` | the node's params as JSON, also `$DCE_PARAM_<KEY>` each; fan-out adds `shard` and `shards` |
| `$DCE_DEVICE`, `$DCE_RUN_NAME` | `cpu` or `gpu`; the DagRun's name |
| `/dce/mnt/<name>` | the volumes of `cluster.mounts`, e.g. the share |
| exit code | 0 = success: `$DCE_OUT` is handed downstream. Anything else = a failed attempt, never read |

Data goes in Arrow IPC files (`<key>.arrow`): every language reads them, and readers map them
into memory instead of parsing. Small results go in JSON.

Optional SDKs make the contract short, with the same `Ctx` in each language ([sdk/](sdk/README.md)):

- **Python**: a function `def simulate(ctx)`, run as `command: [dce-task, actuarial.tasks:simulate]`.
  `ctx.read("years")` maps an input file into memory, `ctx.write(...)` writes one. See
  [apps/actuarial/actuarial/tasks.py](apps/actuarial/actuarial/tasks.py).
- **Go**: `dce.Run(fn)` as the whole of `main`. [apps/actuarial/simulate-go](apps/actuarial/simulate-go/main.go)
  reads `portfolio.json` and writes `years.arrow` with it. Swapping it in for the Python step changes
  two lines of the DagRun ([dagrun-go.yaml](apps/actuarial/e2e/dagrun-go.yaml)); the report can't tell.
- **C# and F#**: `return DceTask.Run(ctx => ...)` from `Main`, package `Dce.Sdk` ([sdk/dotnet](sdk/dotnet/Dce.Sdk/Ctx.cs)).

Any other language just reads the environment variables and writes files.

## DagRun reference

```yaml
apiVersion: dce.dev/v1alpha1
kind: DagRun
metadata: {generateName: scr-}       # kubectl create: a new name per run
spec:
  cancel: false                      # true cancels the run, false again resumes it
  cluster:
    image: my-team/model:1.4         # default image of every node
    max_parallel: 8                  # steps of this run in flight
    defaults: {cpu: 250m, memory: 512Mi, retries: 2, timeout_s: 900, backoff_s: 2}
    data: {claim: dce-nfs}           # outputs; default: the driver's DCE_DATA
    mounts: {share: {claim: win-share, read_only: false}}   # -> /dce/mnt/share
  nodes:
    - name: simulate
      image: my-team/sim-go:1.0      # optional, per node
      command: [/simulate]           # a list, or one string run with sh -c
      deps: [prepare]
      fan_out: 8                     # simulate-0 .. simulate-7
      params: {}
      device: cpu                    # or gpu, with gpus: N
      cpu: 750m
      memory: 1Gi
```

The CRD rejects unknown or mistyped fields at `kubectl apply`. The controller rejects what a
schema can't see (cycles, unknown deps): phase `Failed`, the reason in `.status.message` and a
`Rejected` event.

**GPU steps** (`device: gpu`) ask for `gpus` × `nvidia.com/gpu`, land on GPU nodes through the
driver's `DCE_GPU` setting (node selector, tolerations, runtime class), wait in their own queue so
CPU and GPU work never starve each other, and get `DCE_DEVICE=gpu`. On kind, a fake GPU tests
scheduling: `kubectl patch node dce-control-plane --subresource=status --type=json -p
'[{"op":"add","path":"/status/capacity/nvidia.com~1gpu","value":"1"}]'`.

**Volumes**: anything Kubernetes mounts works, because DCE only needs a PVC (or a node directory).
A Windows file server is a PVC through the [SMB CSI driver](https://github.com/kubernetes-csi/csi-driver-smb):
declare it under `shares:` in your values file ([deploy/chart/values.yaml](deploy/chart/values.yaml)).

## Deploy

DCE installs with one Helm chart, [deploy/chart](deploy/chart): the DagRun CRD, the driver and its
RBAC, and optionally a Postgres and your SMB shares. Everything about your cluster is a value in
a file of your own; [values.yaml](deploy/chart/values.yaml) documents each one.

| value | what you decide |
|---|---|
| `image`, `tasks.imageRewrite` | where the driver and app images come from (your registry) |
| `data.hostPath` or `data.claim` | where task outputs live: a node directory, or a ReadWriteMany PVC for multi-node |
| `database` | the bundled Postgres (on a PVC), or `url` / `existingSecret` for your own |
| `shares` | file shares that DagRuns mount, e.g. the actuary's folder: SMB (a Windows share) or NFS |
| `service` | how the CLI reaches the driver: ClusterIP + port-forward, NodePort, LoadBalancer |
| `tasks.maxPods`, `tasks.gpu`, ... | pod caps, GPU node placement, Job TTL |

```bash
# local: kind (deploy/values/kind.yaml)
make up

# any cluster: copy .env.example to .env and deploy/values/cluster.example.yaml to
# deploy/values/my-cluster.local.yaml, fill both in, then
make push          # build the images, push them to $REGISTRY
make deploy        # the CRD, then the chart as a helm_release (Terraform, in a container)
make dce A=ls      # the dce CLI against $DCE_URL
```

Plain manifests, for GitOps or any other way of applying them:
`helm template dce deploy/chart -f <values> --include-crds`.

The tools that need the cluster run as containers in [compose.yaml](compose.yaml): Terraform
([deploy/terraform](deploy/terraform)), crane (image push) and Headlamp. Each gets one file of
`~/.kube`, the kubeconfig `DCE_KUBECONFIG` names, read-only; Headlamp listens on localhost only.

`.env` and values files ending in `.local.yaml` are git-ignored: your infrastructure stays out
of the repo, and `.env` is the one place that says how this checkout reaches it. Without `.env`,
the Makefile uses the kind cluster's private kubeconfig, never your default kube context.

## Operating it

| | |
|---|---|
| `make help` | the ten targets |
| `make test` | every test: the driver (`go test ./...`), SDKs (Python, Go, C#), app, Go vs Python |
| `make headlamp` | Kubernetes web UI on http://localhost:4466: DagRuns, Jobs, pods and their logs |
| `make kube A="get dagruns"` / `A="describe dagrun <run>"` | phase, progress / history |
| `make dce A="status <run>"`, `A="cancel <run>"`, `A="resume <run>"` | per-step attempts and failures; cancel and resume |
| `make kube A="logs deploy/dce-driver -f"` | driver logs |
| `make kube A="exec -it deploy/dce-postgres -- psql -U dce dce"` | the control plane is rows: `select workflow_uuid, status, name from dbos.workflow_status;` |
| `make up` again | after changing code: rebuilds, redeploys. Runs in flight carry on, unless `engine.WorkflowVersion` changed |

The driver reads its settings from `DCE_*` environment variables, listed in
[internal/config](internal/config/config.go).

## Layout

```
cmd/dce-driver/         the driver: wires the parts below into one process
cmd/dce/                the command line
internal/
  spec/                 the DagRun spec: decoding, validation, fan-out expansion, topological order
  contract/             the step contract: env names, paths; writes sdk/contract.json
  config/               driver settings (DCE_* env vars)
  engine/               runDag + runTask (DBOS workflows), the scheduler, start/cancel/resume/view,
                        Executor: what a backend implements (Launch, Wait, StopRun)
  kube/                 controller, DagRun objects (watch, events, status), JobExecutor (one Job per attempt)
  server/               the HTTP API for the CLI
  cli/                  the command line's commands
  api/                  the types the driver and the CLI share
sdk/                    the SDKs: python/ (dce-sdk, dce-task), go/, dotnet/ (C#, F#);
                        contract.json, the fixture that keeps them in step with internal/contract
apps/actuarial/         the Excel model: inputs, calibration, montecarlo, results, tasks (Python);
                        simulate-go/ (the Go simulation); e2e/ (inputs, DagRuns, walkthrough); tests/
deploy/                 chart/ (Helm: CRD, driver, Postgres, shares), values/ (kind, example),
                        terraform/ (the chart as a helm_release), dev/ (kind cluster, Samba and NFS fixtures)
docs/diagrams/          components.svg, internals.svg
```

## Limits

- One driver replica: several would need distinct DBOS executor IDs.
- The driver's HTTP API has no authentication, and DagRuns may mount any host path: expose it only
  to people you would give `kubectl create` in the namespace.
- One pod per attempt means seconds of startup per step: fine for steps of seconds to hours,
  not for Spark-sized tasks of milliseconds.
- `hostPath` data isn't shared between nodes: use a ReadWriteMany PVC on multi-node clusters.
- Step outputs are never deleted automatically (on kind: `rm -r .data/r*`).

## License

MIT: see [LICENSE](LICENSE).
