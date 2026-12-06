# Multi-arch CI & Self-Hosted Runner Image for Assay (SRS §8 Topology 2, NFR-010, UNV-01)
# Builds the static Assay CLI binary (with embedded Studio SPA) alongside agent-browser,
# headless Chromium dependencies, ffmpeg, optional Xvfb virtual display, and Apache-2.0/NOTICE attributions.

ARG NODE_VERSION=22
ARG GO_VERSION=1.27

FROM node:${NODE_VERSION}-bookworm-slim AS studio-builder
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

FROM node:${NODE_VERSION}-bookworm-slim AS runtime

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
    && agent-browser install --with-deps \
    && npm cache clean --force

COPY --from=go-builder /out/assay /usr/local/bin/assay
COPY LICENSE /usr/share/licenses/assay/LICENSE
COPY NOTICE /usr/share/licenses/assay/NOTICE

RUN useradd --create-home --shell /bin/bash assay \
    && mkdir -p /workspace \
    && chown -R assay:assay /workspace /ms-playwright

USER assay
WORKDIR /workspace

EXPOSE 8420
ENTRYPOINT ["assay"]
CMD ["--help"]
