# Multi-stage build for guild-harness-general: Primary General Harness
# implementing guild.harness.v1.HarnessService natively with zero kagent
# dependencies. Build context is the repository root.

FROM golang:1.24-alpine AS gobuild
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

FROM gcr.io/distroless/static-debian12:nonroot
WORKDIR /app

COPY --from=gobuild /out/guild-harness-general /app/guild-harness-general

ENV GUILD_HARNESS_GRPC_ADDR=:80 \
    GUILD_HARNESS_HEALTH_ADDR=:8081 \
    GUILD_HARNESS_DATA_DIR=/data

USER nonroot:nonroot
EXPOSE 80 8081

ENTRYPOINT ["/app/guild-harness-general"]
