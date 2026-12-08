# syntax=docker/dockerfile:1

# WebFile production image: PAM-enabled production build with 7-Zip and FFmpeg.
# Run it as two services from this one image (see deploy/container/compose.yaml):
#   webfile-launcher  root, minimal capabilities, no network, holds user data
#   webfile           unprivileged broker, no capabilities, no user data
#
# Build from the repository root:
#   docker build --build-arg VERSION="$(cat releases/RELEASE_VERSION)" \
#     --build-arg COMMIT="$(git rev-parse HEAD)" -t webfile .
# Run the production-tag Go tests on the build platform:
#   docker build --target test .

FROM docker.io/library/node:26.14.0-slim@sha256:0266f6c9d930c7e62881a56f737231ea23fc02b0e96703da0784a09032f71389 AS frontend
WORKDIR /src/web
COPY web/package.json web/package-lock.json ./
RUN --mount=type=cache,target=/root/.npm \
    npm ci --no-audit --no-fund
COPY web/ ./
RUN npm run build

FROM docker.io/library/golang:1.27.4-trixie@sha256:0265811751813d84b20ece57dc7af6c2f9832595c5e8dc3d138f05aca9f9bf28 AS build
# hadolint ignore=DL3008
RUN apt-get update \
 && apt-get install --yes --no-install-recommends libpam0g-dev \
 && rm -rf /var/lib/apt/lists/*
ENV CGO_ENABLED=1 GOTOOLCHAIN=local GOFLAGS=-mod=readonly
WORKDIR /src/backend
COPY backend/go.mod backend/go.sum ./
RUN go mod download
COPY backend/ ./
COPY --from=frontend /src/backend/internal/ui/dist/ ./internal/ui/dist/
ARG VERSION=dev
ARG COMMIT=unknown
ARG BUILD_DATE=unknown
RUN --mount=type=cache,target=/root/.cache/go-build \
    go build -tags "production pam" -trimpath \
      -ldflags "-s -w -X main.version=${VERSION} -X main.commit=${COMMIT} -X main.buildDate=${BUILD_DATE}" \
      -o /out/webfile ./cmd/webfile \
 && /out/webfile version

# Production-tag tests, run as an unprivileged user so permission checks apply.
FROM build AS test
# hadolint ignore=DL3008
RUN apt-get update \
 && apt-get install --yes --no-install-recommends 7zip ffmpeg \
 && rm -rf /var/lib/apt/lists/* \
 && useradd --create-home --uid 10001 tester \
 && chown -R tester /src/backend
USER tester
ENV GOCACHE=/tmp/go-build GOPROXY=off
# Thumbnail reuse tests track inode and ctime across renames, which overlayfs
# build layers do not preserve; run them on tmpfs like an ordinary filesystem.
RUN --mount=type=tmpfs,target=/tmp \
    go vet -tags "production pam" ./... \
 && go test -tags "production pam" ./...

FROM docker.io/library/debian:13.8-slim@sha256:8aa5a7bf5a1955bddbe7d74fcdd0b91ab30e74362a8b73af672b0481b35b44a0 AS runtime
# hadolint ignore=DL3008
RUN apt-get update \
 && apt-get install --yes --no-install-recommends \
      7zip ca-certificates ffmpeg libnss-extrausers libpam-modules libpam-runtime libpam0g tini \
 && rm -rf /var/lib/apt/lists/*
# The service account has fixed IDs below runtime.min_user_uid so host files
# such as the TLS key can be granted to it (chown root:900, mode 0640).
RUN groupadd --system --gid 900 webfile \
 && useradd --system --uid 900 --gid webfile --home-dir /var/lib/webfile \
      --no-create-home --shell /usr/sbin/nologin webfile \
 && install -d -m 0755 -o root -g root /etc/webfile /run/webfile /var/cache/webfile /var/lib/webfile-accounts \
 && install -d -m 0750 -o webfile -g webfile /var/lib/webfile /var/cache/webfile/thumbnails \
 && rmdir /var/lib/extrausers \
 && ln -s /var/lib/webfile-accounts/etc /var/lib/extrausers
COPY deploy/container/nsswitch.conf /etc/nsswitch.conf
COPY deploy/webfile.pam /etc/pam.d/webfile
COPY deploy/container/webfile.json /etc/webfile/webfile.json
COPY --chmod=0755 deploy/container/webfile-entrypoint deploy/container/webfile-accounts /usr/local/bin/
COPY --from=build /out/webfile /usr/local/bin/webfile

ARG VERSION=dev
ARG COMMIT=unknown
ARG BUILD_DATE=unknown
ARG SOURCE_URL=https://github.com/ahjephson/webfile
LABEL org.opencontainers.image.title="WebFile" \
      org.opencontainers.image.description="Self-hosted Linux file manager for your browser" \
      org.opencontainers.image.licenses="MIT" \
      org.opencontainers.image.source="${SOURCE_URL}" \
      org.opencontainers.image.version="${VERSION}" \
      org.opencontainers.image.revision="${COMMIT}" \
      org.opencontainers.image.created="${BUILD_DATE}"

USER 900:900
EXPOSE 8443
STOPSIGNAL SIGTERM
ENTRYPOINT ["/usr/bin/tini", "--", "/usr/local/bin/webfile-entrypoint"]
CMD ["serve", "-config", "/etc/webfile/webfile.json"]
