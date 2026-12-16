# syntax=docker/dockerfile:1
#
# agentbox base image for Amazon Bedrock AgentCore Runtime v2: a general
# purpose Linux userland plus boxd, the in-box daemon (see README.md).
#
#   docker buildx build --platform linux/arm64 -t agentbox-base .
#
# AgentCore Runtime runs ARM64 by default; pass --platform linux/amd64 only for
# a runtime created with the x86_64 architecture.

ARG GO_VERSION=1.27
ARG DEBIAN_VERSION=trixie-slim

# The builder runs on the build host's architecture and cross-compiles, so no
# emulation is needed to produce an image for another platform.
FROM --platform=$BUILDPLATFORM golang:${GO_VERSION} AS build
ARG TARGETOS=linux
ARG TARGETARCH=arm64
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY . .
RUN CGO_ENABLED=0 GOOS=${TARGETOS} GOARCH=${TARGETARCH} \
    go build -trimpath -ldflags '-s -w' -o /out/boxd ./cmd/boxd

FROM debian:${DEBIAN_VERSION}
# WITH_FFMPEG=true adds ffmpeg (about 400 MB).
ARG WITH_FFMPEG=false
# EXTRA_PACKAGES is a space separated list of additional Debian packages.
ARG EXTRA_PACKAGES=""

RUN apt-get update \
 && apt-get install -y --no-install-recommends \
      bash ca-certificates coreutils curl git jq less openssh-client procps tar unzip xz-utils zip \
      ${EXTRA_PACKAGES} \
 && if [ "${WITH_FFMPEG}" = "true" ]; then apt-get install -y --no-install-recommends ffmpeg; fi \
 && rm -rf /var/lib/apt/lists/*

# Commands, the shell and file operations all run as this user, never as root.
RUN groupadd --gid 1000 box \
 && useradd --uid 1000 --gid 1000 --create-home --shell /bin/bash box \
 && mkdir -p /workspace \
 && chown box:box /workspace

COPY --from=build /out/boxd /usr/local/bin/boxd

USER box
WORKDIR /workspace
ENV HOME=/home/box \
    SHELL=/bin/bash \
    BOXD_ROOT=/workspace \
    BOXD_CONTRACT_ADDR=0.0.0.0:8080 \
    BOXD_BOX_ADDR=0.0.0.0:8000

# 8080: the Runtime container contract (/ping, /invocations).
# 8000: the box protocol; it must be listed in the runtime's allowedPorts.
EXPOSE 8080 8000

ENTRYPOINT ["/usr/local/bin/boxd"]
