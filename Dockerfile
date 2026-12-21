# Build the manager binary
FROM --platform=$BUILDPLATFORM golang:1.27.1 AS builder
ARG TARGETOS
ARG TARGETARCH

WORKDIR /workspace
# Copy the Go Modules manifests
COPY go.mod go.mod
COPY go.sum go.sum
# cache deps before building and copying source so that we don't need to re-download as much
# and so that source changes don't invalidate our downloaded layer
RUN go mod download

# Copy the Go source (relies on .dockerignore to filter)
COPY . .

# Build
# the GOARCH has no default value to allow the binary to be built according to the host where the command
# was called. For example, if we call make docker-build in a local env which has the Apple Silicon M1 SO
# the docker BUILDPLATFORM arg will be linux/arm64 when for Apple x86 it will be linux/amd64. Therefore,
# by leaving it empty we can ensure that the container and binary shipped on it will have the same platform.
FROM builder AS manager-builder
# The build context has no .git, so the version cannot come from the Go VCS
# build information: pass it in (see internal/version). Empty is allowed.
ARG VERSION
ARG COMMIT
RUN --mount=type=cache,target=/root/.cache/go-build \
    --mount=type=cache,target=/go/pkg \
    CGO_ENABLED=0 GOOS=${TARGETOS:-linux} GOARCH=${TARGETARCH} go build -a \
    -ldflags "-X github.com/kubermatic-labs/sonic-operator/internal/version.version=${VERSION} -X github.com/kubermatic-labs/sonic-operator/internal/version.commit=${COMMIT}" \
    -o manager ./cmd

# Use distroless as minimal base image to package the manager binary
# Refer to https://github.com/GoogleContainerTools/distroless for more details
FROM gcr.io/distroless/static:nonroot AS manager
WORKDIR /
COPY --from=manager-builder /workspace/manager .
USER 65532:65532

ENTRYPOINT ["/manager"]


# State 1: Build agent binaries
FROM builder AS agent-builder
RUN --mount=type=cache,target=/root/.cache/go-build \
    --mount=type=cache,target=/go/pkg \
    CGO_ENABLED=0 GOOS=${TARGETOS:-linux} GOARCH=${TARGETARCH} go build -a -o switch-agent-server cmd/agent/main.go && \
    CGO_ENABLED=0 GOOS=${TARGETOS:-linux} GOARCH=${TARGETARCH} go build -a -o switch-agent-client cmd/agent_cli/main.go

# Stage 2: Final agent image. It holds only the agent binaries: the agent
# starts no program on the switch. Kernel state comes from netlink, daemon
# state from Redis, and checks inside SONiC containers use the Docker Engine
# API when the agent has container access (docs/usage/agent.md).
FROM gcr.io/distroless/static:nonroot AS sonic-agent

WORKDIR /

# Copy the built binaries from builder stage
COPY --from=agent-builder /workspace/switch-agent-server .
COPY --from=agent-builder /workspace/switch-agent-client .

# Expose the service ports
EXPOSE 50051 50051

ENTRYPOINT ["/switch-agent-server"]


