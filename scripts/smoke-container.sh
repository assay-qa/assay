#!/usr/bin/env sh
set -eu

PORT=18787
SMOKE_DIR="/tmp/assay-container-smoke"
rm -rf "$SMOKE_DIR"
mkdir -p "$SMOKE_DIR/evidence"

SERVER_PID=""
cleanup() {
  if [ -n "$SERVER_PID" ]; then
    kill "$SERVER_PID" >/dev/null 2>&1 || true
    wait "$SERVER_PID" >/dev/null 2>&1 || true
  fi
  rm -rf "$SMOKE_DIR"
}
trap cleanup EXIT INT TERM

node -e '
const http = require("http");
const html = `<!doctype html>
<html lang="en">
  <head><meta charset="utf-8"><title>Assay Smoke</title></head>
  <body>
    <main>
      <h1 data-testid="smoke-heading">Assay Runner Ready</h1>
    </main>
  </body>
</html>`;
const server = http.createServer((req, res) => {
  res.writeHead(200, { "Content-Type": "text/html; charset=utf-8" });
  res.end(html);
});
server.listen(18787, "127.0.0.1");
' &
SERVER_PID="$!"

ready=0
for _ in $(seq 1 30); do
  if curl -sf "http://127.0.0.1:${PORT}/" >/dev/null 2>&1; then
    ready=1
    break
  fi
  sleep 0.2
done

if [ "$ready" -ne 1 ]; then
  echo "error: local smoke fixture server did not become ready on 127.0.0.1:${PORT}" >&2
  exit 1
fi

cat > "${SMOKE_DIR}/smoke.assay.json" <<'EOF'
{
  "$schema": "https://assay-qa.dev/schemas/assay.test.v1.json",
  "schemaVersion": "assay.test.v1",
  "id": "tst_container_smoke_01",
  "title": "Container smoke headless browser verification",
  "driver": "web",
  "metadata": {
    "acRefs": ["REL-01#AC-1"],
    "tags": ["smoke", "release"],
    "readOnlySafe": true,
    "authoredBy": "release-ci@assay-qa.dev"
  },
  "environment": {
    "baseUrlVar": "BASE_URL",
    "allowedDomains": ["127.0.0.1"]
  },
  "steps": [
    {
      "id": "step_1",
      "order": 1,
      "intent": "Open local smoke page and verify heading and clean console",
      "driverTarget": "web",
      "action": "open",
      "input": { "url": "{{BASE_URL}}/" },
      "assertions": [
        {
          "id": "a_url",
          "mode": "hard",
          "kind": "url_matches",
          "expected": "**/*",
          "acClauseId": "REL-01#AC-1"
        },
        {
          "id": "a_heading",
          "mode": "hard",
          "kind": "text_equals",
          "target": { "primary": { "by": "testid", "value": "smoke-heading" } },
          "expected": "Assay Runner Ready",
          "acClauseId": "REL-01#AC-1"
        },
        {
          "id": "a_console",
          "mode": "hard",
          "kind": "console_zero_errors",
          "expected": true
        },
        {
          "id": "a_page",
          "mode": "hard",
          "kind": "page_zero_errors",
          "expected": true
        }
      ]
    }
  ],
  "budget": { "maxStepRetries": 1, "timeoutMs": 20000 }
}
EOF

echo "==> Validating smoke spec inside assay-runner..."
assay validate "${SMOKE_DIR}/smoke.assay.json"

echo "==> Running headless Chromium smoke spec inside assay-runner..."
assay run \
  --base-url "http://127.0.0.1:${PORT}" \
  --evidence-dir "${SMOKE_DIR}/evidence" \
  "${SMOKE_DIR}/smoke.assay.json"

MANIFEST_COUNT="$(find "${SMOKE_DIR}/evidence" -name evidence.manifest.json | wc -l | tr -d ' ')"
if [ "${MANIFEST_COUNT}" -lt 1 ]; then
  echo "error: expected at least 1 evidence.manifest.json in ${SMOKE_DIR}/evidence" >&2
  find "${SMOKE_DIR}/evidence" -maxdepth 3 >&2 || true
  exit 1
fi

echo "Container smoke passed (manifest count: ${MANIFEST_COUNT})."
