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
    go build -trimpath -ldflags '-s -w' -o /out/ ./cmd/boxd ./cmd/boxd-init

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

# amazon-efs-utils: the mount helper boxd-init runs when a box is created with
# a shared workspace (README.md, "A mounted workspace"). From AWS's package
# repository for Debian 13; the signing key is checked against the digest
# below, so a changed key fails the build instead of being trusted.
#   connection_mode = endpoint   EFS Endpoints on port 443 only: a box is not
#                                in the file system's VPC, and the default
#                                first waits for a mount target it cannot reach
#   optimize_readahead = false   /sys is read-only in a box
#   retry_nfs_mount_command = false   one attempt: a refused mount is then
#                                reported at once, not after two more
#                                attempts of 15 s each; boxd-init has its
#                                own limit for the whole mount
# WITH_EFS=false leaves it out (about 30 MB less, compressed); such an image
# refuses a workspace.
ARG WITH_EFS=true
ARG EFS_UTILS_REPO=https://amazon-efs-utils.aws.com
ARG EFS_UTILS_SIGNER_SHA256=85e3b74edc649954c0112c5a3917bd3d496a3aea136d4e965d05e4b52c374dc4
ARG EFS_UTILS_MIN_VERSION=4.0.1
RUN set -eu; \
    [ "${WITH_EFS}" = "true" ] || exit 0; \
    curl -fsSL "${EFS_UTILS_REPO}/efs-utils.gpg" -o /usr/share/keyrings/efs-utils.gpg; \
    echo "${EFS_UTILS_SIGNER_SHA256}  /usr/share/keyrings/efs-utils.gpg" | sha256sum -c -; \
    echo "deb [signed-by=/usr/share/keyrings/efs-utils.gpg] ${EFS_UTILS_REPO}/repo/deb/debian/13 13 main" \
      > /etc/apt/sources.list.d/efs-utils.list; \
    apt-get update; \
    apt-get install -y --no-install-recommends amazon-efs-utils; \
    rm -rf /var/lib/apt/lists/* /etc/apt/sources.list.d/efs-utils.list; \
    dpkg --compare-versions "$(dpkg-query -W -f '${Version}' amazon-efs-utils)" ge "${EFS_UTILS_MIN_VERSION}"; \
    conf=/etc/amazon/efs/efs-utils.conf; \
    sed -i -e 's/^connection_mode = auto$/connection_mode = endpoint/' \
           -e 's/^optimize_readahead = true$/optimize_readahead = false/' \
           -e 's/^retry_nfs_mount_command = true$/retry_nfs_mount_command = false/' "${conf}"; \
    grep -q '^connection_mode = endpoint$' "${conf}"; grep -q '^optimize_readahead = false$' "${conf}"; \
    grep -q '^retry_nfs_mount_command = false$' "${conf}"; \
    # Only boxd-init mounts, and it is root already.
    chmod u-s /sbin/mount.nfs; \
    test -x /sbin/mount.efs; test -x /usr/bin/efs-proxy; test -x /usr/bin/amazon-efs-mount-watchdog

# Commands, the shell and file operations all run as this user, never as root.
RUN groupadd --gid 1000 box \
 && useradd --uid 1000 --gid 1000 --create-home --shell /bin/bash box \
 && mkdir -p /workspace \
 && chown box:box /workspace

# PYTHON_DATA=true makes the data variant: Python with the pinned packages of
# requirements-data.txt (numpy, pandas, matplotlib, scipy, scikit-learn,
# office and PDF documents, HTTP, HTML), for an environment that runs code
# (README.md, "Code"). They live in a virtual environment that is first on
# PATH, so `python3` and `pip` of a box are its own and the system's Python,
# which the mount helper runs on, stays as Debian ships it. The environment
# belongs to the user of the box: `pip install` works, for that box. About
# 200 MB more, compressed.
ARG PYTHON_DATA=false
COPY requirements-data.txt warmup-data.py /usr/local/share/boxd/
RUN set -eu; \
    [ "${PYTHON_DATA}" = "true" ] || exit 0; \
    apt-get update; \
    apt-get install -y --no-install-recommends python3 python3-venv; \
    rm -rf /var/lib/apt/lists/*; \
    python3 -m venv /opt/python; \
    /opt/python/bin/pip install --no-cache-dir --only-binary=:all: --no-deps \
      -r /usr/local/share/boxd/requirements-data.txt; \
    /opt/python/bin/pip check; \
    chown -R box:box /opt/python; \
    # As the box runs it: no display, and the font list of matplotlib is made
    # here, not by the first chart of every box.
    su box -s /bin/sh -c 'cd /tmp && HOME=/home/box MPLBACKEND=Agg \
      /opt/python/bin/python3 /usr/local/share/boxd/warmup-data.py --check'

COPY --from=build /out/boxd /out/boxd-init /usr/local/bin/

# The image starts as root and stays so for one program: boxd-init, process
# 1, which starts boxd as the user box (no capabilities, no_new_privs) and
# mounts a workspace when a box is created with one. Everything a box runs is
# a child of boxd. An image built on this one must end with USER root too;
# with another user boxd-init becomes boxd at once and the image cannot mount.
USER root
WORKDIR /workspace
# MPLBACKEND: a box has no display; matplotlib draws into files.
# BOXD_WARMUP_COMMAND: what the build warmup hook of the runtime runs
# (README.md, /warmup). In the data variant it reads the packages once, which
# is what makes the first import of a box take a second and not half a
# minute; create the runtime with the hook. Without the packages, nothing.
ENV HOME=/home/box \
    BOXD_WARMUP_COMMAND="[ ! -x /opt/python/bin/python3 ] || /opt/python/bin/python3 /usr/local/share/boxd/warmup-data.py" \
    SHELL=/bin/bash \
    PATH=/opt/python/bin:/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin \
    MPLBACKEND=Agg \
    BOXD_ROOT=/workspace \
    BOXD_CONTRACT_ADDR=0.0.0.0:8080 \
    BOXD_BOX_ADDR=0.0.0.0:8000

# 8080: the Runtime container contract (/ping, /invocations).
# 8000: the box protocol; it must be listed in the runtime's allowedPorts.
EXPOSE 8080 8000

ENTRYPOINT ["/usr/local/bin/boxd-init"]
