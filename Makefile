# Contract artifacts. Everything runs in a container: the contract must
# regenerate identically on a laptop and in CI, and neither is required to have
# a Go toolchain installed.
GO_IMAGE      ?= golang:1.26
PG_IMAGE      ?= postgres:18.1-bookworm
ENVTEST_K8S   ?= 1.34.x
# The published images. The registry is Docker Hub, which is what the charts
# default to; override REGISTRY and IMAGE_TAG to publish somewhere else.
REGISTRY      ?= javdet
# The same source CI uses, so a local push and a pipeline push cannot disagree.
IMAGE_TAG     ?= $(shell tr -d '[:space:]' < VERSION)
# The nodes that run these are amd64, and a build on an Apple laptop is arm64
# unless it is told otherwise. Pushing the wrong architecture is discovered as
# a CrashLoopBackOff with `exec format error`, so the platform is explicit.
PLATFORM      ?= linux/amd64
# One image per agent, each a target of image/Dockerfile. AGENTS=codex builds or
# pushes that one alone.
AGENTS        ?= claude-code codex opencode antigravity
agent_image    = $(REGISTRY)/haliphron-agent-$(1):$(IMAGE_TAG)
AGENT_IMAGES   = $(foreach a,$(AGENTS),$(call agent_image,$(a)))
AGENT_VERSION ?= $(IMAGE_TAG)
# The image the Docker host's end-to-end check hardens and runs curl in. Any of
# them will do.
AGENT_IMAGE   ?= $(call agent_image,claude-code)
CONTROLLER_VERSION ?= 0.1.0
DOCKERHOST_VERSION ?= 0.1.0
BACKEND_VERSION    ?= 0.1.0
BACKEND_IMAGE      ?= $(REGISTRY)/haliphron-backend:$(IMAGE_TAG)
CONTROLLER_IMAGE   ?= $(REGISTRY)/haliphron-controller:$(IMAGE_TAG)
DOCKERHOST_IMAGE   ?= $(REGISTRY)/haliphron-dockerhost:$(IMAGE_TAG)
FRONTEND_IMAGE     ?= $(REGISTRY)/haliphron-frontend:$(IMAGE_TAG)
FRONTEND_VERSION   ?= $(IMAGE_TAG)
NODE_IMAGE         ?= node:22-alpine
# The UI's toolchain runs in a container too, for the same reason the Go one
# does: a laptop without Node still has to be able to build and check it.
NPM_RUN         = docker run --rm -v haliphron-npm:/root/.npm \
                  -v $(PWD)/frontend:/w -w /w $(NODE_IMAGE)
HELM               ?= helm
# Empty packages the charts at the version their Chart.yaml says. A release
# sets it from the tag, so v0.6.0 publishes 0.6.0 of both charts with
# appVersion 0.6.0, whatever the files say: the same rule the images follow.
CHART_VERSION      ?=
CHART_CP           = deploy/charts/haliphron
CHART_RT           = deploy/charts/haliphron-runtime
PG_CONTAINER   = haliphron-contract-pg
PG_NETWORK     = haliphron-contract-net
# Every target below starts by reaching a registry, and a registry that is
# briefly unreachable is not a broken build. hack/pull.sh is a no-op once the
# image is local; see its header for what it does when it is not.
PULL           = sh hack/pull.sh
DOCKER_RUN     = docker run --rm -e GOMAXPROCS=2 \
                 -v haliphron-gomod:/go/pkg/mod \
                 -v haliphron-gocache:/root/.cache/go-build \
                 -v haliphron-gobin:/go/bin \
                 -v haliphron-envtest:/envtest \
                 -v $(PWD):/w -w /w $(GO_IMAGE)

.PHONY: generate test db-test fake-test image-test image-build controller-test controller-build backend-test backend-build verify
.PHONY: backend-image controller-image frontend-image images chart-gen chart-deps chart-lint chart-template chart-package chart-verify
.PHONY: backend-push controller-push frontend-push image-push images-push digests
.PHONY: frontend-deps frontend-check frontend-build frontend-dev
.PHONY: pull-go pull-node pull-pg
.PHONY: dockerhost-test dockerhost-build dockerhost-image dockerhost-push dockerhost-e2e

