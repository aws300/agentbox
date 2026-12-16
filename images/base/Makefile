# agentbox base image. `make help` lists the targets.

IMAGE    ?= agentbox-base
TAG      ?= latest
PLATFORM ?= linux/arm64

.PHONY: help gen test build image

help: ## List the targets.
	@grep -E '^[a-z-]+:.*## ' $(MAKEFILE_LIST) | sed 's/:.*## /\t/'

gen: ## Regenerate gen/ from spec/envd (needs buf; generators come from backend/go.mod).
	buf generate

test: ## Run the daemon's unit tests.
	go vet ./... && go test -race -count=1 ./...

build: ## Build boxd for the host.
	CGO_ENABLED=0 go build -trimpath -o bin/boxd ./cmd/boxd

image: ## Build the image for $(PLATFORM).
	docker buildx build --platform $(PLATFORM) -t $(IMAGE):$(TAG) .
