# mona-mcp — MoNA spectral library MCP server.
#
# Two things this file must keep doing right, both learned the hard way:
#
#  1. GOARCH must follow the TARGET host, not the build machine. An arm64 image
#     built on a Mac and run on the amd64 head serves traffic fine (the Go
#     binary is statically linked, so the arch mismatch is invisible to the
#     request path) but every in-container helper binary fails with
#     "exec format error" — which is exactly how this image reported
#     `unhealthy` for 615 straight probes on 2026-12-08 while healthz was
#     actually answering. Always build with --platform linux/amd64 here.
#
#  2. The healthcheck must not depend on a second binary. `wget` and `curl`
#     are both absent from the alpine runtime stage by default; adding either
#     means the probe's fate is tied to that package's arch. The image builds a
#     tiny `mona-mcp-healthcheck` from the same Go toolchain and GOARCH as the
#     server, so the probe cannot mismatch the way a distro package can.
#
# Build (never without the platform pin):
#   docker buildx build --platform linux/amd64 -t mona-mcp:latest --load .

# ---- stage 1: build server and healthcheck ---------------------------------
# --platform=$BUILDPLATFORM keeps the toolchain native during the build (fast);
# TARGETOS/TARGETARCH name the artifact the image will actually run.
FROM --platform=$BUILDPLATFORM golang:1.25-alpine AS builder

ARG TARGETOS
ARG TARGETARCH

WORKDIR /build

COPY go.mod go.sum ./
RUN go mod download

COPY cmd/ cmd/
# Cross-compile for the TARGET platform. Never hard-code GOARCH — that is what
# put an arm64 binary on an amd64 host.
RUN CGO_ENABLED=0 GOOS=${TARGETOS:-linux} GOARCH=${TARGETARCH:-amd64} \
    go build -trimpath -ldflags="-s -w" -o mona-mcp ./cmd/mona-mcp && \
    CGO_ENABLED=0 GOOS=${TARGETOS:-linux} GOARCH=${TARGETARCH:-amd64} \
    go build -trimpath -ldflags="-s -w" -o mona-mcp-healthcheck ./cmd/mona-mcp-healthcheck

# ---- stage 2: runtime -------------------------------------------------------
FROM alpine:3.19

RUN apk --no-cache add ca-certificates

WORKDIR /app

COPY --from=builder /build/mona-mcp .
COPY --from=builder /build/mona-mcp-healthcheck /usr/local/bin/mona-mcp-healthcheck

ENV PORT=8080 \
    VERSION=1.0.0

EXPOSE 8080

# The probe is the same-toolchain binary above, so it can never be the thing
# that is architecturally wrong.
HEALTHCHECK --interval=30s --timeout=3s --start-period=5s --retries=3 \
    CMD ["/usr/local/bin/mona-mcp-healthcheck"]

CMD ["./mona-mcp"]