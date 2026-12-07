import { useEffect, useMemo, useState } from 'react';
import { APIError, exploreSite, generateSpec, saveSpecFile } from '../lib/api';
import { formatErrorWithGuidance } from '../lib/errorCatalog';
import { validateSpec } from '../lib/validateSpec';
import type {
  ACItem,
  ExploreResponse,
  GenerateResponse,
  ImageAttachment,
  Locator,
  LocatorStrategy,
  TestOutline,
  TestSpec,
} from '../types/assay';

const MAX_DESIGN_IMAGES = 4;
const MAX_IMAGE_BYTES = 4 * 1024 * 1024;
const ALLOWED_IMAGE_MIME = new Set(['image/png', 'image/jpeg', 'image/webp']);

function readFileAsBase64(file: File): Promise<string> {
  return new Promise((resolve, reject) => {
    const reader = new FileReader();
    reader.onload = () => {
      const res = typeof reader.result === 'string' ? reader.result : '';
      const comma = res.indexOf(',');
      if (comma < 0) {
        reject(new Error(`Failed to encode ${file.name}`));
        return;
      }
      resolve(res.slice(comma + 1));
    };
    reader.onerror = () => reject(new Error(`Failed to read ${file.name}`));
    reader.readAsDataURL(file);
  });
}

type SourceMode = 'ac_text' | 'pr_diff' | 'story_json' | 'explore';
type PreviewMode = 'plain' | 'json';

interface GenerateWizardViewProps {
  defaultBaseUrl?: string;
  initialAcText?: string;
  initialStoryId?: string;
  onOpenCompiledSpec: (path: string, spec: TestSpec, noticeText: string) => void;
  onStartViewportPick?: (path: string, spec: TestSpec, stepId: string) => void;
}

const EPHEMERAL_REF_RE = /^@(?:snap:)?e\d+$/i;

function formatLocator(loc?: Locator): string {
  if (!loc) return 'none';
  if (loc.by === 'role') {
    return loc.name ? `role=${loc.role}[name=${JSON.stringify(loc.name)}]` : `role=${loc.role}`;
  }
  return `${loc.by}=${loc.value ?? ''}`;
}

