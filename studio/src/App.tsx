import { useEffect, useRef, useState } from 'react';
import {
  APIError,
  decideApproval,
  escalateApproval,
  fetchHealth,
  getRecorderSteps,
  listApprovals,
  listRuns,
  listSpecs,
  readSpecFile,
  saveSpecFile,
  setRecordingState,
  triggerRun,
} from './lib/api';
import { STARTER_SPEC } from './lib/defaults';
import { formatErrorWithGuidance } from './lib/errorCatalog';
import { StudioWSClient, type WSConnectionStatus } from './lib/wsClient';
import type { ApprovalItem, ApproverRole, RunRecord, Step, TestSpec } from './types/assay';
import { WorkspaceView } from './components/WorkspaceView';
import { GenerateWizardView } from './components/GenerateWizardView';
import { CoverageDashboardView } from './components/CoverageDashboardView';
import { EvidenceTriageView } from './components/EvidenceTriageView';
import { HealDiffModal } from './components/HealDiffModal';
import { TeamDashboardView } from './components/TeamDashboardView';

type ScreenTab = 'workspace' | 'generate' | 'coverage' | 'triage' | 'approvals' | 'team';

const DRAFT_STORAGE_PREFIX = 'assay.studio.draft:';

function stepSignature(st: Step): string {
  const primary = st.target?.primary;
  return `${st.action}|${st.intent.trim()}|${primary?.by ?? ''}|${primary?.role ?? ''}|${primary?.name ?? ''}|${primary?.value ?? ''}|${st.input?.url ?? ''}`;
}

export function mergePreservedSteps(existing: Step[], incoming: Step[]): Step[] {
  const result: Step[] = [...existing];
  const seenSigs = new Set(existing.map(stepSignature));
  for (const cand of incoming) {
    const sig = stepSignature(cand);
    const idExists = Boolean(cand.id && result.some((item) => item.id === cand.id && stepSignature(item) === sig));
    if (idExists || seenSigs.has(sig)) {
      continue;
    }
    seenSigs.add(sig);
    const nextOrder = result.length + 1;
    result.push({
      ...cand,
      order: nextOrder,
      id: `step_${nextOrder}`,
    });
  }
  return result.map((st, idx) => ({
    ...st,
    order: idx + 1,
    id: st.id || `step_${idx + 1}`,
  }));
}

function persistSpecDraft(specPath: string, spec: TestSpec): void {
  try {
    if (typeof window !== 'undefined' && window.sessionStorage) {
      window.sessionStorage.setItem(`${DRAFT_STORAGE_PREFIX}${specPath}`, JSON.stringify(spec));
    }
  } catch {
    // Ignore storage quota or sandbox restrictions.
  }
}

export interface AppProps {
  wsFactory?: (url: string) => WebSocket;
}