## pull-go: the Go toolchain image, retrying a registry that is only
##          intermittently reachable
pull-go:
	@$(PULL) $(GO_IMAGE)

## pull-node: the UI toolchain image
pull-node:
	@$(PULL) $(NODE_IMAGE)

## pull-pg: the PostgreSQL image the store suites run against
pull-pg:
	@$(PULL) $(PG_IMAGE)

## generate: deepcopy functions and the AgentRun CRD, from the Go types
generate: pull-go
	$(DOCKER_RUN) sh /w/hack/gen.sh

## test: contract tests, including the CRD against a real API server
test: pull-go
	$(DOCKER_RUN) sh /w/hack/test.sh

## fake-test: the fakes' own contract tests, under the race detector
fake-test: pull-go
	$(DOCKER_RUN) sh -c 'cd /w/fake && go test -count=1 -race ./...'

## image-test: the agent image entrypoint, against FakeControlPlane
image-test: pull-go
	$(DOCKER_RUN) sh -c 'cd /w/image && go test -count=1 -race ./... && cd /w/test/image && go test -count=1 -race ./...'

## image-build: the agent images, one per agent in $(AGENTS)
image-build: $(addprefix image-build-,$(AGENTS))
image-build-%:
	docker build -f image/Dockerfile --target $* -t $(call agent_image,$*) \
	  --build-arg VERSION=$(AGENT_VERSION) .

## controller-test: the controller's own tests, and the contract tests against FakeBackend
controller-test: pull-go
	$(DOCKER_RUN) sh /w/hack/controllertest.sh

## controller-build: the controller binary
controller-build: pull-go
	$(DOCKER_RUN) sh -c 'cd /w/controller && CGO_ENABLED=0 go build -ldflags "-X github.com/automagicops/haliphron/controller/version.Version=$(CONTROLLER_VERSION)" -o /w/bin/haliphron-controller ./cmd/haliphron-controller'

## dockerhost-test: the Docker host controller's own tests, and its contract
##                  suite against FakeBackend and an in-memory daemon
dockerhost-test: pull-go
	$(DOCKER_RUN) sh /w/hack/dockerhosttest.sh

## dockerhost-build: the Docker host controller binary
dockerhost-build: pull-go
	$(DOCKER_RUN) sh -c 'cd /w/dockerhost && CGO_ENABLED=0 go build -ldflags "-X github.com/automagicops/haliphron/dockerhost/version.Version=$(DOCKERHOST_VERSION)" -o /w/bin/haliphron-dockerhost ./cmd/haliphron-dockerhost'

## dockerhost-e2e: against the real daemon of THIS machine, Linux only, opt-in.
##                 Creates a scratch agents network and firewall rules, runs the
##                 agent image hardened as an agent, and checks the network
##                 check passes with the rules and fails without them. Needs
##                 root (the firewall half runs in a privileged host-network
##                 container) and AGENT_IMAGE present or pullable.
dockerhost-e2e: pull-go
	AGENT_IMAGE=$(AGENT_IMAGE) GO_IMAGE=$(GO_IMAGE) sh hack/dockerhost-e2e.sh

## backend-test: the backend's tests, and the contract tests against FakeController
##               and a real PostgreSQL
backend-test: pull-go pull-pg
	@docker network create $(PG_NETWORK) 2>/dev/null || true
	@docker rm -f $(PG_CONTAINER) >/dev/null 2>&1 || true
	docker run -d --name $(PG_CONTAINER) --network $(PG_NETWORK) \
	  -e POSTGRES_PASSWORD=haliphron -e POSTGRES_DB=postgres $(PG_IMAGE) >/dev/null
	@trap 'docker rm -f $(PG_CONTAINER) >/dev/null 2>&1; docker network rm $(PG_NETWORK) >/dev/null 2>&1' EXIT; \
	docker run --rm --network $(PG_NETWORK) -e GOMAXPROCS=2 \
	  -e HALIPHRON_TEST_DSN=postgres://postgres:haliphron@$(PG_CONTAINER):5432/postgres?sslmode=disable \
	  -v haliphron-gomod:/go/pkg/mod \
	  -v haliphron-gocache:/root/.cache/go-build \
	  -v $(PWD):/w -w /w $(GO_IMAGE) sh /w/hack/backendtest.sh

