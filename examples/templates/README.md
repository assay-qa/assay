# Assay GTM Hero Starter Suites (`BRD §6.1`)

Copy-paste ready E2E suites showcasing deterministic-first `$0` LLM execution across web and hybrid desktop stacks:

| Template | Driver | Focus | Spec File |
|---|---|---|---|
| **Next.js Auth + Checkout** | `web` (`agent-browser`) | Masked secrets (`isSecret: true`), analytics blocking, promo code calculation, checkout receipt | [`nextjs-auth-checkout/auth-checkout.assay.json`](./nextjs-auth-checkout/auth-checkout.assay.json) |
| **Linear-Style Issue CRUD** | `web` (`agent-browser`) | Create (`POST` 201), workflow state transition (`Todo -> In Progress`), clean archive teardown | [`linear-crud/issue-crud.assay.json`](./linear-crud/issue-crud.assay.json) |
| **Electron Desktop Export** | `hybrid-electron` (`agent-desktop` + `agent-browser`) | Isolated CDP attach, native OS Save sheet (`set_value` / `click`), OS notification check | [`electron-desktop-export/desktop-export.assay.json`](./electron-desktop-export/desktop-export.assay.json) |

## Quick Local Run Against Included Fixture

```bash
# Validate all three starter templates against assay.test.v1
assay validate examples/templates/*/*.assay.json

# Run both web hero starter suites end-to-end against the local fixture server
./scripts/smoke-templates.sh
```

Or launch them visually inside Assay Studio:

```bash
PORT=18888 node examples/templates/fixture-server.mjs &
assay studio --base-url http://127.0.0.1:18888 --ac-file examples/templates/ac-checklist.json
```

## GitHub Actions Usage (`assay-qa/action@v1`)

```yaml
- uses: assay-qa/action@v1
  with:
    suite: 'examples/templates/nextjs-auth-checkout/*.assay.json examples/templates/linear-crud/*.assay.json'
    env: 'staging'
    base-url: '${{ env.STAGING_URL }}'
    ac-file: 'examples/templates/ac-checklist.json'
    allow-quarantined-pass: 'true'
    post-pr-comment: 'true'
```
