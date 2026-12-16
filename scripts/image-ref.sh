#!/usr/bin/env bash
# image-ref.sh: how an image of this repository is named in a registry. Sourced by deploy.sh
# and render-values.sh, so the images that are pushed and the images the chart is told to run
# cannot differ.
#
# Two layouts, chosen by which variable is set:
#
#   IMAGE_REPO      one repository, the component in the tag (what the Release workflow pushes):
#                     <IMAGE_REPO>:<component><IMAGE_TAG_SUFFIX>
#                     ghcr.io/example/agentbox:viewer-backend-0.1.0
#   IMAGE_REGISTRY  one repository per component, a common tag (the usual layout on Amazon ECR,
#                   where a repository is the unit of lifecycle and scan policy):
#                     <IMAGE_REGISTRY>/<component>:<IMAGE_TAG>
#                     111122223333.dkr.ecr.us-west-2.amazonaws.com/agentbox/viewer-backend:20260101-1
#                   IMAGE_TAG defaults to "latest". The repositories must exist.
#
# Components: backend, viewer-backend, viewer-frontend, playground-backend, playground-frontend.

# image_layout: prints "registry" or "repo"; fails when neither variable is set.
image_layout() {
  if [ -n "${IMAGE_REGISTRY:-}" ]; then
    echo registry
  elif [ -n "${IMAGE_REPO:-}" ]; then
    echo repo
  else
    echo "set IMAGE_REPO (one repository) or IMAGE_REGISTRY (one repository per component)" >&2
    return 1
  fi
}

# image_ref COMPONENT: the full reference of a component's image.
image_ref() {
  case "$(image_layout)" in
    registry) printf '%s/%s:%s\n' "${IMAGE_REGISTRY%/}" "$1" "${IMAGE_TAG:-latest}" ;;
    repo)     printf '%s:%s%s\n' "$IMAGE_REPO" "$1" "${IMAGE_TAG_SUFFIX:-}" ;;
    *)        return 1 ;;
  esac
}
