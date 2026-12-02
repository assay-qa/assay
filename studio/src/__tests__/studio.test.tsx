import { fireEvent, render, screen } from '@testing-library/react';
import { describe, expect, it, vi } from 'vitest';
import { STARTER_SPEC } from '../lib/defaults';
import { validateSpec } from '../lib/validateSpec';
import { StudioWSClient } from '../lib/wsClient';
import { WorkspaceView } from '../components/WorkspaceView';
import { EvidenceTriageView } from '../components/EvidenceTriageView';
import { HealDiffModal } from '../components/HealDiffModal';
import type { ApprovalItem, RunRecord, TestSpec } from '../types/assay';

describe('validateSpec', () => {
  it('accepts valid assay.test.v1 specs and rejects missing plain-English intent', () => {
    expect(validateSpec(STARTER_SPEC)).toEqual([]);

    const invalid: TestSpec = {
      ...STARTER_SPEC,
      steps: [{ ...STARTER_SPEC.steps[0], intent: '   ' }],
    };
    const errs = validateSpec(invalid);
    expect(errs.length).toBeGreaterThan(0);
    expect(errs[0].path).toBe('/steps/0/intent');
  });
});

describe('StudioWSClient', () => {
  it('sends 1:1 pacing ack messages when stream frames arrive', async () => {
    const sent: string[] = [];
    const frames: number[] = [];
    let mockSocket: {
      readyState: number;
      send: (data: string) => void;
      close: () => void;
      onopen?: () => void;
      onmessage?: (ev: { data: string }) => void;
    } | null = null;

    vi.stubGlobal(
      'fetch',
      vi.fn(async () => ({
        ok: true,
        status: 200,
        text: async () => JSON.stringify({ ticket: 't1', wsUrl: 'ws://127.0.0.1:4900/ws/studio/stream?ticket=t1' }),
      })),
    );

    const client = new StudioWSClient({
      onFrame: (f) => frames.push(f.seq),
    });

    await client.connect(() => {
      mockSocket = {
        readyState: 1,
        send: (data) => sent.push(data),
        close: () => undefined,
      };
      return mockSocket as unknown as WebSocket;
    });

    mockSocket!.onmessage?.({ data: JSON.stringify({ type: 'frame', seq: 7, data: 'abc' }) });

    expect(frames).toEqual([7]);
    expect(sent).toHaveLength(1);
    expect(JSON.parse(sent[0])).toEqual({ type: 'ack', pacing: 'ack', seq: 7 });
    vi.unstubAllGlobals();
  });
});

describe('WorkspaceView (SCR-01)', () => {
  it('toggles between Plain-English Steps and JSON views and attaches Hard vs Soft assertions', () => {
    let latestSpec = STARTER_SPEC;
    const onChangeSpec = vi.fn((next: TestSpec) => {
      latestSpec = next;
    });

    const { rerender } = render(
      <WorkspaceView
        specPath="tests/smoke.assay.json"
        spec={latestSpec}
        onChangeSpec={onChangeSpec}
        onSaveSpec={async () => undefined}
        saving={false}
        wsStatus="disconnected"
        recording={true}
        acksSent={0}
        onToggleWS={() => undefined}
        onToggleRecord={() => undefined}
        onViewportInput={() => undefined}
      />,
    );

    fireEvent.click(screen.getByRole('button', { name: 'Soft (AI-Judged)' }));
    fireEvent.click(screen.getByRole('button', { name: 'Add Assertion to Step' }));
    expect(onChangeSpec).toHaveBeenCalled();
    const updatedStep = latestSpec.steps[0];
    expect(updatedStep.assertions?.some((a) => a.mode === 'soft')).toBe(true);

    rerender(
      <WorkspaceView
        specPath="tests/smoke.assay.json"
        spec={latestSpec}
        onChangeSpec={onChangeSpec}
        onSaveSpec={async () => undefined}
        saving={false}
        wsStatus="disconnected"
        recording={true}
        acksSent={0}
        onToggleWS={() => undefined}
        onToggleRecord={() => undefined}
        onViewportInput={() => undefined}
      />,
    );

    fireEvent.click(screen.getByRole('button', { name: 'JSON' }));
    expect(screen.getByLabelText('Raw assay.test.v1 JSON editor')).toBeInTheDocument();
  });
});

