# Multi-arch CI & Self-Hosted Runner Image for Assay (SRS §8 Topology 2, NFR-010, UNV-01)
# Builds the static Assay CLI binary (with embedded Studio SPA) alongside agent-browser,
# headless Chromium dependencies, ffmpeg, optional Xvfb virtual display, and Apache-2.0/NOTICE attributions.

ARG NODE_VERSION=22
ARG GO_VERSION=1.27
ARG TARGETARCH

FROM --platform=$BUILDPLATFORM node:${NODE_VERSION}-bookworm-slim AS studio-builder
WORKDIR /src/studio
COPY studio/package.json studio/package-lock.json ./
RUN npm ci
COPY studio/ ./
RUN npm run build

FROM --platform=$BUILDPLATFORM golang:${GO_VERSION}-bookworm AS go-builder
ARG TARGETOS
ARG TARGETARCH
ARG VERSION=0.1.0-dev
ARG COMMIT=none
ARG BUILD_DATE=unknown

WORKDIR /src
COPY go.mod ./
RUN go mod download
COPY . .
COPY --from=studio-builder /src/studio/dist ./studio/dist

RUN CGO_ENABLED=0 GOOS=${TARGETOS} GOARCH=${TARGETARCH} \
    go build -tags embed_studio -trimpath \
    -ldflags="-s -w -X github.com/assay-qa/assay/internal/version.Version=${VERSION} -X github.com/assay-qa/assay/internal/version.Commit=${COMMIT} -X github.com/assay-qa/assay/internal/version.Date=${BUILD_DATE}" \
    -o /out/assay ./cmd/assay

FROM node:${NODE_VERSION}-bookworm-slim AS runtime-base

ARG VERSION=0.1.0-dev
ARG COMMIT=none
ARG BUILD_DATE=unknown

LABEL org.opencontainers.image.title="assay-runner" \
      org.opencontainers.image.description="Assay deterministic-first QA runner with embedded Studio SPA, agent-browser, Chromium, ffmpeg, and Xvfb" \
      org.opencontainers.image.source="https://github.com/assay-qa/assay" \
      org.opencontainers.image.licenses="Apache-2.0" \
      org.opencontainers.image.version="${VERSION}" \
      org.opencontainers.image.revision="${COMMIT}" \
      org.opencontainers.image.created="${BUILD_DATE}"

ENV DEBIAN_FRONTEND=noninteractive \
    PLAYWRIGHT_BROWSERS_PATH=/ms-playwright

RUN apt-get update && apt-get install -y --no-install-recommends \
    ca-certificates \
    curl \
    ffmpeg \
    git \
    xauth \
    xvfb \
    && rm -rf /var/lib/apt/lists/*

RUN npm install -g agent-browser \
    && npm cache clean --force \
    && mkdir -p /usr/share/licenses/assay/upstream \
    && find /usr/local/lib/node_modules/agent-browser -maxdepth 5 -type f \
       \( -iname 'LICENSE*' -o -iname 'NOTICE*' -o -iname 'THIRD_PARTY*' \) \
       -exec sh -c 'for f; do rel="${f#/usr/local/lib/node_modules/}"; dest="/usr/share/licenses/assay/upstream/${rel}"; mkdir -p "$(dirname "$dest")"; cp "$f" "$dest"; done' _ {} +

COPY --from=go-builder /out/assay /usr/local/bin/assay
COPY LICENSE /usr/share/licenses/assay/LICENSE
COPY NOTICE /usr/share/licenses/assay/NOTICE
COPY THIRD_PARTY_NOTICES.md /usr/share/licenses/assay/THIRD_PARTY_NOTICES.md

FROM runtime-base AS runtime-amd64
RUN agent-browser install --with-deps

FROM runtime-base AS runtime-arm64
RUN apt-get update && apt-get install -y --no-install-recommends \
    chromium \
    && rm -rf /var/lib/apt/lists/* \
    && test -x /usr/bin/chromium
ENV AGENT_BROWSER_EXECUTABLE_PATH=/usr/bin/chromium

FROM runtime-${TARGETARCH} AS runtime

RUN useradd --create-home --shell /bin/bash assay \
    && mkdir -p /workspace /ms-playwright /home/assay/.cache \
    && if [ -d /root/.cache ]; then cp -a /root/.cache/. /home/assay/.cache/; fi \
    && if [ -d /root/.agent-browser ]; then cp -a /root/.agent-browser /home/assay/.agent-browser; fi \
    && chown -R assay:assay /workspace /ms-playwright /home/assay

USER assay
WORKDIR /workspace

EXPOSE 4900
ENTRYPOINT ["assay"]
CMD ["--help"]
