export interface ErrorCatalogEntry {
  code: string;
  category:
    | 'Schema & Validation'
    | 'Execution & Assertions'
    | 'Driver & Policy'
    | 'Evidence & Security'
    | 'Model & Budget'
    | 'Triage & Self-Heal'
    | 'Generation & Coverage'
    | 'Integrations & HTTP'
    | 'Studio Gateway'
    | 'Enterprise Governance'
    | 'Enterprise SSO & RBAC';
  title: string;
  explanation: string;
  nextAction: string;
}

export const ASY_ERROR_CATALOG: Record<string, ErrorCatalogEntry> = {
  'ASY-SCHEMA-001': {
    code: 'ASY-SCHEMA-001',
    category: 'Schema & Validation',
    title: 'Test specification failed schema validation',
    explanation:
      'The .assay.json spec is missing required fields or violates the assay.test.v1 contract (for example empty step intent or unsupported action/locator fields).',
    nextAction:
      'Open the Workspace JSON or Plain-English view, fix the highlighted field path, and re-run assay validate.',
  },
  'ASY-VAL-001': {
    code: 'ASY-VAL-001',
    category: 'Schema & Validation',
    title: 'Validation input is missing or malformed',
    explanation:
      'A required request field (such as acceptance criteria, PR diff, design image, or spec path) was empty or malformed.',
    nextAction:
      'Provide at least one non-empty acceptance criterion, outline, PR diff, or design image and retry.',
  },
  'ASY-IMG-INVALID': {
    code: 'ASY-IMG-INVALID',
    category: 'Schema & Validation',
    title: 'Invalid image attachment',
    explanation:
      'An uploaded design mockup or screenshot uses an unsupported media type or corrupted base64 image payload (only valid PNG, JPEG, and WebP images are permitted).',
    nextAction:
      'Remove the invalid attachment and upload a valid .png, .jpg, or .webp image within size limits.',
  },
  'ASY-RUN-LOCATOR': {
    code: 'ASY-RUN-LOCATOR',
    category: 'Execution & Assertions',
    title: 'Durable locator chain did not match any target element',
    explanation:
      'The primary locator and all configured fallback locators failed to find the target control in the live accessibility tree or DOM.',
    nextAction:
      'Inspect the Failure Screenshot and Snapshot Diff in SCR-03. If UI_DRIFT occurred, review the Heal Diff; otherwise update the locator using Pick Element.',
  },
  'ASY-ASSERT-FAIL': {
    code: 'ASY-ASSERT-FAIL',
    category: 'Execution & Assertions',
    title: 'Test assertion did not match actual state',
    explanation:
      'A deterministic hard assertion or soft expectation reported a mismatch between actual page state and expected result.',
    nextAction:
      'Compare Console, Redacted HAR, and Failure Screenshot in SCR-03 to verify whether this is a PRODUCT_BUG or intentional UI_DRIFT.',
  },
  'ASY-ASSERT-HARD': {
    code: 'ASY-ASSERT-HARD',
    category: 'Execution & Assertions',
    title: 'Hard deterministic assertion failed',
    explanation:
      'A strict DOM, text, visibility, URL, or API check evaluated at zero LLM cost failed during step execution.',
    nextAction:
      'Review the failed step offset, Snapshot Diff, and Redacted HAR response codes before modifying expectations.',
  },
  'ASY-ASSERT-SOFT': {
    code: 'ASY-ASSERT-SOFT',
    category: 'Execution & Assertions',
    title: 'Soft AI-judged expectation failed',
    explanation:
      'ROLE-04 soft judge could not confirm the semantic UI expectation on the captured screenshot and accessibility evidence.',
    nextAction:
      'Inspect the Failure Capture in SCR-03 and confirm the expectation wording or run locally with --skip-soft to isolate.',
  },
  'ASY-VERIFY-HARD': {
    code: 'ASY-VERIFY-HARD',
    category: 'Execution & Assertions',
    title: 'Hard verifier blocked pass promotion',
    explanation:
      'The deterministic verifier detected an unmet hard invariant (such as HTTP 5xx, uncaught console error, or missing expected element).',
    nextAction:
      'Open the Console and Redacted HAR tabs in SCR-03 to pinpoint the failing request or runtime exception.',
  },
  'ASY-TEST-FAIL': {
    code: 'ASY-TEST-FAIL',
    category: 'Execution & Assertions',
    title: 'Test execution exited in failure state',
    explanation:
      'One or more steps or assertions did not complete successfully during deterministic replay.',
    nextAction:
      'Run the cited repro command locally or inspect step-by-step artifacts and ROLE-05 triage in SCR-03.',
  },
  'ASY-DRV-TIMEOUT': {
    code: 'ASY-DRV-TIMEOUT',
    category: 'Driver & Policy',
    title: 'Driver action timed out waiting for target',
    explanation:
      'The browser or desktop driver exceeded the bounded action timeout waiting for navigation, network idle, or element readiness.',
    nextAction:
      'Verify the target server is reachable, check slow network calls in Redacted HAR, or add an explicit wait/navigation check.',
  },
  'ASY-DRV-POLICY': {
    code: 'ASY-DRV-POLICY',
    category: 'Driver & Policy',
    title: 'Driver safety policy blocked the operation',
    explanation:
      'The active execution policy (for example production-read-only, allowedDomains, or auth profile guard) prevented a disallowed navigation or mutating action.',
    nextAction:
      'Check environment.allowedDomains, authMode, and policy flags; test mutating flows against staging with explicit allowlists.',
  },
  'ASY-DRV-INFRA': {
    code: 'ASY-DRV-INFRA',
    category: 'Driver & Policy',
    title: 'Browser or desktop driver infrastructure unavailable',
    explanation:
      'Assay could not launch or communicate with the underlying agent-browser / agent-desktop binary or Chromium runtime.',
    nextAction:
      'Run assay doctor to verify agent-browser/Chromium installation and permissions, then retry the test run.',
  },
  'ASY-DRV-ERR': {
    code: 'ASY-DRV-ERR',
    category: 'Driver & Policy',
    title: 'Unexpected driver execution error',
    explanation:
      'The browser or desktop driver returned an unexpected non-zero failure while executing a step command.',
    nextAction:
      'Inspect the Console tab and repro command output for the exact driver stderr trace.',
  },
  'ASY-EVID-NOFFMPEG': {
    code: 'ASY-EVID-NOFFMPEG',
    category: 'Evidence & Security',
    title: 'FFmpeg unavailable for contact sheet/video encoding',
    explanation:
      'Evidence capture fell back because ffmpeg is not installed on PATH; screenshots, diffs, and HAR bundles remain available.',
    nextAction:
      'Install ffmpeg locally if full failure video or contact-sheet stitching is needed.',
  },
  'ASY-EVID-READ': {
    code: 'ASY-EVID-READ',
    category: 'Evidence & Security',
    title: 'Failed to load run evidence artifact',
    explanation:
      'Studio could not fetch the requested artifact from the scrubbed evidence bundle endpoint.',
    nextAction:
      'Confirm the run still exists in .assay/evidence and refresh runs from the top bar.',
  },
  'ASY-EVID-REDACT': {
    code: 'ASY-EVID-REDACT',
    category: 'Evidence & Security',
    title: 'Evidence secret redaction failed',
    explanation:
      'The fail-closed redaction gate aborted evidence persistence because secret scrubbing could not complete safely.',
    nextAction:
      'Ensure evidence destination directories are writable and verify redaction rules before re-running.',
  },
  'ASY-SEC-REDACT': {
    code: 'ASY-SEC-REDACT',
    category: 'Evidence & Security',
    title: 'Security redaction gate blocked raw artifact emission',
    explanation:
      'Raw secret-bearing data was blocked to prevent unredacted tokens, cookies, or passwords from reaching disk or model prompts.',
    nextAction:
      'Mark sensitive inputs with isSecret: true or env placeholders ({{SECRET}}) and re-run with clean evidence capture.',
  },
  'ASY-MOD-SCHEMA': {
    code: 'ASY-MOD-SCHEMA',
    category: 'Model & Budget',
    title: 'Model output violated strict JSON role schema',
    explanation:
      'The configured LLM provider returned malformed JSON or omitted required fields after schema repair attempts.',
    nextAction:
      'Run assay doctor --model to check provider compatibility, or switch role bindings to a structured-output model.',
  },
  'ASY-COST-CAP': {
    code: 'ASY-COST-CAP',
    category: 'Model & Budget',
    title: 'Configured LLM cost budget cap reached',
    explanation:
      'The suite or step halted because token spend reached maxCostPerRunUsd / maxCostPerTestUsd.',
    nextAction:
      'Increase the budget cap in assay.config.json for larger suites or run deterministic steps without soft/triage calls.',
  },
  'ASY-TRIAGE-ERR': {
    code: 'ASY-TRIAGE-ERR',
    category: 'Triage & Self-Heal',
    title: 'ROLE-05 failure triage could not complete',
    explanation:
      'Assay could not produce a verified triage classification from the captured evidence bundle.',
    nextAction:
      'Check provider connectivity with assay doctor and inspect the Console/HAR tabs manually in SCR-03.',
  },
  'ASY-HEAL-BLOCKED': {
    code: 'ASY-HEAL-BLOCKED',
    category: 'Triage & Self-Heal',
    title: 'Self-healing blocked by invariant or bug classification',
    explanation:
      'Healing is intentionally disabled for PRODUCT_BUG failures, auth/payment barriers, or unsafe patch targets to avoid hiding defects.',
    nextAction:
      'Inspect backend errors in Redacted HAR / Console and file the defect to Jira or Linear from SCR-03.',
  },
  'ASY-HEAL-DRYRUN': {
    code: 'ASY-HEAL-DRYRUN',
    category: 'Triage & Self-Heal',
    title: 'Proposed heal patch failed deterministic Dry-Run replay',
    explanation:
      'Before committing a heal patch, Assay replayed the patched spec at $0 LLM cost and the run did not pass.',
    nextAction:
      'Reject the heal draft, inspect the dry-run failure details, or adjust the locator manually in Workspace.',
  },
  'ASY-HEAL-ERR': {
    code: 'ASY-HEAL-ERR',
    category: 'Triage & Self-Heal',
    title: 'Heal proposal generation or patch application failed',
    explanation:
      'ROLE-06 could not synthesize a valid RFC 6902 patch or apply it cleanly to the target spec.',
    nextAction:
      'Open the spec in Workspace to update the failing step directly and validate with assay validate.',
  },
  'ASY-AUTH-LEAD_REQ': {
    code: 'ASY-AUTH-LEAD_REQ',
    category: 'Triage & Self-Heal',
    title: 'QA Lead approval required for expectation change',
    explanation:
      'This patch modifies assertions or test expectations (EXPECTATION_CHANGE), so QA Analyst accounts cannot commit it without QA Lead sign-off.',
    nextAction:
      'Escalate to a QA Lead (role=lead) to review the diff or reject the patch as a PRODUCT_BUG.',
  },
  'ASY-AUTH-INVALID_ROLE': {
    code: 'ASY-AUTH-INVALID_ROLE',
    category: 'Triage & Self-Heal',
    title: 'Unrecognized or unauthorized approver role',
    explanation:
      'The approval request specified a role outside the allowed analyst/lead set.',
    nextAction:
      'Select either QA Analyst (analyst) or QA Lead (lead) before submitting the approval decision.',
  },
  'ASY-GEN-ERR': {
    code: 'ASY-GEN-ERR',
    category: 'Generation & Coverage',
    title: 'AC-to-Test generation failed',
    explanation:
      'ROLE-01 outline planning or ROLE-02 step compilation failed to produce a complete spec.',
    nextAction:
      'Simplify or clarify the acceptance criteria, check target URL snapshots, and retry Draft Outlines.',
  },
  'ASY-GEN-EPHEMERAL': {
    code: 'ASY-GEN-EPHEMERAL',
    category: 'Generation & Coverage',
    title: 'Ephemeral @eN snapshot reference rejected',
    explanation:
      'Generated or user-entered locators must never persist raw session-scoped @eN or @snap:eN references in saved .assay.json specs (ADR-004).',
    nextAction:
      'Use Pick Element to bind a durable locator (testid, role, label, placeholder, css, or text) instead of @eN.',
  },
  'ASY-EXPLORE-ERR': {
    code: 'ASY-EXPLORE-ERR',
    category: 'Generation & Coverage',
    title: 'Bounded site exploration failed',
    explanation:
      'The PRD-021 crawler could not reach or traverse the starting URL within configured allowedDomains and policy bounds.',
    nextAction:
      'Verify the Start URL is running and matches Allowed Domains, then re-run Bounded Explore.',
  },
  'ASY-COV-ERR': {
    code: 'ASY-COV-ERR',
    category: 'Generation & Coverage',
    title: 'Coverage & Flake mapping failed',
    explanation:
      'Assay could not load acceptance criteria mappings or compute flake history for SCR-05.',
    nextAction:
      'Verify the optional AC File path exists inside the workspace and refresh SCR-05.',
  },
  'ASY-INT-CONFIG': {
    code: 'ASY-INT-CONFIG',
    category: 'Integrations & HTTP',
    title: 'Issue tracker integration not configured',
    explanation:
      'Jira or Linear project credentials/environment variables are missing or incomplete for automated bug filing.',
    nextAction:
      'Configure integrations.jira or integrations.linear in assay.config.json (or use dry-run draft export).',
  },
  'ASY-INT-ERR': {
    code: 'ASY-INT-ERR',
    category: 'Integrations & HTTP',
    title: 'External integration request failed',
    explanation:
      'An outbound Jira, Linear, or webhook integration call returned an error.',
    nextAction:
      'Check network connectivity, API token scopes, and project/team keys before retrying.',
  },
  'ASY-HTTP-ERR': {
    code: 'ASY-HTTP-ERR',
    category: 'Integrations & HTTP',
    title: 'Studio API request returned an HTTP error',
    explanation:
      'The Studio backend rejected the API request without a more specific ASY-* code.',
    nextAction:
      'Check Studio server logs or refresh the page if your local session restarted.',
  },
  'ASY-STUDIO-AUTH': {
    code: 'ASY-STUDIO-AUTH',
    category: 'Studio Gateway',
    title: 'Studio session authentication required',
    explanation:
      'Your Studio session cookie is missing, expired, or invalid for this loopback Studio instance.',
    nextAction:
      'Re-open Studio using the tokenized bootstrap URL printed by assay studio in your terminal.',
  },
  'ASY-STUDIO-BAD_REQ': {
    code: 'ASY-STUDIO-BAD_REQ',
    category: 'Studio Gateway',
    title: 'Malformed Studio API request',
    explanation:
      'The JSON payload or query parameters sent to the Studio gateway could not be parsed.',
    nextAction:
      'Verify input values (such as spec path or approver fields) and retry the action.',
  },
  'ASY-STUDIO-HOST': {
    code: 'ASY-STUDIO-HOST',
    category: 'Studio Gateway',
    title: 'Studio rejected untrusted Host header',
    explanation:
      'DNS-rebinding protection rejected a request whose Host header did not match the loopback Studio bind address.',
    nextAction:
      'Access Studio strictly via its bound loopback address (127.0.0.1) printed by assay studio.',
  },
  'ASY-STUDIO-IO': {
    code: 'ASY-STUDIO-IO',
    category: 'Studio Gateway',
    title: 'Studio workspace file I/O failure',
    explanation:
      'The Studio gateway could not read or write the requested spec or artifact on disk.',
    nextAction:
      'Confirm filesystem permissions and available disk space inside the workspace directory.',
  },
  'ASY-STUDIO-NOT_FOUND': {
    code: 'ASY-STUDIO-NOT_FOUND',
    category: 'Studio Gateway',
    title: 'Requested Studio resource not found',
    explanation:
      'The referenced spec, run ID, approval item, or evidence artifact no longer exists on the Studio server.',
    nextAction:
      'Refresh runs and approvals from the Studio UI and verify the target path exists.',
  },
  'ASY-STUDIO-ORIGIN': {
    code: 'ASY-STUDIO-ORIGIN',
    category: 'Studio Gateway',
    title: 'Studio rejected cross-origin request or WebSocket upgrade',
    explanation:
      'Cross-Site WebSocket Hijacking (CSWSH) protection blocked a non-same-origin request or Origin mismatch.',
    nextAction:
      'Interact with Studio directly from its same-origin browser tab on localhost / 127.0.0.1.',
  },
  'ASY-STUDIO-PATH': {
    code: 'ASY-STUDIO-PATH',
    category: 'Studio Gateway',
    title: 'Spec or artifact path escapes workspace root',
    explanation:
      'Directory traversal protection blocked a path containing .. or pointing outside the active project directory.',
    nextAction:
      'Choose a relative spec or evidence path inside the workspace root.',
  },
  'ASY-STUDIO-TICKET': {
    code: 'ASY-STUDIO-TICKET',
    category: 'Studio Gateway',
    title: 'Single-use WebSocket ticket invalid or expired',
    explanation:
      'The short-lived WebSocket connection ticket expired or was already consumed before handshake completion.',
    nextAction:
      'Reconnect the WebSocket stream; Studio automatically fetches a fresh ticket on reconnect.',
  },
  'ASY-STUDIO-UPSTREAM': {
    code: 'ASY-STUDIO-UPSTREAM',
    category: 'Studio Gateway',
    title: 'Upstream live browser stream unreachable',
    explanation:
      'The Studio loopback proxy could not connect to the upstream agent-browser viewport stream.',
    nextAction:
      'Ensure the upstream browser session is running, or use auto-reconnect once the browser worker restarts.',
  },
  'ASY-AUD-001': {
    code: 'ASY-AUD-001',
    category: 'Enterprise Governance',
    title: 'Strict compliance audit sink unreachable',
    explanation:
      'Assay is running in strict compliance mode (SRS-027) and rejected this mutation because the append-only WORM audit sink could not record the event.',
    nextAction:
      'Restore connectivity or disk permissions for the Audit Log sink, then verify chain integrity with assay cloud audit-verify.',
  },
  'ASY-AUTH-CERT_EXPIRED': {
    code: 'ASY-AUTH-CERT_EXPIRED',
    category: 'Enterprise SSO & RBAC',
    title: 'Identity Provider X.509 certificate expired or not yet valid',
    explanation:
      'Assay failed closed because the SAML 2.0 or OIDC Identity Provider certificate fell outside its validity window (SRS-026).',
    nextAction:
      'Upload the rotated IdP certificate metadata in Enterprise SSO settings.',
  },
  'ASY-AUTH-SSO_INVALID': {
    code: 'ASY-AUTH-SSO_INVALID',
    category: 'Enterprise SSO & RBAC',
    title: 'Invalid SAML assertion or OIDC ID token signature',
    explanation:
      'SSO login failed closed due to a signature, issuer, audience, or XML structural validation failure.',
    nextAction:
      'Check the IdP EntityID, Audience URI, and signing certificate fingerprint.',
  },
  'ASY-AUTH-SCOPE_DENIED': {
    code: 'ASY-AUTH-SCOPE_DENIED',
    category: 'Enterprise SSO & RBAC',
    title: 'Token missing required CLI/API scope',
    explanation:
      'The authenticated token does not include the granular scope required by this endpoint.',
    nextAction:
      'Request an Org Admin to issue a token carrying the required scope.',
  },
  'ASY-CLOUD-FORBIDDEN': {
    code: 'ASY-CLOUD-FORBIDDEN',
    category: 'Enterprise SSO & RBAC',
    title: 'Read-only Viewer seat or insufficient RBAC permissions',
    explanation:
      'Free Viewer/PM seats are strictly read-only and cannot modify specs, trigger runs, approve patches, or export sign-off packs.',
    nextAction:
      'Ask an Org Admin or SCIM group administrator to grant Author, Lead, or Admin access.',
  },
};

