export type DriverType = 'web' | 'desktop' | 'hybrid-electron';
export type DriverTarget = 'web' | 'desktop';
export type AssertionMode = 'hard' | 'soft';
export type LocatorStrategy =
  | 'testid'
  | 'role'
  | 'label'
  | 'placeholder'
  | 'native_id'
  | 'desktop_role_name'
  | 'hint'
  | 'css'
  | 'xpath'
  | 'text';

export interface Locator {
  by: LocatorStrategy;
  value?: string;
  role?: string;
  name?: string;
  exact?: boolean;
}

export interface Target {
  primary: Locator;
  fallbacks?: Locator[];
}

export interface StepInput {
  url?: string;
  value?: string;
  secretRef?: string;
  isSecret?: boolean;
  profile?: string;
  app?: string;
  waitTreeMs?: number;
}

export interface Assertion {
  id: string;
  mode: AssertionMode;
  kind: string;
  target?: Target;
  urlFilter?: string;
  method?: string;
  expected?: unknown;
  acClauseId?: string;
  confidenceThreshold?: number;
}

export interface Step {
  id: string;
  order: number;
  intent: string;
  driverTarget: DriverTarget;
  action: string;
  surface?: string;
  target?: Target;
  input?: StepInput;
  requiresHeaded?: boolean;
  timeoutMs?: number;
  assertions?: Assertion[];
}

export interface NetworkMock {
  urlPattern: string;
  mode: 'abort' | 'fulfill';
  resourceTypes?: string[];
  status?: number;
  allowOrigin?: string;
  body?: unknown;
}

export interface TestSpec {
  $schema?: string;
  schemaVersion: 'assay.test.v1';
  id: string;
  title: string;
  driver: DriverType;
  metadata?: {
    acRefs?: string[];
    owner?: string;
    authoredBy?: string;
    tags?: string[];
    readOnlySafe?: boolean;
  };
  environment?: {
    baseUrlVar?: string;
    allowedDomains?: string[];
    authProfile?: string;
    appName?: string;
    desktopArgs?: string[];
    cleanupCloseApp?: boolean;
    networkMocks?: NetworkMock[];
  };
  steps: Step[];
  budget?: {
    maxStepRetries?: number;
    timeoutMs?: number;
  };
}

export interface ValidationError {
  path: string;
  message: string;
}

export interface RedactionSummary {
  harHeadersScrubbedCount: number;
  screenshotBoxesMaskedCount: number;
  redactionVerified: boolean;
}

export interface StepOffset {
  stepId: string;
  videoOffsetMs: number;
  snapshotDiffPath?: string;
  screenshotPath?: string;
  consoleErrorIds?: string[];
  harEntryIndices?: number[];
}

export interface EvidenceManifest {
  schemaVersion: 'evidence.manifest.v1';
  runId: string;
  testId: string;
  buildSha?: string;
  videoPath?: string;
  contactSheetPath?: string;
  scrubbedHarPath?: string;
  consolePath?: string;
  pageErrorsPath?: string;
  desktopTracePath?: string;
  redactionSummary: RedactionSummary;
  stepOffsets: StepOffset[];
}

export type TriageCategory = 'PRODUCT_BUG' | 'UI_DRIFT' | 'FLAKE' | 'ENV_DATA' | 'MODEL_ERROR';

export interface TriageReport {
  category: TriageCategory;
  confidence: number;
  summary: string;
  citedEvidenceIds: string[];
  isExpectationBroken: boolean;
  recommendedNextAction: string;
}

export interface TriageOutcome {
  report: TriageReport;
  source: 'role-05' | 'deterministic-fallback' | string;
  provider?: string;
  model?: string;
  tokensIn?: number;
  tokensOut?: number;
  costUsd: number;
  retriesUsed?: number;
  warning?: string;
}

export interface AssertionResult {
  assertionId: string;
  kind?: string;
  mode: AssertionMode;
  verdict: 'PASS' | 'FAIL' | 'NEEDS_REVIEW' | 'AI_JUDGED';
  confidence?: number;
  citedEvidenceIds?: string[];
  actual?: string;
  expected?: string;
  error?: string;
  durationMs?: number;
  costUsd: number;
}

export interface StepResult {
  stepId: string;
  order: number;
  intent: string;
  action: string;
  state: string;
  passed: boolean;
  retriesUsed?: number;
  matchedBy?: string;
  assertions?: AssertionResult[];
  errorCode?: string;
  error?: string;
  durationMs: number;
}

export interface RunResult {
  runId: string;
  testId: string;
  specFile?: string;
  sessionId?: string;
  finalState: string;
  passed: boolean;
  llmCalls: number;
  llmCostUsd: number;
  stepsPassed: number;
  stepsTotal: number;
  durationMs: number;
  evidenceManifestPath?: string;
  errorCode?: string;
  error?: string;
  steps?: StepResult[];
}

