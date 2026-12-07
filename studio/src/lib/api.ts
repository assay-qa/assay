import type {
  ApprovalItem,
  ApproverRole,
  AuditVerificationReport,
  BugFilingRequest,
  BugFilingResult,
  CoverageResponse,
  ExploreRequest,
  ExploreResponse,
  GenerateRequest,
  GenerateResponse,
  HealPRResult,
  OrgAIUsageSummary,
  ReleaseSignOffPack,
  RunRecord,
  Step,
  TrendAnalyticsReport,
  TriageOutcome,
} from '../types/assay';

export class APIError extends Error {
  status: number;
  errorCode: string;
  payload: Record<string, unknown>;

  constructor(status: number, errorCode: string, message: string, payload: Record<string, unknown> = {}) {
    super(message);
    this.status = status;
    this.errorCode = errorCode;
    this.payload = payload;
  }
}

async function apiFetch<T>(path: string, init?: RequestInit): Promise<T> {
  const res = await fetch(path, {
    ...init,
    credentials: 'same-origin',
    headers: {
      'Content-Type': 'application/json',
      ...(init?.headers ?? {}),
    },
  });
  const text = await res.text();
  let data: Record<string, unknown> = {};
  if (text) {
    try {
      data = JSON.parse(text) as Record<string, unknown>;
    } catch {
      data = { error: text };
    }
  }
  if (!res.ok) {
    throw new APIError(
      res.status,
      String(data.errorCode ?? 'ASY-HTTP-ERR'),
      String(data.error ?? `Request failed (${res.status})`),
      data,
    );
  }
  return data as T;
}

export async function fetchHealth(): Promise<{ ok: boolean; addr: string; env: string; acksRelayed: number }> {
  return apiFetch('/api/v1/health');
}

export async function issueWSTicket(): Promise<{ ticket: string; wsUrl: string }> {
  return apiFetch('/api/v1/auth/ws-ticket', { method: 'POST' });
}

export async function listSpecs(): Promise<{ specs: string[] }> {
  return apiFetch('/api/v1/specs');
}

export async function readSpecFile(specPath: string): Promise<{ path: string; content: string }> {
  return apiFetch(`/api/v1/specs?path=${encodeURIComponent(specPath)}`);
}

export async function saveSpecFile(specPath: string, content: string): Promise<{ saved: boolean; path: string; id: string }> {
  return apiFetch('/api/v1/specs', {
    method: 'PUT',
    body: JSON.stringify({ path: specPath, content }),
  });
}

export async function listRuns(): Promise<{ runs: RunRecord[] }> {
  return apiFetch('/api/v1/runs');
}

export async function triggerRun(params: {
  specPath: string;
  baseUrl?: string;
  skipSoft?: boolean;
  triage?: boolean;
  healDraft?: boolean;
}): Promise<RunRecord> {
  return apiFetch('/api/v1/runs', {
    method: 'POST',
    body: JSON.stringify(params),
  });
}

export async function fetchRun(runId: string): Promise<RunRecord> {
  return apiFetch(`/api/v1/runs/${encodeURIComponent(runId)}`);
}

export async function fetchRunTriage(
  runId: string,
): Promise<{ runId: string; triage: Record<string, TriageOutcome> }> {
  return apiFetch(`/api/v1/runs/${encodeURIComponent(runId)}/triage`);
}

export async function fetchEvidenceText(runId: string, relPath: string): Promise<string> {
  const cleanRel = relPath.replace(/^\/+/, '');
  const res = await fetch(`/api/v1/runs/${encodeURIComponent(runId)}/evidence/${cleanRel}`, {
    credentials: 'same-origin',
  });
  if (!res.ok) {
    throw new APIError(res.status, 'ASY-EVID-READ', `Failed to load evidence (${res.status})`);
  }
  return res.text();
}

export function evidenceArtifactURL(runId: string, relPath: string): string {
  const cleanRel = relPath.replace(/^\/+/, '');
  return `/api/v1/runs/${encodeURIComponent(runId)}/evidence/${cleanRel}`;
}

export async function listApprovals(): Promise<{ approvals: ApprovalItem[] }> {
  return apiFetch('/api/v1/approvals');
}

