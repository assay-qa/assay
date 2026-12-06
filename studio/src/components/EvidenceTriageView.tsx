import { useEffect, useState } from 'react';
import type { ApprovalItem, BugFilingResult, RunRecord } from '../types/assay';
import { APIError, evidenceArtifactURL, fetchEvidenceText, fileBugTicket } from '../lib/api';
import { lookupErrorCode } from '../lib/errorCatalog';

interface EvidenceTriageViewProps {
  runs: RunRecord[];
  selectedRun: RunRecord | null;
  onSelectRun: (run: RunRecord) => void;
  approvals: ApprovalItem[];
  onOpenHealDiff: (item: ApprovalItem) => void;
}

type EvidenceTab = 'diff' | 'console' | 'har';

export function EvidenceTriageView({
  runs,
  selectedRun,
  onSelectRun,
  approvals,
  onOpenHealDiff,
}: EvidenceTriageViewProps) {
  const [tab, setTab] = useState<EvidenceTab>('diff');
  const [selectedStepIdx, setSelectedStepIdx] = useState(0);
  const [diffText, setDiffText] = useState('');
  const [consoleText, setConsoleText] = useState('');
  const [harText, setHarText] = useState('');
  const [bugProvider, setBugProvider] = useState<'jira' | 'linear'>('jira');
  const [bugBusy, setBugBusy] = useState(false);
  const [bugResult, setBugResult] = useState<BugFilingResult | null>(null);
  const [bugError, setBugError] = useState<string | null>(null);

  const run = selectedRun ?? runs[0] ?? null;

  useEffect(() => {
    setBugResult(null);
    setBugError(null);
  }, [run?.runId]);
  const manifest = run?.manifest;
  const stepOffsets = manifest?.stepOffsets ?? [];
  const activeOffset = stepOffsets[selectedStepIdx] ?? stepOffsets[stepOffsets.length - 1];

  useEffect(() => {
    if (!run || !manifest) {
      setDiffText('');
      setConsoleText('');
      setHarText('');
      return;
    }
    let cancelled = false;
    const loadArtifacts = async () => {
      if (activeOffset?.snapshotDiffPath) {
        try {
          const text = await fetchEvidenceText(run.runId, activeOffset.snapshotDiffPath);
          if (!cancelled) setDiffText(text);
        } catch {
          if (!cancelled) setDiffText('Snapshot diff unavailable');
        }
      } else {
        setDiffText('No snapshot diff recorded for this step.');
      }

      if (manifest.consolePath) {
        try {
          const text = await fetchEvidenceText(run.runId, manifest.consolePath);
          if (!cancelled) setConsoleText(text);
        } catch {
          if (!cancelled) setConsoleText('Console log unavailable');
        }
      } else {
        setConsoleText('[]');
      }

      if (manifest.scrubbedHarPath) {
        try {
          const text = await fetchEvidenceText(run.runId, manifest.scrubbedHarPath);
          if (!cancelled) setHarText(text);
        } catch {
          if (!cancelled) setHarText('Scrubbed HAR unavailable');
        }
      } else {
        setHarText('{}');
      }
    };
    void loadArtifacts();
    return () => {
      cancelled = true;
    };
  }, [run?.runId, activeOffset?.stepId]);

  if (!run) {
    return (
      <section className="pane">
        <div className="pane-header">
          <h2 className="pane-title">Evidence-First Triage Inspector</h2>
        </div>
        <div className="pane-body">
          <p style={{ margin: 0, color: 'var(--text-muted)' }}>
            No completed runs yet. Use Run Spec in the top bar to execute a suite and inspect its scrubbed Evidence
            Bundle and ROLE-05 triage outcome.
          </p>
        </div>
      </section>
    );
  }

  const triageOutcome = run.triage ? Object.values(run.triage)[0] : undefined;
  const linkedApproval = approvals.find((a) => a.runId === run.runId || a.id === run.approvalId);

  const diagnosticEntries = (() => {
    const rawCodes: Array<string | undefined> = [
      run.result.errorCode,
      run.result.error,
      ...(run.result.steps ?? []).flatMap((s) => [s.errorCode, s.error]),
      bugError ?? undefined,
    ];
    const seen = new Set<string>();
    const entries = [];
    for (const candidate of rawCodes) {
      const entry = lookupErrorCode(candidate);
      if (entry && !seen.has(entry.code)) {
        seen.add(entry.code);
        entries.push(entry);
      }
    }
    return entries;
  })();

  const handleCitationClick = (id: string) => {
    if (id.startsWith('har_req')) {
      setTab('har');
    } else if (id.startsWith('console') || id.startsWith('page_err')) {
      setTab('console');
    } else {
      setTab('diff');
    }
  };

  return (
    <div className="split-triage">
      <section className="pane" aria-label="Evidence Bundle Viewer">
        <div className="pane-header">
          <h2 className="pane-title">
            Evidence First — {run.testId} ({run.result.finalState})
          </h2>
          <select
            className="select-compact"
            value={run.runId}
            onChange={(e) => {
              const found = runs.find((r) => r.runId === e.target.value);
              if (found) onSelectRun(found);
            }}
            aria-label="Select run"
          >
            {runs.map((r) => (
              <option key={r.runId} value={r.runId}>
                {r.runId} ({r.result.passed ? 'PASS' : 'FAIL'})
              </option>
            ))}
          </select>
        </div>

        <div className="pane-body">
          {(manifest?.videoPath || activeOffset?.screenshotPath || manifest?.contactSheetPath) && (
            <div className="evidence-preview">
              {manifest?.videoPath ? (
                <video controls aria-label="Test execution failure recording" src={evidenceArtifactURL(run.runId, manifest.videoPath)}>
                  <track kind="captions" src="data:text/vtt,WEBVTT" srcLang="en" label="No audio narration" default />
                </video>
              ) : activeOffset?.screenshotPath ? (
                <img
                  src={evidenceArtifactURL(run.runId, activeOffset.screenshotPath)}
                  alt={`Masked failure screenshot for ${activeOffset.stepId}`}
                />
              ) : manifest?.contactSheetPath ? (
                <img
                  src={evidenceArtifactURL(run.runId, manifest.contactSheetPath)}
                  alt="Run contact sheet"
                />
              ) : null}
            </div>
          )}

          {stepOffsets.length > 0 && (
            <div style={{ display: 'flex', flexWrap: 'wrap', gap: 6, marginBottom: 12 }}>
              {stepOffsets.map((so, idx) => (
                <button
                  key={so.stepId}
                  type="button"
                  aria-pressed={idx === selectedStepIdx}
                  className="cite-pill tabular"
                  onClick={() => setSelectedStepIdx(idx)}
                  style={
                    idx === selectedStepIdx
                      ? { borderColor: 'var(--accent)', background: 'var(--accent-tint)', fontWeight: 600 }
                      : undefined
                  }
                >
                  {so.stepId} @ {so.videoOffsetMs}ms
                </button>
              ))}
            </div>
          )}

          <div style={{ display: 'flex', justifyContent: 'space-between', alignItems: 'center', marginBottom: 10 }}>
            <div className="segmented" role="group" aria-label="Evidence artifacts">
              <button type="button" aria-pressed={tab === 'diff'} onClick={() => setTab('diff')}>
                Snapshot Diff
              </button>
              <button type="button" aria-pressed={tab === 'console'} onClick={() => setTab('console')}>
                Console
              </button>
              <button type="button" aria-pressed={tab === 'har'} onClick={() => setTab('har')}>
                Redacted HAR
              </button>
            </div>
            {manifest && (
              <span className="tabular" style={{ fontSize: 'var(--text-sm)', color: 'var(--text-muted)' }}>
                Scrubbed: {manifest.redactionSummary.harHeadersScrubbedCount} headers,{' '}
                {manifest.redactionSummary.screenshotBoxesMaskedCount} masks
              </span>
            )}
          </div>

          <pre className="artifact-pre">
            {tab === 'diff' ? diffText || 'No snapshot diff' : tab === 'console' ? consoleText : harText}
          </pre>

          <p className="mono" style={{ marginTop: 10, marginBottom: 0, fontSize: 'var(--text-sm)', color: 'var(--text-muted)' }}>
            Repro: assay run {run.specFile || `${run.testId}.assay.json`} --evidence-dir .assay/evidence
          </p>
        </div>
      </section>

      <section className="pane" aria-label="ROLE-05 Triage Classification">
        <div className="pane-header">
          <h2 className="pane-title">ROLE-05 Triage</h2>
          {triageOutcome ? (
            <span
              className={`status-label ${
                triageOutcome.report.category === 'UI_DRIFT' ? 'drift' : 'bug'
              } tabular`}
            >
              {triageOutcome.report.category} ({Math.round(triageOutcome.report.confidence * 100)}%)
            </span>
          ) : (
            <span className={`status-label ${run.result.passed ? 'pass' : 'bug'}`}>
              {run.result.passed ? 'GREEN' : run.result.errorCode || 'FAILED'}
            </span>
          )}
        </div>

        <div className="pane-body">
          {triageOutcome ? (
            <>
              <p style={{ marginTop: 0, fontSize: 'var(--text-body)' }}>{triageOutcome.report.summary}</p>
              <p style={{ fontSize: 'var(--text-sm)', color: 'var(--text-muted)' }}>
                Source: <strong>{triageOutcome.source}</strong> · Next: {triageOutcome.report.recommendedNextAction}
              </p>
              <div style={{ marginBottom: 14 }}>
                <div style={{ fontSize: 'var(--text-sm)', fontWeight: 600, marginBottom: 6 }}>
                  Cited Deterministic Evidence
                </div>
                <div style={{ display: 'flex', flexWrap: 'wrap', gap: 6 }}>
                  {triageOutcome.report.citedEvidenceIds.map((id) => (
                    <button key={id} type="button" className="cite-pill mono" onClick={() => handleCitationClick(id)}>
                      {id}
                    </button>
                  ))}
                </div>
              </div>

              {triageOutcome.report.category === 'PRODUCT_BUG' ? (
                <div style={{ display: 'flex', flexDirection: 'column', gap: 10 }}>
                  <div className="notice-bar error" role="alert">
                    <span>Self-Healing Blocked (PRODUCT_BUG): inspect backend logs and file defect.</span>
                  </div>
                  <div style={{ display: 'flex', gap: 8, alignItems: 'center', flexWrap: 'wrap' }}>
                    <select
                      className="select-compact"
                      aria-label="Issue tracker provider"
                      value={bugProvider}
                      onChange={(e) => setBugProvider(e.target.value as 'jira' | 'linear')}
                    >
                      <option value="jira">Jira</option>
                      <option value="linear">Linear</option>
                    </select>
                    <button
                      type="button"
                      className="btn-primary"
                      disabled={bugBusy}
                      onClick={() => {
                        void (async () => {
                          setBugBusy(true);
                          setBugError(null);
                          try {
                            const created = await fileBugTicket({ runId: run.runId, provider: bugProvider });
                            setBugResult(created);
                          } catch (err) {
                            const msg =
                              err instanceof APIError
                                ? `${err.errorCode}: ${err.message}`
                                : err instanceof Error
                                  ? err.message
                                  : 'Bug filing failed';
                            setBugError(msg);
                          } finally {
                            setBugBusy(false);
                          }
                        })();
                      }}
                    >
                      {bugBusy ? 'Filing Bug...' : 'File Bug to Jira/Linear'}
                    </button>
                  </div>
                  {bugError && (
                    <div className="notice-bar error" role="alert">
                      <span>{bugError}</span>
                    </div>
                  )}
                  {bugResult && (
                    <div className="notice-bar" role="status">
                      <span>
                        Filed <strong>{bugResult.issueKey || bugResult.issueId || bugResult.provider}</strong>
                        {bugResult.issueUrl ? (
                          <>
                            {' '}
                            (
                            <a href={bugResult.issueUrl} target="_blank" rel="noreferrer">
                              {bugResult.issueUrl}
                            </a>
                            )
                          </>
                        ) : null}
                      </span>
                    </div>
                  )}
                </div>
              ) : linkedApproval ? (
                <button type="button" className="btn-primary" onClick={() => onOpenHealDiff(linkedApproval)}>
                  Review Proposed Heal Diff
                </button>
              ) : null}
            </>
          ) : (
            <p style={{ margin: 0, color: 'var(--text-muted)', fontSize: 'var(--text-body)' }}>
              {run.result.passed
                ? `Deterministic run passed in ${run.result.durationMs}ms at $0.00 LLM cost.`
                : run.result.error || 'Run failed; invoke triage to inspect deterministic evidence citations.'}
            </p>
          )}

          {diagnosticEntries.length > 0 && (
            <div className="error-diag-stack" data-testid="error-diagnostics-card" aria-label="Canonical Error Diagnostics">
              {diagnosticEntries.map((diag) => (
                <div key={diag.code} className="error-diag-card">
                  <div className="error-diag-head">
                    <span className="status-label bug mono">{diag.code}</span>
                    <span className="step-meta">{diag.category}</span>
                  </div>
                  <div className="error-diag-title">{diag.title}</div>
                  <p className="error-diag-body">{diag.explanation}</p>
                  <p className="error-diag-next">
                    <strong>Next action:</strong> {diag.nextAction}
                  </p>
                </div>
              ))}
            </div>
          )}
        </div>
      </section>
    </div>
  );
}