export interface RunRecord {
  runId: string;
  specFile?: string;
  testId: string;
  baseUrl?: string;
  bundleDir?: string;
  result: RunResult;
  manifest?: EvidenceManifest;
  triage?: Record<string, TriageOutcome>;
  approvalId?: string;
  recordedAtUtc: string;
}

export type PatchType = 'LOCATOR_UPDATE' | 'STEP_SPLIT' | 'EXPECTATION_CHANGE';
export type ApproverRole = 'analyst' | 'lead';

export interface JSONPatchOp {
  op: 'replace' | 'add' | 'remove';
  path: string;
  value?: unknown;
}

export interface HealProposal {
  patchType: PatchType;
  requiresLeadApproval: boolean;
  stepId: string;
  jsonPatchOps: JSONPatchOp[];
  rationale: string;
  citedRef: string;
}

export interface RiskAssessment {
  effectivePatchType: PatchType;
  requiresLeadApproval: boolean;
  requiredRole: ApproverRole;
  overrodeModelClaim: boolean;
  reason?: string;
}

export interface ApprovalDecision {
  approved: boolean;
  httpStatus: number;
  errorCode?: string;
  approvedByRole?: string;
  auditReason?: string;
  reason?: string;
}

export interface DryRunResult {
  passed: boolean;
  exitCode: number;
  llmCalls: number;
  runResult: RunResult;
  error?: string;
}

export interface HealDraft {
  schemaVersion: string;
  runId: string;
  testId: string;
  specFile: string;
  baseUrl?: string;
  failingStepId?: string;
  status: string;
  blockedReason?: string;
  triage?: TriageReport;
  proposal?: HealProposal;
  risk?: RiskAssessment;
  unifiedDiff?: string;
  source?: string;
  provider?: string;
  model?: string;
  costUsd: number;
  approval?: ApprovalDecision;
  dryRun?: DryRunResult;
  updatedAt: string;
}

export interface ApprovalItem {
  id: string;
  runId: string;
  testId: string;
  bundleDir?: string;
  draft: HealDraft;
}

export interface ACItem {
  id: string;
  text: string;
}

export interface OutlineStep {
  intent: string;
  action: string;
  targetHint?: string;
  inputValue?: string;
  assertions?: Assertion[];
}

export interface TestOutline {
  title: string;
  acRefs: string[];
  steps: OutlineStep[];
}

export interface StepCompilationMeta {
  stepId: string;
  source: string;
  confidence: number;
  requiresHeaded: boolean;
  attempts?: number;
  needsManualPick?: boolean;
  manualPickReason?: string;
  warning?: string;
}

export interface ImageAttachment {
  label?: string;
  mediaType: string;
  data: string;
}

export interface GenerateRequest {
  acText?: string;
  storyId?: string;
  prDiff?: string;
  sourceKind?: string;
  url?: string;
  driver?: DriverType;
  specId?: string;
  title?: string;
  selectedAcIds?: string[];
  outlines?: TestOutline[];
  draftOnly?: boolean;
  savePath?: string;
  images?: ImageAttachment[];
  figmaUrls?: string[];
  allowManualTakeover?: boolean;
}

export interface GenerateResponse {
  acs: ACItem[];
  outlines: TestOutline[];
  spec?: TestSpec;
  specJson?: string;
  suggestedPath?: string;
  plannerSource: string;
  compilerSource?: string;
  stepMeta?: StepCompilationMeta[];
  provider?: string;
  model?: string;
  tokensIn?: number;
  tokensOut?: number;
  costUsd: number;
  warnings?: string[];
  saved?: boolean;
  savedPath?: string;
}

export interface ExploreLandmark {
  role?: string;
  name?: string;
  testId?: string;
  label?: string;
  placeholder?: string;
  css?: string;
  href?: string;
}

export interface ExploreCandidate {
  id: string;
  rank: number;
  priority: 'high' | 'medium' | 'low' | string;
  score: number;
  title: string;
  route: string;
  rationale: string;
  landmarks?: ExploreLandmark[];
  outline: TestOutline;
  suggestedPath?: string;
  spec?: TestSpec;
  specJson?: string;
  writtenPath?: string;
}

export interface ExploreRequest {
  startUrl: string;
  allowedDomains: string[];
  maxSteps?: number;
  maxDepth?: number;
  outDir?: string;
  compileDrafts?: boolean;
}

export interface ExploreResponse {
  startUrl: string;
  allowedDomains: string[];
  policyName: string;
  maxSteps: number;
  maxDepth: number;
  stepsTaken: number;
  maxDepthReached: number;
  stopReason: string;
  explorerSource: string;
  candidates: ExploreCandidate[];
  blockedUrls?: string[];
  blockedActions?: string[];
  warnings?: string[];
  costUsd: number;
}

export interface HealPRResult {
  created: boolean;
  dryRun: boolean;
  repo: string;
  baseBranch: string;
  branchName: string;
  commitSha?: string;
  prNumber?: number;
  prUrl?: string;
  title: string;
  body: string;
}

