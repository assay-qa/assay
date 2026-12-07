import { act, fireEvent, render, screen, waitFor } from '@testing-library/react';
import axe from 'axe-core';
import { describe, expect, it, vi } from 'vitest';
import { App } from '../App';
import { STARTER_SPEC } from '../lib/defaults';
import { ASY_ERROR_CATALOG, CANONICAL_ASY_CODES, extractErrorCode, lookupErrorCode } from '../lib/errorCatalog';
import { validateSpec } from '../lib/validateSpec';
import { StudioWSClient } from '../lib/wsClient';
import { WorkspaceView } from '../components/WorkspaceView';
import { GenerateWizardView } from '../components/GenerateWizardView';
import { CoverageDashboardView } from '../components/CoverageDashboardView';
import { EvidenceTriageView } from '../components/EvidenceTriageView';
import { HealDiffModal } from '../components/HealDiffModal';
import { TeamDashboardView } from '../components/TeamDashboardView';
import type { ApprovalItem, CoverageResponse, RunRecord, TestSpec, TrendAnalyticsReport } from '../types/assay';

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

  it('files a Jira/Linear bug ticket on PRODUCT_BUG from SCR-03 and displays ticket link', async () => {
    const bugRun: RunRecord = {
      runId: 'run_bug_file_1',
      testId: 'tst_bug_file',
      specFile: 'tests/promo.assay.json',
      recordedAtUtc: '2026-12-01T12:00:00Z',
      result: {
        runId: 'run_bug_file_1',
        testId: 'tst_bug_file',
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
        tst_bug_file: {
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

    const fetchMock = vi.fn(async (input: RequestInfo | URL, init?: RequestInit) => {
      if (String(input) === '/api/v1/integrations/bugs' && init?.method === 'POST') {
        return {
          ok: true,
          status: 200,
          text: async () =>
            JSON.stringify({
              provider: 'linear',
              dryRun: false,
              created: true,
              issueKey: 'PAY-501',
              issueUrl: 'https://linear.app/assay/issue/PAY-501',
              draft: { title: 'Bug', markdownBody: 'Body', reproCommand: 'assay run tests/promo.assay.json' },
            }),
        };
      }
      throw new Error(`unexpected fetch ${String(input)}`);
    });
    vi.stubGlobal('fetch', fetchMock);

    render(
      <EvidenceTriageView
        runs={[bugRun]}
        selectedRun={bugRun}
        onSelectRun={() => undefined}
        approvals={[]}
        onOpenHealDiff={() => undefined}
      />,
    );

    fireEvent.change(screen.getByLabelText('Issue tracker provider'), { target: { value: 'linear' } });
    fireEvent.click(screen.getByRole('button', { name: 'File Bug to Jira/Linear' }));

    await screen.findByText('PAY-501');
    expect(screen.getByRole('link', { name: 'https://linear.app/assay/issue/PAY-501' })).toBeInTheDocument();

    vi.unstubAllGlobals();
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

  it('enforces ADR-007 Lead Gate on Approve & Open GitHub PR and forwards openPr option', async () => {
    const onDecide = vi.fn(async () => undefined);
    const item: ApprovalItem = {
      id: 'run_drift_pr:tst_checkout',
      runId: 'run_drift_pr',
      testId: 'tst_checkout',
      draft: {
        schemaVersion: 'assay.heal.draft.v1',
        runId: 'run_drift_pr',
        testId: 'tst_checkout',
        specFile: 'tests/checkout.assay.json',
        failingStepId: 'step_apply_promo',
        status: 'DRAFT',
        costUsd: 0.002,
        updatedAt: '2026-12-06T10:00:00Z',
        unifiedDiff: '- expected: "$80.00"\n+ expected: "$75.00"',
        proposal: {
          patchType: 'EXPECTATION_CHANGE',
          requiresLeadApproval: true,
          stepId: 'step_apply_promo',
          jsonPatchOps: [{ op: 'replace', path: '/steps/0/assertions/0/expected', value: '$75.00' }],
          rationale: 'Promo discount increased',
          citedRef: 'dom#promo-total',
        },
        risk: {
          effectivePatchType: 'EXPECTATION_CHANGE',
          requiresLeadApproval: true,
          requiredRole: 'lead',
          overrodeModelClaim: false,
        },
      },
    };

    const { container } = render(
      <HealDiffModal
        item={item}
        busy={false}
        onClose={() => undefined}
        onDecide={onDecide}
      />,
    );

    const openPrBtn = screen.getByRole('button', { name: 'Approve & Open GitHub PR' });
    expect(openPrBtn).toBeDisabled();

    fireEvent.change(screen.getByLabelText('Human Approver Role'), { target: { value: 'lead' } });
    fireEvent.change(screen.getByLabelText('Audit Reason'), { target: { value: 'Lead verified promo copy' } });
    expect(openPrBtn).not.toBeDisabled();
    expect((await runAxeAudit(container)).violations).toEqual([]);

    fireEvent.click(openPrBtn);
    expect(onDecide).toHaveBeenCalledWith(
      'run_drift_pr:tst_checkout',
      'APPROVE',
      'lead',
      'Lead verified promo copy',
      { openPr: true },
    );
  });
});

describe('GenerateWizardView (SCR-02)', () => {
  it('drafts ROLE-01 outlines, compiles durable ADR-004 locators, and saves into workspace', async () => {
    const generatedSpec: TestSpec = {
      schemaVersion: 'assay.test.v1',
      id: 'pay-142-promo',
      title: 'Apply 20% promo',
      driver: 'web',
      metadata: {
        acRefs: ['PAY-142', 'AC-1'],
        authoredBy: 'assay-generate',
      },
      steps: [
        {
          id: 'step_1',
          order: 1,
          intent: 'Open checkout page',
          driverTarget: 'web',
          action: 'open',
          input: { url: '{{BASE_URL}}' },
        },
        {
          id: 'step_2',
          order: 2,
          intent: 'Click Apply promo button',
          driverTarget: 'web',
          action: 'click',
          target: {
            primary: { by: 'testid', value: 'promo-apply-btn' },
            fallbacks: [{ by: 'role', role: 'button', name: 'Apply', exact: true }],
          },
          assertions: [{ id: 'step_2_ac_1', mode: 'hard', kind: 'visible', acClauseId: 'AC-1' }],
        },
      ],
    };

    const fetchMock = vi.fn(async (input: RequestInfo | URL, init?: RequestInit) => {
      const url = String(input);
      if (url === '/api/v1/generate' && init?.method === 'POST') {
        const body = JSON.parse(String(init.body));
        if (body.draftOnly) {
          return {
            ok: true,
            status: 200,
            text: async () =>
              JSON.stringify({
                acs: [
                  { id: 'AC-1', text: 'Valid 20% promo updates cart total' },
                  { id: 'AC-2', text: 'Invalid promo displays inline error' },
                ],
                outlines: [
                  {
                    title: 'Valid 20% promo updates cart total',
                    acRefs: ['AC-1'],
                    steps: [{ intent: 'Click Apply promo button', action: 'click', targetHint: 'Apply' }],
                  },
                  {
                    title: 'Invalid promo displays inline error',
                    acRefs: ['AC-2'],
                    steps: [{ intent: 'Verify error banner', action: 'click', targetHint: 'Error' }],
                  },
                ],
                plannerSource: 'role-01',
                model: 'r1-test',
                costUsd: 0.0012,
              }),
          };
        }
        return {
          ok: true,
          status: 200,
          text: async () =>
            JSON.stringify({
              acs: [{ id: 'AC-1', text: 'Valid 20% promo updates cart total' }],
              outlines: body.outlines ?? [],
              spec: generatedSpec,
              specJson: JSON.stringify(generatedSpec, null, 2),
              suggestedPath: 'tests/pay-142-promo.assay.json',
              plannerSource: 'role-01',
              compilerSource: 'role-02',
              costUsd: 0.0024,
            }),
        };
      }
      if (url === '/api/v1/specs' && init?.method === 'PUT') {
        return {
          ok: true,
          status: 200,
          text: async () => JSON.stringify({ saved: true, path: 'tests/pay-142-promo.assay.json', id: 'pay-142-promo' }),
        };
      }
      throw new Error(`unexpected fetch ${url}`);
    });
    vi.stubGlobal('fetch', fetchMock);

    const onOpenCompiledSpec = vi.fn();
    render(<GenerateWizardView onOpenCompiledSpec={onOpenCompiledSpec} />);

    fireEvent.click(screen.getByRole('button', { name: 'Draft Outlines (ROLE-01)' }));
    await screen.findByLabelText('Select AC-1');

    // Uncheck AC-2 so only AC-1 is compiled.
    fireEvent.click(screen.getByLabelText('Select AC-2'));
    fireEvent.click(screen.getByRole('button', { name: 'Compile Selected (ROLE-02)' }));

    await screen.findByText('schema valid (assay.test.v1)');
    expect(screen.getByText('testid=promo-apply-btn')).toBeInTheDocument();

    const saveBtn = screen.getByRole('button', { name: 'Save & Open in Workspace' });
    fireEvent.click(saveBtn);
    await vi.waitFor(() => {
      expect(onOpenCompiledSpec).toHaveBeenCalledWith(
        'tests/pay-142-promo.assay.json',
        generatedSpec,
        expect.stringContaining('tests/pay-142-promo.assay.json'),
      );
      expect(screen.getByRole('button', { name: 'Save & Open in Workspace' })).not.toBeDisabled();
    });

    vi.unstubAllGlobals();
  });

  it('attaches Figma/design PNG files to POST /api/v1/generate, allows removal, and rejects unsupported types', async () => {
    let seenBody: Record<string, unknown> | null = null;
    vi.stubGlobal(
      'fetch',
      vi.fn(async (_input: RequestInfo | URL, init?: RequestInit) => {
        seenBody = JSON.parse(String(init?.body ?? '{}')) as Record<string, unknown>;
        return {
          ok: true,
          status: 200,
          text: async () =>
            JSON.stringify({
              acs: [{ id: 'AC-1', text: 'Match mockup' }],
              outlines: [{ title: 'Mockup check', acRefs: ['AC-1'], steps: [{ intent: 'Click button', action: 'click' }] }],
              plannerSource: 'role-01',
              costUsd: 0.001,
            }),
        };
      }),
    );

    render(<GenerateWizardView onOpenCompiledSpec={vi.fn()} />);

    const input = screen.getByLabelText('Attach Figma or design images') as HTMLInputElement;

    // 1. Reject unsupported file type cleanly.
    const badFile = new File(['<svg></svg>'], 'bad.svg', { type: 'image/svg+xml' });
    fireEvent.change(input, { target: { files: [badFile] } });
    expect(await screen.findByRole('alert')).toHaveTextContent('Unsupported image type');

    // 2. Attach two PNG files and remove one before submitting.
    const png1 = new File([new Uint8Array([137, 80, 78, 71])], 'frame-a.png', { type: 'image/png' });
    const png2 = new File([new Uint8Array([137, 80, 78, 71])], 'frame-b.png', { type: 'image/png' });
    fireEvent.change(input, { target: { files: [png1, png2] } });

    await screen.findByText('frame-a.png');
    await screen.findByText('frame-b.png');

    fireEvent.click(screen.getByRole('button', { name: 'Remove frame-a.png' }));
    expect(screen.queryByText('frame-a.png')).not.toBeInTheDocument();

    fireEvent.click(screen.getByRole('button', { name: 'Draft Outlines (ROLE-01)' }));
    await vi.waitFor(() => {
      expect(seenBody).not.toBeNull();
    });
    const imgs = seenBody!.images as Array<{ label?: string; mediaType: string; data: string }>;
    expect(imgs).toHaveLength(1);
    expect(imgs[0].label).toBe('frame-b.png');
    expect(imgs[0].mediaType).toBe('image/png');
    expect(imgs[0].data.length).toBeGreaterThan(0);

    vi.unstubAllGlobals();
  });

  it('forwards optional Figma Frame URL in POST /api/v1/generate with 0 axe violations', async () => {
    let seenBody: Record<string, unknown> | null = null;
    vi.stubGlobal(
      'fetch',
      vi.fn(async (_input: RequestInfo | URL, init?: RequestInit) => {
        seenBody = JSON.parse(String(init?.body ?? '{}')) as Record<string, unknown>;
        return {
          ok: true,
          status: 200,
          text: async () =>
            JSON.stringify({
              acs: [{ id: 'AC-1', text: 'Match Figma design' }],
              outlines: [{ title: 'Figma flow', acRefs: ['AC-1'], steps: [{ intent: 'Click button', action: 'click' }] }],
              plannerSource: 'role-01',
              costUsd: 0.001,
            }),
        };
      }),
    );

    const { container } = render(<GenerateWizardView onOpenCompiledSpec={vi.fn()} />);
    const figmaInput = screen.getByLabelText('Figma Frame URL (optional)') as HTMLInputElement;
    fireEvent.change(figmaInput, { target: { value: '  https://www.figma.com/design/abc123/Checkout?node-id=12-34  ' } });
    expect((await runAxeAudit(container)).violations).toEqual([]);

    fireEvent.click(screen.getByRole('button', { name: 'Draft Outlines (ROLE-01)' }));
    await vi.waitFor(() => {
      expect(seenBody).not.toBeNull();
    });
    expect(seenBody!.figmaUrls).toEqual(['https://www.figma.com/design/abc123/Checkout?node-id=12-34']);

    vi.unstubAllGlobals();
  });

  it('runs bounded Explore URL (PRD-021) and hands off selected candidate into Workspace', async () => {
    const exploredSpec: TestSpec = {
      ...STARTER_SPEC,
      id: 'exp_checkout',
      title: 'Explore /checkout critical path',
    };
    let explorePayload: Record<string, unknown> | null = null;
    vi.stubGlobal(
      'fetch',
      vi.fn(async (input: RequestInfo | URL, init?: RequestInit) => {
        if (String(input) === '/api/v1/explore' && init?.method === 'POST') {
          explorePayload = JSON.parse(String(init.body ?? '{}')) as Record<string, unknown>;
          return {
            ok: true,
            status: 200,
            text: async () =>
              JSON.stringify({
                startUrl: 'https://staging.example.com',
                allowedDomains: ['staging.example.com'],
                policyName: 'production-read-only',
                maxSteps: 10,
                maxDepth: 2,
                stepsTaken: 2,
                maxDepthReached: 1,
                stopReason: 'frontier_exhausted',
                explorerSource: 'deterministic-fallback',
                costUsd: 0,
                candidates: [
                  {
                    id: 'exp_checkout',
                    rank: 1,
                    priority: 'high',
                    score: 85,
                    title: 'Explore /checkout critical path',
                    route: '/checkout',
                    rationale: 'depth=1; revenue/checkout route',
                    suggestedPath: 'tests/explore-checkout.assay.json',
                    outline: { title: 'Checkout', acRefs: ['EXP_CHECKOUT'], steps: [] },
                    spec: exploredSpec,
                  },
                ],
              }),
          };
        }
        throw new Error(`unexpected fetch ${String(input)}`);
      }),
    );

    const onOpenCompiledSpec = vi.fn();
    render(
      <GenerateWizardView
        defaultBaseUrl="https://staging.example.com"
        onOpenCompiledSpec={onOpenCompiledSpec}
      />,
    );

    fireEvent.click(screen.getByRole('button', { name: 'Explore URL (PRD-021)' }));
    fireEvent.click(screen.getByRole('button', { name: 'Run Bounded Explore' }));

    await screen.findByText('/checkout');
    expect(explorePayload).toMatchObject({
      startUrl: 'https://staging.example.com',
      allowedDomains: ['staging.example.com'],
      compileDrafts: true,
    });

    fireEvent.click(screen.getByRole('button', { name: 'Open in Workspace' }));
    expect(onOpenCompiledSpec).toHaveBeenCalledWith(
      'tests/explore-checkout.assay.json',
      exploredSpec,
      expect.stringContaining('/checkout'),
    );

    vi.unstubAllGlobals();
  });
});

describe('CoverageDashboardView (SCR-05)', () => {
  it('renders KPIs, filters uncovered/quarantined items, displays flake table, and drafts uncovered ACs', () => {
    const mockCoverage: CoverageResponse = {
      generatedAtUtc: '2026-12-03T12:00:00Z',
      env: 'staging',
      pendingApprovals: 1,
      mapperSource: 'role-07',
      costUsd: 0.0005,
      summary: {
        totalAcs: 3,
        coveredPassing: 1,
        coveredFailing: 0,
        coveredFlakyQuarantined: 1,
        partial: 0,
        uncovered: 1,
        coveragePct: 33.3,
        linkedPct: 66.7,
        meanFlakeScore: 24.5,
        quarantinedTests: 1,
      },
      entries: [
        {
          acId: 'PAY-142#AC-1',
          storyId: 'PAY-142',
          text: 'Valid promo passes',
          status: 'COVERED_PASSING',
          linkedTests: [
            {
              testId: 'tst_promo',
              specPath: 'tests/promo.assay.json',
              title: 'Promo test',
              flakeScore: 0,
              quarantined: false,
              hasAssertions: true,
            },
          ],
          lastRunStatus: 'PASS',
          maxFlakeScore: 0,
        },
        {
          acId: 'AUTH-19#AC-2',
          storyId: 'AUTH-19',
          text: 'SSO login',
          status: 'COVERED_FLAKY_QUARANTINED',
          linkedTests: [
            {
              testId: 'tst_sso',
              specPath: 'tests/sso.assay.json',
              title: 'SSO login',
              flakeScore: 49,
              quarantined: true,
              hasAssertions: true,
            },
          ],
          lastRunStatus: 'QUARANTINED',
          maxFlakeScore: 49,
        },
        {
          acId: 'PAY-142#AC-4',
          storyId: 'PAY-142',
          text: 'Expired coupon disabled at checkout',
          status: 'UNCOVERED',
          lastRunStatus: 'UNRUN',
          maxFlakeScore: 0,
        },
      ],
      flakeRecords: [
        {
          testId: 'tst_sso',
          windowSize: 20,
          totalRuns: 8,
          flips: 3,
          flakyPasses: 3,
          consecutiveFlakyPasses: 3,
          flakeScore: 49.0,
          status: 'QUARANTINED',
          quarantined: true,
          updatedAt: '2026-12-03T11:50:00Z',
        },
      ],
    };

    const onDraftAC = vi.fn();
    const onOpenSpec = vi.fn();
    const onOpenApprovals = vi.fn();

    render(
      <CoverageDashboardView
        initialData={mockCoverage}
        onDraftAC={onDraftAC}
        onOpenSpec={onOpenSpec}
        onOpenApprovals={onOpenApprovals}
      />,
    );

    expect(screen.getByText('33.3% (1/3)')).toBeInTheDocument();
    expect(screen.getByText('COVERED_FLAKY_QUARANTINED')).toBeInTheDocument();
    expect(screen.getByText('YES (non-green)')).toBeInTheDocument();

    fireEvent.click(screen.getByRole('button', { name: 'Uncovered (1)' }));
    expect(screen.getByText('PAY-142#AC-4')).toBeInTheDocument();
    expect(screen.queryByText('PAY-142#AC-1')).not.toBeInTheDocument();

    fireEvent.click(screen.getByRole('button', { name: '+ Draft AC' }));
    expect(onDraftAC).toHaveBeenCalledWith(expect.objectContaining({ acId: 'PAY-142#AC-4' }));

    fireEvent.click(screen.getByRole('button', { name: 'Review Heal Queue' }));
    expect(onOpenApprovals).toHaveBeenCalled();
  });
});

function hexToRgb(hex: string): [number, number, number] {
  const clean = hex.replace('#', '');
  const full = clean.length === 3 ? clean.split('').map((c) => c + c).join('') : clean;
  return [
    Number.parseInt(full.slice(0, 2), 16),
    Number.parseInt(full.slice(2, 4), 16),
    Number.parseInt(full.slice(4, 6), 16),
  ];
}

function relativeLuminance([r, g, b]: [number, number, number]): number {
  const toLin = (v: number) => {
    const s = v / 255;
    return s <= 0.03928 ? s / 12.92 : ((s + 0.055) / 1.055) ** 2.4;
  };
  return 0.2126 * toLin(r) + 0.7152 * toLin(g) + 0.0722 * toLin(b);
}

function contrastRatio(fgHex: string, bgHex: string): number {
  const l1 = relativeLuminance(hexToRgb(fgHex));
  const l2 = relativeLuminance(hexToRgb(bgHex));
  const lighter = Math.max(l1, l2);
  const darker = Math.min(l1, l2);
  return (lighter + 0.05) / (darker + 0.05);
}

async function runAxeAudit(container: HTMLElement) {
  return axe.run(container, {
    runOnly: { type: 'tag', values: ['wcag2a', 'wcag2aa', 'wcag21a', 'wcag21aa'] },
    rules: {
      'color-contrast': { enabled: false },
    },
  });
}

describe('Canonical ASY-* Error Catalog & SCR-03 Diagnostics (PRD §5)', () => {
  it('maps 100% of canonical ASY-* codes to plain-English explanations and next actions', () => {
    expect(CANONICAL_ASY_CODES.length).toBeGreaterThanOrEqual(41);
    for (const code of CANONICAL_ASY_CODES) {
      const entry = ASY_ERROR_CATALOG[code];
      expect(entry.code).toBe(code);
      expect(entry.title.trim().length).toBeGreaterThan(5);
      expect(entry.explanation.trim().length).toBeGreaterThan(15);
      expect(entry.nextAction.trim().length).toBeGreaterThan(10);
      expect(lookupErrorCode(`Failure [${code}]`)).toEqual(entry);
    }
    expect(extractErrorCode('upstream ws failed ASY-STUDIO-UPSTREAM')).toBe('ASY-STUDIO-UPSTREAM');
    expect(lookupErrorCode('plain text without code')).toBeNull();
  });

  it('renders plain-English error diagnostics card in SCR-03 for failing runs', () => {
    const timedOutRun: RunRecord = {
      runId: 'run_timeout_1',
      testId: 'tst_checkout',
      specFile: 'tests/checkout.assay.json',
      recordedAtUtc: '2026-12-06T12:00:00Z',
      result: {
        runId: 'run_timeout_1',
        testId: 'tst_checkout',
        finalState: 'FAIL_RECORD',
        passed: false,
        llmCalls: 0,
        llmCostUsd: 0,
        stepsPassed: 1,
        stepsTotal: 2,
        durationMs: 15020,
        errorCode: 'ASY-DRV-TIMEOUT',
        error: 'ASY-DRV-TIMEOUT: timed out waiting for button "Pay now"',
        steps: [
          {
            stepId: 'step_2',
            order: 2,
            intent: 'Click Pay now',
            action: 'click',
            state: 'FAIL',
            passed: false,
            errorCode: 'ASY-RUN-LOCATOR',
            error: 'Locator did not match within timeout',
            durationMs: 15000,
          },
        ],
      },
    };

    render(
      <EvidenceTriageView
        runs={[timedOutRun]}
        selectedRun={timedOutRun}
        onSelectRun={() => undefined}
        approvals={[]}
        onOpenHealDiff={() => undefined}
      />,
    );

    const card = screen.getByTestId('error-diagnostics-card');
    expect(card).toHaveTextContent('ASY-DRV-TIMEOUT');
    expect(card).toHaveTextContent(ASY_ERROR_CATALOG['ASY-DRV-TIMEOUT'].title);
    expect(card).toHaveTextContent(ASY_ERROR_CATALOG['ASY-DRV-TIMEOUT'].nextAction);
    expect(card).toHaveTextContent('ASY-RUN-LOCATOR');
  });
});

describe('WebSocket Reconnect State Preservation (SRS-001) & Cross-Origin Iframe Guidance (PRD §11.2)', () => {
  it('auto-reconnects StudioWSClient on unexpected close and stops on manual close', async () => {
    vi.useFakeTimers();
    const tickets: string[] = [];
    const statuses: string[] = [];
    const sockets: Array<{
      readyState: number;
      send: (d: string) => void;
      close: () => void;
      onopen?: () => void;
      onclose?: () => void;
      onmessage?: (ev: { data: string }) => void;
    }> = [];

    let ticketSeq = 0;
    vi.stubGlobal(
      'fetch',
      vi.fn(async () => {
        ticketSeq += 1;
        return {
          ok: true,
          status: 200,
          text: async () => JSON.stringify({ ticket: `t${ticketSeq}`, wsUrl: `ws://127.0.0.1:4900/ws/studio/stream?ticket=t${ticketSeq}` }),
        };
      }),
    );

    const iframeNotices: string[] = [];
    const client = new StudioWSClient({
      reconnectBaseDelayMs: 50,
      maxReconnectAttempts: 3,
      onStatus: (s) => statuses.push(s),
      onIframeNotice: (d) => iframeNotices.push(d),
    });

    await client.connect((url) => {
      tickets.push(url);
      const sock = {
        readyState: 1,
        send: vi.fn(),
        close: () => undefined,
      };
      sockets.push(sock);
      return sock as unknown as WebSocket;
    });

    sockets[0].onopen?.();
    expect(statuses).toContain('connected');

    // Unexpected disconnect triggers bounded reconnect with fresh ticket.
    sockets[0].onclose?.();
    expect(statuses).toContain('reconnecting');

    await act(async () => {
      await vi.advanceTimersByTimeAsync(60);
    });
    expect(tickets).toHaveLength(2);
    expect(tickets[1]).toContain('ticket=t2');

    sockets[1].onopen?.();
    expect(client.currentReconnectAttempt).toBe(0);

    // Cross-origin iframe notice detected cleanly.
    client.handleRawMessage(JSON.stringify({ type: 'iframe_notice', detail: 'Stripe PaymentElement frame isolated' }));
    expect(iframeNotices).toEqual(['Stripe PaymentElement frame isolated']);

    // Manual close suppresses further reconnects.
    client.close();
    expect(statuses[statuses.length - 1]).toBe('disconnected');

    vi.useRealTimers();
    vi.unstubAllGlobals();
  });

  it('preserves recorded IntentStep[] cards across unexpected WS disconnect and reconnect in App', async () => {
    const sockets: Array<{
      readyState: number;
      send: (d: string) => void;
      close: () => void;
      onopen?: () => void;
      onclose?: () => void;
      onmessage?: (ev: { data: string }) => void;
    }> = [];

    let ticketSeq = 0;
    let recordingSyncCalls = 0;
    vi.stubGlobal(
      'fetch',
      vi.fn(async (input: RequestInfo | URL) => {
        const url = String(input);
        if (url === '/api/v1/auth/ws-ticket') {
          ticketSeq += 1;
          return {
            ok: true,
            status: 200,
            text: async () => JSON.stringify({ ticket: `r${ticketSeq}`, wsUrl: `ws://127.0.0.1:4900/ws?t=${ticketSeq}` }),
          };
        }
        if (url === '/api/v1/recorder/steps') {
          return {
            ok: true,
            status: 200,
            text: async () =>
              JSON.stringify({
                recording: true,
                steps: [
                  {
                    id: 'rec_1',
                    order: 2,
                    intent: 'Click Apply Promo button',
                    driverTarget: 'web',
                    action: 'click',
                    target: { primary: { by: 'testid', value: 'apply-promo' } },
                  },
                ],
              }),
          };
        }
        if (url === '/api/v1/recorder/recording') {
          recordingSyncCalls += 1;
          return { ok: true, status: 200, text: async () => JSON.stringify({ recording: true }) };
        }
        if (url === '/api/v1/specs') {
          return { ok: true, status: 200, text: async () => JSON.stringify({ specs: ['tests/smoke.assay.json'] }) };
        }
        if (url.startsWith('/api/v1/specs?')) {
          return { ok: true, status: 200, text: async () => JSON.stringify({ path: 'tests/smoke.assay.json', content: JSON.stringify(STARTER_SPEC) }) };
        }
        return { ok: true, status: 200, text: async () => JSON.stringify({ ok: true, runs: [], approvals: [] }) };
      }),
    );

    render(
      <App
        wsFactory={() => {
          const sock = { readyState: 1, send: vi.fn(), close: vi.fn() };
          sockets.push(sock);
          return sock as unknown as WebSocket;
        }}
      />,
    );

    fireEvent.click(screen.getByRole('button', { name: 'Connect Stream' }));
    await waitFor(() => expect(sockets).toHaveLength(1));

    act(() => {
      sockets[0].onopen?.();
      sockets[0].onmessage?.({
        data: JSON.stringify({
          type: 'recorded_step',
          step: {
            id: 'rec_1',
            order: 2,
            intent: 'Click Apply Promo button',
            driverTarget: 'web',
            action: 'click',
            target: { primary: { by: 'testid', value: 'apply-promo' } },
          },
        }),
      });
    });

    await screen.findByDisplayValue('Click Apply Promo button');

    // Simulate drop & wait for automatic reconnect (default 500ms backoff).
    act(() => {
      sockets[0].onclose?.();
    });
    expect(screen.getByTestId('ws-reconnect-banner')).toHaveTextContent('preserved');
    expect(screen.getByDisplayValue('Click Apply Promo button')).toBeInTheDocument();

    await waitFor(() => expect(sockets).toHaveLength(2), { timeout: 2500 });
    act(() => {
      sockets[1].onopen?.();
    });

    await waitFor(() => expect(recordingSyncCalls).toBeGreaterThanOrEqual(1));
    // Recorded card is preserved and NOT duplicated across reconnect.
    expect(screen.getAllByDisplayValue('Click Apply Promo button')).toHaveLength(1);
    vi.unstubAllGlobals();
  });

  it('displays Cross-Origin Iframe Guidance recipes in WorkspaceView (SCR-01)', () => {
    render(
      <WorkspaceView
        specPath="tests/smoke.assay.json"
        spec={STARTER_SPEC}
        onChangeSpec={() => undefined}
        onSaveSpec={async () => undefined}
        saving={false}
        wsStatus="connected"
        iframeNotice="Embedded payment widget iframe cannot be inspected out-of-band"
        recording={true}
        acksSent={2}
        onToggleWS={() => undefined}
        onToggleRecord={() => undefined}
        onViewportInput={() => undefined}
      />,
    );

    expect(screen.getByText(/Embedded payment widget iframe/)).toBeInTheDocument();
    const guidance = screen.getByTestId('cross-origin-iframe-guidance');
    expect(guidance).toHaveTextContent('environment.networkMocks');
    expect(guidance).toHaveTextContent('--auth-state');
    expect(guidance).toHaveTextContent('visual_judge');
  });
});

describe('Pick Element Pause-and-Takeover Recovery (SRS-003)', () => {
  it('pauses on ROLE-02 3-attempt failure, rejects @eN refs, and binds durable locator', async () => {
    const pausedSpec: TestSpec = {
      ...STARTER_SPEC,
      id: 'checkout-save',
      steps: [
        {
          id: 'step_1',
          order: 1,
          intent: 'Open checkout',
          driverTarget: 'web',
          action: 'open',
          input: { url: '{{BASE_URL}}' },
        },
        {
          id: 'step_2',
          order: 2,
          intent: 'Click ambiguous Save icon',
          driverTarget: 'web',
          action: 'click',
          target: { primary: { by: 'text', value: 'Save' } },
        },
      ],
    };

    vi.stubGlobal(
      'fetch',
      vi.fn(async () => ({
        ok: true,
        status: 200,
        text: async () =>
          JSON.stringify({
            acs: [{ id: 'AC-1', text: 'Save changes' }],
            outlines: [{ title: 'Save changes', acRefs: ['AC-1'], steps: [] }],
            spec: pausedSpec,
            specJson: JSON.stringify(pausedSpec, null, 2),
            suggestedPath: 'tests/checkout-save.assay.json',
            plannerSource: 'role-01',
            compilerSource: 'paused-manual-pick',
            stepMeta: [
              {
                stepId: 'step_2',
                source: 'paused-manual-pick',
                confidence: 0,
                requiresHeaded: false,
                attempts: 3,
                needsManualPick: true,
                manualPickReason: 'ROLE-02 failed after 3 attempts (ASY-GEN-EPHEMERAL). Use Pick Element to bind a durable locator.',
              },
            ],
            costUsd: 0.001,
          }),
      })),
    );

    render(<GenerateWizardView onOpenCompiledSpec={vi.fn()} />);
    fireEvent.click(screen.getByRole('button', { name: 'Draft & Compile' }));

    const takeover = await screen.findByTestId('pick-element-takeover');
    expect(takeover).toHaveTextContent('3/3 attempts');

    fireEvent.click(screen.getByRole('button', { name: 'Pick Element (step_2)' }));
    fireEvent.change(screen.getByLabelText('Locator Strategy for step_2'), { target: { value: 'testid' } });
    const valueInput = screen.getByLabelText('Picked Locator Value');

    // Ephemeral @e99 input is blocked cleanly with ASY-GEN-EPHEMERAL guidance.
    fireEvent.change(valueInput, { target: { value: '@e99' } });
    fireEvent.click(screen.getByRole('button', { name: 'Apply Locator & Resume' }));
    expect(screen.getByText(/ASY-GEN-EPHEMERAL: Ephemeral @eN snapshot references cannot be saved/)).toBeInTheDocument();

    // Durable testid succeeds and clears paused banner.
    fireEvent.change(valueInput, { target: { value: 'save-checkout-btn' } });
    fireEvent.click(screen.getByRole('button', { name: 'Apply Locator & Resume' }));

    expect(screen.queryByTestId('pick-element-takeover')).not.toBeInTheDocument();
    expect(screen.getByText('testid=save-checkout-btn')).toBeInTheDocument();
    vi.unstubAllGlobals();
  });
});

describe('WCAG 2.1 AA Accessibility Audit (NFR-011)', () => {
  it('traps Tab/Shift+Tab focus inside HealDiffModal and closes on Escape restoring trigger focus', () => {
    const trigger = document.createElement('button');
    trigger.textContent = 'Review Diff Trigger';
    document.body.appendChild(trigger);
    trigger.focus();

    const onClose = vi.fn();
    const item: ApprovalItem = {
      id: 'run_1:tst_1',
      runId: 'run_1',
      testId: 'tst_1',
      draft: {
        schemaVersion: 'assay.heal.draft.v1',
        runId: 'run_1',
        testId: 'tst_1',
        specFile: 'tests/smoke.assay.json',
        failingStepId: 'step_2',
        status: 'DRAFT',
        costUsd: 0,
        updatedAt: '2026-12-06T12:00:00Z',
        unifiedDiff: '- "text": "Old"\n+ "text": "New"',
        proposal: {
          patchType: 'LOCATOR_UPDATE',
          requiresLeadApproval: false,
          stepId: 'step_2',
          jsonPatchOps: [{ op: 'replace', path: '/steps/1/target/primary/value', value: 'new-btn' }],
          rationale: 'Updated selector',
          citedRef: '@e2',
        },
      },
    };

    const { unmount } = render(
      <HealDiffModal item={item} busy={false} onClose={onClose} onDecide={vi.fn(async () => undefined)} />,
    );

    const closeBtn = screen.getByRole('button', { name: 'Close' });
    const approveBtn = screen.getByRole('button', { name: 'Approve & Run Dry-Run Commit' });
    expect(document.activeElement).toBe(closeBtn);

    // Shift+Tab from first wraps to last focusable inside modal.
    fireEvent.keyDown(document, { key: 'Tab', shiftKey: true });
    expect(document.activeElement).toBe(approveBtn);

    // Tab from last wraps back to first focusable inside modal.
    fireEvent.keyDown(document, { key: 'Tab' });
    expect(document.activeElement).toBe(closeBtn);

    // Escape closes modal cleanly.
    fireEvent.keyDown(document, { key: 'Escape' });
    expect(onClose).toHaveBeenCalledTimes(1);

    unmount();
    expect(document.activeElement).toBe(trigger);
    trigger.remove();
  });

  it('meets WCAG 2.1 AA >= 4.5:1 color contrast across Studio semantic CSS palette pairs', () => {
    const pairs: Array<[string, string, string]> = [
      ['primary on surface', '#101828', '#ffffff'],
      ['muted on surface', '#475467', '#ffffff'],
      ['muted on subtle', '#475467', '#eef1f5'],
      ['white on accent', '#ffffff', '#0f766e'],
      ['pass-ink on pass-tint', '#166534', '#ecfdf3'],
      ['warn-ink on warn-tint', '#92400e', '#fffbeb'],
      ['fail-ink on fail-tint', '#b91c1c', '#fef2f2'],
      ['diff add on dark', '#4ade80', '#0f172a'],
      ['diff del on dark', '#fca5a5', '#0f172a'],
      ['diff light on dark', '#e2e8f0', '#0f172a'],
    ];
    for (const [label, fg, bg] of pairs) {
      expect(contrastRatio(fg, bg), `contrast failure for ${label}`).toBeGreaterThanOrEqual(4.5);
    }
  });

  it('passes axe-core WCAG 2.1 AA checks with zero violations across SCR-01..SCR-05', async () => {
    // SCR-01 Workspace
    const s1 = render(
      <WorkspaceView
        specPath="tests/smoke.assay.json"
        spec={STARTER_SPEC}
        onChangeSpec={() => undefined}
        onSaveSpec={async () => undefined}
        saving={false}
        wsStatus="reconnecting"
        reconnectAttempt={1}
        iframeNotice="Cross-origin iframe isolated"
        recording={true}
        acksSent={1}
        onToggleWS={() => undefined}
        onToggleRecord={() => undefined}
        onViewportInput={() => undefined}
      />,
    );
    expect((await runAxeAudit(s1.container)).violations).toEqual([]);
    s1.unmount();

    // SCR-02 Generate Wizard
    const s2 = render(<GenerateWizardView onOpenCompiledSpec={() => undefined} />);
    expect((await runAxeAudit(s2.container)).violations).toEqual([]);
    s2.unmount();

    // SCR-03 Evidence & Triage + Error Diagnostics
    const bugRun: RunRecord = {
      runId: 'run_axe_1',
      testId: 'tst_axe',
      recordedAtUtc: '2026-12-06T12:00:00Z',
      result: {
        runId: 'run_axe_1',
        testId: 'tst_axe',
        finalState: 'FAIL_RECORD',
        passed: false,
        llmCalls: 0,
        llmCostUsd: 0,
        stepsPassed: 0,
        stepsTotal: 1,
        durationMs: 120,
        errorCode: 'ASY-ASSERT-FAIL',
      },
    };
    const s3 = render(
      <EvidenceTriageView
        runs={[bugRun]}
        selectedRun={bugRun}
        onSelectRun={() => undefined}
        approvals={[]}
        onOpenHealDiff={() => undefined}
      />,
    );
    expect((await runAxeAudit(s3.container)).violations).toEqual([]);
    s3.unmount();

    // SCR-04 Heal Diff Modal
    const s4 = render(
      <HealDiffModal
        item={{
          id: 'run_axe_1:tst_axe',
          runId: 'run_axe_1',
          testId: 'tst_axe',
          draft: {
            schemaVersion: 'assay.heal.draft.v1',
            runId: 'run_axe_1',
            testId: 'tst_axe',
            specFile: 'tests/smoke.assay.json',
            failingStepId: 'step_1',
            status: 'DRAFT',
            costUsd: 0,
            updatedAt: '2026-12-06T12:00:00Z',
            unifiedDiff: '- a\n+ b',
          },
        }}
        busy={false}
        onClose={() => undefined}
        onDecide={async () => undefined}
      />,
    );
    expect((await runAxeAudit(s4.container)).violations).toEqual([]);
    s4.unmount();

    // SCR-05 Coverage Dashboard
    const covData: CoverageResponse = {
      generatedAtUtc: '2026-12-06T12:00:00Z',
      env: 'local',
      pendingApprovals: 0,
      mapperSource: 'deterministic',
      costUsd: 0,
      summary: {
        totalAcs: 1,
        coveredPassing: 1,
        coveredFailing: 0,
        coveredFlakyQuarantined: 0,
        partial: 0,
        uncovered: 0,
        coveragePct: 100,
        linkedPct: 100,
        meanFlakeScore: 0,
        quarantinedTests: 0,
      },
      entries: [
        {
          acId: 'AC-1',
          text: 'Smoke flow passes',
          status: 'COVERED_PASSING',
          lastRunStatus: 'PASS',
          maxFlakeScore: 0,
        },
      ],
    };
    const s5 = render(
      <CoverageDashboardView
        initialData={covData}
        onDraftAC={() => undefined}
        onOpenSpec={() => undefined}
        onOpenApprovals={() => undefined}
      />,
    );
    expect((await runAxeAudit(s5.container)).violations).toEqual([]);
    s5.unmount();
  });
});

describe('TeamDashboardView (BRD §5, PRD §9)', () => {
  const sampleReport: TrendAnalyticsReport = {
    tenantId: 'org-acme',
    seatRole: 'viewer',
    isFreeViewerSeat: true,
    generatedAtUtc: '2026-12-07T16:00:00Z',
    summary: {
      windowDays: 90,
      totalRuns: 12,
      overallPassRatePct: 91.7,
      meanFlakeScore: 6.5,
      quarantinedTests: 1,
      mttrMinutes: 24.5,
      totalLlmCostUsd: 0.0125,
      costByRole: { 'ROLE-05': 0.0085, 'ROLE-06': 0.004 },
      costByProvider: { bedrock: 0.0125 },
      acCoveragePct: 87.5,
      totalAcs: 8,
      coveredAcs: 7,
    },
    projects: [
      { suiteId: 'suite-web', name: 'Web Storefront', totalRuns: 8, passRatePct: 87.5, quarantinedTests: 1 },
      { suiteId: 'suite-api', name: 'Checkout API', totalRuns: 4, passRatePct: 100.0, quarantinedTests: 0 },
    ],
    dailyTrends: [
      { date: '2026-12-06', totalRuns: 5, passedRuns: 4, failedRuns: 1, passRatePct: 80.0, flakyRuns: 1, flakeRatePct: 20.0, llmCostUsd: 0.008, llmCalls: 2 },
      { date: '2026-12-07', totalRuns: 7, passedRuns: 7, failedRuns: 0, passRatePct: 100.0, flakyRuns: 0, flakeRatePct: 0.0, llmCostUsd: 0.0045, llmCalls: 1 },
    ],
  };

  it('hides Admin write controls on free Viewer seats while rendering 90-day trends with 0 axe violations', async () => {
    const view = render(
      <TeamDashboardView
        seatRole="viewer"
        initialReport={sampleReport}
        onUpdateBudget={vi.fn(async () => undefined)}
        onTriggerCoverageSync={vi.fn(async () => undefined)}
      />,
    );

    expect(screen.getByText(/Viewer \(Free Read-Only Seat\)/)).toBeInTheDocument();
    expect(screen.getByRole('img', { name: '90-day pass rate trend chart' })).toBeInTheDocument();
    expect(screen.getByText('91.7%')).toBeInTheDocument();
    expect(screen.getByText('87.5%')).toBeInTheDocument();
    expect(screen.getByText(/ROLE-05/)).toBeInTheDocument();

    // Admin write controls MUST NOT render for Viewer seats.
    expect(screen.queryByRole('button', { name: 'Save Spend Cap' })).not.toBeInTheDocument();
    expect(screen.queryByRole('button', { name: 'Push AC Coverage' })).not.toBeInTheDocument();
    expect(screen.queryByLabelText('Org AI Spend Cap (USD/mo)')).not.toBeInTheDocument();

    expect((await runAxeAudit(view.container)).violations).toEqual([]);
    view.unmount();
  });

  it('exposes Admin spend cap & coverage sync controls on Admin seat', async () => {
    const onUpdateBudget = vi.fn(async () => undefined);
    const onTriggerCoverageSync = vi.fn(async () => undefined);

    const view = render(
      <TeamDashboardView
        seatRole="admin"
        initialReport={{ ...sampleReport, seatRole: 'admin', isFreeViewerSeat: false }}
        initialSyncJobs={[
          { jobId: 'sync_1', tenantId: 'org-acme', provider: 'jira', status: 'RETRYING', attempts: 1, maxRetries: 4 },
        ]}
        onUpdateBudget={onUpdateBudget}
        onTriggerCoverageSync={onTriggerCoverageSync}
      />,
    );

    fireEvent.change(screen.getByLabelText('AI Gateway Mode'), { target: { value: 'managed' } });
    fireEvent.change(screen.getByLabelText('Org AI Spend Cap (USD/mo)'), { target: { value: '250' } });
    fireEvent.click(screen.getByRole('button', { name: 'Save Spend Cap' }));
    await waitFor(() => {
      expect(onUpdateBudget).toHaveBeenCalledWith('managed', 250);
    });

    fireEvent.click(screen.getByRole('button', { name: 'Push AC Coverage' }));
    await waitFor(() => {
      expect(onTriggerCoverageSync).toHaveBeenCalledTimes(1);
    });

    expect((await runAxeAudit(view.container)).violations).toEqual([]);
    view.unmount();
  });
});

describe('Sprint 5B Governance — SCR-04 Lead Escalation & SCR-05 Release Sign-Off', () => {
  it('supports Escalate to QA Lead on EXPECTATION_CHANGE and blocks mutations on Viewer seats with 0 axe violations', async () => {
    const onEscalate = vi.fn(async () => undefined);
    const expectationItem: ApprovalItem = {
      id: 'run_99:tst_tax',
      runId: 'run_99',
      testId: 'tst_tax',
      draft: {
        schemaVersion: 'assay.heal.draft.v1',
        runId: 'run_99',
        testId: 'tst_tax',
        specFile: 'tests/tax.assay.json',
        status: 'DRAFT',
        risk: {
          effectivePatchType: 'EXPECTATION_CHANGE',
          requiresLeadApproval: true,
          requiredRole: 'lead',
          overrodeModelClaim: false,
          reason: 'Modifies assertion expected total',
        },
        proposal: {
          patchType: 'EXPECTATION_CHANGE',
          requiresLeadApproval: true,
          stepId: 'step_1',
          jsonPatchOps: [{ op: 'replace', path: '/steps/0/assertions/0/expected', value: '$54.00' }],
          rationale: 'Updated expected price',
          citedRef: '@e2',
        },
        unifiedDiff: '- "expected": "$49.00"\n+ "expected": "$54.00"',
        costUsd: 0,
        updatedAt: '2026-12-07T20:00:00Z',
      },
    };

    const authorModal = render(
      <HealDiffModal
        item={expectationItem}
        busy={false}
        seatRole="author"
        onClose={() => undefined}
        onEscalate={onEscalate}
        onDecide={async () => undefined}
      />,
    );
    fireEvent.click(screen.getByRole('button', { name: 'Escalate to QA Lead' }));
    await waitFor(() => {
      expect(onEscalate).toHaveBeenCalledWith('run_99:tst_tax', expect.stringContaining('Escalated'));
    });
    expect((await runAxeAudit(authorModal.container)).violations).toEqual([]);
    authorModal.unmount();

    const viewerModal = render(
      <HealDiffModal
        item={expectationItem}
        busy={false}
        seatRole="viewer"
        onClose={() => undefined}
        onEscalate={onEscalate}
        onDecide={async () => undefined}
      />,
    );
    expect(screen.queryByRole('button', { name: 'Approve & Run Dry-Run Commit' })).not.toBeInTheDocument();
    expect(screen.getByText(/Viewer seats are strictly read-only/)).toBeInTheDocument();
    expect((await runAxeAudit(viewerModal.container)).violations).toEqual([]);
    viewerModal.unmount();
  });

  it('exports signed JSON and PDF Release Sign-Off packs on SCR-05 with audit chain proof', async () => {
    const onExportSignOff = vi.fn(async () => ({
      schemaVersion: 'assay.release.signoff.v1',
      signOffId: 'signoff_abc123',
      tenantId: 'acme',
      releaseTag: 'v0.1.0-rc1',
      buildSha: 'sha98765',
      generatedAtUtc: '2026-12-07T20:00:00Z',
      signedByActor: 'qa.lead',
      signedByRole: 'lead',
      acSummary: {
        totalAcs: 1,
        coveredPassing: 1,
        coveredFailing: 0,
        quarantined: 0,
        partial: 0,
        uncovered: 0,
        coveragePct: 100,
      },
      auditProof: {
        chainValid: true,
        totalAuditEvents: 12,
        headSeq: 12,
        headHash: 'abc123',
      },
      contentSha256: 'deadbeef001122334455',
      signature: {
        algorithm: 'Ed25519',
        keyId: 'k1',
        publicKeyB64: 'pk',
        signatureB64: 'sig',
      },
    }));

    const view = render(
      <CoverageDashboardView
        seatRole="lead"
        auditStatus={{ valid: true, checkedCount: 12, headSeq: 12, headHash: 'abc123' }}
        initialData={{
          generatedAtUtc: '2026-12-07T20:00:00Z',
          env: 'staging',
          pendingApprovals: 0,
          mapperSource: 'deterministic',
          costUsd: 0,
          summary: {
            totalAcs: 1,
            coveredPassing: 1,
            coveredFailing: 0,
            coveredFlakyQuarantined: 0,
            partial: 0,
            uncovered: 0,
            coveragePct: 100,
            linkedPct: 100,
            meanFlakeScore: 0,
            quarantinedTests: 0,
          },
          entries: [],
        }}
        onExportSignOff={onExportSignOff}
        onDraftAC={() => undefined}
        onOpenSpec={() => undefined}
        onOpenApprovals={() => undefined}
      />,
    );

    expect(screen.getByText(/VERIFIED \(12 events\)/)).toBeInTheDocument();
    fireEvent.change(screen.getByLabelText('Release Tag'), { target: { value: 'v0.1.0-rc1' } });
    fireEvent.change(screen.getByLabelText('Build Commit SHA'), { target: { value: 'sha98765' } });
    fireEvent.click(screen.getByRole('button', { name: 'Export Signed JSON' }));
    await waitFor(() => {
      expect(onExportSignOff).toHaveBeenCalledWith('v0.1.0-rc1', 'sha98765', 'json');
    });
    expect(await screen.findByText(/Signed JSON Release Pack signoff_abc123/)).toBeInTheDocument();

    fireEvent.click(screen.getByRole('button', { name: 'Export Signed PDF' }));
    await waitFor(() => {
      expect(onExportSignOff).toHaveBeenCalledWith('v0.1.0-rc1', 'sha98765', 'pdf');
    });
    expect((await runAxeAudit(view.container)).violations).toEqual([]);
    view.unmount();
  });
});
