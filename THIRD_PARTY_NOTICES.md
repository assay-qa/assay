# Third-Party Notices and Attributions (`UNV-01`)

Assay (`assay-qa`) is licensed under the [Apache License, Version 2.0](./LICENSE). See [NOTICE](./NOTICE) for Assay's primary attribution notice.

This document records third-party software components integrated with or bundled into Assay binary archives and `assay-runner` container images.

---

## Core Driver Integrations & Container Bundled Packages

### `agent-browser`
- **Project:** https://agent-browser.dev/introduction
- **License:** Apache License, Version 2.0
- **Distribution:** Installed inside the `ghcr.io/assay-qa/assay-runner` container image (`/usr/local/lib/node_modules/agent-browser`) and invoked as a host/container prerequisite for web execution (`BrowserDriver`).

### `agent-desktop`
- **Project:** https://agent-browser.dev/desktop
- **License:** Apache License, Version 2.0
- **Distribution:** Optional host dependency invoked by `DesktopDriver` and `HybridElectronBridge` for native desktop and Electron accessibility automation.

### `axe-core` (vendored via `agent-browser`)
- **Project:** https://github.com/dequelabs/axe-core
- **License:** Mozilla Public License 2.0 (`MPL-2.0`)
- **Distribution:** Used for `a11y_zero_violations` accessibility checks via `agent-browser`. In accordance with `MPL-2.0`, source code is publicly available upstream at https://github.com/dequelabs/axe-core, and all upstream license/notice files bundled with `agent-browser` are preserved inside `assay-runner` container images under `/usr/share/licenses/assay/upstream/`.

---

## Embedded Authoring Studio SPA Dependencies

The static `assay` release binary embeds the prebuilt Authoring Studio SPA (`studio/dist`) via `-tags embed_studio`, which bundles runtime JavaScript dependencies:

- **`react` & `react-dom`** (`^19.0.0`) — MIT License (Meta Platforms, Inc. and affiliates)

---

## Container Runtime Packages (`assay-runner`)

The `ghcr.io/assay-qa/assay-runner` container image (`Dockerfile`) is based on `node:22-bookworm-slim` (Debian Bookworm) and includes:

- **Node.js** — MIT License
- **Chromium / Playwright browser dependencies** — BSD-style / Apache-2.0 / MIT licenses (managed by `agent-browser install --with-deps` on `linux/amd64`, and Debian Bookworm's `chromium` package at `/usr/bin/chromium` via `AGENT_BROWSER_EXECUTABLE_PATH` on `linux/arm64`)
- **`ffmpeg`** — LGPL-2.1+ / GPL-2.0+ (standard Debian Bookworm `ffmpeg` package, used for video and masked screenshot evidence capture)
- **`xvfb` & `xauth`** — MIT / X11 License (virtual X display support)
- **`ca-certificates`, `curl`, `git`** — Debian Bookworm system packages

---

## Container License Directory

Inside `ghcr.io/assay-qa/assay-runner`, attribution files are installed at:

- `/usr/share/licenses/assay/LICENSE`
- `/usr/share/licenses/assay/NOTICE`
- `/usr/share/licenses/assay/THIRD_PARTY_NOTICES.md`
- `/usr/share/licenses/assay/upstream/` (verbatim `LICENSE*`, `NOTICE*`, `THIRD_PARTY*`, and nested `axe-core` attribution files preserved from `agent-browser`)