export const CANONICAL_ASY_CODES = Object.keys(ASY_ERROR_CATALOG);

const ASY_CODE_RE = /\b(ASY-[A-Z0-9_-]+)\b/i;

export function extractErrorCode(input?: string | null): string | null {
  if (!input) return null;
  const trimmed = input.trim();
  if (!trimmed) return null;
  const exact = trimmed.toUpperCase();
  if (ASY_ERROR_CATALOG[exact]) {
    return exact;
  }
  const match = ASY_CODE_RE.exec(trimmed);
  return match ? match[1].toUpperCase() : null;
}

export function lookupErrorCode(codeOrMessage?: string | null): ErrorCatalogEntry | null {
  const code = extractErrorCode(codeOrMessage);
  if (!code) return null;
  if (ASY_ERROR_CATALOG[code]) {
    return ASY_ERROR_CATALOG[code];
  }
  return {
    code,
    category: 'Execution & Assertions',
    title: `Unrecognized Assay error (${code})`,
    explanation:
      'An Assay component emitted an error code not yet cataloged in this Studio build.',
    nextAction:
      'Inspect the accompanying error message, Console/HAR logs, or run assay doctor for diagnostics.',
  };
}

export function formatErrorWithGuidance(codeOrMessage: string): string {
  const entry = lookupErrorCode(codeOrMessage);
  if (!entry) return codeOrMessage;
  if (codeOrMessage.includes(entry.title)) return codeOrMessage;
  return `${codeOrMessage} — ${entry.title}. Next: ${entry.nextAction}`;
}
