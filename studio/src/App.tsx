import { useEffect, useRef, useState } from 'react';
import {
  APIError,
  decideApproval,
  fetchHealth,
  listApprovals,
  listRuns,
  listSpecs,
  readSpecFile,
  saveSpecFile,
  setRecordingState,
  triggerRun,
} from './lib/api';
import { STARTER_SPEC } from './lib/defaults';
import { StudioWSClient } from './lib/wsClient';
import type { ApprovalItem, ApproverRole, RunRecord, TestSpec } from './types/assay';
import { WorkspaceView } from './components/WorkspaceView';
import { GenerateWizardView } from './components/GenerateWizardView';
import { CoverageDashboardView } from './components/CoverageDashboardView';
import { EvidenceTriageView } from './components/EvidenceTriageView';
import { HealDiffModal } from './components/HealDiffModal';

type ScreenTab = 'workspace' | 'generate' | 'coverage' | 'triage' | 'approvals';

export function App() {
  const [screen, setScreen] = useState<ScreenTab>('workspace');
  const [envLabel, setEnvLabel] = useState('local');
  const [specsList, setSpecsList] = useState<string[]>(['tests/smoke.assay.json']);
  const [specPath, setSpecPath] = useState('tests/smoke.assay.json');
  const [spec, setSpec] = useState<TestSpec>(STARTER_SPEC);
  const [runs, setRuns] = useState<RunRecord[]>([]);
  const [selectedRun, setSelectedRun] = useState<RunRecord | null>(null);
  const [approvals, setApprovals] = useState<ApprovalItem[]>([]);
  const [activeApproval, setActiveApproval] = useState<ApprovalItem | null>(null);

  const [wsStatus, setWsStatus] = useState<'disconnected' | 'connecting' | 'connected' | 'closed' | 'error'>(
    'disconnected',
  );
  const [recording, setRecording] = useState(true);
  const [acksSent, setAcksSent] = useState(0);
  const [lastFrameUrl, setLastFrameUrl] = useState<string | undefined>(undefined);
  const [lastFrameData, setLastFrameData] = useState<string | undefined>(undefined);

  const [saving, setSaving] = useState(false);
  const [running, setRunning] = useState(false);
  const [modalBusy, setModalBusy] = useState(false);
  const [modalError, setModalError] = useState<string | null>(null);
  const [notice, setNotice] = useState<{ kind: 'info' | 'success' | 'error'; text: string } | null>(null);
  const [draftAcSeed, setDraftAcSeed] = useState<{ acText: string; storyId?: string } | null>(null);

  const wsRef = useRef<StudioWSClient | null>(null);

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

  const handleSelectSpecPath = async (nextPath: string) => {
    setSpecPath(nextPath);
    try {
      const loaded = await readSpecFile(nextPath);
      setSpec(JSON.parse(loaded.content) as TestSpec);
      setNotice(null);
    } catch (err) {
      setNotice({
        kind: 'error',
        text: err instanceof Error ? err.message : 'Unable to load spec',
      });
    }
  };

  const handleSaveSpec = async (nextSpec: TestSpec) => {
    setSaving(true);
    try {
      await saveSpecFile(specPath, JSON.stringify(nextSpec, null, 2));
      setSpec(nextSpec);
      setNotice({ kind: 'success', text: `Saved ${specPath}` });
    } catch (err) {
      setNotice({
        kind: 'error',
        text: err instanceof Error ? err.message : 'Save failed',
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
          : `FAIL ${rec.testId} [${rec.result.errorCode || rec.result.finalState}]`,
      });
      if (!rec.result.passed) {
        setScreen('triage');
      }
    } catch (err) {
      setNotice({
        kind: 'error',
        text: err instanceof Error ? err.message : 'Run trigger failed',
      });
    } finally {
      setRunning(false);
    }
  };

  const handleToggleWS = async () => {
    if (wsStatus === 'connected' || wsStatus === 'connecting') {
      wsRef.current?.close();
      wsRef.current = null;
      setWsStatus('disconnected');
      return;
    }
    const client = new StudioWSClient({
      onStatus: (s, detail) => {
        setWsStatus(s);
        if (s === 'error' && detail) {
          setNotice({ kind: 'error', text: detail });
        }
      },
      onFrame: (f) => {
        setLastFrameData(f.data);
        if (f.url) setLastFrameUrl(f.url);
      },
      onAckSent: () => {
        setAcksSent((c) => c + 1);
      },
      onRecordedStep: (step) => {
        setSpec((prev) => ({
          ...prev,
          steps: [...prev.steps, { ...step, order: prev.steps.length + 1, id: `step_${prev.steps.length + 1}` }],
        }));
      },
    });
    wsRef.current = client;
    try {
      await client.connect();
    } catch (err) {
      setWsStatus('error');
      setNotice({
        kind: 'error',
        text: err instanceof Error ? err.message : 'Unable to connect authenticated WebSocket stream',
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
  ) => {
    setModalBusy(true);
    setModalError(null);
    try {
      const res = await decideApproval(approvalId, { decision, role, comment });
      setApprovals((prev) => prev.map((item) => (item.id === approvalId ? res.approval : item)));
      setActiveApproval(null);
      setNotice({
        kind: 'success',
        text: res.applied
          ? `Dry-Run replay passed ($0 LLM); committed patch to ${res.approval.draft.specFile}.`
          : `Proposal ${approvalId} marked ${decision}.`,
      });
      await handleSelectSpecPath(specPath);
    } catch (err) {
      const msg =
        err instanceof APIError
          ? `${err.errorCode}: ${err.message}`
          : err instanceof Error
            ? err.message
            : 'Approval request failed';
      setModalError(msg);
    } finally {
      setModalBusy(false);
    }
  };

  return (
    <div className="studio-shell">
      <header className="topbar">
        <div className="topbar-left">
          <span className="brand-wordmark">Assay Studio</span>
          <nav className="segmented" aria-label="Studio screens">
            <button
              type="button"
              aria-pressed={screen === 'workspace'}
              onClick={() => setScreen('workspace')}
            >
              Workspace
            </button>
            <button
              type="button"
              aria-pressed={screen === 'generate'}
              onClick={() => setScreen('generate')}
            >
              Generate (AC)
            </button>
            <button
              type="button"
              aria-pressed={screen === 'coverage'}
              onClick={() => setScreen('coverage')}
            >
              Coverage &amp; Flakes
            </button>
            <button
              type="button"
              aria-pressed={screen === 'triage'}
              onClick={() => setScreen('triage')}
            >
              Evidence & Triage ({runs.length})
            </button>
            <button
              type="button"
              aria-pressed={screen === 'approvals'}
              onClick={() => setScreen('approvals')}
            >
              Heal Reviews ({approvals.length})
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

      <main className="main-area">
        {notice && (
          <div className={`notice-bar ${notice.kind === 'error' ? 'error' : notice.kind === 'success' ? 'success' : ''}`}>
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
            onChangeSpec={setSpec}
            onSaveSpec={handleSaveSpec}
            saving={saving}
            wsStatus={wsStatus}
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
              setSpec(nextSpec);
              setSpecsList((prev) => (prev.includes(nextPath) ? prev : [nextPath, ...prev]));
              setNotice({ kind: 'success', text: noticeText });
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
                    <div key={item.id} className="step-row" style={{ display: 'flex', justifyContent: 'space-between', alignItems: 'center' }}>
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
      </main>

      {activeApproval && (
        <HealDiffModal
          item={activeApproval}
          busy={modalBusy}
          errorMessage={modalError}
          onClose={() => setActiveApproval(null)}
          onDecide={handleDecideApproval}
        />
      )}
    </div>
  );
}
