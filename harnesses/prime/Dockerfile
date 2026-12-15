# syntax=docker/dockerfile:1
FROM golang:1.27.3-bookworm AS shim
RUN git init -q /src/kagent \
    && git -C /src/kagent fetch --depth 1 https://github.com/kagent-dev/kagent 558e3d761d8ed2b0d23bfef1867a9d1915210121 \
    && git -C /src/kagent checkout --detach FETCH_HEAD
WORKDIR /src/kagent/go
COPY adk/kagent-v1-adk.patch /tmp/lifecycle.patch
RUN git -C /src/kagent apply --include=go/adk/pkg/mcp/lifecycle.go /tmp/lifecycle.patch
COPY prime/shim/ ./cmd/prime-harness/
RUN CGO_ENABLED=0 go build -trimpath -o /out/kagent-prime-harness ./cmd/prime-harness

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
    mkdir -p /usr/local/share/prime-agent /data/workspace; \
    tar -xzf /tmp/prime-agent.tar.gz -C /usr/local/share/prime-agent; \
    mv /usr/local/share/prime-agent/prime-agent /usr/local/bin/prime-agent; \
    rm /tmp/prime-agent.tar.gz
RUN python3 -m venv /opt/prime-kernel \
    && /opt/prime-kernel/bin/pip install --no-cache-dir \
       /usr/local/share/prime-agent/prime-agent-runtime requests httpx pyyaml tomli python-dotenv \
       pandas numpy scipy beautifulsoup4 lxml pillow
COPY --from=shim /out/kagent-prime-harness /usr/local/bin/kagent-prime-harness
COPY --chmod=0755 prime/entrypoint.sh /usr/local/bin/entrypoint.sh
RUN groupadd -g 10001 -r guild \
    && useradd -u 10001 -g guild -m -s /bin/bash guild \
    && setcap cap_net_bind_service=+ep /usr/local/bin/kagent-prime-harness \
    && chown -R 10001:10001 /data
ENV PI_PACKAGE_DIR=/usr/local/share/prime-agent \
    PRIME_AGENT_KERNEL_PYTHON=/opt/prime-kernel/bin/python
USER 10001:10001
WORKDIR /data
EXPOSE 80 8081
ENTRYPOINT ["/usr/local/bin/entrypoint.sh"]
