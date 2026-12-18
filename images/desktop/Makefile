# agentbox desktop environment. `make help` lists the targets.

IMAGE      ?= agentbox-desktop
TAG        ?= latest
PLATFORM   ?= linux/arm64
BASE_IMAGE ?= agentbox-base:latest
# The system font for Chinese, Japanese and Korean: fonts-wqy-microhei (small) or fonts-noto-cjk.
CJK_FONT_PACKAGE ?= fonts-wqy-microhei
# false leaves Firefox out.
WITH_BROWSER ?= true

.PHONY: help image smoke

help: ## List the targets.
	@grep -E '^[a-z-]+:.*## ' $(MAKEFILE_LIST) | sed 's/:.*## /\t/'

image: ## Build the image for $(PLATFORM) on top of $(BASE_IMAGE).
	docker buildx build --platform $(PLATFORM) --provenance=false \
	  --build-arg BASE_IMAGE=$(BASE_IMAGE) \
	  --build-arg CJK_FONT_PACKAGE=$(CJK_FONT_PACKAGE) --build-arg WITH_BROWSER=$(WITH_BROWSER) \
	  -t $(IMAGE):$(TAG) .

smoke: ## In a container of $(IMAGE):$(TAG): start the stream, type into the editor, take a screenshot, stop.
	docker run --rm --user box --entrypoint bash $(IMAGE):$(TAG) -c '\
	  sanddesk stream start && sanddesk launch org.xfce.mousepad && sanddesk wait 2000 && \
	  sanddesk write "Hello from agentbox 你好" && sanddesk press ctrl a && \
	  sanddesk screenshot --out /tmp/desktop.png && sanddesk status && sanddesk stop'
