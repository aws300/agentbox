# agentbox Blender environment. `make help` lists the targets.

IMAGE      ?= agentbox-blender
TAG        ?= latest
PLATFORM   ?= linux/arm64
BASE_IMAGE ?= agentbox-base:latest
# Optional: a portable Blender build (.tar.xz, an https URL or a file in this
# directory) and its sha256. Empty: Debian's blender package.
BLENDER_TARBALL ?=
BLENDER_SHA256  ?=

.PHONY: help image

help: ## List the targets.
	@grep -E '^[a-z-]+:.*## ' $(MAKEFILE_LIST) | sed 's/:.*## /\t/'

image: ## Build the image for $(PLATFORM) on top of $(BASE_IMAGE).
	docker buildx build --platform $(PLATFORM) --provenance=false \
	  --build-arg BASE_IMAGE=$(BASE_IMAGE) \
	  --build-arg BLENDER_TARBALL=$(BLENDER_TARBALL) --build-arg BLENDER_SHA256=$(BLENDER_SHA256) \
	  -t $(IMAGE):$(TAG) .
