import { useEffect, useMemo, useState } from 'react';
import { APIError, generateSpec, saveSpecFile } from '../lib/api';
import { validateSpec } from '../lib/validateSpec';
import type {
  ACItem,
  GenerateResponse,
  ImageAttachment,
  Locator,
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

type SourceMode = 'ac_text' | 'pr_diff' | 'story_json';
type PreviewMode = 'plain' | 'json';

interface GenerateWizardViewProps {
  defaultBaseUrl?: string;
  initialAcText?: string;
  initialStoryId?: string;
  onOpenCompiledSpec: (path: string, spec: TestSpec, noticeText: string) => void;
}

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
  const [attachedImages, setAttachedImages] = useState<ImageAttachment[]>([]);
  const [previewMode, setPreviewMode] = useState<PreviewMode>('plain');
  const [busyMode, setBusyMode] = useState<'draft' | 'compile' | 'save' | null>(null);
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
    const imagesPayload = attachedImages.length > 0 ? attachedImages : undefined;
    if (sourceMode === 'pr_diff') {
      return {
        prDiff: inputText,
        storyId: trimmedStory || undefined,
        sourceKind: sourceMode,
        url: trimmedUrl || undefined,
        draftOnly,
        images: imagesPayload,
      };
    }
    return {
      acText: inputText,
      storyId: trimmedStory || undefined,
      sourceKind: sourceMode,
      url: trimmedUrl || undefined,
      draftOnly,
      images: imagesPayload,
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
    } catch (err) {
      const msg =
        err instanceof APIError
          ? `${err.errorCode}: ${err.message}`
          : err instanceof Error
            ? err.message
            : 'Outline drafting failed';
      setErrorMsg(msg);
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
        selectedAcIds: useExistingOutlines && selectedAcIds.length > 0 ? selectedAcIds : undefined,
        outlines: useExistingOutlines && outlines.length > 0 ? outlines : undefined,
      });
      applyResponse(res, !useExistingOutlines);
    } catch (err) {
      const msg =
        err instanceof APIError
          ? `${err.errorCode}: ${err.message}`
          : err instanceof Error
            ? err.message
            : 'Spec compilation failed';
      setErrorMsg(msg);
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
      const msg =
        err instanceof APIError
          ? `${err.errorCode}: ${err.message}`
          : err instanceof Error
            ? err.message
            : 'Failed to save generated spec';
      setErrorMsg(msg);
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

  return (
    <div className="generate-grid" aria-label="AC-to-Test Generator Wizard (SCR-02)">
      <section className="pane">
        <div className="pane-header">
          <h2 className="pane-title">AC-to-Test Generator Wizard (SCR-02)</h2>
          <div className="segmented" role="tablist" aria-label="Generator input source">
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

          {outlines.length > 0 && (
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
          {!compiledResult?.spec ? (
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
                <div className="notice-bar">
                  <span>{compiledResult.warnings.join(' | ')}</span>
                </div>
              )}

              {previewMode === 'plain' ? (
                <div className="locator-table-wrap">
                  <table className="locator-table">
                    <thead>
                      <tr>
                        <th>Step</th>
                        <th>Intent</th>
                        <th>Action</th>
                        <th>Primary Locator</th>
                        <th>Fallbacks</th>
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