export function GenerateWizardView({
  defaultBaseUrl = '',
  initialAcText,
  initialStoryId,
  onOpenCompiledSpec,
  onStartViewportPick,
}: GenerateWizardViewProps) {
  const [sourceMode, setSourceMode] = useState<SourceMode>('ac_text');
  const [storyId, setStoryId] = useState(initialStoryId ?? '');
  const [targetUrl, setTargetUrl] = useState(defaultBaseUrl);
  const [savePath, setSavePath] = useState('tests/generated-ac.assay.json');
  const [inputText, setInputText] = useState(
    initialAcText || 'AC-1: Valid 20% promo updates cart total\nAC-2: Invalid promo displays inline error',
  );

  useEffect(() => {
    if (initialAcText) {
      setInputText(initialAcText);
    }
    if (initialStoryId !== undefined) {
      setStoryId(initialStoryId);
    }
  }, [initialAcText, initialStoryId]);

  const [acs, setAcs] = useState<ACItem[]>([]);
  const [outlines, setOutlines] = useState<TestOutline[]>([]);
  const [selectedAcIds, setSelectedAcIds] = useState<string[]>([]);
  const [draftMeta, setDraftMeta] = useState<{
    plannerSource: string;
    provider?: string;
    model?: string;
    costUsd: number;
  } | null>(null);

  const [compiledResult, setCompiledResult] = useState<GenerateResponse | null>(null);
  const [pickingStepId, setPickingStepId] = useState<string | null>(null);
  const [pickBy, setPickBy] = useState<LocatorStrategy>('testid');
  const [pickValue, setPickValue] = useState('');
  const [pickRole, setPickRole] = useState('button');
  const [pickName, setPickName] = useState('');
  const [pickError, setPickError] = useState<string | null>(null);
  const [pickNotice, setPickNotice] = useState<string | null>(null);
  const [exploreDomains, setExploreDomains] = useState(() => {
    try {
      if (defaultBaseUrl) {
        return new URL(defaultBaseUrl).hostname;
      }
    } catch {
      // ignore invalid default URL
    }
    return '';
  });
  const [exploreMaxSteps, setExploreMaxSteps] = useState('15');
  const [exploreMaxDepth, setExploreMaxDepth] = useState('3');
  const [exploreResult, setExploreResult] = useState<ExploreResponse | null>(null);
  const [attachedImages, setAttachedImages] = useState<ImageAttachment[]>([]);
  const [figmaUrl, setFigmaUrl] = useState('');
  const [previewMode, setPreviewMode] = useState<PreviewMode>('plain');
  const [busyMode, setBusyMode] = useState<'draft' | 'compile' | 'save' | 'explore' | null>(null);
  const [errorMsg, setErrorMsg] = useState<string | null>(null);

  const handleImageSelect = async (files: FileList | null) => {
    if (!files || files.length === 0) return;
    setErrorMsg(null);
    const next: ImageAttachment[] = [...attachedImages];
    for (const file of Array.from(files)) {
      if (next.length >= MAX_DESIGN_IMAGES) {
        setErrorMsg(`Maximum ${MAX_DESIGN_IMAGES} design images allowed per request.`);
        break;
      }
      const mime = file.type === 'image/jpg' ? 'image/jpeg' : file.type.toLowerCase();
      if (!ALLOWED_IMAGE_MIME.has(mime)) {
        setErrorMsg(`Unsupported image type "${file.type || 'unknown'}" for ${file.name}. Use PNG, JPEG, or WebP.`);
        continue;
      }
      if (file.size <= 0 || file.size > MAX_IMAGE_BYTES) {
        setErrorMsg(`Image ${file.name} exceeds 4 MiB size limit.`);
        continue;
      }
      try {
        const data = await readFileAsBase64(file);
        next.push({ label: file.name, mediaType: mime, data });
      } catch (err) {
        setErrorMsg(err instanceof Error ? err.message : `Failed to load ${file.name}`);
      }
    }
    setAttachedImages(next);
  };

  const removeAttachedImage = (idx: number) => {
    setAttachedImages((prev) => prev.filter((_, i) => i !== idx));
  };

  const validationErrors = useMemo(() => {
    if (!compiledResult?.spec) return [];
    return validateSpec(compiledResult.spec);
  }, [compiledResult]);

  const buildPayload = (draftOnly: boolean) => {
    const trimmedStory = storyId.trim();
    const trimmedUrl = targetUrl.trim();
    const trimmedFigma = figmaUrl.trim();
    const imagesPayload = attachedImages.length > 0 ? attachedImages : undefined;
    const figmaUrlsPayload = trimmedFigma ? [trimmedFigma] : undefined;
    if (sourceMode === 'pr_diff') {
      return {
        prDiff: inputText,
        storyId: trimmedStory || undefined,
        sourceKind: sourceMode,
        url: trimmedUrl || undefined,
        draftOnly,
        images: imagesPayload,
        figmaUrls: figmaUrlsPayload,
      };
    }
    return {
      acText: inputText,
      storyId: trimmedStory || undefined,
      sourceKind: sourceMode,
      url: trimmedUrl || undefined,
      draftOnly,
      images: imagesPayload,
      figmaUrls: figmaUrlsPayload,
    };
  };

  const applyResponse = (res: GenerateResponse, updateDraft: boolean) => {
    if (updateDraft) {
      setAcs(res.acs ?? []);
      setOutlines(res.outlines ?? []);
      const allIds = Array.from(
        new Set([
          ...(res.acs ?? []).map((a) => a.id),
          ...(res.outlines ?? []).flatMap((o) => o.acRefs ?? []),
        ]),
      );
      setSelectedAcIds(allIds);
      setDraftMeta({
        plannerSource: res.plannerSource,
        provider: res.provider,
        model: res.model,
        costUsd: res.costUsd ?? 0,
      });
    }
    if (res.spec) {
      setCompiledResult(res);
      if (res.suggestedPath && savePath === 'tests/generated-ac.assay.json') {
        setSavePath(res.suggestedPath);
      }
    }
  };

  const handleDraft = async () => {
    setBusyMode('draft');
    setErrorMsg(null);
    try {
      const res = await generateSpec(buildPayload(true));
      applyResponse(res, true);
      setCompiledResult(null);
      setPickingStepId(null);
      setPickError(null);
      setPickNotice(null);
    } catch (err) {
      const raw =
        err instanceof APIError
          ? `${err.errorCode}: ${err.message}`
          : err instanceof Error
            ? err.message
            : 'Outline drafting failed';
      setErrorMsg(formatErrorWithGuidance(raw));
    } finally {
      setBusyMode(null);
    }
  };

  const handleCompile = async (useExistingOutlines: boolean) => {
    setBusyMode('compile');
    setErrorMsg(null);
    try {
      const base = buildPayload(false);
      const res = await generateSpec({
        ...base,
        allowManualTakeover: true,
        selectedAcIds: useExistingOutlines && selectedAcIds.length > 0 ? selectedAcIds : undefined,
        outlines: useExistingOutlines && outlines.length > 0 ? outlines : undefined,
      });
      applyResponse(res, !useExistingOutlines);
      setPickingStepId(null);
      setPickError(null);
      setPickNotice(null);
    } catch (err) {
      const raw =
        err instanceof APIError
          ? `${err.errorCode}: ${err.message}`
          : err instanceof Error
            ? err.message
            : 'Spec compilation failed';
      setErrorMsg(formatErrorWithGuidance(raw));
    } finally {
      setBusyMode(null);
    }
  };

  const handleSaveAndOpen = async () => {
    if (!compiledResult?.spec) return;
    setBusyMode('save');
    setErrorMsg(null);
    try {
      const cleanPath = savePath.trim() || compiledResult.suggestedPath || 'tests/generated-ac.assay.json';
      await saveSpecFile(cleanPath, JSON.stringify(compiledResult.spec, null, 2));
      onOpenCompiledSpec(
        cleanPath,
        compiledResult.spec,
        `Generated and saved ${cleanPath} (${compiledResult.spec.steps.length} steps)`,
      );
    } catch (err) {
      const raw =
        err instanceof APIError
          ? `${err.errorCode}: ${err.message}`
          : err instanceof Error
            ? err.message
            : 'Failed to save generated spec';
      setErrorMsg(formatErrorWithGuidance(raw));
    } finally {
      setBusyMode(null);
    }
  };

  const handleExplore = async () => {
    setBusyMode('explore');
    setErrorMsg(null);
    try {
      const allowedDomains = exploreDomains
        .split(',')
        .map((s) => s.trim())
        .filter(Boolean);
      const res = await exploreSite({
        startUrl: targetUrl.trim(),
        allowedDomains,
        maxSteps: Number.parseInt(exploreMaxSteps, 10) || 15,
        maxDepth: Number.parseInt(exploreMaxDepth, 10) || 3,
        compileDrafts: true,
      });
      setExploreResult(res);
    } catch (err) {
      const raw =
        err instanceof APIError
          ? `${err.errorCode}: ${err.message}`
          : err instanceof Error
            ? err.message
            : 'Bounded exploration failed';
      setErrorMsg(formatErrorWithGuidance(raw));
    } finally {
      setBusyMode(null);
    }
  };

  const toggleACSelection = (id: string) => {
    setSelectedAcIds((prev) =>
      prev.includes(id) ? prev.filter((item) => item !== id) : [...prev, id],
    );
  };

  const updateOutlineTitle = (idx: number, nextTitle: string) => {
    setOutlines((prev) => prev.map((o, i) => (i === idx ? { ...o, title: nextTitle } : o)));
  };

  const pausedSteps = useMemo(
    () => (compiledResult?.stepMeta ?? []).filter((m) => m.needsManualPick),
    [compiledResult],
  );

  const openPickElement = (stepId: string) => {
    const existingStep = compiledResult?.spec?.steps.find((s) => s.id === stepId);
    const prim = existingStep?.target?.primary;
    setPickingStepId(stepId);
    setPickError(null);
    setPickNotice(null);
    if (prim?.by === 'role') {
      setPickBy('role');
      setPickRole(prim.role || 'button');
      setPickName(prim.name || '');
      setPickValue('');
    } else if (prim?.by) {
      setPickBy(prim.by);
      setPickValue(prim.value || '');
    } else {
      setPickBy('testid');
      setPickValue('');
    }
  };

  const applyManualPick = (stepId: string) => {
    if (!compiledResult?.spec) return;
    setPickError(null);
    const trimmedVal = pickValue.trim();
    const trimmedRole = pickRole.trim();
    const trimmedName = pickName.trim();

    if (pickBy === 'role') {
      if (!trimmedRole || !trimmedName) {
        setPickError(formatErrorWithGuidance('ASY-VAL-001: Accessible role and name are required.'));
        return;
      }
      if (EPHEMERAL_REF_RE.test(trimmedName) || EPHEMERAL_REF_RE.test(trimmedRole)) {
        setPickError(
          formatErrorWithGuidance('ASY-GEN-EPHEMERAL: Ephemeral @eN snapshot references cannot be saved.'),
        );
        return;
      }
    } else {
      if (!trimmedVal) {
        setPickError(formatErrorWithGuidance('ASY-VAL-001: Locator selector value is required.'));
        return;
      }
      if (EPHEMERAL_REF_RE.test(trimmedVal)) {
        setPickError(
          formatErrorWithGuidance('ASY-GEN-EPHEMERAL: Ephemeral @eN snapshot references cannot be saved.'),
        );
        return;
      }
    }

    const nextLocator: Locator =
      pickBy === 'role'
        ? { by: 'role', role: trimmedRole, name: trimmedName, exact: true }
        : { by: pickBy, value: trimmedVal };

    const nextSteps = compiledResult.spec.steps.map((st) =>
      st.id === stepId
        ? {
            ...st,
            target: {
              primary: nextLocator,
              fallbacks: st.target?.fallbacks ?? [],
            },
          }
        : st,
    );
    const nextSpec: TestSpec = {
      ...compiledResult.spec,
      steps: nextSteps,
    };
    const nextMeta = (compiledResult.stepMeta ?? []).map((m) =>
      m.stepId === stepId
        ? {
            ...m,
            source: 'manual-pick',
            confidence: 1.0,
            needsManualPick: false,
            manualPickReason: undefined,
            warning: undefined,
          }
        : m,
    );
    const anyStillPaused = nextMeta.some((m) => m.needsManualPick);
    setCompiledResult({
      ...compiledResult,
      spec: nextSpec,
      specJson: JSON.stringify(nextSpec, null, 2),
      stepMeta: nextMeta,
      compilerSource: anyStillPaused ? compiledResult.compilerSource : 'manual-pick',
    });
    setPickingStepId(null);
    setPickNotice(`Bound durable locator ${formatLocator(nextLocator)} to ${stepId}.`);
  };

  return (
    <div className="generate-grid" aria-label="AC-to-Test Generator Wizard (SCR-02)">
      <section className="pane">
        <div className="pane-header">
          <h2 className="pane-title">AC-to-Test Generator Wizard (SCR-02)</h2>
          <div className="segmented" role="group" aria-label="Generator input source">
            <button
              type="button"
              aria-pressed={sourceMode === 'ac_text'}
              onClick={() => setSourceMode('ac_text')}
            >
              Paste AC / Story
            </button>
            <button
              type="button"
              aria-pressed={sourceMode === 'pr_diff'}
              onClick={() => setSourceMode('pr_diff')}
            >
              PR Diff
            </button>
            <button
              type="button"
              aria-pressed={sourceMode === 'story_json'}
              onClick={() => setSourceMode('story_json')}
            >
              Story JSON
            </button>
            <button
              type="button"
              aria-pressed={sourceMode === 'explore'}
              onClick={() => setSourceMode('explore')}
            >
              Explore URL (PRD-021)
            </button>
          </div>
        </div>

        <div className="pane-body">
          {errorMsg && (
            <div className="notice-bar error" role="alert">
              <span>{errorMsg}</span>
            </div>
          )}

          <div className="generate-meta-row">
            <label className="field">
              <span>Story / Issue ID</span>
              <input
                type="text"
                className="input-compact"
                value={storyId}
                onChange={(e) => setStoryId(e.target.value)}
                placeholder="PAY-142"
              />
            </label>
            <label className="field">
              <span>Target App URL</span>
              <input
                type="text"
                className="input-compact"
                value={targetUrl}
                onChange={(e) => setTargetUrl(e.target.value)}
                placeholder="http://127.0.0.1:4173/checkout"
              />
            </label>
            <label className="field">
              <span>Output Spec Path</span>
              <input
                type="text"
                className="input-compact mono"
                value={savePath}
                onChange={(e) => setSavePath(e.target.value)}
                placeholder="tests/checkout-promo.assay.json"
              />
            </label>
          </div>

          {sourceMode === 'explore' ? (
            <>
              <div className="generate-meta-row">
                <label className="field">
                  <span>Allowed Domains (required, comma-separated)</span>
                  <input
                    type="text"
                    className="input-compact mono"
                    aria-label="Allowed Domains"
                    value={exploreDomains}
                    onChange={(e) => setExploreDomains(e.target.value)}
                    placeholder="staging.example.com, 127.0.0.1"
                  />
                </label>
                <label className="field">
                  <span>Max Steps</span>
                  <input
                    type="number"
                    min={1}
                    max={50}
                    className="input-compact"
                    aria-label="Max Steps"
                    value={exploreMaxSteps}
                    onChange={(e) => setExploreMaxSteps(e.target.value)}
                  />
                </label>
                <label className="field">
                  <span>Max Depth</span>
                  <input
                    type="number"
                    min={1}
                    max={6}
                    className="input-compact"
                    aria-label="Max Depth"
                    value={exploreMaxDepth}
                    onChange={(e) => setExploreMaxDepth(e.target.value)}
                  />
                </label>
              </div>

              <div className="generate-actions">
                <button
                  type="button"
                  className="btn-primary"
                  disabled={busyMode !== null}
                  onClick={() => void handleExplore()}
                >
                  {busyMode === 'explore' ? 'Exploring Read-Only...' : 'Run Bounded Explore'}
                </button>
              </div>
            </>
          ) : (
            <>
              <label className="field">
                <span>
                  {sourceMode === 'pr_diff'
                    ? 'PR Diff Hunk'
                    : sourceMode === 'story_json'
                      ? 'Jira / Linear Story JSON'
                      : 'Acceptance Criteria / User Story'}
                </span>
                <textarea
                  aria-label="Acceptance criteria input"
                  className="generate-textarea mono"
                  rows={6}
                  value={inputText}
                  onChange={(e) => setInputText(e.target.value)}
                />
              </label>

              <label className="field" htmlFor="figma-frame-url">
                <span>Figma Frame URL (optional)</span>
                <input
                  id="figma-frame-url"
                  type="url"
                  className="input-compact mono"
                  value={figmaUrl}
                  onChange={(e) => setFigmaUrl(e.target.value)}
                  placeholder="https://www.figma.com/design/FILE_KEY/App?node-id=12-34"
                />
              </label>

              <label className="field">
                <span>Figma Frames / Design Screenshots (optional, PNG/JPEG/WebP, max 4)</span>
                <input
                  type="file"
                  accept="image/png,image/jpeg,image/webp"
                  multiple
                  aria-label="Attach Figma or design images"
                  onChange={(e) => {
                    void handleImageSelect(e.target.files);
                    e.currentTarget.value = '';
                  }}
                />
              </label>

              {attachedImages.length > 0 && (
                <div className="step-list" aria-label="Attached design images">
                  {attachedImages.map((img, idx) => (
                    <div key={`${img.label ?? 'img'}-${idx}`} className="step-row">
                      <span className="mono">{img.label || `image-${idx + 1}`}</span>
                      <span className="step-meta">{img.mediaType}</span>
                      <button
                        type="button"
                        className="btn-secondary"
                        aria-label={`Remove ${img.label || `image-${idx + 1}`}`}
                        onClick={() => removeAttachedImage(idx)}
                      >
                        Remove
                      </button>
                    </div>
                  ))}
                </div>
              )}

              <div className="generate-actions">
                <button
                  type="button"
                  className="btn-secondary"
                  disabled={busyMode !== null}
                  onClick={() => void handleDraft()}
                >
                  {busyMode === 'draft' ? 'Drafting Outlines...' : 'Draft Outlines (ROLE-01)'}
                </button>
                <button
                  type="button"
                  className="btn-primary"
                  disabled={busyMode !== null}
                  onClick={() => void handleCompile(false)}
                >
                  {busyMode === 'compile' ? 'Compiling...' : 'Draft & Compile'}
                </button>
              </div>
            </>
          )}

          {sourceMode !== 'explore' && outlines.length > 0 && (
            <div className="generate-outlines" aria-label="ROLE-01 Drafted Outlines">
              <div className="pane-subheader">
                <strong>
                  Stage 1 Outlines ({outlines.length}) · ACs parsed ({acs.length})
                </strong>
                {draftMeta && (
                  <span className="step-meta">
                    planner={draftMeta.plannerSource}
                    {draftMeta.model ? ` (${draftMeta.model})` : ''} · cost=${draftMeta.costUsd.toFixed(4)}
                  </span>
                )}
              </div>

              <div className="step-list">
                {outlines.map((outline, idx) => {
                  const primaryAC = outline.acRefs[0] ?? `AC-${idx + 1}`;
                  const checked = outline.acRefs.some((ref) => selectedAcIds.includes(ref));
                  return (
                    <div key={`${primaryAC}-${idx}`} className="step-row generate-outline-row">
                      <label className="generate-check">
                        <input
                          type="checkbox"
                          checked={checked}
                          onChange={() => {
                            outline.acRefs.forEach((ref) => toggleACSelection(ref));
                          }}
                          aria-label={`Select ${primaryAC}`}
                        />
                        <span className="mono">{outline.acRefs.join(', ')}</span>
                      </label>
                      <input
                        type="text"
                        className="input-compact"
                        value={outline.title}
                        onChange={(e) => updateOutlineTitle(idx, e.target.value)}
                        aria-label={`Outline title ${idx + 1}`}
                      />
                      <span className="step-meta">Draft: {outline.steps.length} steps</span>
                    </div>
                  );
                })}
              </div>

              <div className="generate-actions">
                <button
                  type="button"
                  className="btn-primary"
                  disabled={busyMode !== null || selectedAcIds.length === 0}
                  onClick={() => void handleCompile(true)}
                >
                  {busyMode === 'compile' ? 'Compiling Selected...' : 'Compile Selected (ROLE-02)'}
                </button>
              </div>
            </div>
          )}
        </div>
      </section>

      <section className="pane" aria-label="Compiled Spec Inspection">
        <div className="pane-header">
          <h2 className="pane-title">Compiled assay.test.v1 Spec (ADR-004)</h2>
          <div className="segmented">
            <button
              type="button"
              aria-pressed={previewMode === 'plain'}
              onClick={() => setPreviewMode('plain')}
            >
              Plain-English
            </button>
            <button
              type="button"
              aria-pressed={previewMode === 'json'}
              onClick={() => setPreviewMode('json')}
            >
              JSON
            </button>
          </div>
        </div>

        <div className="pane-body">
          {sourceMode === 'explore' ? (
            !exploreResult ? (
              <p style={{ margin: 0, color: 'var(--text-muted)' }}>
                Enter Target App URL and Allowed Domains, then run bounded read-only exploration to discover prioritized E2E candidate specs.
              </p>
            ) : (
              <>
                <div className="generate-summary-strip">
                  <span className="status-label pass">{exploreResult.policyName}</span>
                  <span className="step-meta">
                    steps={exploreResult.stepsTaken}/{exploreResult.maxSteps} · depth≤{exploreResult.maxDepth} · source=
                    {exploreResult.explorerSource} · stop={exploreResult.stopReason}
                  </span>
                  <span className="step-meta">cost=${exploreResult.costUsd.toFixed(4)}</span>
                </div>

                {exploreResult.blockedUrls && exploreResult.blockedUrls.length > 0 && (
                  <div className="notice-bar">
                    <span>Blocked off-domain URLs: {exploreResult.blockedUrls.join(', ')}</span>
                  </div>
                )}

                <div className="step-list" aria-label="Exploratory Candidate Outlines">
                  {exploreResult.candidates.map((cand) => (
                    <div key={cand.id} className="step-row generate-outline-row">
                      <span className="mono">
                        #{cand.rank} {cand.priority.toUpperCase()} ({cand.score})
                      </span>
                      <div>
                        <strong className="mono">{cand.route}</strong> — {cand.title}
                        <div className="step-meta">
                          {cand.rationale} · landmarks={cand.landmarks?.length ?? 0}
                        </div>
                      </div>
                      {cand.spec && (
                        <button
                          type="button"
                          className="btn-primary"
                          onClick={() =>
                            onOpenCompiledSpec(
                              cand.suggestedPath || `tests/${cand.id}.assay.json`,
                              cand.spec!,
                              `Loaded explored candidate ${cand.route} (rank #${cand.rank}) into Workspace`,
                            )
                          }
                        >
                          Open in Workspace
                        </button>
                      )}
                    </div>
                  ))}
                </div>
              </>
            )
          ) : !compiledResult?.spec ? (
            <p style={{ margin: 0, color: 'var(--text-muted)' }}>
              Draft outlines with ROLE-01 or run Draft &amp; Compile to inspect compiled durable ADR-004 locator chains.
            </p>
          ) : (
            <>
              <div className="generate-summary-strip">
                <span className={`status-label ${validationErrors.length === 0 ? 'pass' : 'bug'}`}>
                  {validationErrors.length === 0
                    ? 'schema valid (assay.test.v1)'
                    : `${validationErrors.length} schema error(s)`}
                </span>
                <span className="step-meta">
                  acRefs: {(compiledResult.spec.metadata?.acRefs ?? []).join(', ') || 'none'}
                </span>
                <span className="step-meta">
                  planner={compiledResult.plannerSource} · compiler={compiledResult.compilerSource} · cost=$
                  {compiledResult.costUsd.toFixed(4)}
                </span>
              </div>

              {compiledResult.warnings && compiledResult.warnings.length > 0 && (
                <div className="notice-bar" role="status" aria-live="polite">
                  <span>{compiledResult.warnings.join(' | ')}</span>
                </div>
              )}

              {pickNotice && (
                <div className="notice-bar success" role="status" aria-live="polite">
                  <span>{pickNotice}</span>
                </div>
              )}

              {pausedSteps.length > 0 && (
                <div className="takeover-panel" role="alert" data-testid="pick-element-takeover">
                  <div className="takeover-head">
                    <h3>Pick Element Pause-and-Takeover Required (SRS-003)</h3>
                    <span className="status-label bug">{pausedSteps.length} paused step(s)</span>
                  </div>
                  <p className="takeover-copy">
                    ROLE-02 exhausted 3 compilation attempts on the step(s) below. Pick or bind a durable locator
                    (testid, role, label, placeholder, css, or text) to resume safely without @eN refs.
                  </p>
                  <div className="step-list">
                    {pausedSteps.map((pm) => (
                      <div key={pm.stepId} className="step-row">
                        <div className="takeover-step-head">
                          <span className="mono">
                            <strong>{pm.stepId}</strong> · {pm.attempts ?? 3}/3 attempts
                          </span>
                          <div style={{ display: 'flex', gap: 8 }}>
                            <button
                              type="button"
                              className="btn-primary"
                              onClick={() => openPickElement(pm.stepId)}
                            >
                              Pick Element ({pm.stepId})
                            </button>
                            {onStartViewportPick && (
                              <button
                                type="button"
                                className="btn-secondary"
                                onClick={() =>
                                  onStartViewportPick(
                                    savePath.trim() ||
                                      compiledResult.suggestedPath ||
                                      'tests/generated-ac.assay.json',
                                    compiledResult.spec!,
                                    pm.stepId,
                                  )
                                }
                              >
                                Pick in Live Viewport
                              </button>
                            )}
                          </div>
                        </div>
                        <div className="step-meta">{pm.manualPickReason || pm.warning}</div>

                        {pickingStepId === pm.stepId && (
                          <div className="takeover-form" aria-label={`Pick Element form for ${pm.stepId}`}>
                            {pickError && (
                              <div className="notice-bar error" role="alert">
                                <span>{pickError}</span>
                              </div>
                            )}
                            <div className="picker-grid">
                              <label className="field">
                                <span>Locator Strategy</span>
                                <select
                                  className="select-compact"
                                  aria-label={`Locator Strategy for ${pm.stepId}`}
                                  value={pickBy}
                                  onChange={(e) => setPickBy(e.target.value as LocatorStrategy)}
                                >
                                  <option value="testid">testid</option>
                                  <option value="role">role + accessible name</option>
                                  <option value="label">label</option>
                                  <option value="placeholder">placeholder</option>
                                  <option value="css">css</option>
                                  <option value="text">text</option>
                                </select>
                              </label>
                              {pickBy === 'role' ? (
                                <>
                                  <label className="field">
                                    <span>Accessible Role</span>
                                    <input
                                      type="text"
                                      className="input-compact mono"
                                      aria-label="Picked Accessible Role"
                                      value={pickRole}
                                      onChange={(e) => setPickRole(e.target.value)}
                                      placeholder="button"
                                    />
                                  </label>
                                  <label className="field">
                                    <span>Accessible Name</span>
                                    <input
                                      type="text"
                                      className="input-compact"
                                      aria-label="Picked Accessible Name"
                                      value={pickName}
                                      onChange={(e) => setPickName(e.target.value)}
                                      placeholder="Save"
                                    />
                                  </label>
                                </>
                              ) : (
                                <label className="field">
                                  <span>Durable Selector Value</span>
                                  <input
                                    type="text"
                                    className="input-compact mono"
                                    aria-label="Picked Locator Value"
                                    value={pickValue}
                                    onChange={(e) => setPickValue(e.target.value)}
                                    placeholder="save-changes-btn"
                                  />
                                </label>
                              )}
                            </div>
                            <div className="generate-actions" style={{ marginTop: 8 }}>
                              <button
                                type="button"
                                className="btn-primary"
                                onClick={() => applyManualPick(pm.stepId)}
                              >
                                Apply Locator &amp; Resume
                              </button>
                              <button
                                type="button"
                                className="btn-secondary"
                                onClick={() => {
                                  setPickingStepId(null);
                                  setPickError(null);
                                }}
                              >
                                Cancel
                              </button>
                            </div>
                          </div>
                        )}
                      </div>
                    ))}
                  </div>
                </div>
              )}

              {previewMode === 'plain' ? (
                <div className="locator-table-wrap">
                  <table className="locator-table" aria-label="Compiled locator chain">
                    <thead>
                      <tr>
                        <th scope="col">Step</th>
                        <th scope="col">Intent</th>
                        <th scope="col">Action</th>
                        <th scope="col">Primary Locator</th>
                        <th scope="col">Fallbacks</th>
                      </tr>
                    </thead>
                    <tbody>
                      {compiledResult.spec.steps.map((st) => (
                        <tr key={st.id}>
                          <td className="mono">{st.id}</td>
                          <td>{st.intent}</td>
                          <td className="mono">{st.action}</td>
                          <td className="mono">
                            {st.input?.url ? `url=${st.input.url}` : formatLocator(st.target?.primary)}
                          </td>
                          <td className="mono">
                            {st.target?.fallbacks?.length
                              ? st.target.fallbacks.map((f) => formatLocator(f)).join(' -> ')
                              : '—'}
                          </td>
                        </tr>
                      ))}
                    </tbody>
                  </table>
                </div>
              ) : (
                <pre className="diff-view" aria-label="Compiled assay.test.v1 JSON">
                  {compiledResult.specJson || JSON.stringify(compiledResult.spec, null, 2)}
                </pre>
              )}

              <div className="generate-actions">
                <button
                  type="button"
                  className="btn-primary"
                  disabled={busyMode !== null || validationErrors.length > 0}
                  onClick={() => void handleSaveAndOpen()}
                >
                  {busyMode === 'save' ? 'Saving...' : 'Save & Open in Workspace'}
                </button>
                <button
                  type="button"
                  className="btn-secondary"
                  onClick={() =>
                    onOpenCompiledSpec(
                      savePath.trim() || compiledResult.suggestedPath || 'tests/generated-ac.assay.json',
                      compiledResult.spec!,
                      `Loaded generated draft ${compiledResult.spec!.id} into Workspace (unsaved)`,
                    )
                  }
                >
                  Load in Workspace
                </button>
              </div>
            </>
          )}
        </div>
      </section>
    </div>
  );
}
