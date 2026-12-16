#!/usr/bin/env bash
# deploy.sh: build and push the images, package the chart, and install it into the current
# Kubernetes context. Nothing here is specific to one cluster or account: every target comes
# from the environment.
#
# Usage: scripts/deploy.sh <images|chart|deploy|all>
#
#   images  build and push the images of IMAGE_COMPONENTS (docker buildx, IMAGE_PLATFORMS)
#   chart   package the chart and push it to CHART_REGISTRY (oci://...)
#   deploy  helm upgrade --install with HELM_VALUES_FILE and the override rendered by
#           scripts/render-values.sh from the environment (see that script for the inputs)
#   all     images, then deploy
#
# Environment:
#   IMAGE_REPO         one repository for every image, the component in the tag:
#                      <IMAGE_REPO>:<component><IMAGE_TAG_SUFFIX>, e.g. ghcr.io/example/agentbox
#   IMAGE_TAG_SUFFIX   appended to those tags (default: -<short git sha>, or empty outside git)
#   IMAGE_REGISTRY     instead of IMAGE_REPO: one repository per component,
#                      <IMAGE_REGISTRY>/<component>:<IMAGE_TAG>, e.g.
#                      111122223333.dkr.ecr.us-west-2.amazonaws.com/agentbox (the repositories
#                      must exist; see scripts/image-ref.sh). One of the two is required for
#                      images and deploy.
#   IMAGE_TAG          the tag in the IMAGE_REGISTRY layout (default: latest)
#   IMAGE_COMPONENTS   the images to build, space separated. Default: backend viewer-backend
#                      viewer-frontend playground-backend playground-frontend
#   IMAGE_PLATFORMS    default linux/amd64,linux/arm64
#   IMAGE_BUILD_ARGS   further `docker buildx build` arguments, e.g. "--provenance=false"
#   PYTHON             interpreter with grpcio-tools for the playground's generated stubs
#                      (default: playground/backend/.venv/bin/python if it exists, else python3)
#   CHART_REGISTRY     e.g. oci://111122223333.dkr.ecr.us-west-2.amazonaws.com/charts
#   HELM_RELEASE_NAME  default agentbox
#   HELM_NAMESPACE     default agentbox
#   HELM_VALUES_FILE   your values file (issuers, environments, ...); optional
#   HELM_EXTRA_ARGS    further helm arguments, e.g. "--atomic --timeout 10m"
#
# Log in to the registry first (docker login, or for Amazon ECR:
#   aws ecr get-login-password | docker login --username AWS --password-stdin <registry>).
set -euo pipefail

ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
# shellcheck source=scripts/image-ref.sh
. "$ROOT/scripts/image-ref.sh"

IMAGE_PLATFORMS="${IMAGE_PLATFORMS:-linux/amd64,linux/arm64}"
IMAGE_COMPONENTS="${IMAGE_COMPONENTS:-backend viewer-backend viewer-frontend playground-backend playground-frontend}"
HELM_RELEASE_NAME="${HELM_RELEASE_NAME:-agentbox}"
HELM_NAMESPACE="${HELM_NAMESPACE:-agentbox}"
HELM_VALUES_FILE="${HELM_VALUES_FILE:-}"
HELM_EXTRA_ARGS="${HELM_EXTRA_ARGS:-}"
if [ -z "${IMAGE_TAG_SUFFIX+set}" ]; then
  if sha="$(git -C "$ROOT" rev-parse --short=12 HEAD 2>/dev/null)"; then
    IMAGE_TAG_SUFFIX="-${sha}"
  else
    IMAGE_TAG_SUFFIX=""
  fi
fi
export IMAGE_TAG_SUFFIX

log()  { echo "[deploy] $*"; }
fail() { echo "[deploy] ERROR: $*" >&2; exit 1; }

need() {
  local cmd
  for cmd in "$@"; do
    command -v "$cmd" >/dev/null 2>&1 || fail "missing tool: $cmd"
  done
}

