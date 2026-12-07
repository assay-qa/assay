import { useEffect, useState } from 'react';
import { fetchTrendAnalytics, updateOrgAIBudget } from '../lib/api';
import type { CoveragePushJob, OrgAIUsageSummary, SeatRole, TrendAnalyticsReport } from '../types/assay';

interface TeamDashboardViewProps {
  seatRole?: SeatRole;
  initialReport?: TrendAnalyticsReport;
  initialUsage?: OrgAIUsageSummary;
  initialSyncJobs?: CoveragePushJob[];
  onUpdateBudget?: (mode: 'managed' | 'byok', capUsd: number) => Promise<void>;
  onTriggerCoverageSync?: () => Promise<void>;
}

export function TeamDashboardView({
  seatRole,
  initialReport,
  initialUsage,
  initialSyncJobs = [],
  onUpdateBudget,
  onTriggerCoverageSync,
}: TeamDashboardViewProps) {
  const [report, setReport] = useState<TrendAnalyticsReport | null>(initialReport ?? null);
  const [selectedSuite, setSelectedSuite] = useState<string>(initialReport?.suiteId ?? '');
  const [usage, setUsage] = useState<OrgAIUsageSummary | null>(initialUsage ?? null);
  const [syncJobs] = useState<CoveragePushJob[]>(initialSyncJobs);
  const [aiMode, setAiMode] = useState<'managed' | 'byok'>(
    initialUsage?.policy.mode === 'managed' ? 'managed' : 'byok',
  );
  const [spendCapInput, setSpendCapInput] = useState<string>(
    String(initialUsage?.policy.monthlySpendCapUsd ?? 100),
  );
  const [busy, setBusy] = useState(false);
  const [statusMsg, setStatusMsg] = useState<string | null>(null);
  const [errorMsg, setErrorMsg] = useState<string | null>(null);

  useEffect(() => {
    if (initialReport) return;
    let active = true;
    const load = async () => {
      try {
        const res = await fetchTrendAnalytics(selectedSuite || undefined, 90);
        if (active) {
          setReport(res);
          setErrorMsg(null);
        }
      } catch (err) {
        if (active) {
          setErrorMsg(err instanceof Error ? err.message : 'Failed to load 90-day team analytics');
        }
      }
    };
    void load();
    return () => {
      active = false;
    };
  }, [initialReport, selectedSuite]);

  const resolvedRole = seatRole || (report?.seatRole as SeatRole) || 'admin';
  const isViewer = resolvedRole === 'viewer' || Boolean(report?.isFreeViewerSeat && !seatRole);
  const canAdmin = !isViewer && (resolvedRole === 'admin' || resolvedRole === 'lead');

  const handleSaveCap = async () => {
    if (!canAdmin) return;
    const parsedCap = Number(spendCapInput);
    if (!Number.isFinite(parsedCap) || parsedCap < 0) {
      setErrorMsg('Monthly spend cap must be a valid non-negative USD amount.');
      return;
    }
    setBusy(true);
    setErrorMsg(null);
    setStatusMsg(null);
    try {
      if (onUpdateBudget) {
        await onUpdateBudget(aiMode, parsedCap);
      } else {
        const saved = await updateOrgAIBudget({ mode: aiMode, monthlySpendCapUsd: parsedCap });
        setUsage((prev) =>
          prev
            ? { ...prev, policy: saved }
            : {
                tenantId: report?.tenantId || 'local',
                policy: saved,
                spentUsd: report?.summary.totalLlmCostUsd ?? 0,
                remainingUsd: Math.max(0, parsedCap - (report?.summary.totalLlmCostUsd ?? 0)),
                capExceeded: false,
                totalTokensIn: 0,
                totalTokensOut: 0,
                markupUsd: 0,
              },
        );
      }
      setStatusMsg(`Saved AI policy (${aiMode === 'byok' ? '$0-markup BYOK' : 'Managed Credits'}, cap=$${parsedCap.toFixed(2)}).`);
    } catch (err) {
      setErrorMsg(err instanceof Error ? err.message : 'Failed to save AI spend cap');
    } finally {
      setBusy(false);
    }
  };

  const handlePushSync = async () => {
    if (!canAdmin || !onTriggerCoverageSync) return;
    setBusy(true);
    setErrorMsg(null);
    try {
      await onTriggerCoverageSync();
      setStatusMsg('Queued asynchronous Jira/Linear AC coverage sync.');
    } catch (err) {
      setErrorMsg(err instanceof Error ? err.message : 'Failed to queue tracker sync');
    } finally {
      setBusy(false);
    }
  };

  const summary = report?.summary;
  const daily = report?.dailyTrends ?? [];
  const projects = report?.projects ?? [];
  const costByRole = Object.entries(summary?.costByRole ?? {});
  const costByProvider = Object.entries(summary?.costByProvider ?? {});

  return (
    <section className="pane" aria-label="Hosted Team Analytics & AI Governance Dashboard">
      <div className="pane-header">
        <div>
          <h2 className="pane-title">Team Dashboard — 90-Day Trends &amp; AI Cost</h2>
          <span className="step-meta">
            Seat: <strong>{isViewer ? 'Viewer (Free Read-Only Seat)' : resolvedRole}</strong>
            {report?.tenantId ? ` · Workspace: ${report.tenantId}` : ''}
          </span>
        </div>

        <div style={{ display: 'flex', gap: 10, alignItems: 'center' }}>
          <label htmlFor="team-project-select" className="step-meta">
            Project
          </label>
          <select
            id="team-project-select"
            aria-label="Workspace Project"
            className="select-compact"
            value={selectedSuite}
            onChange={(e) => setSelectedSuite(e.target.value)}
          >
            <option value="">All Projects ({projects.length || 1})</option>
            {projects.map((p) => (
              <option key={p.suiteId} value={p.suiteId}>
                {p.name} ({p.passRatePct.toFixed(0)}% pass)
              </option>
            ))}
          </select>
        </div>
      </div>

      <div className="pane-body">
        {errorMsg && (
          <div className="notice-bar error" role="alert">
            <span>{errorMsg}</span>
          </div>
        )}
        {statusMsg && (
          <div className="notice-bar success" role="status">
            <span>{statusMsg}</span>
          </div>
        )}

        <div className="kpi-grid" aria-label="90-Day Workspace KPIs">
          <div className="kpi-card">
            <div className="kpi-label">90d Pass Rate</div>
            <div className="kpi-value">{(summary?.overallPassRatePct ?? 0).toFixed(1)}%</div>
            <div className="step-meta">{summary?.totalRuns ?? 0} total runs</div>
          </div>
          <div className="kpi-card">
            <div className="kpi-label">Mean Flake / Quarantine</div>
            <div className="kpi-value">{(summary?.meanFlakeScore ?? 0).toFixed(1)}%</div>
            <div className="step-meta">{summary?.quarantinedTests ?? 0} quarantined</div>
          </div>
          <div className="kpi-card">
            <div className="kpi-label">MTTR</div>
            <div className="kpi-value">{(summary?.mttrMinutes ?? 0).toFixed(1)}m</div>
            <div className="step-meta">Mean fail-to-pass recovery</div>
          </div>
          <div className="kpi-card">
            <div className="kpi-label">AC Coverage</div>
            <div className="kpi-value">{(summary?.acCoveragePct ?? 0).toFixed(1)}%</div>
            <div className="step-meta">
              {summary?.coveredAcs ?? 0}/{summary?.totalAcs ?? 0} ACs passing
            </div>
          </div>
          <div className="kpi-card">
            <div className="kpi-label">90d LLM Spend</div>
            <div className="kpi-value">${(summary?.totalLlmCostUsd ?? 0).toFixed(4)}</div>
            <div className="step-meta">
              {usage?.policy.mode === 'byok' || !usage ? '$0-markup BYOK' : 'Managed Credits'}
            </div>
          </div>
        </div>

        <div className="crop-box">
          <h3>90-Day Pass &amp; Flake Trend</h3>
          {daily.length === 0 ? (
            <p className="step-meta" style={{ margin: 0 }}>
              No historical runs recorded in this window yet.
            </p>
          ) : (
            <>
              <svg
                role="img"
                aria-label="90-day pass rate trend chart"
                viewBox={`0 0 ${Math.max(daily.length * 42, 160)} 96`}
                style={{ width: '100%', maxHeight: 110, display: 'block', marginBottom: 8 }}
              >
                {daily.map((pt, idx) => {
                  const barH = Math.max(4, Math.round((pt.passRatePct / 100) * 70));
                  const x = idx * 42 + 8;
                  const y = 78 - barH;
                  return (
                    <g key={pt.date}>
                      <rect x={x} y={y} width={26} height={barH} rx={3} fill="#0f766e" />
                      <text x={x + 13} y={92} textAnchor="middle" fontSize="9" fill="#344054">
                        {pt.date.slice(5)}
                      </text>
                    </g>
                  );
                })}
              </svg>
              <table className="cov-table" aria-label="Daily run trend breakdown">
                <thead>
                  <tr>
                    <th>Date</th>
                    <th>Runs</th>
                    <th>Pass Rate</th>
                    <th>Flake Rate</th>
                    <th>LLM Cost</th>
                  </tr>
                </thead>
                <tbody>
                  {daily.map((pt) => (
                    <tr key={pt.date}>
                      <td className="mono">{pt.date}</td>
                      <td>{pt.totalRuns}</td>
                      <td>{pt.passRatePct.toFixed(1)}%</td>
                      <td>{pt.flakeRatePct.toFixed(1)}%</td>
                      <td className="mono">${pt.llmCostUsd.toFixed(4)}</td>
                    </tr>
                  ))}
                </tbody>
              </table>
            </>
          )}
        </div>

        <div className="crop-grid">
          <div className="crop-box">
            <h3>LLM Cost Attribution</h3>
            {costByRole.length === 0 && costByProvider.length === 0 ? (
              <p className="step-meta" style={{ margin: 0 }}>
                $0 LLM cost — deterministic checks ran without model invocations.
              </p>
            ) : (
              <ul style={{ margin: 0, paddingLeft: 18 }}>
                {costByRole.map(([roleKey, usd]) => (
                  <li key={`role-${roleKey}`}>
                    <span className="mono">{roleKey}</span>: ${usd.toFixed(4)}
                  </li>
                ))}
                {costByProvider.map(([provKey, usd]) => (
                  <li key={`prov-${provKey}`}>
                    provider <span className="mono">{provKey}</span>: ${usd.toFixed(4)}
                  </li>
                ))}
              </ul>
            )}
          </div>

          <div className="crop-box">
            <h3>Jira / Linear Async Sync Queue</h3>
            {syncJobs.length === 0 ? (
              <p className="step-meta" style={{ margin: 0 }}>
                No pending outbound AC sync jobs.
              </p>
            ) : (
              <ul style={{ margin: 0, paddingLeft: 18 }}>
                {syncJobs.map((j) => (
                  <li key={j.jobId}>
                    <span className="mono">{j.provider}</span> · {j.status} (attempts={j.attempts}/{j.maxRetries})
                  </li>
                ))}
              </ul>
            )}
            {canAdmin && onTriggerCoverageSync && (
              <div style={{ marginTop: 10 }}>
                <button type="button" className="btn-secondary" disabled={busy} onClick={() => void handlePushSync()}>
                  Push AC Coverage
                </button>
              </div>
            )}
          </div>
        </div>

        {canAdmin && (
          <div className="crop-box" aria-label="Admin AI Spend Governance">
            <h3>Admin Controls — Org AI Spend Cap &amp; Gateway Mode</h3>
            <div className="picker-grid">
              <div>
                <label htmlFor="ai-gateway-mode" style={{ display: 'block', fontSize: 'var(--text-sm)', marginBottom: 4 }}>
                  AI Gateway Mode
                </label>
                <select
                  id="ai-gateway-mode"
                  className="select-compact"
                  value={aiMode}
                  onChange={(e) => setAiMode(e.target.value as 'managed' | 'byok')}
                >
                  <option value="byok">$0-Markup BYOK Pass-Through</option>
                  <option value="managed">Managed AI Credits</option>
                </select>
              </div>
              <div>
                <label htmlFor="org-spend-cap" style={{ display: 'block', fontSize: 'var(--text-sm)', marginBottom: 4 }}>
                  Org AI Spend Cap (USD/mo)
                </label>
                <input
                  id="org-spend-cap"
                  type="number"
                  min={0}
                  step="1"
                  className="input-compact"
                  value={spendCapInput}
                  onChange={(e) => setSpendCapInput(e.target.value)}
                />
              </div>
            </div>
            <div style={{ marginTop: 10, display: 'flex', justifyContent: 'flex-end' }}>
              <button type="button" className="btn-primary" disabled={busy} onClick={() => void handleSaveCap()}>
                {busy ? 'Saving...' : 'Save Spend Cap'}
              </button>
            </div>
          </div>
        )}
      </div>
    </section>
  );
}
