# etunneld multi-stage build: static Go binary on distroless.
# OAuth/webhook outbound calls need CA certificates, hence nonroot (which
# bundles them) instead of distroless/static.

FROM golang:1.27-alpine AS build
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY . .
RUN CGO_ENABLED=0 go build -trimpath -ldflags="-s -w -X github.com/topcheer/etunnel/server.Version=$(cat VERSION)" -o /out/etunneld ./cmd/etunneld
# The final image runs as uid 65532; create its state directory with that
# owner here (distroless has no shell/mkdir, and a root-owned VOLUME would be
# unwritable for the server).
RUN mkdir -p /out/data

FROM gcr.io/distroless/base-debian12:nonroot
COPY --from=build --chown=65532:65532 /out/etunneld /etunneld
COPY --from=build --chown=65532:65532 /out/data /var/lib/etunnel
# Persistent state: the default accounts store is
# /var/lib/etunnel/accounts.json (ACME caches also live below this directory).
VOLUME /var/lib/etunnel
EXPOSE 8080 7946 7946/udp
USER nonroot
ENTRYPOINT ["/etunneld"]
