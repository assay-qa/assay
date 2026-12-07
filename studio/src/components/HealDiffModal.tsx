import { useEffect, useRef, useState } from 'react';
import type { ApprovalItem, ApproverRole, SeatRole } from '../types/assay';
import { evidenceArtifactURL } from '../lib/api';
import { lookupErrorCode } from '../lib/errorCatalog';

interface HealDiffModalProps {
  item: ApprovalItem;
  busy: boolean;
  seatRole?: SeatRole;
  errorMessage?: string | null;
  onClose: () => void;
  onEscalate?: (approvalId: string, reason: string) => Promise<void>;
  onDecide: (
    approvalId: string,
    decision: 'APPROVE' | 'REJECT',
    role: ApproverRole,
    comment: string,
    options?: { openPr?: boolean },
  ) => Promise<void>;
}

const FOCUSABLE_SELECTOR =
  'button:not([disabled]), [href], input:not([disabled]), select:not([disabled]), textarea:not([disabled]), [tabindex]:not([tabindex="-1"])';

export function HealDiffModal({
  item,
  busy,
  seatRole,
  errorMessage,
  onClose,
  onEscalate,
  onDecide,
}: HealDiffModalProps) {
  const draft = item.draft;
  const requiresLead = Boolean(draft.risk?.requiresLeadApproval || draft.proposal?.requiresLeadApproval);
  const isViewer = seatRole === 'viewer';
  const [role, setRole] = useState<ApproverRole>('analyst');
  const [comment, setComment] = useState('');

  const dialogRef = useRef<HTMLDivElement | null>(null);
  const closeButtonRef = useRef<HTMLButtonElement | null>(null);
  const previousFocusRef = useRef<HTMLElement | null>(null);

  useEffect(() => {
    previousFocusRef.current = document.activeElement instanceof HTMLElement ? document.activeElement : null;
    closeButtonRef.current?.focus();

    return () => {
      if (previousFocusRef.current && document.contains(previousFocusRef.current)) {
        previousFocusRef.current.focus();
      }
    };
  }, []);

  useEffect(() => {
    const handleKeyDown = (e: KeyboardEvent) => {
      if (e.key === 'Escape') {
        if (!busy) {
          e.preventDefault();
          onClose();
        }
        return;
      }

      if (e.key !== 'Tab' || !dialogRef.current) {
        return;
      }

      const focusable = Array.from(dialogRef.current.querySelectorAll<HTMLElement>(FOCUSABLE_SELECTOR));
      if (focusable.length === 0) {
        e.preventDefault();
        return;
      }

      const first = focusable[0];
      const last = focusable[focusable.length - 1];
      const active = document.activeElement as HTMLElement | null;

      if (e.shiftKey) {
        if (active === first || !dialogRef.current.contains(active)) {
          e.preventDefault();
          last.focus();
        }
      } else if (active === last || !dialogRef.current.contains(active)) {
        e.preventDefault();
        first.focus();
      }
    };

    document.addEventListener('keydown', handleKeyDown);
    return () => document.removeEventListener('keydown', handleKeyDown);
  }, [busy, onClose]);

  const analystBlockedOnExpectation = requiresLead && role !== 'lead';
  const diffLines = (draft.unifiedDiff ?? '').split('\n');
  const leadDiag = lookupErrorCode('ASY-AUTH-LEAD_REQ');
  const errorDiag = lookupErrorCode(errorMessage);

  const screenshotRel =
    draft.failingStepId && item.bundleDir
      ? `steps/${draft.failingStepId}/screenshot-fail.png`
      : undefined;

  return (
    <div
      className="modal-backdrop"
      role="dialog"
      aria-modal="true"
      aria-labelledby="heal-diff-title"
      aria-describedby="heal-diff-desc"
    >
      <div className="modal-card" ref={dialogRef}>
        <div className="pane-header">
          <h2 id="heal-diff-title" className="pane-title">
            Proposed Heal: {draft.failingStepId || draft.proposal?.stepId || draft.testId}
          </h2>
          <div style={{ display: 'flex', gap: 10, alignItems: 'center' }}>
            <span className={`status-label ${requiresLead ? 'bug' : 'drift'}`}>
              {draft.risk?.effectivePatchType || draft.proposal?.patchType || 'LOCATOR_UPDATE'} (
              {requiresLead ? 'Lead Gate' : 'Analyst Gate'})
            </span>
            <button ref={closeButtonRef} type="button" className="btn-secondary" onClick={onClose} disabled={busy}>
              Close
            </button>
          </div>
        </div>

        <div className="modal-body" id="heal-diff-desc">
          {requiresLead && (
            <div className="lead-banner" role="alert">
              <div>
                Requires QA Lead Approval to Merge (ASY-AUTH-LEAD_REQ): this patch modifies test expectations or
                assertions.
              </div>
              {leadDiag && (
                <div style={{ fontWeight: 400, marginTop: 4 }}>
                  {leadDiag.nextAction}
                </div>
              )}
            </div>
          )}

          {errorMessage && (
            <div className="notice-bar error" role="alert">
              <div>
                <div>{errorMessage}</div>
                {errorDiag && (
                  <div style={{ marginTop: 4 }}>
                    <strong>{errorDiag.title}:</strong> {errorDiag.nextAction}
                  </div>
                )}
              </div>
            </div>
          )}

          <div className="crop-grid">
            <div className="crop-box">
              <h3>Failure Capture &amp; Target Context</h3>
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
              <h3>ROLE-06 Rationale &amp; Cited Ref</h3>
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

          {isViewer ? (
            <div className="notice-bar" role="status">
              <span>Viewer seats are strictly read-only (ASY-CLOUD-FORBIDDEN); approval decisions require Author or QA Lead access.</span>
            </div>
          ) : (
            <div style={{ display: 'flex', justifyContent: 'flex-end', gap: 10, flexWrap: 'wrap' }}>
              {requiresLead && role !== 'lead' && onEscalate && (
                <button
                  type="button"
                  className="btn-secondary"
                  disabled={busy}
                  onClick={() =>
                    void onEscalate(
                      item.id,
                      comment || 'Escalated EXPECTATION_CHANGE diff for mandatory QA Lead sign-off',
                    )
                  }
                >
                  Escalate to QA Lead
                </button>
              )}
              <button
                type="button"
                className="btn-danger"
                disabled={busy}
                onClick={() => void onDecide(item.id, 'REJECT', role, comment || 'Rejected in Studio')}
              >
                Reject &amp; Mark Bug
              </button>
              <button
                type="button"
                className="btn-secondary"
                disabled={busy || analystBlockedOnExpectation}
                onClick={() => void onDecide(item.id, 'APPROVE', role, comment, { openPr: true })}
              >
                {busy ? 'Opening GitHub PR...' : 'Approve & Open GitHub PR'}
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
          )}
        </div>
      </div>
    </div>
  );
}
