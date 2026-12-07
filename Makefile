# Image repository without tag, for example registry.example.com/gtd-review (required for build and push)
IMAGE_REPOSITORY ?=
PLATFORM  := linux/amd64
# Optional buildx builder name; the default builder is used when empty
BUILDER   ?=
HELM_VALUES ?= .ci/chart/values-production.yaml
IMAGES    := gtd-review

GIT_SHA    := $(shell git rev-parse HEAD 2>/dev/null || echo unknown)
VERSION    ?= $(shell git describe --tags --always --dirty 2>/dev/null || echo dev)
BUILD_TIME := $(shell date -u +%Y-%m-%dT%H:%M:%SZ)
VERSION_ARGS = --build-arg VERSION=$(VERSION) --build-arg GIT_SHA=$(GIT_SHA) --build-arg BUILD_TIME=$(BUILD_TIME)
# Same registry cache CI reads and writes, so local and CI builds reuse each other's layers
CACHE_ARGS = --cache-from type=registry,ref=$(1):buildcache --cache-to type=registry,ref=$(1):buildcache,mode=max

GTD_REVIEW_DB ?= postgres://postgres:postgres@localhost:5434/gtd_review?sslmode=disable

.PHONY: db dev test bin install-launcher $(addprefix build-,$(IMAGES)) push deploy

db:                ## a local Postgres on :5434 (skipped when the container exists)
	@docker inspect gtd-review-pg >/dev/null 2>&1 || \
		docker run -d --name gtd-review-pg -p 5434:5432 -e POSTGRES_PASSWORD=postgres -e POSTGRES_DB=gtd_review postgres:16-alpine

dev:               ## the bot and scheduler against $(GTD_REVIEW_DB)
	GTD_REVIEW_DB=$(GTD_REVIEW_DB) go run ./cmd/gtd-review serve

test:              ## set GTD_REVIEW_TEST_PG to run the database tests (make db first)
	go vet ./... && go test -race ./...

bin:               ## bin/gtd-review
	CGO_ENABLED=0 go build -ldflags "-X main.version=$(VERSION)" -o bin/gtd-review ./cmd/gtd-review

install-launcher:  ## the plan-session launcher on the agents VM: ~/.local/bin/gtd-review
	CGO_ENABLED=0 go build -o ~/.local/bin/gtd-review ./cmd/gtd-review

$(addprefix build-,$(IMAGES)): build-%:
	@test -n "$(IMAGE_REPOSITORY)" || { echo "IMAGE_REPOSITORY is not set: make $@ IMAGE_REPOSITORY=registry.example.com/gtd-review" >&2; exit 1; }
	docker buildx build $(if $(BUILDER),--builder $(BUILDER)) --platform $(PLATFORM) --file docker/$*.Dockerfile --target production \
		$(VERSION_ARGS) $(call CACHE_ARGS,$(IMAGE_REPOSITORY)) \
		--tag $(IMAGE_REPOSITORY):$(VERSION) --tag $(IMAGE_REPOSITORY):latest --push .

push: $(addprefix build-,$(IMAGES))

deploy:            ## helm upgrade into production with $(HELM_VALUES) and the current VERSION tag
	@test -f $(HELM_VALUES) || { echo "$(HELM_VALUES) not found: create it from .ci/chart/values.yaml or set HELM_VALUES=<file>" >&2; exit 1; }
	helm repo add mononen-charts https://mononen.github.io/charts/ >/dev/null 2>&1 || true
	helm repo update mononen-charts >/dev/null
	helm dependency update .ci/chart
	helm upgrade --install gtd-review .ci/chart --namespace production -f $(HELM_VALUES) \
		--set mononen-library-chart.global.imageDefaults.tag=$(VERSION)
