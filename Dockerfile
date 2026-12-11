FROM golang:1.27-alpine AS build
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY . .
RUN CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o /webx ./cmd/webx
RUN CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o /webxd ./cmd/webxd

# Both runtime images run as UID/GID 65532 (the conventional "nonroot"). State
# lives under /data — HOME points there so ~/.webx resolves to /data/.webx.
# /data is created and chowned in the image, so a fresh named volume mounted
# on it inherits that ownership; bind mounts must be chowned 65532 on the host.
FROM alpine:3.21 AS base
RUN apk add --no-cache ca-certificates \
    && addgroup -g 65532 -S webx \
    && adduser -u 65532 -S -G webx -h /data -s /sbin/nologin webx \
    && mkdir -p /data && chown 65532:65532 /data
ENV HOME=/data \
    WEBX_INDEX_DB=/data/index.db
USER 65532:65532
WORKDIR /data
EXPOSE 8080

# webxd — durable edition; multi-worker job claims via Postgres SKIP LOCKED.
# Render (--render/--auto-render) needs a Chrome host or WEBX_RENDER_URL —
# these images are intentionally Chrome-free.
FROM base AS webxd
COPY --from=build /webxd /usr/local/bin/webxd
VOLUME /data
HEALTHCHECK --interval=30s --timeout=3s --start-period=10s \
  CMD wget -q -O /dev/null http://127.0.0.1:8080/health || exit 1
ENTRYPOINT ["webxd"]
CMD ["--addr", ":8080"]

# Last stage = default `docker build .` target: the CLI/server image.
FROM base AS webx
COPY --from=build /webx /usr/local/bin/webx
VOLUME /data
HEALTHCHECK --interval=30s --timeout=3s --start-period=10s \
  CMD wget -q -O /dev/null http://127.0.0.1:8080/health || exit 1
ENTRYPOINT ["webx"]
CMD ["serve", "--addr", ":8080"]
