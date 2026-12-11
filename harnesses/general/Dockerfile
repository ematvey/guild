# Multi-stage build for guild-harness-general: Primary General Harness
# implementing guild.harness.v1.HarnessService natively with zero kagent
# dependencies and a rich Debian + Python/CLI sandbox for bash/file execution
# inside Substrate gVisor Actors. Build context is the repository root.

FROM golang:1.27-alpine AS gobuild
WORKDIR /src/server

COPY server/go.mod server/go.sum ./
RUN go mod download

COPY server/ ./

ARG GUILD_BUILD_VERSION=dev
ARG GUILD_BUILD_COMMIT=unknown

RUN CGO_ENABLED=0 GOOS=linux go build \
    -trimpath \
    -ldflags="-s -w -X main.Version=${GUILD_BUILD_VERSION} -X main.Commit=${GUILD_BUILD_COMMIT}" \
    -o /out/guild-harness-general \
    ./cmd/guild-harness-general

FROM debian:bookworm-slim

RUN apt-get update \
    && apt-get install -y --no-install-recommends \
       bash \
       ca-certificates \
       curl \
       diffutils \
       fd-find \
       file \
       gawk \
       git \
       jq \
       less \
       libcap2-bin \
       nodejs \
       patch \
       procps \
       python3 \
       python3-pip \
       python3-venv \
       ripgrep \
       sqlite3 \
       unzip \
       zip \
    && rm -rf /var/lib/apt/lists/* \
    && ln -sf /usr/bin/fdfind /usr/local/bin/fd \
    && mkdir -p /app /data/workspace

RUN python3 -m venv /opt/sandbox-venv \
    && /opt/sandbox-venv/bin/pip install --no-cache-dir --upgrade pip setuptools \
    && /opt/sandbox-venv/bin/pip install --no-cache-dir \
       requests \
       httpx \
       pyyaml \
       pandas \
       numpy \
       scipy \
       matplotlib \
       openpyxl \
       beautifulsoup4 \
       soupsieve \
       lxml \
       pillow \
       pypdf \
       tabulate \
    && printf 'export PATH="/opt/sandbox-venv/bin:$PATH"\n' > /etc/profile.d/sandbox-venv.sh

COPY --from=gobuild /out/guild-harness-general /app/guild-harness-general

RUN groupadd -g 10001 -r guild \
    && useradd -u 10001 -g guild -m -s /bin/bash guild \
    && setcap cap_net_bind_service=+ep /app/guild-harness-general \
    && chown -R 10001:10001 /data /app

ENV PATH="/opt/sandbox-venv/bin:/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin" \
    GUILD_HARNESS_GRPC_ADDR=:80 \
    GUILD_HARNESS_HEALTH_ADDR=:8081 \
    GUILD_HARNESS_DATA_DIR=/data \
    GUILD_HARNESS_WORKSPACE_DIR=/data/workspace

USER 10001:10001
WORKDIR /data/workspace
EXPOSE 80 8081

ENTRYPOINT ["/app/guild-harness-general"]