# build NAME CONTEXT: build and push the image of a component. In the IMAGE_REPO layout the
# moving tag <IMAGE_REPO>:NAME is pushed as well as the suffixed one.
build() {
  local name="$1" context="$2" ref
  ref="$(image_ref "$name")"
  local tags=(-t "$ref")
  if [ "$(image_layout)" = repo ] && [ -n "$IMAGE_TAG_SUFFIX" ]; then
    tags+=(-t "${IMAGE_REPO}:${name}")
  fi
  log "building ${ref} from ${context} for ${IMAGE_PLATFORMS}"
  # shellcheck disable=SC2086 # IMAGE_BUILD_ARGS is split on purpose
  docker buildx build --platform "$IMAGE_PLATFORMS" ${IMAGE_BUILD_ARGS:-} "${tags[@]}" --push "$context" \
    || fail "build of ${name} failed"
}

# The playground backend's protobuf stubs are generated, not committed, and its Dockerfile
# refuses to build without them (playground/README.md).
playground_stubs() {
  local py="${PYTHON:-}"
  if [ -z "$py" ]; then
    py="$ROOT/playground/backend/.venv/bin/python"
    [ -x "$py" ] || py=python3
  fi
  need make buf
  make -C "$ROOT/playground/protos" gen-python PYTHON="$py" >/dev/null \
    || fail "generating the playground stubs failed (needs buf and a Python with grpcio-tools: PYTHON=...)"
}

# context NAME: the build context of a component.
context() {
  case "$1" in
    backend)             echo "$ROOT/backend" ;;
    viewer-backend)      echo "$ROOT/viewer/backend" ;;
    viewer-frontend)     echo "$ROOT/viewer/frontend" ;;
    playground-backend)  echo "$ROOT/playground/backend" ;;
    playground-frontend) echo "$ROOT/playground/frontend" ;;
    *) fail "unknown image component: $1" ;;
  esac
}

images() {
  image_layout >/dev/null || fail "IMAGE_REPO or IMAGE_REGISTRY is required"
  need docker
  local name dir
  for name in $IMAGE_COMPONENTS; do
    dir="$(context "$name")"
    [ -f "$dir/Dockerfile" ] || fail "no Dockerfile in $dir"
    [ "$name" = playground-backend ] && playground_stubs
    build "$name" "$dir"
  done
}

chart() {
  : "${CHART_REGISTRY:?CHART_REGISTRY is required, e.g. oci://<registry>/charts}"
  need helm
  local dir
  dir="$(mktemp -d)"
  trap 'rm -rf "$dir"' RETURN
  helm package "$ROOT/charts" --destination "$dir" >/dev/null || fail "helm package failed"
  helm push "$dir"/*.tgz "$CHART_REGISTRY" || fail "helm push failed"
}

deploy() {
  image_layout >/dev/null || fail "IMAGE_REPO or IMAGE_REGISTRY is required"
  need helm kubectl
  local override args=()
  override="$(mktemp)"
  trap 'rm -f "$override"' RETURN
  "$ROOT/scripts/render-values.sh" > "$override"
  if [ -n "$HELM_VALUES_FILE" ]; then
    [ -f "$HELM_VALUES_FILE" ] || fail "values file not found: $HELM_VALUES_FILE"
    args+=(--values "$HELM_VALUES_FILE")
  fi
  args+=(--values "$override")
  # shellcheck disable=SC2206 # HELM_EXTRA_ARGS is split on purpose
  args+=(${HELM_EXTRA_ARGS})

  log "release ${HELM_RELEASE_NAME} in namespace ${HELM_NAMESPACE} ($(kubectl config current-context 2>/dev/null || echo in-cluster))"
  helm upgrade --install "$HELM_RELEASE_NAME" "$ROOT/charts" \
    --namespace "$HELM_NAMESPACE" --create-namespace "${args[@]}" \
    || fail "helm upgrade failed"
  kubectl -n "$HELM_NAMESPACE" rollout status "deployment/$(release_fullname)" --timeout=5m \
    || fail "rollout did not finish"
}

# The chart's full name: the release name if it contains "agentbox", else <release>-agentbox.
release_fullname() {
  case "$HELM_RELEASE_NAME" in
    *agentbox*) echo "$HELM_RELEASE_NAME" ;;
    *) echo "${HELM_RELEASE_NAME}-agentbox" ;;
  esac
}

case "${1:-}" in
  images) images ;;
  chart)  chart ;;
  deploy) deploy ;;
  all)    images && deploy ;;
  *)      sed -n '2,34p' "$0" >&2; exit 1 ;;
esac
