ARG GO_IMAGE=docker.io/library/golang:1.26.11-bookworm
ARG RUNTIME_IMAGE=docker.io/library/debian:bookworm-slim

FROM ${GO_IMAGE} AS build

WORKDIR /src

COPY go.mod go.sum ./
RUN go mod download

COPY cmd ./cmd
COPY internal ./internal

RUN CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o /out/qaqd ./cmd/qaqd \
    && CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o /out/qaq ./cmd/qaq \
    && CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o /out/qaq-feishu ./cmd/qaq-feishu \
    && CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o /out/qaq-bench ./cmd/qaq-bench

FROM ${RUNTIME_IMAGE}

RUN apt-get update \
    && apt-get install -y --no-install-recommends ca-certificates curl \
    && rm -rf /var/lib/apt/lists/* \
    && groupadd --gid 10001 qaq \
    && useradd --uid 10001 --gid 10001 --no-create-home --shell /usr/sbin/nologin qaq \
    && mkdir -p /data \
    && chown -R qaq:qaq /data

COPY --from=build /out/ /usr/local/bin/

LABEL org.opencontainers.image.title="QAQ Agent Minimal Loop" \
      org.opencontainers.image.version="0.1.0-minimal-loop" \
      org.opencontainers.image.description="Minimal closed-loop build for benchmark data generation and new-feature testing; not production-ready." \
      org.opencontainers.image.licenses="UNLICENSED"

USER qaq
WORKDIR /data

CMD ["qaqd", "-config", "/opt/qaq/config.toml", "-seed", "/opt/qaq/corpus", "-addr", "0.0.0.0:8096"]
