# Go-CloudDrive server on Debian, including the client installers.
# Used by compose.yaml:  podman-compose up -d --build
# (deploy/Containerfile is the smaller distroless image that deploy/run-dev.sh uses.)

# The client installers are built (CLIENTS=build) or, to update only the
# server, copied from the image there is now (CLIENTS=keep); compose.yaml
# sets this from GOCD_CLIENTS. The stages that are not needed are skipped.
ARG CLIENTS=build

FROM docker.io/library/golang:1.27 AS build
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY . .
# Build number: dd-mm-yy.nn, counted per day in a build cache that outlives
# images. This step reruns only when the sources changed.
RUN --mount=type=cache,id=gocd-buildno,target=/var/cache/gocd-buildno \
    mkdir -p /out && sh deploy/version.sh /var/cache/gocd-buildno > /out/VERSION && cat /out/VERSION
RUN CGO_ENABLED=0 go build -trimpath -ldflags="-s -w -X go-clouddrive/internal/shared/version.Version=$(cat /out/VERSION)" \
    -o /out/gocd-server ./cmd/server

# Client installers served at /downloads/: the Windows exe and the Fedora RPM
# here, the Debian / Ubuntu package in the next stage.
# Built on Fedora so the RPM matches Fedora's libraries.
FROM registry.fedoraproject.org/fedora:45 AS clients
RUN dnf install -y --setopt=install_weak_deps=False golang gcc mingw64-gcc rpm-build \
      libX11-devel libXcursor-devel libXrandr-devel libXinerama-devel libXi-devel libXxf86vm-devel \
      mesa-libGL-devel libxkbcommon-devel wayland-devel && dnf clean all
ENV GOPROXY=https://proxy.golang.org,direct GOTOOLCHAIN=local
WORKDIR /src
COPY go.mod go.sum ./
RUN --mount=type=cache,target=/root/go/pkg/mod go mod download
COPY . .
COPY --from=build /out/VERSION /out/VERSION
RUN --mount=type=cache,target=/root/go/pkg/mod --mount=type=cache,target=/root/.cache/go-build \
    GOCD_VERSION=$(cat /out/VERSION) bash deploy/build-clients.sh /out/clients

# The Debian / Ubuntu package, built on Ubuntu 22.04 so that it runs on
# Ubuntu 22.04+ and Debian 12+: the program needs at least the glibc it was
# built with, and Fedora's is newer.
FROM docker.io/library/ubuntu:22.04 AS deb
RUN apt-get update && DEBIAN_FRONTEND=noninteractive apt-get install -y --no-install-recommends \
      ca-certificates gcc libc6-dev pkg-config dpkg-dev libgl1-mesa-dev libx11-dev libxcursor-dev \
      libxrandr-dev libxinerama-dev libxi-dev libxxf86vm-dev libxkbcommon-dev libwayland-dev && rm -rf /var/lib/apt/lists/*
COPY --from=build /usr/local/go /usr/local/go
ENV PATH=/usr/local/go/bin:$PATH GOPROXY=https://proxy.golang.org,direct GOTOOLCHAIN=local
WORKDIR /src
COPY go.mod go.sum ./
RUN --mount=type=cache,target=/root/go/pkg/mod go mod download
COPY . .
COPY --from=build /out/VERSION /out/VERSION
RUN --mount=type=cache,target=/root/go/pkg/mod --mount=type=cache,id=gocd-deb-build,target=/root/.cache/go-build \
    GOCD_VERSION=$(cat /out/VERSION) bash deploy/build-deb.sh /out/deb

FROM scratch AS clients-build
COPY --from=clients /out/clients /usr/share/gocd/clients
COPY --from=deb /out/deb/ /usr/share/gocd/clients/

FROM localhost/go-clouddrive:latest AS clients-keep

FROM clients-${CLIENTS} AS client-files

FROM docker.io/library/debian:latest
RUN apt-get update \
 && apt-get install -y --no-install-recommends ca-certificates openssl \
 && rm -rf /var/lib/apt/lists/* \
 && groupadd --gid 65532 gocd \
 && useradd --uid 65532 --gid 65532 --no-create-home --home-dir /data --shell /usr/sbin/nologin gocd \
 && mkdir -p /data && chown gocd:gocd /data
COPY --from=build /out/gocd-server /usr/local/bin/gocd-server
COPY --from=client-files /usr/share/gocd/clients /usr/share/gocd/clients
COPY --chmod=0755 deploy/entrypoint.sh /usr/local/bin/gocd-entrypoint
ENV LISTEN_ADDR=:8443 \
    DEFAULT_VOLUME_PATH=/data \
    CLIENTS_DIR=/usr/share/gocd/clients \
    TLS_CERT=/data/tls/server.crt \
    TLS_KEY=/data/tls/server.key
VOLUME ["/data"]
EXPOSE 8443
USER gocd
HEALTHCHECK --interval=30s --timeout=6s --start-period=60s --retries=3 \
  CMD ["/usr/local/bin/gocd-server", "-healthcheck", "-env", ""]
ENTRYPOINT ["/usr/local/bin/gocd-entrypoint"]
