# Build context is the repository root.

FROM public.ecr.aws/docker/library/golang:1.27-alpine AS gobuild
WORKDIR /src/server

COPY server/go.mod server/go.sum ./
RUN go mod download

COPY server/ ./

ARG GUILD_BUILD_VERSION=dev
ARG GUILD_BUILD_COMMIT=unknown

RUN CGO_ENABLED=0 GOOS=linux go build \
    -trimpath \
    -ldflags="-s -w -X main.Version=${GUILD_BUILD_VERSION} -X main.Commit=${GUILD_BUILD_COMMIT}" \
    -o /out/guild-sandboxd \
    ./cmd/guild-sandboxd

FROM public.ecr.aws/docker/library/debian:bookworm-slim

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
    && mkdir -p /app /data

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

COPY --from=gobuild /out/guild-sandboxd /app/guild-sandboxd

RUN groupadd -g 10001 -r guild \
    && useradd -u 10001 -g guild -m -s /bin/bash guild \
    && setcap cap_net_bind_service=+ep /app/guild-sandboxd \
    && chown -R 10001:10001 /data /app

ENV PATH="/opt/sandbox-venv/bin:/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin" \
    GUILD_SANDBOX_GRPC_ADDR=:80 \
    GUILD_SANDBOX_HEALTH_ADDR=:8081 \
    GUILD_SANDBOX_DATA_DIR=/data

USER 10001:10001
WORKDIR /data
EXPOSE 80 8081

HEALTHCHECK --interval=30s --timeout=3s --start-period=5s --retries=3 \
    CMD curl -fsS http://127.0.0.1:8081/readyz >/dev/null || exit 1

ENTRYPOINT ["/app/guild-sandboxd"]
