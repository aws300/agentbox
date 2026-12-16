# syntax=docker/dockerfile:1
#
# agentbox Blender environment for Amazon Bedrock AgentCore Runtime v2: the
# agentbox base image (../base) plus Blender for headless rendering on the CPU
# (see README.md).
#
#   docker buildx build --platform linux/arm64 --build-arg BASE_IMAGE=agentbox-base -t agentbox-blender .
#
# Where Blender comes from:
#
#   - Default: Debian's own `blender` package, for the architecture of the
#     image. Blender publishes no official Linux build for ARM64, the default
#     architecture of AgentCore Runtime.
#   - BLENDER_TARBALL: a portable build as a .tar.xz with one top-level
#     directory, either an https URL or the name of a file in the build
#     context. For linux/amd64 that can be the official release from
#     https://download.blender.org/release/; for linux/arm64, a build of your
#     own. Give BLENDER_SHA256 with it.

ARG BASE_IMAGE=agentbox-base
ARG DEBIAN_VERSION=trixie-slim

# Unpacks the portable build, if one is given. The tarball is in no layer of
# the final image; without one this stage leaves /opt/blender empty.
FROM --platform=$BUILDPLATFORM debian:${DEBIAN_VERSION} AS portable
ARG BLENDER_TARBALL=""
ARG BLENDER_SHA256=""
RUN --mount=type=bind,target=/context \
    set -eu; mkdir -p /opt/blender; \
    if [ -n "${BLENDER_TARBALL}" ]; then \
      apt-get update; \
      apt-get install -y --no-install-recommends ca-certificates curl xz-utils; \
      case "${BLENDER_TARBALL}" in \
        https://*) curl -fsSL --retry 3 -o /tmp/blender.tar.xz "${BLENDER_TARBALL}" ;; \
        *) cp "/context/${BLENDER_TARBALL}" /tmp/blender.tar.xz ;; \
      esac; \
      if [ -n "${BLENDER_SHA256}" ]; then echo "${BLENDER_SHA256}  /tmp/blender.tar.xz" | sha256sum -c -; fi; \
      tar -xJf /tmp/blender.tar.xz -C /opt/blender --strip-components=1; \
      cd /opt/blender; \
      # Not needed to render without a display: translations of the user
      # interface, desktop integration, Python's own test suite and Tk.
      rm -rf ./*/datafiles/locale readme.html blender.desktop blender-launcher blender-thumbnailer \
             ./*/python/lib/python*/test ./*/python/lib/python*/idlelib ./*/python/lib/python*/tkinter \
             ./*/python/lib/python*/turtledemo; \
      find . -name __pycache__ -type d -prune -exec rm -rf {} +; \
    fi

FROM ${BASE_IMAGE}
USER root
COPY --from=portable /opt/blender /opt/blender
# A portable build carries its own libraries and needs only the system ones it
# links to. Debian's package brings its dependencies with it.
RUN set -eu; \
    apt-get update; \
    if [ -x /opt/blender/blender ]; then \
      apt-get install -y --no-install-recommends \
        libatomic1 libdrm2 libegl1 libgl1 libice6 libsm6 libx11-6 libxcb1 libxext6 libxfixes3 libxi6 \
        libxkbcommon0 libxrender1 libxxf86vm1; \
      ln -s /opt/blender/blender /usr/local/bin/blender; \
    else \
      rmdir /opt/blender; \
      apt-get install -y --no-install-recommends blender; \
    fi; \
    rm -rf /var/lib/apt/lists/* /usr/share/doc/* /usr/share/man/* /usr/share/locale/*; \
    HOME=/tmp blender --version | head -1

COPY --chmod=0755 blender-smoke /usr/local/bin/blender-smoke
COPY smoke.py /usr/local/share/agentbox/blender-smoke.py

# A session of Runtime platform version V2 restores a snapshot, and files of
# the snapshot are slow the first time they are read: without preparation the
# first `blender` of a session takes about a minute. boxd runs this command
# in the runtime's build warmup hook (POST /warmup), which makes the files it
# reads fast for new sessions. Create the runtime with that hook (README.md).
ENV BOXD_WARMUP_COMMAND="blender-smoke /tmp/blender-warmup.png 64 36 1"

USER box
# Blender keeps its configuration and caches under $HOME (/home/box).
