# syntax=docker/dockerfile:1
#
# The standalone image: the whole server in one container, for a small project
# that wants a single container (one pod with one container on Kubernetes). It
# runs its own Docker engine for build stages, so it must run privileged. See
# "Run in a container" in docs/operations.md.
#
# Build from the repository root:
#   docker build -f docker/standalone/Dockerfile --build-arg VERSION=$(cat VERSION) .

ARG GO_VERSION=1.26
ARG DOCKER_VERSION=29.10.2
# Kubernetes supports a kubectl within one minor version of the cluster.
ARG KUBECTL_VERSION=1.36.6

# The program is cross-compiled on the build machine's own platform, so only
# the final stage runs under emulation when building for another architecture.
FROM --platform=$BUILDPLATFORM golang:${GO_VERSION}-alpine AS build
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY cmd ./cmd
COPY internal ./internal
ARG TARGETOS
ARG TARGETARCH
ARG VERSION=dev
ARG COMMIT=
RUN CGO_ENABLED=0 GOOS=$TARGETOS GOARCH=$TARGETARCH go build -trimpath \
      -ldflags "-s -w -X app/internal/product.Version=${VERSION} -X app/internal/product.Commit=${COMMIT}" \
      -o /out/cicd ./cmd/cicd

FROM registry.k8s.io/kubectl:v${KUBECTL_VERSION} AS kubectl

FROM docker:${DOCKER_VERSION}-dind
# git reads repositories; the Docker engine and command line come with the base.
RUN apk add --no-cache git ca-certificates
COPY --from=build /out/cicd /usr/local/bin/cicd
# Used only when stages run as pods (execution_backend: kubernetes).
COPY --from=kubectl /bin/kubectl /usr/local/bin/kubectl
# Limits the engine's build cache, which by default may fill most of the disk.
COPY docker/standalone/daemon.json /etc/docker/daemon.json
COPY --chmod=0755 docker/standalone/entrypoint.sh /usr/local/bin/standalone-entrypoint

ARG VERSION=dev
ARG COMMIT=
ARG CREATED=
ARG SOURCE=https://github.com/mrdalrymple/cicd.tool
LABEL org.opencontainers.image.title="cicd-standalone" \
      org.opencontainers.image.description="The CI/CD server, its build worker and a Docker engine in one container. Runs privileged." \
      org.opencontainers.image.version="${VERSION}" \
      org.opencontainers.image.revision="${COMMIT}" \
      org.opencontainers.image.created="${CREATED}" \
      org.opencontainers.image.source="${SOURCE}"

# The engine listens on its unix socket only: no TCP port, so no certificates.
ENV DOCKER_TLS_CERTDIR="" \
    TINI_SUBREAPER=1 \
    CICD_WORKSPACE=/workspace
# The workspace holds the database, packages, artifacts, credentials and the
# control repo checkout. /var/lib/docker (declared by the base image) holds the
# inner engine's images and build cache.
VOLUME /workspace
EXPOSE 8080
HEALTHCHECK --interval=30s --timeout=5s --start-period=60s --retries=3 \
  CMD wget -q -O /dev/null --header "Authorization: Bearer ${CICD_AUTH_TOKEN:-}" http://127.0.0.1:8080/healthz || exit 1

# docker-init (tini) is PID 1: it reaps orphaned processes and passes signals
# on to the entrypoint script.
ENTRYPOINT ["docker-init", "--", "standalone-entrypoint"]
CMD ["serve", "--addr", "0.0.0.0:8080"]
