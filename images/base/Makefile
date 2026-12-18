# agentbox base image. `make help` lists the targets.

IMAGE    ?= agentbox-base
TAG      ?= latest
PLATFORM ?= linux/arm64
GO_VERSION ?= 1.27

.PHONY: help gen test test-root build image image-data

help: ## List the targets.
	@grep -E '^[a-z-]+:.*## ' $(MAKEFILE_LIST) | sed 's/:.*## /\t/'

gen: ## Regenerate gen/ from spec/envd (needs buf; generators come from backend/go.mod).
	buf generate

test: ## Run the daemon's unit tests.
	go vet ./... && go test -race -count=1 ./...

test-root: ## Run the tests that need root (the privilege drop of boxd-init) in a container.
	tar -c --exclude=bin . | docker run --rm -i golang:$(GO_VERSION) sh -c \
	  'mkdir /src && tar -x -C /src && cd /src && go test -count=1 -run "TestDrop|TestRun" -v ./internal/boxinit/'

build: ## Build boxd and boxd-init for the host.
	CGO_ENABLED=0 go build -trimpath -o bin/ ./cmd/boxd ./cmd/boxd-init

image: ## Build the image for $(PLATFORM).
	docker buildx build --platform $(PLATFORM) -t $(IMAGE):$(TAG) .

image-data: ## Build the data variant (Python with the packages of requirements-data.txt).
	docker buildx build --platform $(PLATFORM) --build-arg PYTHON_DATA=true -t $(IMAGE):$(TAG)-python3-data .
