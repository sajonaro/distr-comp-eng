# Deploy DCE with Terraform

This installs the Helm chart ([../chart](../chart)) as one `helm_release`. Use it when your
cluster is managed with Terraform; otherwise `make deploy` does the same thing.

From the repo root, Terraform runs in a container (the `tf` service of
[compose.yaml](../../compose.yaml)) with its variables taken from `.env`:

```bash
make terraform                          # init, select workspace $TF_WORKSPACE, plan
make terraform A="apply -auto-approve"
make terraform A="destroy -auto-approve"
```

| .env | becomes |
|---|---|
| `DCE_KUBECONFIG` | the kubeconfig, mounted read-only (`kubeconfig`) |
| `VALUES`, `NAMESPACE` | `values_files`, `namespace` |
| `DATABASE_PASSWORD` | `database_password` |
| `TF_WORKSPACE` | the workspace: one per cluster, so their states stay apart |

With a local Terraform instead, use `terraform.tfvars` (from `terraform.tfvars.example`) and the
variables below.

| variable | default | |
|---|---|---|
| `kubeconfig` | required | the target cluster; there is no fallback to your default context |
| `kube_context` | current context | a context in that kubeconfig |
| `values_files` | required | chart values files, in order; start from [../values/cluster.example.yaml](../values/cluster.example.yaml) |
| `set` | `{}` | single values on top, e.g. `{ "tasks.maxPods" = "16" }` |
| `database_password` | none | `database.password`, passed as a sensitive value |
| `namespace`, `release` | `dce`, `dce` | where it goes and what its objects are called |

A failed install or upgrade is rolled back (`atomic`). Outputs: the namespace, the driver's
service name (for `DCE_URL`) and the chart version.

Runs are not part of this. A DagRun is a single calculation, not infrastructure that should stay
in a given state: create runs with `dce run` or `kubectl create -f`, as before.