## backend-build: the control plane binary
backend-build: pull-go
	$(DOCKER_RUN) sh -c 'cd /w/backend && CGO_ENABLED=0 go build -ldflags "-X github.com/automagicops/haliphron/backend/version.Version=$(BACKEND_VERSION)" -o /w/bin/haliphron-backend ./cmd/haliphron-backend'

## db-test: store contract tests against a real PostgreSQL
db-test: pull-go pull-pg
	@docker network create $(PG_NETWORK) 2>/dev/null || true
	@docker rm -f $(PG_CONTAINER) >/dev/null 2>&1 || true
	docker run -d --name $(PG_CONTAINER) --network $(PG_NETWORK) \
	  -e POSTGRES_PASSWORD=haliphron -e POSTGRES_DB=postgres $(PG_IMAGE) >/dev/null
	@trap 'docker rm -f $(PG_CONTAINER) >/dev/null 2>&1; docker network rm $(PG_NETWORK) >/dev/null 2>&1' EXIT; \
	docker run --rm --network $(PG_NETWORK) -e GOMAXPROCS=2 \
	  -e HALIPHRON_TEST_DSN=postgres://postgres:haliphron@$(PG_CONTAINER):5432/postgres?sslmode=disable \
	  -v haliphron-gomod:/go/pkg/mod \
	  -v haliphron-gocache:/root/.cache/go-build \
	  -v $(PWD):/w -w /w $(GO_IMAGE) sh /w/hack/dbtest.sh

## frontend-deps: install the UI's dependencies from the lockfile
frontend-deps: pull-node
	$(NPM_RUN) npm ci

## frontend-check: typecheck the UI. There is no separate lint step: the
##                 compiler with noUnused* on is the lint.
frontend-check: frontend-deps
	$(NPM_RUN) npm run typecheck

## frontend-build: the production bundle, into frontend/dist
frontend-build: frontend-deps
	$(NPM_RUN) npm run build

