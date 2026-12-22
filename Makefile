# Which cluster: .env (git-ignored; see .env.example). Without it, the local kind cluster
# through its private kubeconfig, never your default context.
-include .env
KIND_KUBECONFIG := $(CURDIR)/.kube/kind-dce.yaml
DCE_KUBECONFIG ?= $(KIND_KUBECONFIG)
export KUBECONFIG := $(DCE_KUBECONFIG)
export DCE_URL ?= http://localhost:18080
# the command that runs kubectl against the cluster (a wrapper, if the cluster is reached through one)
KUBECTL ?= kubectl
NAMESPACE ?= dce
RELEASE ?= dce
VALUES ?= deploy/values/kind.yaml
# Terraform (compose.yaml): a workspace per cluster keeps their states apart
TF_WORKSPACE ?= default
# for push: host[:port]/path the cluster pulls from, and crane flags (--insecure for plain HTTP)
REGISTRY ?=
CRANE_FLAGS ?=
export VALUES NAMESPACE DCE_KUBECONFIG

K := $(KUBECTL) -n $(NAMESPACE)
TF := docker compose run --rm tf
DATA := $(CURDIR)/.data
ACT := apps/actuarial
IMAGES := dce dce-actuarial dce-actuarial-go
SMB_CSI := https://raw.githubusercontent.com/kubernetes-csi/csi-driver-smb/master/deploy/v1.20.4

define build
	docker build -t dce:dev .
	docker build -f $(ACT)/Dockerfile -t dce-actuarial:dev .
	docker build -f $(ACT)/simulate-go/Dockerfile -t dce-actuarial-go:dev .
endef

.PHONY: help up down push deploy e2e test headlamp kube dce

help:      ## list targets
	@grep -E '^[a-z0-9-]+:.*##' $(firstword $(MAKEFILE_LIST)) | sed 's/:.*##/\t/'

up:        ## local kind cluster with everything (images, Samba share, DCE); run again after code changes
	@test "$(DCE_KUBECONFIG)" = "$(KIND_KUBECONFIG)" || (echo "make up is for kind; .env points at another cluster" && exit 1)
	@mkdir -p .kube $(DATA)/smb-share
	@kind get clusters | grep -qx dce || sed 's#__DATA_DIR__#$(DATA)#' deploy/dev/kind-cluster.yaml | kind create cluster --config - --kubeconfig $(KUBECONFIG)
	$(build)
	kind load docker-image $(IMAGES:%=%:dev) --name dce
	for f in rbac-csi-smb csi-smb-driver csi-smb-controller csi-smb-node; do $(KUBECTL) apply -f $(SMB_CSI)/$$f.yaml; done
	$(MAKE) deploy
	$(K) apply -f - < deploy/dev/smb-server.yaml
	$(K) rollout restart deploy/$(RELEASE)-driver
	$(K) rollout status deploy/$(RELEASE)-driver --timeout=120s

down:      ## delete the kind cluster
	kind delete cluster --name dce --kubeconfig $(KIND_KUBECONFIG)

push:      ## build every image and push it to $(REGISTRY), with crane from compose.yaml
	@test -n "$(REGISTRY)" || (echo "set REGISTRY=host[:port]/path in .env" && exit 1)
	$(build)
	@mkdir -p .push
	for i in $(IMAGES); do docker save $$i:dev -o .push/$$i.tar && chmod 644 .push/$$i.tar && \
	  docker compose run --rm crane push $(CRANE_FLAGS) /w/$$i.tar $(REGISTRY)/$$i:dev; done
	rm -r .push

deploy:    ## DCE on the cluster: the DagRun CRD, then the chart with $(VALUES) through Terraform
	$(KUBECTL) apply --server-side --force-conflicts -f - < deploy/chart/crds/dagruns.yaml
	$(TF) init -input=false
	$(TF) workspace select -or-create=true $(TF_WORKSPACE)
	$(TF) apply -auto-approve -input=false

e2e:       ## the Excel example on kind: inputs to the share, run, results to ./results (GO=1: simulate in Go)
	mkdir -p $(DATA)/smb-share/scr-2026q4 && cp -r $(ACT)/e2e/inputs/. $(DATA)/smb-share/scr-2026q4/
	chmod -R a+rwX $(DATA)/smb-share/scr-2026q4
	go run ./cmd/dce run $(ACT)/e2e/dagrun$(if $(GO),-go).yaml

test:      ## every test: the driver (Go), the SDKs (Go, Python, C# in a container), the Excel example
	go test ./...
	uv run pytest -q
	cd sdk/go && go test ./...
	docker run --rm -v $(CURDIR)/sdk:/sdk -w /sdk/dotnet mcr.microsoft.com/dotnet/sdk:9.0 dotnet test Dce.Sdk.Tests

headlamp:  ## Kubernetes web UI on localhost (stop: docker compose down headlamp)
	docker compose up -d headlamp
	@echo "Headlamp: http://localhost:$${HEADLAMP_PORT:-4466}"

kube:      ## kubectl against the cluster, in the DCE namespace: make kube A="get dagruns"
	$(K) $(A)

dce:       ## the dce CLI against $(DCE_URL): make dce A=ls
	go run ./cmd/dce $(A)
