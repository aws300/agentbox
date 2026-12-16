# agentbox backend. Multi-arch: the build stage runs on the build machine and cross-compiles
# (CGO off), so `docker buildx build --platform linux/amd64,linux/arm64` needs no emulation.
FROM --platform=$BUILDPLATFORM golang:1.27-alpine AS builder
ARG TARGETOS TARGETARCH
WORKDIR /src
COPY go.mod go.sum ./
RUN --mount=type=cache,target=/go/pkg/mod go mod download
COPY . .
RUN --mount=type=cache,target=/go/pkg/mod --mount=type=cache,target=/root/.cache/go-build \
    CGO_ENABLED=0 GOOS=$TARGETOS GOARCH=$TARGETARCH \
    go build -trimpath -ldflags '-s -w' -o /out/server ./cmd/server

# Distroless static: CA certificates and tzdata, no shell, runs as uid 65532.
FROM gcr.io/distroless/static-debian12:nonroot
WORKDIR /app
COPY --from=builder /out/server /app/server
# The local-development configuration and the default Cedar policies. The Helm chart mounts its
# own under /etc/agentbox and points CONFIG_PATH and AGENTBOX_CONFIG there.
COPY configs/ /app/configs/
USER 65532:65532
EXPOSE 8080 8081 8443 9090
ENTRYPOINT ["/app/server"]