export interface BugFilingRequest {
  runId: string;
  provider?: 'jira' | 'linear' | '';
  dryRun?: boolean;
  labels?: string[];
}

export interface BugFilingResult {
  provider: string;
  dryRun: boolean;
  created: boolean;
  issueId?: string;
  issueKey?: string;
  issueUrl?: string;
  draft: {
    title: string;
    markdownBody: string;
    reproCommand: string;
  };
}

export type CoverageStatus =
  | 'COVERED_PASSING'
  | 'COVERED_FAILING'
  | 'COVERED_FLAKY_QUARANTINED'
  | 'PARTIAL'
  | 'UNCOVERED';

export interface LinkedTestCoverage {
  testId: string;
  specPath: string;
  title: string;
  matchedClauses?: string[];
  lastPassed?: boolean;
  lastRunId?: string;
  flakeScore: number;
  flakeStatus?: string;
  quarantined: boolean;
  hasAssertions: boolean;
}

export interface CoverageEntry {
  acId: string;
  storyId?: string;
  text: string;
  status: CoverageStatus;
  linkedTests?: LinkedTestCoverage[];
  missingClauses?: string[];
  lastRunStatus: string;
  maxFlakeScore: number;
  source?: string;
}

export interface CoverageSummary {
  totalAcs: number;
  coveredPassing: number;
  coveredFailing: number;
  coveredFlakyQuarantined: number;
  partial: number;
  uncovered: number;
  coveragePct: number;
  linkedPct: number;
  meanFlakeScore: number;
  quarantinedTests: number;
}

export interface FlakeRecord {
  testId: string;
  windowSize: number;
  totalRuns: number;
  flips: number;
  flakyPasses: number;
  consecutiveFlakyPasses: number;
  flakeScore: number;
  status: string;
  quarantined: boolean;
  updatedAt: string;
}

export interface CoverageResponse {
  generatedAtUtc: string;
  summary: CoverageSummary;
  entries: CoverageEntry[];
  flakeRecords?: FlakeRecord[];
  mapperSource: string;
  costUsd: number;
  warnings?: string[];
  env: string;
  pendingApprovals: number;
  acFile?: string;
}

export type SeatRole = 'viewer' | 'author' | 'analyst' | 'lead' | 'admin';

export interface AuditVerificationReport {
  valid: boolean;
  checkedCount: number;
  firstTamperedSeq?: number;
  headSeq: number;
  headHash: string;
  error?: string;
}

export interface ReleaseSignOffPack {
  schemaVersion: string;
  signOffId: string;
  tenantId: string;
  suiteId?: string;
  releaseTag: string;
  buildSha: string;
  generatedAtUtc: string;
  signedByActor: string;
  signedByRole: string;
  acSummary: {
    totalAcs: number;
    coveredPassing: number;
    coveredFailing: number;
    quarantined: number;
    partial: number;
    uncovered: number;
    coveragePct: number;
  };
  auditProof: {
    chainValid: boolean;
    totalAuditEvents: number;
    headSeq: number;
    headHash: string;
  };
  contentSha256: string;
  signature: {
    algorithm: string;
    keyId: string;
    publicKeyB64: string;
    signatureB64: string;
  };
}

export interface TrendPoint {
  date: string;
  totalRuns: number;
  passedRuns: number;
  failedRuns: number;
  passRatePct: number;
  flakyRuns: number;
  flakeRatePct: number;
  llmCostUsd: number;
  llmCalls: number;
}

export interface ProjectSummary {
  suiteId: string;
  name: string;
  totalRuns: number;
  passRatePct: number;
  quarantinedTests: number;
}

export interface AnalyticsSummary {
  windowDays: number;
  totalRuns: number;
  overallPassRatePct: number;
  meanFlakeScore: number;
  quarantinedTests: number;
  mttrMinutes: number;
  totalLlmCostUsd: number;
  costByRole?: Record<string, number>;
  costByProvider?: Record<string, number>;
  acCoveragePct: number;
  totalAcs: number;
  coveredAcs: number;
}

export interface TrendAnalyticsReport {
  tenantId: string;
  suiteId?: string;
  seatRole: SeatRole | string;
  isFreeViewerSeat: boolean;
  generatedAtUtc: string;
  summary: AnalyticsSummary;
  projects?: ProjectSummary[];
  dailyTrends: TrendPoint[];
}

export interface OrgAIUsageSummary {
  tenantId: string;
  policy: {
    tenantId: string;
    mode: 'managed' | 'byok' | string;
    monthlySpendCapUsd: number;
    markupPct: number;
  };
  spentUsd: number;
  remainingUsd: number;
  capExceeded: boolean;
  totalTokensIn: number;
  totalTokensOut: number;
  markupUsd: number;
}

export interface CoveragePushJob {
  jobId: string;
  tenantId: string;
  provider: string;
  status: string;
  attempts: number;
  maxRetries: number;
  lastError?: string;
}
