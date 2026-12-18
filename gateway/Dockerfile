# Build from the repository root:
#   docker build -f gateway/Dockerfile -t watchword-gateway .
#
# The runtime image only needs ca-certificates for remote (http) upstreams.
# For stdio upstreams that run through npx/uvx, pick a runtime that has them:
#   docker build -f gateway/Dockerfile --build-arg RUNTIME_IMAGE=node:22-alpine -t watchword-gateway .
ARG RUNTIME_IMAGE=alpine:3.21

FROM --platform=$BUILDPLATFORM golang:1.24-alpine AS builder
ARG TARGETOS TARGETARCH
WORKDIR /app
COPY go.mod go.sum ./
RUN go mod download
COPY . .
RUN CGO_ENABLED=0 GOOS=$TARGETOS GOARCH=$TARGETARCH go build -o /watchword-gateway ./gateway/cmd/watchword-gateway

FROM ${RUNTIME_IMAGE}
RUN apk add --no-cache ca-certificates 2>/dev/null || true
COPY --from=builder /watchword-gateway /usr/local/bin/watchword-gateway
# Token store for OAuth secrets lives here; mount a volume.
RUN mkdir -p /data/tokens && chmod 700 /data/tokens
ENV WATCHWORD_GW_CONFIG=/etc/watchword-gateway/config.yaml \
    WATCHWORD_GW_LISTEN=0.0.0.0:3001
EXPOSE 3001
HEALTHCHECK --interval=30s --timeout=3s CMD wget -q -O /dev/null --header "Host: localhost" http://127.0.0.1:3001/healthz || exit 1
ENTRYPOINT ["watchword-gateway"]
CMD ["serve"]
