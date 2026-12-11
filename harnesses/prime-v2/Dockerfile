# syntax=docker/dockerfile:1
# Multi-stage build for the Guild v0.9 Prime v2 Harness: compiles the zero-kagent
# Go gRPC shim (guild-harness-prime) and bundles prime-agent v0.10.7 + Python kernel.
# Build from the repository root:
#   docker build -f harnesses/prime-v2/Dockerfile -t registry.example.com/platform/guild-harness-prime:0.10.7-v2 .

FROM golang:1.27.3-bookworm AS shim
WORKDIR /src/server

COPY server/go.mod server/go.sum ./
RUN go mod download

COPY server/ ./

ARG GUILD_BUILD_VERSION=0.10.7-v2
ARG GUILD_BUILD_COMMIT=unknown

RUN CGO_ENABLED=0 GOOS=linux go build \
    -trimpath \
    -ldflags="-s -w -X main.Version=${GUILD_BUILD_VERSION} -X main.Commit=${GUILD_BUILD_COMMIT}" \
    -o /out/guild-harness-prime \
    ./cmd/guild-harness-prime

FROM debian:bookworm-slim
ARG TARGETARCH
RUN apt-get update \
    && apt-get install -y --no-install-recommends ca-certificates curl git libcap2-bin python3 python3-venv bash \
    && rm -rf /var/lib/apt/lists/*
RUN set -eu; \
    version=0.10.7; \
    case "$TARGETARCH" in \
      amd64) arch=x64; digest=a14141f82aebc88c98f0bc9c78a3def758c5c9d8851acdddcacae1ea337bd600 ;; \
      arm64) arch=arm64; digest=2fdaff57954552d3d638b6ca5fc832af7b336aed1b34a680758844cf93203167 ;; \
      *) echo "Unsupported Prime Agent architecture: $TARGETARCH" >&2; exit 1 ;; \
    esac; \
    curl -fLSs "https://github.com/PrimeIntellect-ai/prime-agent/releases/download/v$version/prime-agent-$version-linux-$arch.tar.gz" -o /tmp/prime-agent.tar.gz; \
    echo "$digest  /tmp/prime-agent.tar.gz" | sha256sum -c; \
    mkdir -p /usr/local/share/prime-agent /data/workspace /data/turns; \
    tar -xzf /tmp/prime-agent.tar.gz -C /usr/local/share/prime-agent; \
    mv /usr/local/share/prime-agent/prime-agent /usr/local/bin/prime-agent; \
    rm /tmp/prime-agent.tar.gz
RUN python3 -m venv /opt/prime-kernel \
    && /opt/prime-kernel/bin/pip install --no-cache-dir \
       /usr/local/share/prime-agent/prime-agent-runtime requests httpx pyyaml tomli python-dotenv \
       pandas numpy scipy beautifulsoup4 lxml pillow
COPY --from=shim /out/guild-harness-prime /usr/local/bin/guild-harness-prime
COPY --chmod=0755 harnesses/prime-v2/entrypoint.sh /usr/local/bin/entrypoint.sh
RUN groupadd -g 10001 -r guild \
    && useradd -u 10001 -g guild -m -s /bin/bash guild \
    && setcap cap_net_bind_service=+ep /usr/local/bin/guild-harness-prime \
    && chown -R 10001:10001 /data
ENV PI_PACKAGE_DIR=/usr/local/share/prime-agent \
    PRIME_AGENT_KERNEL_PYTHON=/opt/prime-kernel/bin/python \
    RLM_GLOBAL_HARNESS_STATE_DIR=/dev/null \
    RLM_MAX_DEPTH=0 \
    GUILD_HARNESS_GRPC_ADDR=:80 \
    GUILD_HARNESS_HEALTH_ADDR=:8081
USER 10001:10001
WORKDIR /data
EXPOSE 80 8081
ENTRYPOINT ["/usr/local/bin/entrypoint.sh"]
