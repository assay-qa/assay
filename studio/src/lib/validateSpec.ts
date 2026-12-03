import type { LocatorStrategy, Target, TestSpec, ValidationError } from '../types/assay';

const VALID_DRIVERS = new Set(['web', 'desktop', 'hybrid-electron']);
const VALID_TARGETS = new Set(['web', 'desktop']);
const VALID_MODES = new Set(['hard', 'soft']);
const VALID_BYS = new Set<LocatorStrategy>([
  'testid',
  'role',
  'label',
  'placeholder',
  'native_id',
  'desktop_role_name',
  'hint',
  'css',
  'xpath',
  'text',
]);

function validateTarget(basePath: string, t: Target, addErr: (path: string, msg: string) => void): void {
  if (!t.primary || !VALID_BYS.has(t.primary.by)) {
    addErr(`${basePath}/primary/by`, `unsupported locator strategy "${t.primary?.by ?? ''}"`);
  }
  if (Array.isArray(t.fallbacks)) {
    t.fallbacks.forEach((fb, k) => {
      if (!VALID_BYS.has(fb.by)) {
        addErr(`${basePath}/fallbacks/${k}/by`, `unsupported locator strategy "${fb.by}"`);
      }
    });
  }
}

export function validateSpec(spec: unknown): ValidationError[] {
  if (!spec || typeof spec !== 'object') {
    return [{ path: '/', message: 'spec must be a JSON object' }];
  }
  const s = spec as Partial<TestSpec>;
  const errs: ValidationError[] = [];
  const addErr = (path: string, message: string) => errs.push({ path, message });

  if (s.schemaVersion !== 'assay.test.v1') {
    addErr('/schemaVersion', `must be "assay.test.v1", got "${String(s.schemaVersion ?? '')}"`);
  }
  if (!s.id || !s.id.trim()) {
    addErr('/id', 'id must be a non-empty string');
  }
  if (!s.title || !s.title.trim()) {
    addErr('/title', 'title must be a non-empty string');
  }
  if (!s.driver || !VALID_DRIVERS.has(s.driver)) {
    addErr('/driver', `invalid driver "${String(s.driver ?? '')}"`);
  }
  if (!Array.isArray(s.steps) || s.steps.length === 0) {
    addErr('/steps', 'steps must contain at least one step');
  } else {
    const seenIds = new Set<string>();
    s.steps.forEach((step, idx) => {
      const sp = `/steps/${idx}`;
      if (!step.id || !step.id.trim()) {
        addErr(`${sp}/id`, 'step id must be non-empty');
      } else if (seenIds.has(step.id)) {
        addErr(`${sp}/id`, `duplicate step id "${step.id}"`);
      } else {
        seenIds.add(step.id);
      }
      if (typeof step.order !== 'number' || step.order < 1) {
        addErr(`${sp}/order`, 'step order must be >= 1');
      }
      if (!step.intent || !step.intent.trim()) {
        addErr(`${sp}/intent`, 'plain-English intent is mandatory');
      }
      if (!step.driverTarget || !VALID_TARGETS.has(step.driverTarget)) {
        addErr(`${sp}/driverTarget`, `invalid driverTarget "${String(step.driverTarget ?? '')}"`);
      }
      if (!step.action || !step.action.trim()) {
        addErr(`${sp}/action`, 'step action must be non-empty');
      }
      if (step.target) {
        validateTarget(`${sp}/target`, step.target, addErr);
      }
      if (Array.isArray(step.assertions)) {
        step.assertions.forEach((a, j) => {
          const ap = `${sp}/assertions/${j}`;
          if (!a.id || !a.id.trim()) {
            addErr(`${ap}/id`, 'assertion id must be non-empty');
          }
          if (!a.mode || !VALID_MODES.has(a.mode)) {
            addErr(`${ap}/mode`, `invalid assertion mode "${String(a.mode ?? '')}"`);
          }
          if (!a.kind || !a.kind.trim()) {
            addErr(`${ap}/kind`, 'assertion kind must be non-empty');
          }
          if (
            a.confidenceThreshold !== undefined &&
            (a.confidenceThreshold <= 0 || a.confidenceThreshold > 1)
          ) {
            addErr(`${ap}/confidenceThreshold`, 'confidenceThreshold must be in (0, 1]');
          }
          if (a.target) {
            validateTarget(`${ap}/target`, a.target, addErr);
          }
        });
      }
    });
  }

  return errs;
}
