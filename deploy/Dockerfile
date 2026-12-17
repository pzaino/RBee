# Multi-stage standalone RBee runtime image recipe (linux/amd64 native CGO).
# Build with deploy/build-container.sh so required immutable base digests,
# verified Go archive and package lock are enforced and recorded. Both base
# images are Alpine Linux 3.20 (musl) with explicit content digests.

ARG BASE_IMAGE=alpine@sha256:d9e853e87e55526f6b2917df91a2115c36dd7c696a35be12163d44e6e2a4b6bc
ARG RUNTIME_IMAGE=alpine@sha256:d9e853e87e55526f6b2917df91a2115c36dd7c696a35be12163d44e6e2a4b6bc

FROM ${BASE_IMAGE} AS build
ARG GO_TARBALL_URL=https://go.dev/dl/go1.26.11.linux-amd64.tar.gz
ARG GO_TARBALL_SHA256=9849f4e04ee35303714e34fbc3ac8ab44ea3e448a95aa182f91e3b9b79c710ec

RUN set -eux; \
    apk add --no-cache \
      gcc=13.2.1_git20240309-r1 \
      musl-dev=1.2.5-r4 \
      libx11-dev=1.8.9-r1 \
      libxtst-dev=1.2.4-r6 \
      ca-certificates=20261020-r0; \
    wget -q -O /tmp/go.tgz "${GO_TARBALL_URL}"; \
    echo "${GO_TARBALL_SHA256}  /tmp/go.tgz" | sha256sum -c -; \
    tar -C /usr/local -xzf /tmp/go.tgz; \
    rm -f /tmp/go.tgz

ENV PATH=/usr/local/go/bin:${PATH} \
    GOTOOLCHAIN=local \
    CGO_ENABLED=1

RUN go version && test "$(go env GOVERSION)" = "go1.26.11"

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
    go build -mod=readonly ./...; \
    install -d /out; \
    go build -mod=readonly -trimpath -o /out/rbee ./cmd/rbee; \
    go build -mod=readonly -trimpath -o /out/rbee-deploy ./cmd/rbee-deploy

FROM ${RUNTIME_IMAGE} AS runtime

RUN set -eux; \
    apk add --no-cache \
      musl=1.2.5-r4 \
      libx11=1.8.9-r1 \
      libxtst=1.2.4-r6 \
      libxext=1.3.6-r2 \
      libxcb=1.16.1-r0; \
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
