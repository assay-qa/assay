import { useEffect, useMemo, useState } from 'react';
import { APIError, exportReleaseSignOff, exportReleaseSignOffPDF, fetchCoverage } from '../lib/api';
import { formatErrorWithGuidance } from '../lib/errorCatalog';
import type {
  AuditVerificationReport,
  CoverageEntry,
  CoverageResponse,
  CoverageStatus,
  ReleaseSignOffPack,
  SeatRole,
} from '../types/assay';

type FilterMode =
  | 'ALL'
  | 'UNCOVERED'
  | 'COVERED_FAILING'
  | 'COVERED_FLAKY_QUARANTINED'
  | 'PARTIAL'
  | 'COVERED_PASSING';

interface CoverageDashboardViewProps {
  initialData?: CoverageResponse | null;
  pendingApprovalsCount?: number;
  seatRole?: SeatRole;
  auditStatus?: AuditVerificationReport | null;
  onExportSignOff?: (
    releaseTag: string,
    buildSha: string,
    format: 'json' | 'pdf',
  ) => Promise<ReleaseSignOffPack | void>;
  onDraftAC: (entry: CoverageEntry) => void;
  onOpenSpec: (specPath: string) => void;
  onOpenApprovals: () => void;
}

function badgeClass(status: CoverageStatus): string {
  switch (status) {
    case 'COVERED_PASSING':
      return 'status-label pass';
    case 'COVERED_FAILING':
    case 'UNCOVERED':
      return 'status-label bug';
    case 'COVERED_FLAKY_QUARANTINED':
    case 'PARTIAL':
      return 'status-label drift';
    default:
      return 'status-label';
  }
}

