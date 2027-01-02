# syntax=docker/dockerfile:1
#
# Build from the repository root:
#   docker build -f docker/Dockerfile -t twoletterai/agent .
#
# Or use docker-compose.yaml in the repository root.

# ---- build ---------------------------------------------------------------
FROM golang:1.26-bookworm AS build
WORKDIR /build

# Download modules first so they stay cached when only source changes.
COPY src/go.mod src/go.sum src/
RUN cd src && go mod download

COPY src/ src/
COPY examples/ examples/

# Docker sets these to the platform being built. A default here would win over that.
ARG TARGETOS
ARG TARGETARCH
ENV CGO_ENABLED=0 GOOS=${TARGETOS} GOARCH=${TARGETARCH}

RUN cd src \
 && go build -trimpath -ldflags="-s -w" -o /out/bin/agent ./cmd/agent \
 && go build -trimpath -ldflags="-s -w" -o /out/bin/agentctl ./cmd/agentctl

# Example tool packages, laid out the way the agent expects:
# <dir>/<name>/tool.yaml and, for Go packages, bin/<os>-<arch>/<name>.
RUN mkdir -p /out/tools \
 && cp -r examples/tools/hostinfo examples/tools/s3 /out/tools/ \
 && rm -rf /out/tools/hostinfo/bin /out/tools/hostinfo/*.go /out/tools/hostinfo/go.* \
 && cd examples/tools/hostinfo \
 && go build -trimpath -ldflags="-s -w" -o /out/tools/hostinfo/bin/${TARGETOS}-${TARGETARCH}/hostinfo .

# ---- run -----------------------------------------------------------------
FROM debian:bookworm-slim

# CA certificates for TLS to the Claude API, taken from the build image so
# this stage needs no package downloads. Tool packages that need more (for
# example uvx for Python MCP servers) can extend this image.
COPY --from=build /etc/ssl/certs/ca-certificates.crt /etc/ssl/certs/ca-certificates.crt

RUN useradd --system --uid 10001 --home-dir /data --shell /usr/sbin/nologin agent \
 && mkdir -p /data/memory /data/shared \
 && chown -R agent:agent /data

COPY --from=build /out/bin/ /usr/local/bin/
COPY --from=build /out/tools/ /opt/agent/tools/
COPY docker/agent.yaml /etc/agent/agent.yaml

USER agent
WORKDIR /data
# Memory and shared files. Mount a volume here to keep them.
VOLUME /data
EXPOSE 7700

# Where agentctl finds the client token when run inside the container.
ENV AGENT_TOKEN_FILE=/data/token

# The agent needs ANTHROPIC_API_KEY.
ENTRYPOINT ["agent", "-config", "/etc/agent/agent.yaml"]
