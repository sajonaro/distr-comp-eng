# Which cluster: .env (git-ignored; see .env.example). Without it, the local kind cluster
# through its private kubeconfig, never your default context.
-include .env
DCE_KUBECONFIG ?= $(CURDIR)/.kube/kind-dce.yaml
export KUBECONFIG := $(DCE_KUBECONFIG)
export DCE_URL ?= http://localhost:18080
# the command that runs kubectl against the cluster (a wrapper, if the cluster is reached through one)
KUBECTL ?= kubectl
NAMESPACE ?= dce
RELEASE ?= dce
VALUES ?= deploy/values/kind.yaml
K := $(KUBECTL) -n $(NAMESPACE)
# Terraform (compose.yaml): a workspace per cluster keeps their states apart
TF_WORKSPACE ?= default
TF := docker compose run --rm tf
export VALUES NAMESPACE DCE_KUBECONFIG
SMB_CSI := https://raw.githubusercontent.com/kubernetes-csi/csi-driver-smb/master/deploy/v1.20.4
RUN ?=
# for push: host[:port]/path the cluster pulls from, and crane flags (--insecure for plain HTTP)
REGISTRY ?=
CRANE_FLAGS ?=
PUSH := $(CURDIR)/.push
DATA := $(CURDIR)/.data
ACT := apps/actuarial
IMAGES := dce dce-actuarial dce-actuarial-go

.PHONY: help up cluster build images image image-apps deploy apply manifests terraform headlamp headlamp-down kube cli redeploy down test test-sdks e2e e2e-go e2e-upload \
        gpu-fake jobs logs kill-driver nfs smb clean-data push psql

help:            ## list targets
	@grep -E '^[a-z0-9-]+:.*##' $(firstword $(MAKEFILE_LIST)) | sed 's/:.*##/\t/'

up: cluster images deploy  ## kind cluster, all images, the chart (CRD, Postgres, driver)

cluster:
	@mkdir -p .kube $(DATA)
	@kind get clusters | grep -qx dce || sed 's#__DATA_DIR__#$(DATA)#' deploy/dev/kind-cluster.yaml | kind create cluster --config - --kubeconfig $(KUBECONFIG)

build:           ## build every image, for push
	docker build -t dce:dev .
	docker build -f $(ACT)/Dockerfile -t dce-actuarial:dev .
	docker build -f $(ACT)/simulate-go/Dockerfile -t dce-actuarial-go:dev .

images: image image-apps  ## build every image and load it into kind

image:           ## the DCE driver image (framework only)
	docker build -t dce:dev .
	kind load docker-image dce:dev --name dce

image-apps:      ## the actuarial app: dce-actuarial (Python + SDK), dce-actuarial-go (Go simulate)
	docker build -f $(ACT)/Dockerfile -t dce-actuarial:dev .
	docker build -f $(ACT)/simulate-go/Dockerfile -t dce-actuarial-go:dev .
	kind load docker-image dce-actuarial:dev dce-actuarial-go:dev --name dce

deploy:          ## install or upgrade the chart with $(VALUES) (default: kind)
	helm upgrade --install $(RELEASE) deploy/chart -n $(NAMESPACE) --create-namespace -f $(VALUES) --wait --timeout 5m

apply:           ## render the chart with $(VALUES) and apply it with $(KUBECTL), when helm can't reach the cluster
	$(KUBECTL) create namespace $(NAMESPACE) --dry-run=client -o yaml | $(KUBECTL) apply -f -
	helm template $(RELEASE) deploy/chart -n $(NAMESPACE) -f $(VALUES) --include-crds | $(K) apply -f -

manifests:       ## render the chart with $(VALUES), for clusters you apply to some other way
	@helm template $(RELEASE) deploy/chart -n $(NAMESPACE) -f $(VALUES) --include-crds

terraform:       ## deploy/terraform in a container, against .env's cluster: make terraform A="apply -auto-approve"
	$(TF) init -input=false
	$(TF) workspace select -or-create=true $(TF_WORKSPACE)
	$(TF) $(or $(A),plan)

headlamp:        ## Kubernetes web UI for the configured cluster on localhost (make headlamp-down)
	docker compose up -d headlamp
	@echo "Headlamp: http://localhost:$${HEADLAMP_PORT:-4466}"

headlamp-down:
	docker compose down headlamp

