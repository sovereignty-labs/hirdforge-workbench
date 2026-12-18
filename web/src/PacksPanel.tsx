import { useCallback, useEffect, useMemo, useRef, useState, type FormEvent } from "react";
import {
  deleteUserPack,
  importPackManifest,
  installPackAutomation,
  listPacks,
  validatePackManifest,
  type LoadedPack,
  type PackAutomationPreset,
  type PackLoadWarning,
  type PackLoopPreset,
  type PackManifest,
  type PackSource,
} from "./packsApi";
import { importThemePackJSON } from "./theme";

type SourceFilter = "all" | PackSource;

const SOURCE_FILTERS: { value: SourceFilter; label: string }[] = [
  { value: "all", label: "All" },
  { value: "builtin", label: "Built-in" },
  { value: "user", label: "User" },
  { value: "project", label: "Project" },
];

interface NormalizedThemeItem {
  id: string;
  name: string;
  payload: Record<string, unknown> | null;
}

interface NormalizedSkillItem {
  name: string;
  command: string;
  description?: string;
  content?: string;
  file?: string;
}

function errorMessage(err: unknown): string {
  return err instanceof Error ? err.message : String(err);
}

function isPlainObject(v: unknown): v is Record<string, unknown> {
  return typeof v === "object" && v !== null && !Array.isArray(v);
}

function safeHttpHref(raw: string | undefined): string | null {
  if (!raw) return null;
  const trimmed = raw.trim();
  if (!trimmed) return null;
  try {
    const u = new URL(trimmed);
    if (u.protocol === "http:" || u.protocol === "https:") {
      return u.toString();
    }
  } catch {
    return null;
  }
  return null;
}

function sourcePillClass(source: PackSource): string {
  switch (source) {
    case "project":
      return "pill pill-live";
    case "user":
    case "builtin":
    default:
      return "pill pill-muted";
  }
}

function warningPillClass(kind: string): string {
  if (kind === "invalid" || kind === "unreadable") {
    return "pill pill-crit";
  }
  return "pill pill-muted";
}

function formatLoopReviewer(loop: PackLoopPreset): string | null {
  const harness = loop.review_harness?.trim();
  const model = loop.review_model?.trim();
  if (harness && model) return `${harness}/${model}`;
  if (model) return model;
  if (harness) return harness;
  return null;
}

function extractPackThemes(pack: LoadedPack): NormalizedThemeItem[] {
  const manifestThemes = pack.manifest.themes ?? [];
  const resolvedThemes = pack.resolved_themes ?? [];
  const count = Math.max(manifestThemes.length, resolvedThemes.length);
  const out: NormalizedThemeItem[] = [];
  for (let i = 0; i < count; i += 1) {
    const entry = manifestThemes[i];
    const resolved = resolvedThemes[i];
    const payload =
      isPlainObject(resolved) && isPlainObject(resolved.data)
        ? resolved.data
        : isPlainObject(resolved)
          ? resolved
          : isPlainObject(entry?.inline)
            ? entry.inline
            : null;
    const id =
      entry?.id ??
      (typeof payload?.id === "string" && payload.id ? payload.id : undefined) ??
      (typeof resolved?.id === "string" && resolved.id ? resolved.id : undefined) ??
      `theme-${i}`;
    const name =
      (typeof payload?.name === "string" && payload.name.trim()
        ? payload.name.trim()
        : undefined) ??
      (typeof resolved?.name === "string" && resolved.name.trim()
        ? resolved.name.trim()
        : undefined) ??
      id;
    out.push({ id, name, payload });
  }
  return out;
}

function extractPackSkills(pack: LoadedPack): NormalizedSkillItem[] {
  if (pack.resolved_skills && pack.resolved_skills.length > 0) {
    return pack.resolved_skills;
  }
  return pack.manifest.skills ?? [];
}

function renderAutomationPreview(auto: PackAutomationPreset) {
  const cfg = isPlainObject(auto.action_config) ? auto.action_config : undefined;
  const wrapStyle = { whiteSpace: "pre-wrap" as const, overflowWrap: "anywhere" as const };

  if (auto.action_kind === "webhook_notify") {
    const url = typeof cfg?.url === "string" ? cfg.url.trim() : "";
    return (
      <div className="meta mono" style={wrapStyle}>
        target: POST {url || "(missing url)"} (autonomous outbound POST once enabled)
      </div>
    );
  }

  if (auto.action_kind === "enqueue_message") {
    const prompt = typeof cfg?.prompt === "string" ? cfg.prompt.trim() : "";
    return (
      <div className="meta mono" style={wrapStyle}>
        prompt: {prompt || "(missing prompt)"}
      </div>
    );
  }

  if (auto.action_kind === "start_loop") {
    const kind = typeof cfg?.kind === "string" ? cfg.kind.trim() : "";
    const verifyCommand =
      typeof cfg?.verify_command === "string" ? cfg.verify_command.trim() : "";
    const maxIters =
      typeof cfg?.max_iterations === "number" && cfg.max_iterations > 0
        ? cfg.max_iterations
        : null;
    return (
      <>
        <div className="meta mono" style={wrapStyle}>
          loop: {kind || "(unspecified)"}
          {maxIters !== null ? ` (max ${maxIters} iters)` : ""}
        </div>
        {verifyCommand && (
          <div className="meta mono" style={wrapStyle}>
            cmd: {verifyCommand}
          </div>
        )}
      </>
    );
  }

  if (cfg && Object.keys(cfg).length > 0) {
    return (
      <div className="meta mono" style={wrapStyle}>
        config: {JSON.stringify(cfg)}
      </div>
    );
  }

  return (
    <div className="meta mono" style={wrapStyle}>
      action: {auto.action_kind}
    </div>
  );
}