export async function decideApproval(
  approvalId: string,
  params: {
    decision: 'APPROVE' | 'REJECT';
    role: ApproverRole;
    comment?: string;
    openPr?: boolean;
    prDryRun?: boolean;
    repo?: string;
    baseBranch?: string;
  },
): Promise<{
  applied: boolean;
  decision: string;
  approval: ApprovalItem;
  pr?: HealPRResult;
  errorCode?: string;
  error?: string;
}> {
  return apiFetch(`/api/v1/approvals/${encodeURIComponent(approvalId)}/decide`, {
    method: 'POST',
    body: JSON.stringify(params),
  });
}

export async function getRecorderSteps(): Promise<{ recording: boolean; steps: Step[] }> {
  return apiFetch('/api/v1/recorder/steps');
}

export async function setRecordingState(recording: boolean): Promise<{ recording: boolean }> {
  return apiFetch('/api/v1/recorder/recording', {
    method: 'POST',
    body: JSON.stringify({ recording }),
  });
}

export async function clearRecorderSteps(): Promise<{ cleared: boolean }> {
  return apiFetch('/api/v1/recorder/steps', { method: 'DELETE' });
}

export async function generateSpec(params: GenerateRequest): Promise<GenerateResponse> {
  return apiFetch('/api/v1/generate', {
    method: 'POST',
    body: JSON.stringify(params),
  });
}

export async function exploreSite(params: ExploreRequest): Promise<ExploreResponse> {
  return apiFetch('/api/v1/explore', {
    method: 'POST',
    body: JSON.stringify(params),
  });
}

export async function fileBugTicket(params: BugFilingRequest): Promise<BugFilingResult> {
  return apiFetch('/api/v1/integrations/bugs', {
    method: 'POST',
    body: JSON.stringify(params),
  });
}

export async function fetchCoverage(acFile?: string): Promise<CoverageResponse> {
  const query = acFile && acFile.trim() ? `?acFile=${encodeURIComponent(acFile.trim())}` : '';
  return apiFetch(`/api/v1/coverage${query}`);
}

export async function fetchTrendAnalytics(suiteId?: string, days = 90): Promise<TrendAnalyticsReport> {
  const params = new URLSearchParams();
  if (suiteId && suiteId.trim()) {
    params.set('suiteId', suiteId.trim());
  }
  if (days > 0) {
    params.set('days', String(days));
  }
  const qs = params.toString();
  return apiFetch(`/api/v1/analytics/trends${qs ? `?${qs}` : ''}`);
}

export async function updateOrgAIBudget(params: {
  mode: 'managed' | 'byok';
  monthlySpendCapUsd: number;
  markupPct?: number;
}): Promise<OrgAIUsageSummary['policy']> {
  return apiFetch('/api/v1/ai/budget', {
    method: 'PUT',
    body: JSON.stringify(params),
  });
}

export async function escalateApproval(
  approvalId: string,
  reason?: string,
): Promise<{ escalated: boolean }> {
  return apiFetch(`/api/v1/approvals/${encodeURIComponent(approvalId)}/escalate`, {
    method: 'POST',
    body: JSON.stringify({ reason: reason ?? 'Requested QA Lead review via Studio' }),
  });
}

export async function fetchAuditVerify(): Promise<AuditVerificationReport> {
  return apiFetch('/api/v1/audit/verify');
}

export async function exportReleaseSignOff(params: {
  releaseTag: string;
  buildSha: string;
  suiteId?: string;
}): Promise<ReleaseSignOffPack> {
  return apiFetch('/api/v1/release-signoff', {
    method: 'POST',
    body: JSON.stringify(params),
  });
}

export async function exportReleaseSignOffPDF(params: {
  releaseTag: string;
  buildSha: string;
  suiteId?: string;
}): Promise<Blob> {
  const res = await fetch('/api/v1/release-signoff?format=pdf', {
    method: 'POST',
    credentials: 'include',
    headers: { 'Content-Type': 'application/json' },
    body: JSON.stringify(params),
  });
  if (!res.ok) {
    throw new APIError(res.status, 'ASY-STUDIO-ERR', await res.text());
  }
  return res.blob();
}
