import { fireEvent, render, screen } from '@testing-library/react';
import { describe, expect, it, vi } from 'vitest';
import { STARTER_SPEC } from '../lib/defaults';
import { validateSpec } from '../lib/validateSpec';
import { StudioWSClient } from '../lib/wsClient';
import { WorkspaceView } from '../components/WorkspaceView';
import { GenerateWizardView } from '../components/GenerateWizardView';
import { CoverageDashboardView } from '../components/CoverageDashboardView';
import { EvidenceTriageView } from '../components/EvidenceTriageView';
import { HealDiffModal } from '../components/HealDiffModal';
import type { ApprovalItem, CoverageResponse, RunRecord, TestSpec } from '../types/assay';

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
