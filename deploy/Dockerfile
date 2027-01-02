FROM node:24-alpine AS web
WORKDIR /src
COPY web/package.json web/package-lock.json ./
RUN npm ci
COPY web/ ./
RUN npm run build

# Compiling the Claude SDK takes 1.5 GB of memory, far more than the rest. So it
# comes first and on its own, and is only repeated when go.mod changes. If that
# happens and Docker is short of memory, run `make down` before `make up`.
FROM golang:1.26-alpine AS claude
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
ENV CGO_ENABLED=0 GOFLAGS="-trimpath -p=1" GOGC=20
RUN go build github.com/anthropics/anthropic-sdk-go/v2

FROM golang:1.26-alpine AS go
COPY --from=claude /root/.cache/go-build /root/.cache/go-build
COPY --from=claude /go/pkg/mod /go/pkg/mod
WORKDIR /src
COPY go.mod go.sum ./
# The libraries are most of the work and rarely change, so they get a layer of their
# own. Two at a time, or a small Docker machine runs out of memory.
ENV CGO_ENABLED=0 GOFLAGS="-trimpath -p=2"
RUN go build \
    github.com/TwiN/go-away github.com/coder/websocket github.com/golang-jwt/jwt/v5 github.com/jackc/pgx/v5/pgxpool \
    github.com/minio/minio-go/v7 github.com/prometheus/client_golang/prometheus/promhttp github.com/redis/go-redis/v9 github.com/twmb/franz-go/pkg/kadm \
    go.etcd.io/etcd/client/v3 google.golang.org/grpc/keepalive \
    go.opentelemetry.io/otel/exporters/otlp/otlptrace/otlptracegrpc
COPY cmd/ cmd/
COPY internal/ internal/
RUN mkdir /out && go build -ldflags="-s -w" -o /out/ ./cmd/gateway ./cmd/canvas ./cmd/scores ./cmd/shop ./cmd/swarm ./cmd/historian ./cmd/mod ./cmd/lookout

FROM gcr.io/distroless/static-debian12:nonroot
COPY --from=go /out/ /bin/
COPY --from=web /src/dist /web
