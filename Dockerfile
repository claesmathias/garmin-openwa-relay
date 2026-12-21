# Build stage
FROM golang:1.27-alpine AS builder

ARG VERSION=dev
ARG COMMIT=unknown

RUN apk add --no-cache git

WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY . .

RUN CGO_ENABLED=0 go build \
    -ldflags "-s -w -X main.Version=${VERSION} -X main.Commit=${COMMIT} -X main.BuildTime=$(date -u +%Y-%m-%dT%H:%M:%SZ)" \
    -o /garmin-openwa-relay \
    ./cmd/garmin-openwa-relay

# Runtime stage
FROM alpine:3.25

# apk upgrade also patches the packages that come with the base image (busybox, OpenSSL).
RUN apk upgrade --no-cache && apk add --no-cache ca-certificates ffmpeg tzdata su-exec

COPY --from=builder /garmin-openwa-relay /usr/local/bin/garmin-openwa-relay
COPY docker-entrypoint.sh /usr/local/bin/docker-entrypoint.sh
RUN chmod +x /usr/local/bin/docker-entrypoint.sh

# A fixed ID: one picked by adduser -S moves when the base image adds system
# users (100:101 became 101:102 with Alpine 3.25), and /data then stays owned
# by the old one. The entrypoint moves files over to this ID.
RUN addgroup -S -g 10001 relay && adduser -S -u 10001 -G relay relay

WORKDIR /data
VOLUME ["/data"]

ENTRYPOINT ["docker-entrypoint.sh"]
EXPOSE 8090
# Probes the relay's /healthz on loopback (port from openwa.webhook.listen).
# Unhealthy when Garmin has been disconnected for 5+ minutes.
HEALTHCHECK --interval=30s --timeout=10s --start-period=60s --retries=3 \
    CMD ["garmin-openwa-relay", "healthcheck", "-config", "/data/config.yaml"]
CMD ["run", "-config", "/data/config.yaml"]
