# One image, two containers: `gtd-review` (the bot) and `vault-sync` (obsidian-headless on the shared vault PVC).
FROM golang:1.27-alpine AS build
WORKDIR /src
COPY go.mod go.sum ./
RUN --mount=type=cache,target=/go/pkg/mod go mod download
COPY cmd ./cmd
COPY internal ./internal
ARG VERSION=dev
RUN --mount=type=cache,target=/go/pkg/mod --mount=type=cache,target=/root/.cache/go-build \
    CGO_ENABLED=0 go build -trimpath -ldflags "-s -w -X main.version=${VERSION}" -o /out/gtd-review ./cmd/gtd-review

FROM node:24-bookworm-slim AS production
RUN apt-get update \
 && apt-get install -y --no-install-recommends ca-certificates \
 && rm -rf /var/lib/apt/lists/* \
 && npm install -g obsidian-headless@0.0.14 \
 && npm cache clean --force \
 && groupadd -g 568 gtd && useradd -u 568 -g 568 -M -s /usr/sbin/nologin gtd
COPY --from=build /out/gtd-review /usr/local/bin/gtd-review
COPY --chmod=0755 docker/vault-sync.sh /usr/local/bin/vault-sync
ARG VERSION=dev
ARG GIT_SHA=unknown
ARG BUILD_TIME=unknown
LABEL org.opencontainers.image.version=${VERSION} org.opencontainers.image.revision=${GIT_SHA} org.opencontainers.image.created=${BUILD_TIME}
USER 568:568
ENTRYPOINT ["gtd-review"]
CMD ["serve"]
