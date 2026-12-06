import { useState } from 'react';
import type { Assertion, AssertionMode, Step, Target, TestSpec, ValidationError } from '../types/assay';
import { formatErrorWithGuidance } from '../lib/errorCatalog';
import { validateSpec } from '../lib/validateSpec';

interface WorkspaceViewProps {
  specPath: string;
  spec: TestSpec;
  onChangeSpec: (next: TestSpec) => void;
  onSaveSpec: (next: TestSpec) => Promise<void>;
  saving: boolean;
  wsStatus: string;
  reconnectAttempt?: number;
  reconnectedNotice?: string | null;
  iframeNotice?: string | null;
  onDismissIframeNotice?: () => void;
  pickStepId?: string | null;
  onCompletePick?: () => void;
  recording: boolean;
  acksSent: number;
  lastFrameUrl?: string;
  lastFrameData?: string;
  onToggleWS: () => void;
  onToggleRecord: () => void;
  onViewportInput: (action: 'click' | 'fill', x: number, y: number, text?: string) => void;
}

function summarizeTarget(target?: Target): string {
  if (!target?.primary) return 'none';
  const p = target.primary;
  if (p.by === 'role') {
    return `role=${p.role ?? 'element'} name="${p.name ?? ''}"`;
  }
  return `${p.by}="${p.value ?? ''}"`;
}

