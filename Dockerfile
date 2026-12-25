# syntax=docker/dockerfile:1
FROM --platform=$BUILDPLATFORM golang:1.27-trixie AS build
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY . .
ARG TARGETOS TARGETARCH
RUN --mount=type=cache,target=/root/.cache/go-build \
    CGO_ENABLED=0 GOOS=$TARGETOS GOARCH=$TARGETARCH \
    go build -trimpath -ldflags="-s -w" -o /browser-mcp ./cmd/browser-mcp

FROM debian:trixie-slim
# Not chromium-sandbox: that is the setuid helper, and the sandbox uses
# unprivileged user namespaces instead (see deploy/seccomp.json).
RUN apt-get update \
    && apt-get install -y --no-install-recommends \
        ca-certificates chromium tini xvfb \
        fonts-liberation fonts-noto-core fonts-noto-cjk fonts-noto-color-emoji \
    && rm -rf /var/lib/apt/lists/* \
    && useradd --uid 10001 --create-home browser \
    && install -d -o browser -g browser /data
# Defence in depth; the server already refuses such URLs. Do not add
# DeveloperToolsAvailability: disabling DevTools also blocks the CDP connection.
COPY deploy/chromium-policy.json /etc/chromium/policies/managed/browser-mcp.json
COPY --from=build /browser-mcp /usr/local/bin/browser-mcp

LABEL org.opencontainers.image.title="browser-mcp" \
      org.opencontainers.image.description="MCP server that lets AI agents drive Chromium" \
      org.opencontainers.image.source="https://github.com/denysvitali/browser-mcp"

ENV BROWSER_MCP_DATA_DIR=/data
USER 10001:10001
EXPOSE 8080 8081
HEALTHCHECK --interval=30s --timeout=5s --start-period=30s --start-interval=1s \
    CMD ["browser-mcp", "healthcheck"]
ENTRYPOINT ["tini", "--", "browser-mcp"]