describe('EvidenceTriageView (SCR-03) and HealDiffModal (SCR-04)', () => {
  it('blocks healing banner on PRODUCT_BUG in triage view', () => {
    const bugRun: RunRecord = {
      runId: 'run_bug_1',
      testId: 'tst_bug',
      specFile: 'tests/promo.assay.json',
      recordedAtUtc: '2026-12-01T12:00:00Z',
      result: {
        runId: 'run_bug_1',
        testId: 'tst_bug',
        finalState: 'FAIL_RECORD',
        passed: false,
        llmCalls: 1,
        llmCostUsd: 0.001,
        stepsPassed: 0,
        stepsTotal: 1,
        durationMs: 250,
        errorCode: 'ASY-ASSERT-FAIL',
      },
      triage: {
        tst_bug: {
          report: {
            category: 'PRODUCT_BUG',
            confidence: 0.96,
            summary: 'Backend promo endpoint returned HTTP 500.',
            citedEvidenceIds: ['har_req#0'],
            isExpectationBroken: true,
            recommendedNextAction: 'Fix backend promo service.',
          },
          source: 'role-05',
          costUsd: 0.001,
        },
      },
    };

    render(
      <EvidenceTriageView
        runs={[bugRun]}
        selectedRun={bugRun}
        onSelectRun={() => undefined}
        approvals={[]}
        onOpenHealDiff={() => undefined}
      />,
    );

    expect(screen.getByText(/Self-Healing Blocked \(PRODUCT_BUG\)/)).toBeInTheDocument();
  });

  it('locks Analyst commit on EXPECTATION_CHANGE and permits Lead approval', () => {
    const onDecide = vi.fn(async () => undefined);
    const item: ApprovalItem = {
      id: 'run_drift_1:tst_checkout',
      runId: 'run_drift_1',
      testId: 'tst_checkout',
      bundleDir: '',
      draft: {
        schemaVersion: 'assay.heal.draft.v1',
        runId: 'run_drift_1',
        testId: 'tst_checkout',
        specFile: 'tests/promo.assay.json',
        failingStepId: 'step_3',
        status: 'DRAFT',
        costUsd: 0,
        updatedAt: '2026-12-01T12:00:00Z',
        unifiedDiff: '--- a/promo.assay.json\n+++ b/promo.assay.json\n-  "expected": "$19.20"\n+  "expected": "$24.00"',
        proposal: {
          patchType: 'EXPECTATION_CHANGE',
          requiresLeadApproval: true,
          stepId: 'step_3',
          jsonPatchOps: [{ op: 'replace', path: '/steps/2/assertions/0/expected', value: '$24.00' }],
          rationale: 'Total updated',
          citedRef: '@e4',
        },
        risk: {
          effectivePatchType: 'EXPECTATION_CHANGE',
          requiresLeadApproval: true,
          requiredRole: 'lead',
          overrodeModelClaim: false,
        },
      },
    };

    render(
      <HealDiffModal
        item={item}
        busy={false}
        onClose={() => undefined}
        onDecide={onDecide}
      />,
    );

    expect(screen.getByRole('alert')).toHaveTextContent('ASY-AUTH-LEAD_REQ');
    const approveBtn = screen.getByRole('button', { name: 'Approve & Run Dry-Run Commit' });
    expect(approveBtn).toBeDisabled();

    fireEvent.change(screen.getByLabelText('Human Approver Role'), { target: { value: 'lead' } });
    expect(approveBtn).not.toBeDisabled();

    fireEvent.click(approveBtn);
    expect(onDecide).toHaveBeenCalledWith('run_drift_1:tst_checkout', 'APPROVE', 'lead', '');
  });
});