export function WorkspaceView({
  specPath,
  spec,
  onChangeSpec,
  onSaveSpec,
  saving,
  wsStatus,
  reconnectAttempt = 0,
  reconnectedNotice = null,
  iframeNotice = null,
  onDismissIframeNotice,
  pickStepId = null,
  onCompletePick,
  recording,
  acksSent,
  lastFrameUrl,
  lastFrameData,
  onToggleWS,
  onToggleRecord,
  onViewportInput,
}: WorkspaceViewProps) {
  const [editorMode, setEditorMode] = useState<'intent' | 'json'>('intent');
  const [selectedStepIdx, setSelectedStepIdx] = useState(0);
  const [jsonText, setJsonText] = useState(() => JSON.stringify(spec, null, 2));
  const [jsonErr, setJsonErr] = useState<string | null>(null);
  const [newAC, setNewAC] = useState('');

  const [assertMode, setAssertMode] = useState<AssertionMode>('hard');
  const [assertKind, setAssertKind] = useState('text_equals');
  const [assertExpected, setAssertExpected] = useState('$19.20');
  const [assertTargetValue, setAssertTargetValue] = useState('cart-total');
  const [fillText, setFillText] = useState('SAVE20');

  const validationErrors: ValidationError[] = validateSpec(spec);

  const syncJSONFromSpec = (next: TestSpec) => {
    onChangeSpec(next);
    setJsonText(JSON.stringify(next, null, 2));
    setJsonErr(null);
  };

  const switchEditorMode = (nextMode: 'intent' | 'json') => {
    if (nextMode === 'json') {
      setJsonText(JSON.stringify(spec, null, 2));
      setJsonErr(null);
      setEditorMode('json');
      return;
    }
    try {
      const parsed = JSON.parse(jsonText) as TestSpec;
      const errs = validateSpec(parsed);
      if (errs.length > 0) {
        setJsonErr(`${errs[0].path}: ${errs[0].message}`);
        return;
      }
      onChangeSpec(parsed);
      setJsonErr(null);
      setEditorMode('intent');
    } catch (err) {
      setJsonErr(err instanceof Error ? err.message : 'Invalid JSON');
    }
  };

  const handleJSONChange = (raw: string) => {
    setJsonText(raw);
    try {
      const parsed = JSON.parse(raw) as TestSpec;
      const errs = validateSpec(parsed);
      if (errs.length > 0) {
        setJsonErr(`${errs[0].path}: ${errs[0].message}`);
      } else {
        setJsonErr(null);
        onChangeSpec(parsed);
      }
    } catch (err) {
      setJsonErr(err instanceof Error ? err.message : 'Invalid JSON');
    }
  };

  const updateStepIntent = (idx: number, intent: string) => {
    const nextSteps = spec.steps.map((st, i) => (i === idx ? { ...st, intent } : st));
    syncJSONFromSpec({ ...spec, steps: nextSteps });
  };

  const addStep = () => {
    const order = spec.steps.length + 1;
    const nextStep: Step = {
      id: `step_${order}`,
      order,
      intent: 'Describe user intent in plain English',
      driverTarget: spec.driver === 'desktop' ? 'desktop' : 'web',
      action: 'click',
      target: { primary: { by: 'testid', value: 'target-element' } },
      assertions: [],
    };
    syncJSONFromSpec({ ...spec, steps: [...spec.steps, nextStep] });
    setSelectedStepIdx(spec.steps.length);
  };

  const addACRef = () => {
    const trimmed = newAC.trim();
    if (!trimmed) return;
    const existing = spec.metadata?.acRefs ?? [];
    if (existing.includes(trimmed)) {
      setNewAC('');
      return;
    }
    syncJSONFromSpec({
      ...spec,
      metadata: { ...spec.metadata, acRefs: [...existing, trimmed] },
    });
    setNewAC('');
  };

  const removeACRef = (ref: string) => {
    const existing = spec.metadata?.acRefs ?? [];
    syncJSONFromSpec({
      ...spec,
      metadata: { ...spec.metadata, acRefs: existing.filter((x) => x !== ref) },
    });
  };

  const attachAssertion = () => {
    const targetStep = spec.steps[selectedStepIdx] ?? spec.steps[0];
    if (!targetStep) return;
    const assertionCount = (targetStep.assertions?.length ?? 0) + 1;
    const newAssertion: Assertion = {
      id: `${targetStep.id}_assert_${assertionCount}`,
      mode: assertMode,
      kind: assertKind,
      expected: assertKind === 'console_zero_errors' ? true : assertExpected,
      ...(assertTargetValue.trim()
        ? { target: { primary: { by: 'testid', value: assertTargetValue.trim() } } }
        : {}),
      ...(assertMode === 'soft' ? { confidenceThreshold: 0.85 } : {}),
    };
    const nextSteps = spec.steps.map((st, idx) =>
      idx === selectedStepIdx ? { ...st, assertions: [...(st.assertions ?? []), newAssertion] } : st,
    );
    syncJSONFromSpec({ ...spec, steps: nextSteps });
  };

  const handleViewportClick = (e: React.MouseEvent<HTMLDivElement>) => {
    const rect = e.currentTarget.getBoundingClientRect();
    const x = Math.round(e.clientX - rect.left);
    const y = Math.round(e.clientY - rect.top);
    onViewportInput('click', x, y);
  };

  const wsButtonLabel =
    wsStatus === 'connected'
      ? 'Disconnect Stream'
      : wsStatus === 'reconnecting'
        ? 'Cancel Reconnect'
        : 'Connect Stream';

  return (
    <div className="split-workbench">
      <section className="pane" aria-label="Intent and JSON Editor">
        <div className="pane-header">
          <h2 className="pane-title">{spec.title || specPath}</h2>
          <div style={{ display: 'flex', gap: 8, alignItems: 'center' }}>
            <div className="segmented" role="group" aria-label="Editor view mode">
              <button
                type="button"
                aria-pressed={editorMode === 'intent'}
                onClick={() => switchEditorMode('intent')}
              >
                Plain-English Steps
              </button>
              <button
                type="button"
                aria-pressed={editorMode === 'json'}
                onClick={() => switchEditorMode('json')}
              >
                JSON
              </button>
            </div>
            <button
              type="button"
              className="btn-secondary"
              disabled={saving || validationErrors.length > 0 || jsonErr !== null}
              onClick={() => onSaveSpec(spec)}
            >
              {saving ? 'Saving...' : 'Save Spec'}
            </button>
          </div>
        </div>

        <div className="pane-body">
          <div className="ac-strip">
            <span style={{ color: 'var(--text-muted)', fontWeight: 600 }}>Linked AC:</span>
            {(spec.metadata?.acRefs ?? []).map((ref) => (
              <span key={ref} className="ac-tag">
                <span>{ref}</span>
                <button type="button" aria-label={`Remove ${ref}`} onClick={() => removeACRef(ref)}>
                  ×
                </button>
              </span>
            ))}
            <input
              className="input-compact"
              style={{ width: 130, height: 28 }}
              value={newAC}
              onChange={(e) => setNewAC(e.target.value)}
              placeholder="PAY-142#AC-2"
              aria-label="Add acceptance criterion reference"
            />
            <button type="button" className="btn-secondary" style={{ height: 28 }} onClick={addACRef}>
              + Link AC
            </button>
          </div>

          {validationErrors.length > 0 && (
            <div className="notice-bar error" role="alert">
              <span>
                {formatErrorWithGuidance(`ASY-SCHEMA-001: ${validationErrors[0].path} — ${validationErrors[0].message}`)}
              </span>
            </div>
          )}
          {jsonErr && (
            <div className="notice-bar error" role="alert">
              <span>JSON Error: {jsonErr}</span>
            </div>
          )}

          {editorMode === 'intent' ? (
            <div className="step-list">
              {spec.steps.map((st, idx) => {
                const isSelected = idx === selectedStepIdx || st.id === pickStepId;
                return (
                  <div key={st.id} className={`step-row ${isSelected ? 'selected' : ''}`}>
                    <div className="step-head">
                      <button
                        type="button"
                        className="step-row-select tabular"
                        aria-pressed={isSelected}
                        aria-label={`Select step ${st.order} (${st.id})`}
                        onClick={() => setSelectedStepIdx(idx)}
                      >
                        [{st.order}] {st.id}
                      </button>
                      <input
                        className="step-intent-input"
                        value={st.intent}
                        onFocus={() => setSelectedStepIdx(idx)}
                        onChange={(e) => updateStepIntent(idx, e.target.value)}
                        aria-label={`Intent for ${st.id}`}
                      />
                    </div>
                    <div className="step-meta">
                      <span>
                        action=<strong>{st.action}</strong>
                      </span>
                      <span>
                        target=<span className="mono">{summarizeTarget(st.target)}</span>
                      </span>
                      {st.target?.fallbacks && st.target.fallbacks.length > 0 && (
                        <span className="tabular">+{st.target.fallbacks.length} fallback(s)</span>
                      )}
                      {st.input?.isSecret && <span>input=MASKED</span>}
                    </div>
                    {st.assertions && st.assertions.length > 0 && (
                      <div className="assertion-list">
                        {st.assertions.map((a) => (
                          <div key={a.id} className="assertion-item">
                            <span>
                              <span className={`mode-badge ${a.mode}`}>
                                {a.mode === 'hard' ? 'HARD ($0)' : 'SOFT (AI)'}
                              </span>{' '}
                              {a.kind} {a.expected !== undefined ? `= ${String(a.expected)}` : ''}
                            </span>
                            {a.acClauseId && <span style={{ color: 'var(--text-muted)' }}>{a.acClauseId}</span>}
                          </div>
                        ))}
                      </div>
                    )}
                  </div>
                );
              })}
              <div>
                <button type="button" className="btn-secondary" onClick={addStep}>
                  + Add Step
                </button>
              </div>
            </div>
          ) : (
            <textarea
              className="json-editor"
              value={jsonText}
              onChange={(e) => handleJSONChange(e.target.value)}
              aria-label="Raw assay.test.v1 JSON editor"
              spellCheck={false}
            />
          )}
        </div>
      </section>

      <section className="pane" aria-label="Live Pair-Browsing Viewport">
        <div className="pane-header">
          <h2 className="pane-title">Live Viewport ({wsStatus})</h2>
          <div style={{ display: 'flex', gap: 8, alignItems: 'center' }}>
            <span className="tabular" style={{ fontSize: 'var(--text-sm)', color: 'var(--text-muted)' }}>
              pacing: ack {acksSent}
            </span>
            <button type="button" className="btn-secondary" onClick={onToggleWS}>
              {wsButtonLabel}
            </button>
            <button type="button" className="btn-primary" onClick={onToggleRecord}>
              {recording ? 'Stop Recording' : 'Record Steps'}
            </button>
          </div>
        </div>

        <div className="pane-body">
          {wsStatus === 'reconnecting' && (
            <div className="notice-bar" role="status" aria-live="polite" data-testid="ws-reconnect-banner">
              <span>
                Stream reconnecting (attempt {reconnectAttempt}) — {spec.steps.length} recorded step(s) preserved.
              </span>
            </div>
          )}

          {reconnectedNotice && wsStatus === 'connected' && (
            <div className="notice-bar success" role="status" aria-live="polite">
              <span>{reconnectedNotice}</span>
            </div>
          )}

          {pickStepId && (
            <div className="lead-banner" role="status" aria-live="polite" style={{ marginBottom: 10 }}>
              <div style={{ display: 'flex', justifyContent: 'space-between', alignItems: 'center', gap: 8 }}>
                <span>
                  Pick Element Takeover active for <strong>{pickStepId}</strong>: click target control in the Live
                  Viewport or adjust step locator.
                </span>
                {onCompletePick && (
                  <button type="button" className="btn-secondary" onClick={onCompletePick}>
                    Done Picking
                  </button>
                )}
              </div>
            </div>
          )}

          {iframeNotice && (
            <div className="lead-banner" role="status" aria-live="polite" style={{ marginBottom: 10 }}>
              <div style={{ display: 'flex', justifyContent: 'space-between', alignItems: 'center', gap: 8 }}>
                <span>Cross-Origin Iframe Blocked Inspection: {iframeNotice}</span>
                {onDismissIframeNotice && (
                  <button type="button" className="btn-secondary" onClick={onDismissIframeNotice}>
                    Dismiss
                  </button>
                )}
              </div>
            </div>
          )}

          <div
            className="viewport-frame"
            onClick={handleViewportClick}
            role="button"
            tabIndex={0}
            aria-label="Live browser stream viewport"
            onKeyDown={(e) => {
              if (e.key === 'Enter' || e.key === ' ') {
                e.preventDefault();
                onViewportInput('click', 150, 220);
              }
            }}
          >
            <div className="viewport-overlay">
              <span className="mono">{lastFrameUrl || 'ws://127.0.0.1/ws/studio/stream'}</span>
              <span>{recording ? 'Recording out-of-band' : 'Paused'}</span>
            </div>
            <div className="viewport-stage">
              {lastFrameData ? (
                <img src={`data:image/jpeg;base64,${lastFrameData}`} alt="Live browser viewport frame" />
              ) : (
                <>
                  <p style={{ margin: 0, fontWeight: 600 }}>Authenticated Loopback Proxy Stage</p>
                  <p style={{ margin: 0, fontSize: 'var(--text-sm)', color: '#cbd5e1', maxWidth: 420 }}>
                    Click this viewport to dispatch a pointer event through /ws/studio/stream and correlate against
                    snapshot -i -c --json into durable ADR-004 locators.
                  </p>
                </>
              )}
            </div>
          </div>

          <details className="iframe-guidance" data-testid="cross-origin-iframe-guidance">
            <summary>Cross-Origin Iframe Guidance (PRD §11.2)</summary>
            <p className="iframe-guidance-intro">
              Browser security isolates third-party cross-origin iframes from out-of-band AX tree inspection
              (including payment widgets and embedded SSO frames). Use one of these Assay patterns instead of brittle
              iframe selectors:
            </p>
            <ul className="iframe-guidance-list">
              <li>
                <strong>Third-party payment / captcha widgets:</strong> configure{' '}
                <code>environment.networkMocks</code> to deterministically stub widget calls in staging.
              </li>
              <li>
                <strong>External IdP / SSO widgets:</strong> supply a pre-authenticated{' '}
                <code>authStatePath</code> (<code>--auth-state</code>) stored behind your egress firewall.
              </li>
              <li>
                <strong>Rendered widget visual verification:</strong> attach a <code>soft</code> (
                <code>visual_judge</code>) assertion to verify layout visually without DOM injection.
              </li>
            </ul>
          </details>

          <div style={{ display: 'flex', gap: 8, marginTop: 10 }}>
            <input
              className="input-compact"
              style={{ flex: 1 }}
              value={fillText}
              onChange={(e) => setFillText(e.target.value)}
              placeholder="Input value for recorded fill step"
              aria-label="Input text to send over stream"
            />
            <button
              type="button"
              className="btn-secondary"
              onClick={() => onViewportInput('fill', 100, 115, fillText)}
            >
              Send Fill Input
            </button>
          </div>

          <div className="assertion-picker">
            <h3>
              Attach Assertion to Step {spec.steps[selectedStepIdx]?.order ?? 1}
            </h3>
            <div className="picker-grid">
              <div>
                <span id="assertion-mode-label" className="field-label">
                  Assertion Mode
                </span>
                <div className="segmented" role="group" aria-labelledby="assertion-mode-label">
                  <button
                    type="button"
                    aria-pressed={assertMode === 'hard'}
                    onClick={() => setAssertMode('hard')}
                  >
                    Hard ($0 LLM)
                  </button>
                  <button
                    type="button"
                    aria-pressed={assertMode === 'soft'}
                    onClick={() => setAssertMode('soft')}
                  >
                    Soft (AI-Judged)
                  </button>
                </div>
              </div>

              <div>
                <label htmlFor="assert-kind" style={{ display: 'block', fontSize: 'var(--text-sm)', marginBottom: 4 }}>
                  Condition Kind
                </label>
                <select
                  id="assert-kind"
                  className="select-compact"
                  style={{ width: '100%' }}
                  value={assertKind}
                  onChange={(e) => setAssertKind(e.target.value)}
                >
                  <option value="text_equals">text_equals</option>
                  <option value="text_contains">text_contains</option>
                  <option value="visible">visible</option>
                  <option value="url_matches">url_matches</option>
                  <option value="network_status">network_status</option>
                  <option value="console_zero_errors">console_zero_errors</option>
                  <option value="visual_judge">visual_judge (soft)</option>
                </select>
              </div>

              <div>
                <label htmlFor="assert-target" style={{ display: 'block', fontSize: 'var(--text-sm)', marginBottom: 4 }}>
                  Target testid
                </label>
                <input
                  id="assert-target"
                  className="input-compact"
                  style={{ width: '100%' }}
                  value={assertTargetValue}
                  onChange={(e) => setAssertTargetValue(e.target.value)}
                />
              </div>

              <div>
                <label htmlFor="assert-expected" style={{ display: 'block', fontSize: 'var(--text-sm)', marginBottom: 4 }}>
                  Expected Outcome
                </label>
                <input
                  id="assert-expected"
                  className="input-compact"
                  style={{ width: '100%' }}
                  value={assertExpected}
                  onChange={(e) => setAssertExpected(e.target.value)}
                />
              </div>
            </div>
            <div style={{ marginTop: 10 }}>
              <button type="button" className="btn-primary" onClick={attachAssertion}>
                Add Assertion to Step
              </button>
            </div>
          </div>
        </div>
      </section>
    </div>
  );
}
