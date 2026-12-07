#!/usr/bin/env bash
set -euo pipefail

ROOT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
cd "$ROOT_DIR"

ASSAY_BIN="${ASSAY_BIN:-$(command -v assay || true)}"
TEMP_BIN=""
if [[ -z "${ASSAY_BIN}" ]]; then
  TEMP_BIN="$(mktemp -t assay-smoke-bin)"
  go build -o "${TEMP_BIN}" ./cmd/assay
  ASSAY_BIN="${TEMP_BIN}"
fi

PORT="${PORT:-18888}"
EVIDENCE_DIR="$(mktemp -d -t assay-templates-evidence)"
SERVER_LOG="$(mktemp -t assay-templates-server)"
SERVER_PID=""

cleanup() {
  if [[ -n "${SERVER_PID}" ]]; then
    kill "${SERVER_PID}" >/dev/null 2>&1 || true
    wait "${SERVER_PID}" >/dev/null 2>&1 || true
  fi
  rm -rf "${EVIDENCE_DIR}" "${SERVER_LOG}"
  if [[ -n "${TEMP_BIN}" ]]; then
    rm -f "${TEMP_BIN}"
  fi
}
trap cleanup EXIT INT TERM

echo "==> Validating all GTM hero starter suites..."
"${ASSAY_BIN}" validate \
  examples/templates/nextjs-auth-checkout/auth-checkout.assay.json \
  examples/templates/linear-crud/issue-crud.assay.json \
  examples/templates/electron-desktop-export/desktop-export.assay.json

echo "==> Starting local fixture server on http://127.0.0.1:${PORT}..."
PORT="${PORT}" node examples/templates/fixture-server.mjs >"${SERVER_LOG}" 2>&1 &
SERVER_PID="$!"

READY=0
for _ in $(seq 1 30); do
  if NO_PROXY=127.0.0.1,localhost HTTP_PROXY= HTTPS_PROXY= http_proxy= https_proxy= curl -sf "http://127.0.0.1:${PORT}/health" >/dev/null 2>&1; then
    READY=1
    break
  fi
  sleep 0.2
done

if [[ "${READY}" -ne 1 ]]; then
  echo "error: fixture server failed to become ready on 127.0.0.1:${PORT}" >&2
  cat "${SERVER_LOG}" >&2 || true
  exit 1
fi

echo "==> Executing Web Hero Starter Suites against live fixture..."
NO_PROXY=127.0.0.1,localhost HTTP_PROXY= HTTPS_PROXY= http_proxy= https_proxy= "${ASSAY_BIN}" run \
  --base-url "http://127.0.0.1:${PORT}" \
  --ac-file examples/templates/ac-checklist.json \
  --evidence-dir "${EVIDENCE_DIR}" \
  --json \
  examples/templates/nextjs-auth-checkout/auth-checkout.assay.json \
  examples/templates/linear-crud/issue-crud.assay.json

MANIFEST_COUNT="$(find "${EVIDENCE_DIR}" -name evidence.manifest.json | wc -l | tr -d ' ')"
if [[ "${MANIFEST_COUNT}" -lt 2 ]]; then
  echo "error: expected at least 2 evidence.manifest.json files, found ${MANIFEST_COUNT}" >&2
  exit 1
fi

echo "GTM hero starter suite smoke passed (manifests: ${MANIFEST_COUNT})."
