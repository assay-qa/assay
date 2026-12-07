#!/usr/bin/env bash
set -euo pipefail

ROOT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
cd "$ROOT_DIR"

for bin in Xvfb ffmpeg ffprobe; do
  if ! command -v "$bin" >/dev/null 2>&1; then
    echo "error: required Linux desktop CI binary $bin not found on PATH" >&2
    exit 1
  fi
done

echo "==> Running Linux Xvfb + ffmpeg x11grab + drawbox desktop/hybrid video parity test..."
ASSAY_TEST_XVFB=1 go test -race -v ./internal/driver -run TestLinuxXvfbDesktopAndHybridVideoCaptureWithDrawboxMasking