## frontend-dev: the Vite dev server against a backend on the host. It proxies
##               /api there, so the browser sees one origin exactly as it does
##               behind the packaged nginx.
frontend-dev:
	cd frontend && HALIPHRON_API=$${HALIPHRON_API:-http://127.0.0.1:8080} npm run dev

## backend-image: the control plane image
backend-image:
	docker build -f backend/Dockerfile -t $(BACKEND_IMAGE) --build-arg VERSION=$(BACKEND_VERSION) .

## controller-image: the cluster controller image
controller-image:
	docker build -f controller/Dockerfile -t $(CONTROLLER_IMAGE) --build-arg VERSION=$(CONTROLLER_VERSION) .

## dockerhost-image: the Docker host controller image
dockerhost-image:
	docker build -f dockerhost/Dockerfile -t $(DOCKERHOST_IMAGE) --build-arg VERSION=$(DOCKERHOST_VERSION) .

## frontend-image: the UI image — the bundle plus the nginx that proxies /api
frontend-image:
	docker build -f frontend/Dockerfile -t $(FRONTEND_IMAGE) --build-arg VERSION=$(FRONTEND_VERSION) frontend

## images: every image, for this machine's architecture
images: backend-image controller-image dockerhost-image frontend-image image-build

## *-push: build for $(PLATFORM) and push to the registry the charts default to.
##         buildx and not build: a laptop's native build is arm64, and the
##         nodes are not.
backend-push:
	docker buildx build --platform $(PLATFORM) -f backend/Dockerfile \
	  -t $(BACKEND_IMAGE) --build-arg VERSION=$(BACKEND_VERSION) --push .

controller-push:
	docker buildx build --platform $(PLATFORM) -f controller/Dockerfile \
	  -t $(CONTROLLER_IMAGE) --build-arg VERSION=$(CONTROLLER_VERSION) --push .

dockerhost-push:
	docker buildx build --platform $(PLATFORM) -f dockerhost/Dockerfile \
	  -t $(DOCKERHOST_IMAGE) --build-arg VERSION=$(DOCKERHOST_VERSION) --push .

frontend-push:
	docker buildx build --platform $(PLATFORM) -f frontend/Dockerfile \
	  -t $(FRONTEND_IMAGE) --build-arg VERSION=$(FRONTEND_VERSION) --push frontend

image-push: $(addprefix image-push-,$(AGENTS))
image-push-%:
	docker buildx build --platform $(PLATFORM) -f image/Dockerfile --target $* \
	  -t $(call agent_image,$*) --build-arg VERSION=$(AGENT_VERSION) --push .

## images-push: all of them, to $(REGISTRY)
images-push: backend-push controller-push dockerhost-push image-push frontend-push

## digests: what to pin. The agent images are passed to the chart by digest,
##          because they are what every run executes.
digests:
	@for i in $(BACKEND_IMAGE) $(CONTROLLER_IMAGE) $(DOCKERHOST_IMAGE) $(AGENT_IMAGES) $(FRONTEND_IMAGE); do \
	  printf '%s\n' "$$(docker buildx imagetools inspect --format '{{.Name}}@{{.Manifest.Digest}}' $$i 2>/dev/null || echo "$$i not pushed")"; \
	done

## chart-gen: copy the generated CRD and RBAC into the runtime chart
chart-gen:
	sh hack/chartgen.sh

## chart-deps: vendor the control plane chart's subcharts. Helm resolves a
##             declared dependency whether or not its condition is met, so this
##             has to run before lint, template, package or install.
chart-deps:
	$(HELM) dependency build $(CHART_CP)

## chart-lint: both charts, against the values in each chart's ci/
chart-lint: chart-gen chart-deps
	$(HELM) lint $(CHART_CP) -f $(CHART_CP)/ci/lint-values.yaml
	$(HELM) lint $(CHART_CP) -f $(CHART_CP)/ci/lint-values-generated.yaml
	$(HELM) lint $(CHART_RT) -f $(CHART_RT)/ci/lint-values.yaml

## chart-template: render both charts, which catches what lint does not
chart-template: chart-gen chart-deps
	$(HELM) template ci $(CHART_CP) -f $(CHART_CP)/ci/lint-values.yaml >/dev/null
	$(HELM) template ci $(CHART_CP) -f $(CHART_CP)/ci/lint-values-generated.yaml >/dev/null
	$(HELM) template ci $(CHART_RT) -f $(CHART_RT)/ci/lint-values.yaml >/dev/null

## chart-package: the two .tgz, into dist/. CHART_VERSION=x.y.z stamps both
##                charts' version and appVersion.
chart-package: chart-lint
	mkdir -p dist
	$(HELM) package $(CHART_CP) -d dist $(if $(CHART_VERSION),--version $(CHART_VERSION) --app-version $(CHART_VERSION))
	$(HELM) package $(CHART_RT) -d dist $(if $(CHART_VERSION),--version $(CHART_VERSION) --app-version $(CHART_VERSION))

## chart-verify: fail if the chart's copies of the CRD and the RBAC are stale
chart-verify: chart-gen
	git diff --exit-code -- $(CHART_RT)/templates/crd.yaml $(CHART_RT)/templates/crd-agentroles.yaml $(CHART_RT)/templates/rbac-controller.yaml || \
		(echo "the chart's generated templates are stale: run make chart-gen and commit" && exit 1)

## verify: fail if the committed artifacts differ from what the types produce
verify: generate chart-gen
	git diff --exit-code -- config/crd config/rbac api $(CHART_RT)/templates/crd.yaml $(CHART_RT)/templates/crd-agentroles.yaml $(CHART_RT)/templates/rbac-controller.yaml || \
		(echo "generated artifacts are stale: run make generate chart-gen and commit" && exit 1)
