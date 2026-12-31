FROM golang:1.27-bookworm AS builder
WORKDIR /go/src/app

# Install build dependencies for CGO (SQLite)
RUN apt-get update && apt-get install -y gcc libc6-dev && rm -rf /var/lib/apt/lists/*

# Build identity for /version.json. The shared kaniko template passes these;
# -require fails the build if no commit is known.
ARG CI_COMMIT_SHA
ARG CI_COMMIT_REF_NAME
ARG CI_PIPELINE_ID

# Copy source and build
COPY . .
# The CI builder (kaniko) stores what every RUN leaves behind, also in stages
# that are thrown away. So whatever only this step needs is deleted in the same
# RUN: the Go build cache and the downloaded modules.
RUN export GOCACHE=/tmp/go-build && \
    go mod download && \
    LDF=$(go run git.aegis-hq.xyz/coldforge/cloistr-common/buildinfo/ldflags -require) && \
    CGO_ENABLED=1 go build -ldflags "-w -s $LDF" -o ./bin/blossom ./cmd/api/main.go && \
    CGO_ENABLED=1 go build -ldflags "-w -s $LDF" -o ./bin/blossom-rewrap-keys ./cmd/rewrap-keys && \
    CGO_ENABLED=1 go build -ldflags "-w -s $LDF" -o ./bin/blossom-copy-db-objects ./cmd/copy-db-objects && \
    rm -rf "$GOCACHE" "$(go env GOMODCACHE)"

# Runtime image - need glibc for CGO
FROM debian:bookworm-slim
RUN apt-get update && apt-get install -y ca-certificates && rm -rf /var/lib/apt/lists/*

COPY --from=builder /go/src/app/bin/blossom /usr/local/bin/blossom
COPY --from=builder /go/src/app/bin/blossom-rewrap-keys /usr/local/bin/blossom-rewrap-keys
COPY --from=builder /go/src/app/bin/blossom-copy-db-objects /usr/local/bin/blossom-copy-db-objects
COPY --from=builder /go/src/app/db/migrations /app/db/migrations

# Create data directories
RUN mkdir -p /data/blobs /data/db

WORKDIR /app
EXPOSE 8000/tcp
CMD ["/usr/local/bin/blossom"]
