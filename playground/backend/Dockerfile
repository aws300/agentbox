# agentbox playground backend. Images are linux/arm64:
#
#   make -C ../protos gen-python                      # the stubs are gitignored
#   docker buildx build --platform linux/arm64 -t agentbox-playground-backend .
#
# What the image holds besides the server:
#
#   - The Claude Agent SDK. Its wheel bundles the `claude` CLI as a standalone executable
#     for the image's architecture (claude_agent_sdk/_bundled/claude), and the SDK starts
#     that file. No Node.js and no separate CLI installation is needed. The model is reached
#     on Amazon Bedrock with the pod's IAM role (CLAUDE_CODE_USE_BEDROCK is set by the
#     backend for the SDK's process; see src/app/playground/agent.py).
#   - Playwright WITHOUT a browser. The agent's browser tools connect to a cloud browser
#     over CDP through agentbox, so `playwright install` is never run and no browser
#     libraries are installed. Playwright's driver is a Node.js binary inside its wheel;
#     on linux/arm64 it links libatomic, which python:slim does not have (libatomic1).

# ── Stage 1: install Python dependencies + application ───────────────────────
FROM python:3.13-slim AS builder

RUN apt-get update && apt-get install -y --no-install-recommends \
    gcc g++ \
    && rm -rf /var/lib/apt/lists/*

WORKDIR /build

RUN python -m venv /opt/venv
ENV PATH="/opt/venv/bin:$PATH"

# requirements.txt is exported from uv.lock with hashes, so the image gets exactly the
# locked versions.
COPY requirements.txt ./
RUN pip install --no-cache-dir --require-hashes -r requirements.txt

COPY pyproject.toml README.md ./

COPY src/ ./src/
RUN pip install --no-cache-dir --no-deps .
# Importing the service registry imports every generated stub and the agent. Without this
# a build from a checkout that never ran gen-python would produce an image that cannot
# start. The second check is for what ships as package data or inside a wheel: the
# rate-limit script, and the `claude` CLI the SDK runs.
RUN python -c "import app.services"
RUN python -c "from infra.ratelimit import REDIS_SCRIPT_PATH; assert REDIS_SCRIPT_PATH.is_file()" \
    && /opt/venv/lib/python3.13/site-packages/claude_agent_sdk/_bundled/claude --version

# ── Stage 2: runtime ─────────────────────────────────────────────────────────
FROM python:3.13-slim

RUN apt-get update && apt-get install -y --no-install-recommends \
    ca-certificates \
    procps \
    curl \
    libatomic1 \
    && rm -rf /var/lib/apt/lists/*

COPY --from=builder /opt/venv /opt/venv
ENV PATH="/opt/venv/bin:$PATH"
# The driver of the agent's browser tools must start in THIS stage's system: a missing
# shared library shows only when the first browser tool runs, as "could not connect".
RUN /opt/venv/lib/python3.13/site-packages/playwright/driver/node --version

# A home directory: the `claude` CLI and Playwright's driver expect one. Conversation
# transcripts go to a private directory under /tmp (playground.agent.stateDir), so /tmp
# must be writable.
RUN groupadd -g 1000 core && \
    useradd -m -u 1000 -g 1000 -s /sbin/nologin core

WORKDIR /app
RUN chown core:core /app
COPY --chown=core:core configs/ ./configs/

USER core
ENV HOME=/home/core

# 8080 — Connect, gRPC-Web and REST (the page's API)
# 8081 — native gRPC (in-cluster, Bearer only; not routed)
# 9090 — Prometheus metrics
EXPOSE 8080 8081 9090

CMD ["app-server"]
