import type { ApprovalItem, RunRecord, TestSpec } from '../types/assay';

export const STARTER_SPEC: TestSpec = {
  $schema: 'https://assay-qa.dev/schemas/assay.test.v1.json',
  schemaVersion: 'assay.test.v1',
  id: 'tst_checkout_promo_01',
  title: 'Valid 20% promo code reduces cart total cleanly',
  driver: 'web',
  metadata: {
    acRefs: ['PAY-142#AC-1'],
    tags: ['checkout', 'smoke'],
    readOnlySafe: false,
  },
  environment: {
    baseUrlVar: 'BASE_URL',
    allowedDomains: ['127.0.0.1', 'localhost'],
  },
  steps: [
    {
      id: 'step_1',
      order: 1,
      intent: 'Open shopping cart page',
      driverTarget: 'web',
      action: 'open',
      input: { url: '{{BASE_URL}}/cart' },
      assertions: [
        {
          id: 'a1_url',
          mode: 'hard',
          kind: 'url_matches',
          expected: '**/cart*',
          acClauseId: 'PAY-142#AC-1',
        },
      ],
    },
    {
      id: 'step_2',
      order: 2,
      intent: 'Fill SAVE20 into promo code field',
      driverTarget: 'web',
      action: 'fill',
      target: {
        primary: { by: 'testid', value: 'promo-code-input' },
        fallbacks: [{ by: 'label', value: 'Promo code' }],
      },
      input: { value: 'SAVE20', isSecret: false },
    },
    {
      id: 'step_3',
      order: 3,
      intent: 'Click Apply button and verify discounted total',
      driverTarget: 'web',
      action: 'click',
      target: {
        primary: { by: 'role', role: 'button', name: 'Apply', exact: true },
        fallbacks: [{ by: 'testid', value: 'apply-promo-btn' }],
      },
      assertions: [
        {
          id: 'a3_total',
          mode: 'hard',
          kind: 'text_equals',
          target: { primary: { by: 'testid', value: 'cart-total' } },
          expected: '$19.20',
          acClauseId: 'PAY-142#AC-1',
        },
      ],
    },
  ],
  budget: { maxStepRetries: 2, timeoutMs: 25000 },
};

export const SAMPLE_RUN_FIXTURES: RunRecord[] = [];
export const SAMPLE_APPROVAL_FIXTURES: ApprovalItem[] = [];
