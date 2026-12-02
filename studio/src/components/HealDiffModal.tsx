import { useState } from 'react';
import type { ApprovalItem, ApproverRole } from '../types/assay';
import { evidenceArtifactURL } from '../lib/api';

interface HealDiffModalProps {
  item: ApprovalItem;
  busy: boolean;
  errorMessage?: string | null;
  onClose: () => void;
  onDecide: (approvalId: string, decision: 'APPROVE' | 'REJECT', role: ApproverRole, comment: string) => Promise<void>;
}

export function HealDiffModal({ item, busy, errorMessage, onClose, onDecide }: HealDiffModalProps) {
  const draft = item.draft;
  const requiresLead = Boolean(draft.risk?.requiresLeadApproval || draft.proposal?.requiresLeadApproval);
  const [role, setRole] = useState<ApproverRole>('analyst');
  const [comment, setComment] = useState('');

  const analystBlockedOnExpectation = requiresLead && role !== 'lead';
  const diffLines = (draft.unifiedDiff ?? '').split('\n');

  const screenshotRel =
    draft.failingStepId && item.bundleDir
      ? `steps/${draft.failingStepId}/screenshot-fail.png`
      : undefined;

  return (
    <div className="modal-backdrop" role="dialog" aria-modal="true" aria-label="Approval-Gated Heal Diff Review">
      <div className="modal-card">
        <div className="pane-header">
          <h2 className="pane-title">
            Proposed Heal: {draft.failingStepId || draft.proposal?.stepId || draft.testId}
          </h2>
          <div style={{ display: 'flex', gap: 10, alignItems: 'center' }}>
            <span className={`status-label ${requiresLead ? 'bug' : 'drift'}`}>
              {draft.risk?.effectivePatchType || draft.proposal?.patchType || 'LOCATOR_UPDATE'} (
              {requiresLead ? 'Lead Gate' : 'Analyst Gate'})
            </span>
            <button type="button" className="btn-secondary" onClick={onClose}>
              Close
            </button>
          </div>
        </div>

        <div className="modal-body">
          {requiresLead && (
            <div className="lead-banner" role="alert">
              Requires QA Lead Approval to Merge (ASY-AUTH-LEAD_REQ): this patch modifies test expectations or assertions.
            </div>
          )}

          {errorMessage && (
            <div className="notice-bar error">
              <span>{errorMessage}</span>
            </div>
          )}

          <div className="crop-grid">
            <div className="crop-box">
              <h4>Failure Capture & Target Context</h4>
              {screenshotRel ? (
                <img
                  src={evidenceArtifactURL(draft.runId, screenshotRel)}
                  alt="Failure capture"
                  style={{ maxWidth: '100%', maxHeight: 140, borderRadius: 4 }}
                />
              ) : (
                <p style={{ margin: 0, fontSize: 'var(--text-sm)', color: 'var(--text-muted)' }}>
                  Step: <strong>{draft.failingStepId || draft.proposal?.stepId}</strong> · Spec: {draft.specFile}
                </p>
              )}
            </div>
            <div className="crop-box">
              <h4>ROLE-06 Rationale & Cited Ref</h4>
              <p style={{ margin: '0 0 6px', fontSize: 'var(--text-sm)' }}>
                {draft.proposal?.rationale || 'Proposed locator update'}
              </p>
              <div className="mono" style={{ fontSize: 'var(--text-sm)', color: 'var(--text-muted)' }}>
                citedRef={draft.proposal?.citedRef || 'n/a'} · status={draft.status}
              </div>
            </div>
          </div>

          <div>
            <div style={{ fontSize: 'var(--text-sm)', fontWeight: 600, marginBottom: 6 }}>
              Spec Diff ({draft.specFile})
            </div>
            <pre className="diff-view">
              {diffLines.map((line, i) => {
                const cls =
                  line.startsWith('+') && !line.startsWith('+++')
                    ? 'diff-line-add'
                    : line.startsWith('-') && !line.startsWith('---')
                      ? 'diff-line-del'
                      : undefined;
                return (
                  <div key={i} className={cls}>
                    {line || ' '}
                  </div>
                );
              })}
            </pre>
          </div>

          <div className="picker-grid">
            <div>
              <label htmlFor="approver-role" style={{ display: 'block', fontSize: 'var(--text-sm)', marginBottom: 4 }}>
                Human Approver Role
              </label>
              <select
                id="approver-role"
                className="select-compact"
                style={{ width: '100%' }}
                value={role}
                onChange={(e) => setRole(e.target.value as ApproverRole)}
              >
                <option value="analyst">QA Analyst (analyst)</option>
                <option value="lead">QA Lead (lead)</option>
              </select>
            </div>
            <div>
              <label htmlFor="audit-reason" style={{ display: 'block', fontSize: 'var(--text-sm)', marginBottom: 4 }}>
                Audit Reason
              </label>
              <input
                id="audit-reason"
                className="input-compact"
                style={{ width: '100%' }}
                value={comment}
                onChange={(e) => setComment(e.target.value)}
                placeholder="Verified against updated UI release"
              />
            </div>
          </div>

          <div style={{ display: 'flex', justifyContent: 'flex-end', gap: 10 }}>
            <button
              type="button"
              className="btn-danger"
              disabled={busy}
              onClick={() => void onDecide(item.id, 'REJECT', role, comment || 'Rejected in Studio')}
            >
              Reject & Mark Bug
            </button>
            <button
              type="button"
              className="btn-primary"
              disabled={busy || analystBlockedOnExpectation}
              onClick={() => void onDecide(item.id, 'APPROVE', role, comment)}
            >
              {busy ? 'Running Dry-Run Replay...' : 'Approve & Run Dry-Run Commit'}
            </button>
          </div>
        </div>
      </div>
    </div>
  );
}