kube:            ## kubectl against the configured cluster: make kube A="get pods"
	$(K) $(A)

cli:             ## the dce CLI against $(DCE_URL): make cli A="ls"
	uv run dce $(A)

redeploy: image  ## rebuild and restart the driver after framework changes
	$(K) rollout restart deploy/$(RELEASE)-driver
	$(K) rollout status deploy/$(RELEASE)-driver --timeout=120s

down:            ## delete the kind cluster
	kind delete cluster --name dce --kubeconfig $(KUBECONFIG)

test:            ## framework, Python SDK and app tests (with Go installed, also Go vs Python)
	uv run pytest -q

test-sdks:       ## the Go SDK (needs Go) and the C# SDK (in the .NET SDK container)
	cd sdk/go && go test ./...
	docker run --rm -v $(CURDIR)/sdk:/sdk -w /sdk/dotnet mcr.microsoft.com/dotnet/sdk:9.0 dotnet test Dce.Sdk.Tests

# ---- the Excel model ----------------------------------------------------------------
e2e-upload:      ## put the Excel model + CSVs on the SMB share as folder scr-2026q4 (needs `make smb`)
	mkdir -p $(DATA)/smb-share/scr-2026q4 && cp -r $(ACT)/e2e/inputs/. $(DATA)/smb-share/scr-2026q4/
	chmod -R a+rwX $(DATA)/smb-share/scr-2026q4   # the share's user must be able to write results
e2e: e2e-upload  ## inputs on the share -> prepare, simulate x 8, report -> results.xlsx (share + ./results)
	uv run dce run $(ACT)/e2e/dagrun.yaml
e2e-go: e2e-upload  ## the same run with the simulation shards in Go
	uv run dce run $(ACT)/e2e/dagrun-go.yaml

# ---- cluster pieces ---------------------------------------------------------------
nfs:             ## in-cluster NFS server + ReadWriteMany PVC "dce-nfs"
	$(K) apply -f - < deploy/dev/nfs-server.yaml
	$(K) rollout status deploy/nfs-server --timeout=120s

smb:             ## SMB CSI driver + a Samba server as the "Windows share" (its PVC comes from the chart)
	for f in rbac-csi-smb csi-smb-driver csi-smb-controller csi-smb-node; do $(KUBECTL) apply -f $(SMB_CSI)/$$f.yaml; done
	mkdir -p $(DATA)/smb-share
	$(K) apply -f - < deploy/dev/smb-server.yaml
	$(KUBECTL) -n kube-system rollout status ds/csi-smb-node --timeout=180s
	$(K) rollout status deploy/smb-server --timeout=120s

gpu-fake:        ## advertise 1 nvidia.com/gpu on the kind node, to test GPU scheduling without a GPU
	$(KUBECTL) patch node dce-control-plane --subresource=status --type=json \
	  -p '[{"op": "add", "path": "/status/capacity/nvidia.com~1gpu", "value": "1"}]'

jobs:            ## jobs and pods (RUN=<run id> to filter)
	$(K) get jobs,pods -l $(if $(RUN),dce/run=$(RUN),app.kubernetes.io/managed-by=dce) -o wide

logs:            ## driver logs
	$(K) logs deploy/$(RELEASE)-driver -f --tail=50

kill-driver:     ## SIGKILL the driver pod mid-run; DBOS must recover
	$(K) delete pod -l app.kubernetes.io/component=driver --grace-period=0 --force

clean-data:      ## delete all task data (Arrow files) from ./.data
	rm -rf $(DATA)/r*

psql:            ## poke at the control plane (DBOS tables, schema dbos)
	$(K) exec -it deploy/$(RELEASE)-postgres -- psql -U dce dce

# ---- a real cluster -----------------------------------------------------------------
push:            ## push all images (make build first) to $(REGISTRY) (crane, from compose.yaml)
	@test -n "$(REGISTRY)" || (echo "set REGISTRY=host[:port]/path" && exit 1)
	@mkdir -p $(PUSH)
	for i in $(IMAGES); do docker save $$i:dev -o $(PUSH)/$$i.tar && chmod 644 $(PUSH)/$$i.tar && \
	  docker compose run --rm crane push $(CRANE_FLAGS) /w/$$i.tar $(REGISTRY)/$$i:dev; done
	rm -rf $(PUSH)