export function App({ wsFactory }: AppProps = {}) {
  const [screen, setScreen] = useState<ScreenTab>('workspace');
  const [envLabel, setEnvLabel] = useState('local');
  const [specsList, setSpecsList] = useState<string[]>(['tests/smoke.assay.json']);
  const [specPath, setSpecPath] = useState('tests/smoke.assay.json');
  const [spec, setSpec] = useState<TestSpec>(STARTER_SPEC);
  const [runs, setRuns] = useState<RunRecord[]>([]);
  const [selectedRun, setSelectedRun] = useState<RunRecord | null>(null);
  const [approvals, setApprovals] = useState<ApprovalItem[]>([]);
  const [activeApproval, setActiveApproval] = useState<ApprovalItem | null>(null);

  const [wsStatus, setWsStatus] = useState<WSConnectionStatus>('disconnected');
  const [reconnectAttempt, setReconnectAttempt] = useState(0);
  const [reconnectedNotice, setReconnectedNotice] = useState<string | null>(null);
  const [iframeNotice, setIframeNotice] = useState<string | null>(null);
  const [recording, setRecording] = useState(true);
  const [acksSent, setAcksSent] = useState(0);
  const [lastFrameUrl, setLastFrameUrl] = useState<string | undefined>(undefined);
  const [lastFrameData, setLastFrameData] = useState<string | undefined>(undefined);
  const [pendingPickStepId, setPendingPickStepId] = useState<string | null>(null);

  const [saving, setSaving] = useState(false);
  const [running, setRunning] = useState(false);
  const [modalBusy, setModalBusy] = useState(false);
  const [modalError, setModalError] = useState<string | null>(null);
  const [notice, setNotice] = useState<{ kind: 'info' | 'success' | 'error'; text: string } | null>(null);
  const [draftAcSeed, setDraftAcSeed] = useState<{ acText: string; storyId?: string } | null>(null);

  const wsRef = useRef<StudioWSClient | null>(null);
  const recordingRef = useRef(recording);
  recordingRef.current = recording;
  const specPathRef = useRef(specPath);
  specPathRef.current = specPath;

  const refreshApprovalsAndRuns = async () => {
    try {
      const [runsRes, appRes] = await Promise.all([listRuns(), listApprovals()]);
      setRuns(runsRes.runs ?? []);
      if (runsRes.runs?.length && !selectedRun) {
        setSelectedRun(runsRes.runs[0]);
      }
      setApprovals(appRes.approvals ?? []);
    } catch {
      // Gateway may not have persisted runs yet; keep current local state.
    }
  };

  useEffect(() => {
    let active = true;
    const bootstrap = async () => {
      try {
        const health = await fetchHealth();
        if (active && health.env) setEnvLabel(health.env);
      } catch {
        // Standalone test render without gateway.
      }
      try {
        const specRes = await listSpecs();
        if (active && specRes.specs?.length) {
          setSpecsList(specRes.specs);
          const first = specRes.specs[0];
          setSpecPath(first);
          const loaded = await readSpecFile(first);
          if (active && loaded.content) {
            setSpec(JSON.parse(loaded.content) as TestSpec);
          }
        }
      } catch {
        // Use starter spec fallback.
      }
      if (active) {
        await refreshApprovalsAndRuns();
      }
    };
    void bootstrap();
    return () => {
      active = false;
      wsRef.current?.close();
    };
  }, []);

  const handleSpecChange = (nextSpec: TestSpec) => {
    setSpec(nextSpec);
    persistSpecDraft(specPathRef.current, nextSpec);
  };

  const handleSelectSpecPath = async (nextPath: string) => {
    setSpecPath(nextPath);
    try {
      const loaded = await readSpecFile(nextPath);
      const parsed = JSON.parse(loaded.content) as TestSpec;
      setSpec(parsed);
      persistSpecDraft(nextPath, parsed);
      setNotice(null);
    } catch (err) {
      const raw = err instanceof APIError ? `${err.errorCode}: ${err.message}` : err instanceof Error ? err.message : 'Unable to load spec';
      setNotice({
        kind: 'error',
        text: formatErrorWithGuidance(raw),
      });
    }
  };

  const handleSaveSpec = async (nextSpec: TestSpec) => {
    setSaving(true);
    try {
      await saveSpecFile(specPath, JSON.stringify(nextSpec, null, 2));
      handleSpecChange(nextSpec);
      setNotice({ kind: 'success', text: `Saved ${specPath}` });
    } catch (err) {
      const raw = err instanceof APIError ? `${err.errorCode}: ${err.message}` : err instanceof Error ? err.message : 'Save failed';
      setNotice({
        kind: 'error',
        text: formatErrorWithGuidance(raw),
      });
    } finally {
      setSaving(false);
    }
  };

  const handleRunSpec = async () => {
    setRunning(true);
    setNotice(null);
    try {
      await saveSpecFile(specPath, JSON.stringify(spec, null, 2));
      const rec = await triggerRun({ specPath, triage: true, healDraft: true });
      setRuns((prev) => [rec, ...prev.filter((x) => x.runId !== rec.runId)]);
      setSelectedRun(rec);
      const appRes = await listApprovals();
      setApprovals(appRes.approvals ?? []);
      setNotice({
        kind: rec.result.passed ? 'success' : 'error',
        text: rec.result.passed
          ? `PASS ${rec.testId} ($${rec.result.llmCostUsd.toFixed(4)} LLM cost)`
          : formatErrorWithGuidance(`FAIL ${rec.testId} [${rec.result.errorCode || rec.result.finalState}]`),
      });
      if (!rec.result.passed) {
        setScreen('triage');
      }
    } catch (err) {
      const raw = err instanceof APIError ? `${err.errorCode}: ${err.message}` : err instanceof Error ? err.message : 'Run trigger failed';
      setNotice({
        kind: 'error',
        text: formatErrorWithGuidance(raw),
      });
    } finally {
      setRunning(false);
    }
  };

  const handleToggleWS = async () => {
    if (wsStatus === 'connected' || wsStatus === 'connecting' || wsStatus === 'reconnecting') {
      wsRef.current?.close();
      wsRef.current = null;
      setReconnectAttempt(0);
      setReconnectedNotice(null);
      setWsStatus('disconnected');
      return;
    }
    setReconnectedNotice(null);
    const client = new StudioWSClient({
      onStatus: (s, detail) => {
        setWsStatus(s);
        if (s === 'connected') {
          setReconnectAttempt(0);
        }
        if (s === 'error' && detail) {
          setNotice({ kind: 'error', text: formatErrorWithGuidance(detail) });
        }
      },
      onReconnectAttempt: (attempt) => {
        setReconnectAttempt(attempt);
      },
      onReconnected: async (attemptsTaken) => {
        setReconnectAttempt(0);
        let syncedCount = 0;
        try {
          const recorderRes = await getRecorderSteps();
          if (Array.isArray(recorderRes.steps) && recorderRes.steps.length > 0) {
            setSpec((prev) => {
              const merged = mergePreservedSteps(prev.steps, recorderRes.steps);
              syncedCount = merged.length;
              const next = { ...prev, steps: merged };
              persistSpecDraft(specPathRef.current, next);
              return next;
            });
          }
          await setRecordingState(recordingRef.current);
        } catch {
          // Local recorded steps are already preserved in state even when REST sync fails.
        }
        setReconnectedNotice(
          `Stream reconnected after ${attemptsTaken || 1} attempt(s)${syncedCount > 0 ? ` — ${syncedCount} step(s) preserved` : ' — recorded steps preserved'}.`,
        );
      },
      onIframeNotice: (detail) => {
        setIframeNotice(detail);
      },
      onFrame: (f) => {
        setLastFrameData(f.data);
        if (f.url) setLastFrameUrl(f.url);
      },
      onAckSent: () => {
        setAcksSent((c) => c + 1);
      },
      onRecordedStep: (step) => {
        setSpec((prev) => {
          const merged = mergePreservedSteps(prev.steps, [step]);
          const next = { ...prev, steps: merged };
          persistSpecDraft(specPathRef.current, next);
          return next;
        });
      },
    });
    wsRef.current = client;
    try {
      await client.connect(wsFactory);
    } catch (err) {
      setWsStatus('error');
      const raw =
        err instanceof APIError
          ? `${err.errorCode}: ${err.message}`
          : err instanceof Error
            ? err.message
            : 'Unable to connect authenticated WebSocket stream';
      setNotice({
        kind: 'error',
        text: formatErrorWithGuidance(raw),
      });
    }
  };

  const handleToggleRecord = async () => {
    const next = !recording;
    setRecording(next);
    try {
      await setRecordingState(next);
    } catch {
      // Gateway offline in isolated preview.
    }
  };

  const handleViewportInput = (action: 'click' | 'fill', x: number, y: number, text?: string) => {
    if (!wsRef.current || wsStatus !== 'connected') {
      setNotice({ kind: 'error', text: 'Connect the authenticated WebSocket stream before sending viewport events.' });
      return;
    }
    wsRef.current.sendInput({ action, x, y, text });
  };

  const handleDecideApproval = async (
    approvalId: string,
    decision: 'APPROVE' | 'REJECT',
    role: ApproverRole,
    comment: string,
    options?: { openPr?: boolean },
  ) => {
    setModalBusy(true);
    setModalError(null);
    try {
      const res = await decideApproval(approvalId, { decision, role, comment, openPr: options?.openPr });
      setApprovals((prev) => prev.map((item) => (item.id === approvalId ? res.approval : item)));
      setActiveApproval(null);
      const prSummary = res.pr?.prUrl
        ? ` Opened GitHub PR #${res.pr.prNumber ?? ''}: ${res.pr.prUrl}`
        : '';
      setNotice({
        kind: 'success',
        text: res.applied
          ? `Dry-Run replay passed ($0 LLM); committed patch to ${res.approval.draft.specFile}.${prSummary}`
          : `Proposal ${approvalId} marked ${decision}.`,
      });
      await handleSelectSpecPath(specPath);
    } catch (err) {
      const raw =
        err instanceof APIError
          ? `${err.errorCode}: ${err.message}`
          : err instanceof Error
            ? err.message
            : 'Approval request failed';
      setModalError(raw);
    } finally {
      setModalBusy(false);
    }
  };

  return (
    <div className="studio-shell">
      <a className="skip-link" href="#studio-main">
        Skip to main content
      </a>

      <header className="topbar">
        <div className="topbar-left">
          <h1 className="brand-title">Assay Studio</h1>
          <nav className="segmented" aria-label="Studio screens">
            <button
              type="button"
              aria-pressed={screen === 'workspace'}
              aria-current={screen === 'workspace' ? 'page' : undefined}
              onClick={() => setScreen('workspace')}
            >
              Workspace
            </button>
            <button
              type="button"
              aria-pressed={screen === 'generate'}
              aria-current={screen === 'generate' ? 'page' : undefined}
              onClick={() => setScreen('generate')}
            >
              Generate (AC)
            </button>
            <button
              type="button"
              aria-pressed={screen === 'coverage'}
              aria-current={screen === 'coverage' ? 'page' : undefined}
              onClick={() => setScreen('coverage')}
            >
              Coverage &amp; Flakes
            </button>
            <button
              type="button"
              aria-pressed={screen === 'triage'}
              aria-current={screen === 'triage' ? 'page' : undefined}
              onClick={() => setScreen('triage')}
            >
              Evidence &amp; Triage ({runs.length})
            </button>
            <button
              type="button"
              aria-pressed={screen === 'approvals'}
              aria-current={screen === 'approvals' ? 'page' : undefined}
              onClick={() => setScreen('approvals')}
            >
              Heal Reviews ({approvals.length})
            </button>
            <button
              type="button"
              aria-pressed={screen === 'team'}
              aria-current={screen === 'team' ? 'page' : undefined}
              onClick={() => setScreen('team')}
            >
              Team Analytics
            </button>
          </nav>
        </div>

        <div className="topbar-right">
          <span style={{ fontSize: 'var(--text-sm)', color: 'var(--text-muted)' }}>env={envLabel}</span>
          <select
            className="select-compact"
            value={specPath}
            onChange={(e) => void handleSelectSpecPath(e.target.value)}
            aria-label="Active spec file"
          >
            {specsList.map((p) => (
              <option key={p} value={p}>
                {p}
              </option>
            ))}
          </select>
          <button type="button" className="btn-primary" disabled={running} onClick={() => void handleRunSpec()}>
            {running ? 'Running...' : 'Run Spec'}
          </button>
        </div>
      </header>

      <main className="main-area" id="studio-main" tabIndex={-1}>
        {notice && (
          <div
            className={`notice-bar ${notice.kind === 'error' ? 'error' : notice.kind === 'success' ? 'success' : ''}`}
            role={notice.kind === 'error' ? 'alert' : 'status'}
            aria-live={notice.kind === 'error' ? 'assertive' : 'polite'}
          >
            <span>{notice.text}</span>
            <button type="button" className="btn-secondary" style={{ height: 26 }} onClick={() => setNotice(null)}>
              Dismiss
            </button>
          </div>
        )}

        {screen === 'workspace' && (
          <WorkspaceView
            specPath={specPath}
            spec={spec}
            onChangeSpec={handleSpecChange}
            onSaveSpec={handleSaveSpec}
            saving={saving}
            wsStatus={wsStatus}
            reconnectAttempt={reconnectAttempt}
            reconnectedNotice={reconnectedNotice}
            iframeNotice={iframeNotice}
            onDismissIframeNotice={() => setIframeNotice(null)}
            pickStepId={pendingPickStepId}
            onCompletePick={() => setPendingPickStepId(null)}
            recording={recording}
            acksSent={acksSent}
            lastFrameUrl={lastFrameUrl}
            lastFrameData={lastFrameData}
            onToggleWS={() => void handleToggleWS()}
            onToggleRecord={() => void handleToggleRecord()}
            onViewportInput={handleViewportInput}
          />
        )}

        {screen === 'generate' && (
          <GenerateWizardView
            initialAcText={draftAcSeed?.acText}
            initialStoryId={draftAcSeed?.storyId}
            onOpenCompiledSpec={(nextPath, nextSpec, noticeText) => {
              setSpecPath(nextPath);
              handleSpecChange(nextSpec);
              setSpecsList((prev) => (prev.includes(nextPath) ? prev : [nextPath, ...prev]));
              setNotice({ kind: 'success', text: noticeText });
              setScreen('workspace');
            }}
            onStartViewportPick={(nextPath, nextSpec, stepId) => {
              setSpecPath(nextPath);
              handleSpecChange(nextSpec);
              setSpecsList((prev) => (prev.includes(nextPath) ? prev : [nextPath, ...prev]));
              setPendingPickStepId(stepId);
              setNotice({
                kind: 'info',
                text: `Pick Element active for ${stepId}: bind a durable locator from the Live Viewport or step inspector.`,
              });
              setScreen('workspace');
            }}
          />
        )}

        {screen === 'coverage' && (
          <CoverageDashboardView
            pendingApprovalsCount={approvals.length}
            onDraftAC={(entry) => {
              setDraftAcSeed({
                acText: `${entry.acId}: ${entry.text}`,
                storyId: entry.storyId,
              });
              setScreen('generate');
            }}
            onOpenSpec={(path) => {
              void handleSelectSpecPath(path);
              setScreen('workspace');
            }}
            onOpenApprovals={() => setScreen('approvals')}
          />
        )}

        {screen === 'triage' && (
          <EvidenceTriageView
            runs={runs}
            selectedRun={selectedRun}
            onSelectRun={setSelectedRun}
            approvals={approvals}
            onOpenHealDiff={(item) => {
              setModalError(null);
              setActiveApproval(item);
            }}
          />
        )}

        {screen === 'approvals' && (
          <section className="pane" aria-label="Pending Heal Approvals">
            <div className="pane-header">
              <h2 className="pane-title">Approval-Gated Self-Heal Queue</h2>
              <button type="button" className="btn-secondary" onClick={() => void refreshApprovalsAndRuns()}>
                Refresh Queue
              </button>
            </div>
            <div className="pane-body">
              {approvals.length === 0 ? (
                <p style={{ margin: 0, color: 'var(--text-muted)' }}>
                  No pending heal diffs. Failed UI_DRIFT runs with clean backends generate approval-gated proposals here.
                </p>
              ) : (
                <div className="step-list">
                  {approvals.map((item) => (
                    <div
                      key={item.id}
                      className="step-row"
                      style={{ display: 'flex', justifyContent: 'space-between', alignItems: 'center' }}
                    >
                      <div>
                        <div style={{ fontWeight: 600 }}>
                          {item.testId} · {item.draft.specFile}
                        </div>
                        <div className="step-meta">
                          <span>status={item.draft.status}</span>
                          <span>type={item.draft.risk?.effectivePatchType || item.draft.proposal?.patchType}</span>
                          <span>gate={item.draft.risk?.requiredRole || 'analyst'}</span>
                        </div>
                      </div>
                      <button
                        type="button"
                        className="btn-primary"
                        onClick={() => {
                          setModalError(null);
                          setActiveApproval(item);
                        }}
                      >
                        Review Diff
                      </button>
                    </div>
                  ))}
                </div>
              )}
            </div>
          </section>
        )}

        {screen === 'team' && <TeamDashboardView />}
      </main>

      {activeApproval && (
        <HealDiffModal
          item={activeApproval}
          busy={modalBusy}
          errorMessage={modalError}
          onClose={() => setActiveApproval(null)}
          onEscalate={async (approvalId, reason) => {
            await escalateApproval(approvalId, reason);
            setNotice({ kind: 'success', text: `Escalated ${approvalId} to QA Lead approval queue.` });
          }}
          onDecide={handleDecideApproval}
        />
      )}
    </div>
  );
}
