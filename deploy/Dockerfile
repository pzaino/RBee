# Multi-stage standalone RBee runtime image recipe (linux/amd64 native CGO).
# Build with deploy/build-container.sh so required immutable base digests,
# verified Go archive and package lock are enforced and recorded. Both base
# images are Alpine Linux 3.24.4 (musl, normally supported stable branch v3.24,
# end of support 2028-06-01) with explicit content digests.

ARG BASE_IMAGE=alpine@sha256:0f49f331d9212aff11b932863be4eb01cdf962969aa86dab7d1ee21ac6f5f52b
ARG RUNTIME_IMAGE=alpine@sha256:0f49f331d9212aff11b932863be4eb01cdf962969aa86dab7d1ee21ac6f5f52b

FROM ${BASE_IMAGE} AS build
ARG GO_TARBALL_URL=https://go.dev/dl/go1.26.12.linux-amd64.tar.gz
ARG GO_TARBALL_SHA256=625e6b3f7170876645a980a9c5813c1bba8b3182ba2d06f002b8dcbb599b9f1f

RUN set -eux; \
    apk add --no-cache \
      gcc=15.2.0-r5 \
      musl-dev=1.2.6-r3 \
      libx11-dev=1.8.14-r0 \
      libxtst-dev=1.2.6-r0 \
      ca-certificates=20261020-r0; \
    wget -q -O /tmp/go.tgz "${GO_TARBALL_URL}"; \
    echo "${GO_TARBALL_SHA256}  /tmp/go.tgz" | sha256sum -c -; \
    tar -C /usr/local -xzf /tmp/go.tgz; \
    rm -f /tmp/go.tgz

ENV PATH=/usr/local/go/bin:${PATH} \
    GOTOOLCHAIN=local \
    GOWORK=off \
    GOENV=off \
    GOFLAGS="" \
    GO111MODULE=on \
    GOPROXY=https://proxy.golang.org \
    GOSUMDB=sum.golang.org \
    GOPRIVATE="" \
    GONOPROXY="" \
    GONOSUMDB="" \
    CGO_ENABLED=1 \
    GOOS=linux \
    GOARCH=amd64 \
    CC=gcc

RUN go version && test "$(go env GOVERSION)" = "go1.26.12" && \
    test "$(go env GOTOOLCHAIN)" = "local" && \
    test "$(go env GOWORK)" = "off" && \
    test -z "$(go env GOENV)" && \
    test -z "$(go env GOFLAGS)" && \
    test "$(go env GOPROXY)" = "https://proxy.golang.org" && \
    test "$(go env GOSUMDB)" = "sum.golang.org" && \
    test -z "$(go env GOPRIVATE)" && \
    test -z "$(go env GONOPROXY)" && \
    test -z "$(go env GONOSUMDB)" && \
    test "$(go env CGO_ENABLED)" = "1" && \
    test "$(go env GOOS)" = "linux" && \
    test "$(go env GOARCH)" = "amd64" && \
    test "$(go env CC)" = "gcc"

WORKDIR /src
COPY go.mod go.sum ./
COPY cmd/ ./cmd/
COPY internal/ ./internal/
COPY pkg/ ./pkg/
COPY configs/ ./configs/
COPY deploy/ ./deploy/
COPY docs/ ./docs/
COPY autobuild.sh LICENSE README.md ./

RUN set -eux; \
    go mod verify; \
    go build -mod=readonly -buildvcs=false ./...; \
    install -d /out; \
    go build -mod=readonly -buildvcs=false -trimpath -o /out/rbee ./cmd/rbee; \
    go build -mod=readonly -buildvcs=false -trimpath -o /out/rbee-deploy ./cmd/rbee-deploy

FROM ${RUNTIME_IMAGE} AS runtime

RUN set -eux; \
    apk add --no-cache \
      musl=1.2.6-r3 \
      libx11=1.8.14-r0 \
      libxtst=1.2.6-r0 \
      libxext=1.3.7-r0 \
      libxcb=1.17.0-r2; \
    addgroup -S -g 10001 rbee; \
    adduser -S -D -H -u 10001 -G rbee -h /var/lib/rbee -s /sbin/nologin rbee; \
    install -d -m 0755 -o root -g root /opt/rbee/bin /usr/share/doc/rbee /usr/share/rbee /etc/rbee; \
    install -d -m 0700 -o rbee -g rbee /var/lib/rbee /run/rbee/locks

COPY --from=build /out/rbee /out/rbee-deploy /opt/rbee/bin/
COPY LICENSE /usr/share/doc/rbee/LICENSE
COPY deploy/configs/ /usr/share/rbee/configs/

USER 10001:10001
WORKDIR /var/lib/rbee
STOPSIGNAL SIGTERM

# No EXPOSE: the management listener is loopback-only inside the isolated VDI
# network namespace and must not be published.
ENTRYPOINT ["/opt/rbee/bin/rbee-deploy"]
CMD ["launch", "-binary", "/opt/rbee/bin/rbee", "-config", "/etc/rbee/config.json", "-lock-dir", "/run/rbee/locks"]