export function PacksSection({ projectId }: { projectId?: string }) {
  const [packs, setPacks] = useState<LoadedPack[] | null>(null);
  const [warnings, setWarnings] = useState<PackLoadWarning[]>([]);
  const [roots, setRoots] = useState<{ user_dir?: string; project_dir?: string } | undefined>(
    undefined,
  );
  const [sourceFilter, setSourceFilter] = useState<SourceFilter>("all");
  const [error, setError] = useState<string | null>(null);
  const [status, setStatus] = useState<string | null>(null);

  const [importOpen, setImportOpen] = useState<boolean>(false);
  const [importJson, setImportJson] = useState<string>("");
  const [importOverwrite, setImportOverwrite] = useState<boolean>(false);
  const [validating, setValidating] = useState<boolean>(false);
  const [importing, setImporting] = useState<boolean>(false);
  const [validateResult, setValidateResult] = useState<{
    valid: boolean;
    manifest?: PackManifest;
    error?: string;
  } | null>(null);

  const [deletingPackId, setDeletingPackId] = useState<string | null>(null);
  const [appliedThemes, setAppliedThemes] = useState<Record<string, boolean>>({});
  const [installingAutomationKey, setInstallingAutomationKey] = useState<string | null>(null);
  const [installedAutomations, setInstalledAutomations] = useState<Record<string, boolean>>({});
  const [expandedSkills, setExpandedSkills] = useState<Record<string, boolean>>({});

  const mountedRef = useRef<boolean>(true);
  const projectIdRef = useRef<string | undefined>(projectId);
  projectIdRef.current = projectId;
  const fetchGenRef = useRef<number>(0);

  useEffect(() => {
    mountedRef.current = true;
    return () => {
      mountedRef.current = false;
    };
  }, []);

  const fetchPacks = useCallback(
    async (isCancelled?: () => boolean) => {
      const targetProjectId = projectId;
      const gen = ++fetchGenRef.current;
      try {
        const res = await listPacks(targetProjectId);
        if (
          isCancelled?.() ||
          !mountedRef.current ||
          projectIdRef.current !== targetProjectId ||
          fetchGenRef.current !== gen
        ) {
          return;
        }
        setPacks(res.packs ?? []);
        setWarnings(res.warnings ?? []);
        setRoots(res.roots);
        setError(null);
      } catch (err) {
        if (
          !isCancelled?.() &&
          mountedRef.current &&
          projectIdRef.current === targetProjectId &&
          fetchGenRef.current === gen
        ) {
          setPacks((prev) => prev ?? []);
          setError(errorMessage(err));
        }
      }
    },
    [projectId],
  );

  useEffect(() => {
    let cancelled = false;
    setInstalledAutomations({});
    void fetchPacks(() => cancelled);
    return () => {
      cancelled = true;
    };
  }, [fetchPacks]);

  const filteredPacks = useMemo(() => {
    if (!packs) return null;
    if (sourceFilter === "all") return packs;
    return packs.filter((p) => p.source === sourceFilter);
  }, [packs, sourceFilter]);

  const shadowWarningsByPackId = useMemo(() => {
    const map = new Map<string, PackLoadWarning[]>();
    for (const w of warnings) {
      if (w.kind === "shadowed" && w.pack_id) {
        const existing = map.get(w.pack_id);
        if (existing) {
          existing.push(w);
        } else {
          map.set(w.pack_id, [w]);
        }
      }
    }
    return map;
  }, [warnings]);

  const handleValidate = async (): Promise<void> => {
    if (validating || importing) return;
    if (!importJson.trim()) {
      setValidateResult({
        valid: false,
        error: "Paste a workbench-pack.json manifest before validating.",
      });
      return;
    }
    setValidating(true);
    setValidateResult(null);
    setError(null);
    try {
      const res = await validatePackManifest(importJson);
      if (!mountedRef.current) return;
      setValidateResult(res);
    } catch (err) {
      if (!mountedRef.current) return;
      setValidateResult({
        valid: false,
        error: errorMessage(err),
      });
    } finally {
      if (mountedRef.current) {
        setValidating(false);
      }
    }
  };

  const handleImportSubmit = async (ev: FormEvent): Promise<void> => {
    ev.preventDefault();
    if (importing || validating) return;
    if (!importJson.trim()) {
      setError("Paste a workbench-pack.json manifest to import.");
      return;
    }
    setImporting(true);
    setError(null);
    setStatus(null);
    try {
      const res = await importPackManifest(importJson, importOverwrite);
      if (!mountedRef.current) return;
      const importedName = res.pack?.manifest?.name || res.pack?.manifest?.id || "pack";
      setImportJson("");
      setImportOverwrite(false);
      setValidateResult(null);
      setImportOpen(false);
      setStatus(`Imported user pack "${importedName}".`);
      await fetchPacks();
    } catch (err) {
      if (mountedRef.current) {
        setError(errorMessage(err));
      }
    } finally {
      if (mountedRef.current) {
        setImporting(false);
      }
    }
  };

  const handleDeletePack = async (pack: LoadedPack): Promise<void> => {
    const id = pack.manifest.id;
    if (deletingPackId === id) return;
    setDeletingPackId(id);
    setError(null);
    setStatus(null);
    try {
      await deleteUserPack(id);
      if (!mountedRef.current) return;
      setPacks((prev) => (prev ?? []).filter((p) => p.manifest.id !== id));
      setStatus(`Deleted user pack "${pack.manifest.name || id}".`);
      await fetchPacks();
    } catch (err) {
      if (mountedRef.current) {
        setError(errorMessage(err));
      }
    } finally {
      if (mountedRef.current) {
        setDeletingPackId(null);
      }
    }
  };

  const handleApplyTheme = (packId: string, theme: NormalizedThemeItem): void => {
    const key = `${packId}:${theme.id}`;
    setError(null);
    setStatus(null);
    if (!theme.payload) {
      setError(`Theme "${theme.id}" has no resolved JSON payload.`);
      return;
    }
    const result = importThemePackJSON(JSON.stringify(theme.payload));
    if (!result.ok) {
      setError(result.error || `Failed to import theme "${theme.name}".`);
      return;
    }
    setAppliedThemes((prev) => ({ ...prev, [key]: true }));
    setStatus(`Applied theme "${result.pack.name || theme.name}".`);
  };

  const handleInstallAutomation = async (
    packId: string,
    automationId: string,
    automationName: string,
  ): Promise<void> => {
    const targetProjectId = projectId;
    const scopedKey = `${targetProjectId ?? ""}:${packId}:${automationId}`;
    if (installingAutomationKey === scopedKey) return;
    setInstallingAutomationKey(scopedKey);
    setError(null);
    setStatus(null);
    try {
      await installPackAutomation(packId, {
        automation_id: automationId,
        ...(targetProjectId ? { project_id: targetProjectId } : {}),
        enabled: false,
      });
      if (!mountedRef.current || projectIdRef.current !== targetProjectId) {
        return;
      }
      setInstalledAutomations((prev) => ({ ...prev, [scopedKey]: true }));
      setStatus(`Installed "${automationName}" as a disabled automation rule.`);
    } catch (err) {
      if (mountedRef.current && projectIdRef.current === targetProjectId) {
        setError(errorMessage(err));
      }
    } finally {
      if (mountedRef.current) {
        setInstallingAutomationKey((prev) => (prev === scopedKey ? null : prev));
      }
    }
  };

  const toggleSkillPreview = (skillKey: string): void => {
    setExpandedSkills((prev) => ({
      ...prev,
      [skillKey]: !prev[skillKey],
    }));
  };

  return (
    <div className="card" data-packs-section>
      <div className="view-sub" style={{ flexWrap: "wrap", gap: "8px" }}>
        <div className="label">Packs &amp; Extensions</div>
        {projectId && (
          <span
            className="chip"
            data-packs-project-scope={projectId}
            title={`Discovering project packs for ${projectId}`}
            style={{
              color: "var(--good)",
              background: "var(--good-bg)",
            }}
          >
            project packs active
          </span>
        )}
        <div
          role="group"
          aria-label="Filter packs by source"
          style={{ display: "flex", alignItems: "center", gap: "4px", flexWrap: "wrap" }}
        >
          {SOURCE_FILTERS.map((f) => {
            const active = sourceFilter === f.value;
            return (
              <button
                key={f.value}
                type="button"
                className={"btn btn-quiet" + (active ? " active" : "")}
                data-pack-filter={f.value}
                aria-pressed={active}
                onClick={() => setSourceFilter(f.value)}
                style={{ padding: "4px 9px", fontSize: "12px" }}
              >
                {f.label}
              </button>
            );
          })}
        </div>
        <button
          type="button"
          className={importOpen ? "btn btn-ghost" : "btn btn-primary"}
          style={{ marginLeft: "auto" }}
          data-pack-import-toggle
          aria-expanded={importOpen}
          onClick={() => {
            setImportOpen((o) => !o);
            setValidateResult(null);
          }}
        >
          {importOpen ? "Cancel" : "+ Import pack JSON"}
        </button>
      </div>

      <div className="section-desc">
        Shareable, pure-data bundles of themes, slash-command skills, bounded loop presets,
        automation templates, squad role presets, and MCP server definitions. Presets stay inert
        until you explicitly apply or install them.
      </div>

      {(roots?.user_dir || roots?.project_dir) && (
        <div
          style={{
            display: "flex",
            alignItems: "center",
            gap: "6px",
            flexWrap: "wrap",
          }}
        >
          {roots.user_dir && (
            <span className="chip mono" title={roots.user_dir}>
              user: {roots.user_dir}
            </span>
          )}
          {roots.project_dir && (
            <span className="chip mono" title={roots.project_dir}>
              project: {roots.project_dir}
            </span>
          )}
        </div>
      )}

      {warnings.length > 0 && (
        <div
          data-packs-warnings
          role="status"
          style={{
            display: "flex",
            flexDirection: "column",
            gap: "6px",
            padding: "10px 12px",
            border: "1px solid var(--warn)",
            borderRadius: "var(--r-md)",
            background: "var(--surface)",
          }}
        >
          <div
            style={{
              display: "flex",
              alignItems: "center",
              gap: "8px",
              fontWeight: 600,
              fontSize: "12.5px",
              color: "var(--warn)",
            }}
          >
            <span>Pack loader warnings ({warnings.length})</span>
          </div>
          {warnings.map((w, idx) => (
            <div
              key={`${w.kind}:${w.source}:${w.path}:${idx}`}
              style={{
                display: "flex",
                flexDirection: "column",
                gap: "3px",
                padding: "6px 8px",
                borderRadius: "var(--r-sm)",
                border: "1px solid var(--line-soft)",
                background: "var(--ground)",
              }}
            >
              <div
                style={{
                  display: "flex",
                  alignItems: "center",
                  gap: "6px",
                  flexWrap: "wrap",
                }}
              >
                <span className={warningPillClass(w.kind)}>{w.kind}</span>
                <span className="chip">{w.source}</span>
                {w.pack_id && <span className="chip mono">{w.pack_id}</span>}
                {w.path && (
                  <span className="meta mono" style={{ whiteSpace: "normal" }}>
                    {w.path}
                  </span>
                )}
              </div>
              <div
                style={{
                  fontSize: "12px",
                  color: "var(--text-2)",
                  whiteSpace: "normal",
                  overflowWrap: "anywhere",
                }}
              >
                {w.message}
              </div>
            </div>
          ))}
        </div>
      )}

      {error && (
        <div className="banner" data-pack-error role="alert">
          <span className="banner-text">{error}</span>
          <button
            type="button"
            className="banner-x"
            onClick={() => setError(null)}
            aria-label="Dismiss pack error"
          >
            &times;
          </button>
        </div>
      )}

      {status && (
        <div
          data-pack-status
          role="status"
          style={{
            display: "flex",
            alignItems: "center",
            gap: "8px",
            padding: "8px 12px",
            border: "1px solid var(--line)",
            borderRadius: "var(--r-md)",
            background: "var(--ground)",
          }}
        >
          <span className="dot dot-good" aria-hidden />
          <span className="meta" style={{ color: "var(--text)", whiteSpace: "normal" }}>
            {status}
          </span>
          <button
            type="button"
            className="banner-x"
            style={{ marginLeft: "auto" }}
            onClick={() => setStatus(null)}
            aria-label="Dismiss pack status"
          >
            &times;
          </button>
        </div>
      )}

      {importOpen && (
        <form
          className="form"
          data-pack-import-form
          onSubmit={(ev) => void handleImportSubmit(ev)}
          style={{
            padding: "12px",
            border: "1px solid var(--line)",
            borderRadius: "var(--r-md)",
            background: "var(--ground)",
          }}
        >
          <div className="field">
            <label className="meta" htmlFor="pack-import-json">
              Manifest JSON (<span className="mono">workbench-pack.json</span> with inline
              themes/skills)
            </label>
            <textarea
              id="pack-import-json"
              className="input mono"
              data-pack-import-json
              rows={8}
              value={importJson}
              onChange={(ev) => {
                setImportJson(ev.target.value);
                if (validateResult) setValidateResult(null);
              }}
              placeholder='{"schema_version": 1, "id": "my-pack", "name": "My Pack", "version": "1.0.0"}'
              disabled={importing || validating}
            />
          </div>

          <label
            style={{
              display: "flex",
              alignItems: "center",
              gap: "8px",
              fontSize: "12px",
              color: "var(--text-2)",
              cursor: "pointer",
            }}
          >
            <input
              type="checkbox"
              checked={importOverwrite}
              onChange={(ev) => setImportOverwrite(ev.target.checked)}
              disabled={importing || validating}
            />
            <span>Overwrite existing user pack with the same ID</span>
          </label>

          {validateResult && (
            <div
              data-pack-validate-result
              style={{
                display: "flex",
                alignItems: "center",
                gap: "8px",
                flexWrap: "wrap",
                padding: "8px 10px",
                borderRadius: "var(--r-sm)",
                border: "1px solid var(--line-soft)",
                background: "var(--surface)",
              }}
            >
              <span
                className={
                  "pill " + (validateResult.valid ? "pill-live" : "pill-crit")
                }
              >
                {validateResult.valid ? "Valid manifest" : "Validation failed"}
              </span>
              {validateResult.valid && validateResult.manifest && (
                <span className="meta mono" style={{ whiteSpace: "normal" }}>
                  {validateResult.manifest.id} v{validateResult.manifest.version}
                </span>
              )}
              {!validateResult.valid && validateResult.error && (
                <span
                  className="meta mono"
                  style={{
                    color: "var(--crit)",
                    whiteSpace: "pre-wrap",
                    overflowWrap: "anywhere",
                  }}
                >
                  {validateResult.error}
                </span>
              )}
            </div>
          )}

          <div className="btn-row" style={{ justifyContent: "flex-start" }}>
            <button
              type="button"
              className="btn btn-ghost"
              data-pack-validate-btn
              disabled={validating || importing}
              onClick={() => void handleValidate()}
            >
              {validating ? "Validating…" : "Validate"}
            </button>
            <button
              type="submit"
              className="btn btn-primary"
              data-pack-import-submit
              disabled={importing || validating}
            >
              {importing ? "Importing…" : "Import pack"}
            </button>
            <button
              type="button"
              className="btn btn-quiet"
              disabled={importing || validating}
              onClick={() => {
                setImportOpen(false);
                setValidateResult(null);
              }}
            >
              Cancel
            </button>
          </div>
        </form>
      )}

      <div
        data-packs-list
        style={{ display: "flex", flexDirection: "column", gap: "10px" }}
      >
        {filteredPacks === null && <div className="meta">Loading packs…</div>}
        {filteredPacks !== null && filteredPacks.length === 0 && (
          <div className="meta">
            {sourceFilter === "all"
              ? "No Workbench packs found."
              : `No ${sourceFilter} packs found.`}
          </div>
        )}
        {filteredPacks?.map((pack) => {
          const m = pack.manifest;
          const themes = extractPackThemes(pack);
          const skills = extractPackSkills(pack);
          const loops = m.loops ?? [];
          const automations = m.automations ?? [];
          const squadRoles = m.squad_roles ?? [];
          const mcpServers = m.mcp_servers ?? [];
          const homepageHref = safeHttpHref(m.homepage);
          const isDeleting = deletingPackId === m.id;
          const shadowWarnings = shadowWarningsByPackId.get(m.id) ?? [];

          return (
            <div
              key={m.id}
              data-pack-card={m.id}
              style={{
                display: "flex",
                flexDirection: "column",
                gap: "10px",
                padding: "12px",
                border: "1px solid var(--line-soft)",
                borderRadius: "var(--r-md)",
                background: "var(--ground)",
              }}
            >
              {/* Card Header */}
              <div
                style={{
                  display: "flex",
                  alignItems: "center",
                  gap: "8px",
                  flexWrap: "wrap",
                }}
              >
                <span style={{ fontWeight: 600, color: "var(--text)" }}>{m.name}</span>
                <span className="chip mono">v{m.version}</span>
                {m.author && <span className="meta">by {m.author}</span>}
                <span className={sourcePillClass(pack.source)}>{pack.source}</span>
                {shadowWarnings.length > 0 && (
                  <span
                    className="chip"
                    data-pack-shadow-badge={m.id}
                    title={shadowWarnings.map((w) => w.message).join("\n")}
                    style={{
                      color: "var(--warn)",
                      background: "var(--warn-bg)",
                    }}
                  >
                    overrides lower-precedence pack
                  </span>
                )}
                {themes.length > 0 && (
                  <span className="chip">
                    {themes.length} {themes.length === 1 ? "theme" : "themes"}
                  </span>
                )}
                {skills.length > 0 && (
                  <span className="chip">
                    {skills.length} {skills.length === 1 ? "skill" : "skills"}
                  </span>
                )}
                {loops.length > 0 && (
                  <span className="chip">
                    {loops.length} {loops.length === 1 ? "loop" : "loops"}
                  </span>
                )}
                {automations.length > 0 && (
                  <span className="chip">
                    {automations.length}{" "}
                    {automations.length === 1 ? "automation" : "automations"}
                  </span>
                )}
                {squadRoles.length > 0 && (
                  <span className="chip">
                    {squadRoles.length} {squadRoles.length === 1 ? "role" : "roles"}
                  </span>
                )}
                {mcpServers.length > 0 && (
                  <span className="chip">{mcpServers.length} MCP</span>
                )}
                {homepageHref && (
                  <a
                    href={homepageHref}
                    target="_blank"
                    rel="noreferrer noopener"
                    className="meta"
                    style={{ color: "var(--text-2)" }}
                  >
                    Homepage
                  </a>
                )}
                {pack.source === "user" && (
                  <button
                    type="button"
                    className="btn btn-stop"
                    data-pack-delete={m.id}
                    disabled={isDeleting}
                    onClick={() => void handleDeletePack(pack)}
                    style={{
                      marginLeft: "auto",
                      padding: "4px 10px",
                      fontSize: "12px",
                    }}
                  >
                    {isDeleting ? "Deleting…" : "Delete"}
                  </button>
                )}
              </div>

              {pack.load_error && (
                <div
                  className="meta mono"
                  style={{ color: "var(--crit)", whiteSpace: "normal" }}
                >
                  Load error: {pack.load_error}
                </div>
              )}

              {m.description && (
                <div
                  className="section-desc"
                  style={{ margin: 0, whiteSpace: "normal" }}
                >
                  {m.description}
                </div>
              )}

              {/* Themes */}
              {themes.length > 0 && (
                <div
                  style={{
                    display: "flex",
                    flexDirection: "column",
                    gap: "6px",
                    paddingTop: "8px",
                    borderTop: "1px solid var(--line-soft)",
                  }}
                >
                  <div className="label" style={{ fontSize: "11.5px" }}>
                    Themes
                  </div>
                  {themes.map((theme) => {
                    const themeKey = `${m.id}:${theme.id}`;
                    const applied = Boolean(appliedThemes[themeKey]);
                    return (
                      <div
                        key={themeKey}
                        style={{
                          display: "flex",
                          alignItems: "center",
                          gap: "8px",
                          flexWrap: "wrap",
                          padding: "6px 8px",
                          borderRadius: "var(--r-sm)",
                          border: "1px solid var(--line-soft)",
                          background: "var(--surface)",
                        }}
                      >
                        <span className="chip mono">{theme.id}</span>
                        <span style={{ fontSize: "12.5px", color: "var(--text)" }}>
                          {theme.name}
                        </span>
                        <div
                          style={{
                            marginLeft: "auto",
                            display: "flex",
                            alignItems: "center",
                            gap: "6px",
                          }}
                        >
                          {applied && <span className="pill pill-live">Applied</span>}
                          <button
                            type="button"
                            className="btn btn-ghost"
                            data-pack-apply-theme={themeKey}
                            disabled={!theme.payload}
                            onClick={() => handleApplyTheme(m.id, theme)}
                            style={{ padding: "4px 10px", fontSize: "12px" }}
                          >
                            Apply Theme
                          </button>
                        </div>
                      </div>
                    );
                  })}
                </div>
              )}

              {/* Automations */}
              {automations.length > 0 && (
                <div
                  style={{
                    display: "flex",
                    flexDirection: "column",
                    gap: "6px",
                    paddingTop: "8px",
                    borderTop: "1px solid var(--line-soft)",
                  }}
                >
                  <div className="label" style={{ fontSize: "11.5px" }}>
                    Automations
                  </div>
                  {automations.map((auto) => {
                    const autoKey = `${m.id}:${auto.id}`;
                    const scopedAutoKey = `${projectId ?? ""}:${autoKey}`;
                    const isInstalling = installingAutomationKey === scopedAutoKey;
                    const isInstalled = Boolean(installedAutomations[scopedAutoKey]);
                    return (
                      <div
                        key={autoKey}
                        style={{
                          display: "flex",
                          flexDirection: "column",
                          gap: "6px",
                          padding: "8px",
                          borderRadius: "var(--r-sm)",
                          border: "1px solid var(--line-soft)",
                          background: "var(--surface)",
                        }}
                      >
                        <div
                          style={{
                            display: "flex",
                            alignItems: "center",
                            gap: "6px",
                            flexWrap: "wrap",
                          }}
                        >
                          <span
                            style={{
                              fontSize: "12.5px",
                              fontWeight: 500,
                              color: "var(--text)",
                            }}
                          >
                            {auto.name}
                          </span>
                          <span className="chip mono">{auto.trigger_event}</span>
                          <span className="chip">{auto.action_kind}</span>
                        </div>
                        {auto.description && (
                          <div className="meta" style={{ whiteSpace: "normal" }}>
                            {auto.description}
                          </div>
                        )}
                        <div
                          data-pack-automation-preview={autoKey}
                          style={{
                            display: "flex",
                            flexDirection: "column",
                            gap: "2px",
                            padding: "6px 8px",
                            borderRadius: "var(--r-sm)",
                            border: "1px solid var(--line-soft)",
                            background: "var(--ground)",
                          }}
                        >
                          {renderAutomationPreview(auto)}
                        </div>
                        <div
                          style={{
                            display: "flex",
                            alignItems: "center",
                            justifyContent: "flex-end",
                            gap: "6px",
                          }}
                        >
                          {isInstalled && (
                            <span
                              className="pill pill-muted"
                              data-pack-automation-installed={autoKey}
                            >
                              Installed (disabled)
                            </span>
                          )}
                          <button
                            type="button"
                            className="btn btn-ghost"
                            data-pack-install-automation={autoKey}
                            disabled={isInstalling}
                            onClick={() =>
                              void handleInstallAutomation(m.id, auto.id, auto.name)
                            }
                            style={{ padding: "4px 10px", fontSize: "12px" }}
                          >
                            {isInstalling ? "Installing…" : "Install Rule"}
                          </button>
                        </div>
                      </div>
                    );
                  })}
                </div>
              )}

              {/* Loop Presets */}
              {loops.length > 0 && (
                <div
                  style={{
                    display: "flex",
                    flexDirection: "column",
                    gap: "6px",
                    paddingTop: "8px",
                    borderTop: "1px solid var(--line-soft)",
                  }}
                >
                  <div className="label" style={{ fontSize: "11.5px" }}>
                    Loop Presets
                  </div>
                  {loops.map((loop) => {
                    const reviewerLabel = formatLoopReviewer(loop);
                    return (
                      <div
                        key={`${m.id}:loop:${loop.id}`}
                        style={{
                          display: "flex",
                          flexDirection: "column",
                          gap: "4px",
                          padding: "8px",
                          borderRadius: "var(--r-sm)",
                          border: "1px solid var(--line-soft)",
                          background: "var(--surface)",
                        }}
                      >
                        <div
                          style={{
                            display: "flex",
                            alignItems: "center",
                            gap: "6px",
                            flexWrap: "wrap",
                          }}
                        >
                          <span
                            style={{
                              fontSize: "12.5px",
                              fontWeight: 500,
                              color: "var(--text)",
                            }}
                          >
                            {loop.name}
                          </span>
                          <span className="chip">{loop.kind}</span>
                          {typeof loop.max_iterations === "number" &&
                            loop.max_iterations > 0 && (
                              <span className="chip mono">
                                max {loop.max_iterations} iters
                              </span>
                            )}
                          {reviewerLabel && (
                            <span
                              className="pill pill-muted mono"
                              data-pack-loop-reviewer={`${m.id}:${loop.id}`}
                              title="Cross-model reviewer"
                            >
                              review: {reviewerLabel}
                            </span>
                          )}
                        </div>
                        {loop.description && (
                          <div className="meta" style={{ whiteSpace: "normal" }}>
                            {loop.description}
                          </div>
                        )}
                        {loop.verify_command && (
                          <div
                            className="meta mono"
                            style={{ whiteSpace: "normal", overflowWrap: "anywhere" }}
                          >
                            cmd: {loop.verify_command}
                          </div>
                        )}
                        {loop.review_prompt && (
                          <div
                            className="meta"
                            style={{ whiteSpace: "normal", overflowWrap: "anywhere" }}
                          >
                            review: {loop.review_prompt}
                          </div>
                        )}
                      </div>
                    );
                  })}
                </div>
              )}

              {/* Squad Roles */}
              {squadRoles.length > 0 && (
                <div
                  data-pack-squad-roles={m.id}
                  style={{
                    display: "flex",
                    flexDirection: "column",
                    gap: "6px",
                    paddingTop: "8px",
                    borderTop: "1px solid var(--line-soft)",
                  }}
                >
                  <div className="label" style={{ fontSize: "11.5px" }}>
                    Squad Roles
                  </div>
                  {squadRoles.map((r) => {
                    const harness = r.harness?.trim();
                    const model = r.model?.trim();
                    const harnessModel =
                      harness && model ? `${harness}/${model}` : harness || model || null;
                    return (
                      <div
                        key={`${m.id}:role:${r.id}`}
                        data-pack-squad-role={`${m.id}:${r.id}`}
                        style={{
                          display: "flex",
                          flexDirection: "column",
                          gap: "4px",
                          padding: "8px",
                          borderRadius: "var(--r-sm)",
                          border: "1px solid var(--line-soft)",
                          background: "var(--surface)",
                        }}
                      >
                        <div
                          style={{
                            display: "flex",
                            alignItems: "center",
                            gap: "6px",
                            flexWrap: "wrap",
                          }}
                        >
                          <span
                            style={{
                              fontSize: "12.5px",
                              fontWeight: 500,
                              color: "var(--text)",
                            }}
                          >
                            {r.name}
                          </span>
                          <span className="chip">{r.role}</span>
                          {harnessModel && (
                            <span className="chip mono">{harnessModel}</span>
                          )}
                        </div>
                        {r.description && (
                          <div className="meta" style={{ whiteSpace: "normal" }}>
                            {r.description}
                          </div>
                        )}
                        {r.best_for && r.best_for.length > 0 && (
                          <div
                            style={{
                              display: "flex",
                              alignItems: "center",
                              gap: "4px",
                              flexWrap: "wrap",
                            }}
                          >
                            {r.best_for.map((tag) => (
                              <span
                                key={tag}
                                className="chip"
                                style={{ border: "1px solid var(--line)" }}
                              >
                                {tag}
                              </span>
                            ))}
                          </div>
                        )}
                      </div>
                    );
                  })}
                </div>
              )}

              {/* Skills */}
              {skills.length > 0 && (
                <div
                  style={{
                    display: "flex",
                    flexDirection: "column",
                    gap: "6px",
                    paddingTop: "8px",
                    borderTop: "1px solid var(--line-soft)",
                  }}
                >
                  <div className="label" style={{ fontSize: "11.5px" }}>
                    Skills
                  </div>
                  {skills.map((skill) => {
                    const skillKey = `${m.id}:skill:${skill.command}`;
                    const isExpanded = Boolean(expandedSkills[skillKey]);
                    return (
                      <div
                        key={skillKey}
                        style={{
                          display: "flex",
                          flexDirection: "column",
                          gap: "6px",
                          padding: "8px",
                          borderRadius: "var(--r-sm)",
                          border: "1px solid var(--line-soft)",
                          background: "var(--surface)",
                        }}
                      >
                        <div
                          style={{
                            display: "flex",
                            alignItems: "center",
                            gap: "6px",
                            flexWrap: "wrap",
                          }}
                        >
                          <span className="chip mono">{skill.command}</span>
                          <span
                            style={{
                              fontSize: "12.5px",
                              fontWeight: 500,
                              color: "var(--text)",
                            }}
                          >
                            {skill.name}
                          </span>
                          <button
                            type="button"
                            className="btn btn-quiet"
                            aria-expanded={isExpanded}
                            onClick={() => toggleSkillPreview(skillKey)}
                            style={{
                              marginLeft: "auto",
                              padding: "3px 8px",
                              fontSize: "11.5px",
                            }}
                          >
                            {isExpanded ? "Hide markdown" : "Preview markdown"}
                          </button>
                        </div>
                        {skill.description && (
                          <div className="meta" style={{ whiteSpace: "normal" }}>
                            {skill.description}
                          </div>
                        )}
                        {isExpanded && (
                          <pre
                            className="input mono"
                            style={{
                              margin: 0,
                              padding: "8px",
                              fontSize: "11.5px",
                              whiteSpace: "pre-wrap",
                              overflowWrap: "anywhere",
                              maxHeight: "240px",
                              overflowY: "auto",
                            }}
                          >
                            {skill.content ?? "(Markdown file content not resolved)"}
                          </pre>
                        )}
                      </div>
                    );
                  })}
                </div>
              )}

              {/* MCP Server Presets */}
              {mcpServers.length > 0 && (
                <div
                  style={{
                    display: "flex",
                    flexDirection: "column",
                    gap: "6px",
                    paddingTop: "8px",
                    borderTop: "1px solid var(--line-soft)",
                  }}
                >
                  <div
                    style={{
                      display: "flex",
                      alignItems: "center",
                      gap: "8px",
                      flexWrap: "wrap",
                    }}
                  >
                    <div className="label" style={{ fontSize: "11.5px" }}>
                      MCP Server Presets
                    </div>
                    <span className="meta" style={{ whiteSpace: "normal" }}>
                      Env var values are supplied by the operator at connect time and never
                      bundled in packs.
                    </span>
                  </div>
                  {mcpServers.map((srv) => (
                    <div
                      key={`${m.id}:mcp:${srv.id}`}
                      style={{
                        display: "flex",
                        flexDirection: "column",
                        gap: "4px",
                        padding: "8px",
                        borderRadius: "var(--r-sm)",
                        border: "1px solid var(--line-soft)",
                        background: "var(--surface)",
                      }}
                    >
                      <div
                        style={{
                          display: "flex",
                          alignItems: "center",
                          gap: "6px",
                          flexWrap: "wrap",
                        }}
                      >
                        <span
                          style={{
                            fontSize: "12.5px",
                            fontWeight: 500,
                            color: "var(--text)",
                          }}
                        >
                          {srv.name}
                        </span>
                        <span className="chip">{srv.transport}</span>
                        {srv.env_keys &&
                          srv.env_keys.map((envKey) => (
                            <span key={envKey} className="chip mono">
                              env: {envKey}
                            </span>
                          ))}
                      </div>
                      {srv.description && (
                        <div className="meta" style={{ whiteSpace: "normal" }}>
                          {srv.description}
                        </div>
                      )}
                      {srv.command && (
                        <div
                          className="meta mono"
                          style={{ whiteSpace: "normal", overflowWrap: "anywhere" }}
                        >
                          {srv.command}
                          {srv.args && srv.args.length > 0
                            ? " " + srv.args.join(" ")
                            : ""}
                        </div>
                      )}
                      {srv.url && (
                        <div
                          className="meta mono"
                          style={{ whiteSpace: "normal", overflowWrap: "anywhere" }}
                        >
                          {srv.url}
                        </div>
                      )}
                    </div>
                  ))}
                </div>
              )}
            </div>
          );
        })}
      </div>
    </div>
  );
}