export function CoverageDashboardView({
  initialData = null,
  pendingApprovalsCount = 0,
  seatRole,
  auditStatus = null,
  onExportSignOff,
  onDraftAC,
  onOpenSpec,
  onOpenApprovals,
}: CoverageDashboardViewProps) {
  const [data, setData] = useState<CoverageResponse | null>(initialData);
  const [acFile, setAcFile] = useState(initialData?.acFile ?? '');
  const [filter, setFilter] = useState<FilterMode>('ALL');
  const [loading, setLoading] = useState(false);
  const [errorMsg, setErrorMsg] = useState<string | null>(null);
  const [releaseTag, setReleaseTag] = useState('v0.1.0');
  const [buildSha, setBuildSha] = useState('main');
  const [signOffBusy, setSignOffBusy] = useState(false);
  const [signOffResult, setSignOffResult] = useState<string | null>(null);
  const canExportSignOff = seatRole !== 'viewer';

  const loadCoverage = async (fileOverride?: string) => {
    setLoading(true);
    setErrorMsg(null);
    try {
      const targetFile = fileOverride !== undefined ? fileOverride : acFile;
      const res = await fetchCoverage(targetFile);
      setData(res);
    } catch (err) {
      const raw =
        err instanceof APIError
          ? `${err.errorCode}: ${err.message}`
          : err instanceof Error
            ? err.message
            : 'Unable to load coverage matrix';
      setErrorMsg(formatErrorWithGuidance(raw));
    } finally {
      setLoading(false);
    }
  };

  useEffect(() => {
    if (!initialData) {
      void loadCoverage('');
    }
  }, []);

  const filteredEntries = useMemo(() => {
    const entries = data?.entries ?? [];
    if (filter === 'ALL') return entries;
    return entries.filter((e) => e.status === filter);
  }, [data, filter]);

  const summary = data?.summary;
  const effectivePendingApprovals = data?.pendingApprovals ?? pendingApprovalsCount;
  const flakeRecords = data?.flakeRecords ?? [];

  return (
    <div className="coverage-shell" aria-label="Release Coverage and Flake Dashboard (SCR-05)">
      <section className="pane">
        <div className="pane-header">
          <div>
            <h2 className="pane-title">Release Coverage &amp; Flake Dashboard (SCR-05)</h2>
            <div className="step-meta">
              <span>env={data?.env ?? 'local'}</span>
              <span>mapper={data?.mapperSource ?? 'deterministic'}</span>
              <span>cost=${(data?.costUsd ?? 0).toFixed(4)}</span>
            </div>
          </div>
          <div className="coverage-toolbar">
            <input
              type="text"
              className="input-compact mono"
              aria-label="AC story file path"
              placeholder="Optional AC file (e.g. docs/stories.json)"
              value={acFile}
              onChange={(e) => setAcFile(e.target.value)}
            />
            <button
              type="button"
              className="btn-primary"
              disabled={loading}
              onClick={() => void loadCoverage()}
            >
              {loading ? 'Refreshing...' : 'Refresh Coverage'}
            </button>
          </div>
        </div>

        <div className="pane-body">
          {errorMsg && (
            <div className="notice-bar error" role="alert">
              <span>{errorMsg}</span>
            </div>
          )}

          {effectivePendingApprovals > 0 && (
            <div className="lead-banner coverage-approval-banner">
              <span>Pending Self-Heal Approvals ({effectivePendingApprovals}) require QA review before release sign-off.</span>
              <button type="button" className="btn-secondary" onClick={onOpenApprovals}>
                Review Heal Queue
              </button>
            </div>
          )}

          <div className="coverage-kpis">
            <div className="kpi-card">
              <span className="kpi-label">AC Coverage</span>
              <strong className="kpi-value tabular">
                {summary ? `${summary.coveragePct.toFixed(1)}% (${summary.coveredPassing}/${summary.totalAcs})` : '—'}
              </strong>
            </div>
            <div className="kpi-card">
              <span className="kpi-label">Passing</span>
              <strong className="kpi-value tabular">{summary?.coveredPassing ?? 0}</strong>
            </div>
            <div className="kpi-card">
              <span className="kpi-label">Failing</span>
              <strong className="kpi-value tabular">{summary?.coveredFailing ?? 0}</strong>
            </div>
            <div className="kpi-card">
              <span className="kpi-label">Quarantined (Non-Green)</span>
              <strong className="kpi-value tabular">{summary?.coveredFlakyQuarantined ?? 0}</strong>
            </div>
            <div className="kpi-card">
              <span className="kpi-label">Partial (ROLE-07)</span>
              <strong className="kpi-value tabular">{summary?.partial ?? 0}</strong>
            </div>
            <div className="kpi-card">
              <span className="kpi-label">Uncovered</span>
              <strong className="kpi-value tabular">{summary?.uncovered ?? 0}</strong>
            </div>
            <div className="kpi-card">
              <span className="kpi-label">Mean Flake Score</span>
              <strong className="kpi-value tabular">{summary ? `${summary.meanFlakeScore.toFixed(1)}%` : '0.0%'}</strong>
            </div>
          </div>

          <div className="segmented" role="group" aria-label="Filter coverage entries">
            <button type="button" aria-pressed={filter === 'ALL'} onClick={() => setFilter('ALL')}>
              All ({data?.entries?.length ?? 0})
            </button>
            <button type="button" aria-pressed={filter === 'UNCOVERED'} onClick={() => setFilter('UNCOVERED')}>
              Uncovered ({summary?.uncovered ?? 0})
            </button>
            <button type="button" aria-pressed={filter === 'COVERED_FAILING'} onClick={() => setFilter('COVERED_FAILING')}>
              Failing ({summary?.coveredFailing ?? 0})
            </button>
            <button
              type="button"
              aria-pressed={filter === 'COVERED_FLAKY_QUARANTINED'}
              onClick={() => setFilter('COVERED_FLAKY_QUARANTINED')}
            >
              Quarantined ({summary?.coveredFlakyQuarantined ?? 0})
            </button>
            <button type="button" aria-pressed={filter === 'PARTIAL'} onClick={() => setFilter('PARTIAL')}>
              Partial ({summary?.partial ?? 0})
            </button>
            <button type="button" aria-pressed={filter === 'COVERED_PASSING'} onClick={() => setFilter('COVERED_PASSING')}>
              Passing ({summary?.coveredPassing ?? 0})
            </button>
          </div>

          {filteredEntries.length === 0 ? (
            <p style={{ margin: 0, color: 'var(--text-muted)' }}>
              No Acceptance Criteria match this filter. Load an AC story file or link <code>metadata.acRefs[]</code> in specs.
            </p>
          ) : (
            <div className="locator-table-wrap">
              <table className="locator-table" aria-label="AC coverage matrix">
                <thead>
                  <tr>
                    <th scope="col">Story / AC</th>
                    <th scope="col">Requirement</th>
                    <th scope="col">Status</th>
                    <th scope="col">Linked Tests</th>
                    <th scope="col">Last Run</th>
                    <th scope="col">Flake</th>
                    <th scope="col">Action</th>
                  </tr>
                </thead>
                <tbody>
                  {filteredEntries.map((entry) => (
                    <tr key={entry.acId}>
                      <td className="mono">{entry.acId}</td>
                      <td>
                        <div>{entry.text}</div>
                        {entry.missingClauses && entry.missingClauses.length > 0 && (
                          <div className="step-meta">
                            Missing: {entry.missingClauses.join(', ')}
                          </div>
                        )}
                      </td>
                      <td>
                        <span className={badgeClass(entry.status)}>{entry.status}</span>
                      </td>
                      <td className="mono">
                        {entry.linkedTests && entry.linkedTests.length > 0
                          ? entry.linkedTests.map((lt) => lt.specPath || lt.testId).join(', ')
                          : '(None)'}
                      </td>
                      <td className="mono">{entry.lastRunStatus}</td>
                      <td className="tabular mono">{entry.maxFlakeScore.toFixed(1)}%</td>
                      <td>
                        {entry.status === 'UNCOVERED' ? (
                          <button
                            type="button"
                            className="btn-secondary"
                            onClick={() => onDraftAC(entry)}
                          >
                            + Draft AC
                          </button>
                        ) : entry.linkedTests?.[0]?.specPath ? (
                          <button
                            type="button"
                            className="btn-secondary"
                            onClick={() => onOpenSpec(entry.linkedTests![0].specPath)}
                          >
                            Open Spec
                          </button>
                        ) : (
                          '—'
                        )}
                      </td>
                    </tr>
                  ))}
                </tbody>
              </table>
            </div>
          )}
        </div>
      </section>

      <section className="pane" aria-label="Rolling Flake Governance">
        <div className="pane-header">
          <h2 className="pane-title">Rolling Flake Governance (TSD-MOD-08)</h2>
          <span className="step-meta">
            Quarantined Tests: {summary?.quarantinedTests ?? 0}
          </span>
        </div>
        <div className="pane-body">
          {flakeRecords.length === 0 ? (
            <p style={{ margin: 0, color: 'var(--text-muted)' }}>
              No rolling flake records stored yet. Run tests with <code>--flake-store</code> to populate trailing W=20 metrics.
            </p>
          ) : (
            <div className="locator-table-wrap">
              <table className="locator-table" aria-label="Flake governance table">
                <thead>
                  <tr>
                    <th scope="col">Test ID</th>
                    <th scope="col">Flake Status</th>
                    <th scope="col">Flake Score</th>
                    <th scope="col">Flips / Runs</th>
                    <th scope="col">Quarantined</th>
                  </tr>
                </thead>
                <tbody>
                  {flakeRecords.map((rec) => (
                    <tr key={rec.testId}>
                      <td className="mono">{rec.testId}</td>
                      <td>
                        <span className={`status-label ${rec.quarantined ? 'drift' : 'pass'}`}>
                          {rec.status}
                        </span>
                      </td>
                      <td className="tabular mono">{rec.flakeScore.toFixed(1)}%</td>
                      <td className="tabular mono">
                        {rec.flips} / {rec.totalRuns}
                      </td>
                      <td className="mono">{rec.quarantined ? 'YES (non-green)' : 'NO'}</td>
                    </tr>
                  ))}
                </tbody>
              </table>
            </div>
          )}
        </div>
      </section>

      <section className="pane" aria-label="Release Sign-Off Export">
        <div className="pane-header">
          <div>
            <h2 className="pane-title">Release Sign-Off &amp; Immutable Audit Proof (PRD-023)</h2>
            <div className="step-meta">
              <span>
                Audit Chain:{' '}
                <strong>
                  {auditStatus ? (auditStatus.valid ? `VERIFIED (${auditStatus.checkedCount} events)` : 'TAMPERED') : 'Ready'}
                </strong>
              </span>
            </div>
          </div>
        </div>
        <div className="pane-body">
          {signOffResult && (
            <div className="notice-bar success" role="status">
              <span>{signOffResult}</span>
            </div>
          )}
          {!canExportSignOff ? (
            <p className="step-meta" style={{ margin: 0 }}>
              Viewer seats cannot export cryptographic Release Sign-Off bundles (requires QA Lead or Admin).
            </p>
          ) : (
            <div className="picker-grid">
              <div>
                <label htmlFor="signoff-release-tag" style={{ display: 'block', fontSize: 'var(--text-sm)', marginBottom: 4 }}>
                  Release Tag
                </label>
                <input
                  id="signoff-release-tag"
                  className="input-compact mono"
                  style={{ width: '100%' }}
                  value={releaseTag}
                  onChange={(e) => setReleaseTag(e.target.value)}
                />
              </div>
              <div>
                <label htmlFor="signoff-build-sha" style={{ display: 'block', fontSize: 'var(--text-sm)', marginBottom: 4 }}>
                  Build Commit SHA
                </label>
                <input
                  id="signoff-build-sha"
                  className="input-compact mono"
                  style={{ width: '100%' }}
                  value={buildSha}
                  onChange={(e) => setBuildSha(e.target.value)}
                />
              </div>
              <div style={{ display: 'flex', gap: 8, alignItems: 'flex-end' }}>
                <button
                  type="button"
                  className="btn-secondary"
                  disabled={signOffBusy || !releaseTag.trim() || !buildSha.trim()}
                  onClick={async () => {
                    setSignOffBusy(true);
                    setErrorMsg(null);
                    try {
                      if (onExportSignOff) {
                        const res = await onExportSignOff(releaseTag.trim(), buildSha.trim(), 'json');
                        setSignOffResult(
                          res && 'signOffId' in res
                            ? `Signed JSON Release Pack ${res.signOffId} (sha256=${res.contentSha256.slice(0, 12)}...)`
                            : `Exported signed JSON Release Sign-Off for ${releaseTag.trim()}.`,
                        );
                      } else {
                        const pack = await exportReleaseSignOff({ releaseTag: releaseTag.trim(), buildSha: buildSha.trim() });
                        setSignOffResult(`Signed JSON Release Pack ${pack.signOffId} (sha256=${pack.contentSha256.slice(0, 12)}...)`);
                      }
                    } catch (err) {
                      setErrorMsg(err instanceof Error ? formatErrorWithGuidance(err.message) : 'Release Sign-Off JSON export failed');
                    } finally {
                      setSignOffBusy(false);
                    }
                  }}
                >
                  Export Signed JSON
                </button>
                <button
                  type="button"
                  className="btn-primary"
                  disabled={signOffBusy || !releaseTag.trim() || !buildSha.trim()}
                  onClick={async () => {
                    setSignOffBusy(true);
                    setErrorMsg(null);
                    try {
                      if (onExportSignOff) {
                        await onExportSignOff(releaseTag.trim(), buildSha.trim(), 'pdf');
                      } else {
                        await exportReleaseSignOffPDF({ releaseTag: releaseTag.trim(), buildSha: buildSha.trim() });
                      }
                      setSignOffResult(`Exported cryptographically signed PDF Release Sign-Off for ${releaseTag.trim()}.`);
                    } catch (err) {
                      setErrorMsg(err instanceof Error ? formatErrorWithGuidance(err.message) : 'Release Sign-Off PDF export failed');
                    } finally {
                      setSignOffBusy(false);
                    }
                  }}
                >
                  Export Signed PDF
                </button>
              </div>
            </div>
          )}
        </div>
      </section>
    </div>
  );
}
