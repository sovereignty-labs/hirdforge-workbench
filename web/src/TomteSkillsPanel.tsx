// Lane 4 — Standalone Tomte Skills Panel UI component.
//
// A crisp Skills section exclusively for Tomtes: list skills that apply to
// the active Tomte (shared "All Tomtes" playbooks plus Tomte-scoped ones),
// toggle enabled/disabled, edit inline, guarded delete, and a "+ New Skill"
// form with scope selector and a Markdown body capped at 32 KiB.
//
// Wire contract (shared with the backend lane, mirrors web/src/modesApi.ts):
//   GET    /api/v1/tomte-skills        -> { skills: TomteSkill[] }
//   POST   /api/v1/tomte-skills        -> 201, returns TomteSkill
//   PATCH  /api/v1/tomte-skills/{id}   -> 200, partial body, returns TomteSkill
//   DELETE /api/v1/tomte-skills/{id}   -> 204 No Content
//
// Auth follows the same-origin / desktop-bridge Bearer token convention of
// modesApi.ts / api.ts. Styling lands in tomteSkillsPanel.css using the
// locked theme.css variables (zero hardcoded hex literals).

import { useEffect, useState } from "react";
import "./tomteSkillsPanel.css";

export interface TomteSkill {
  id: string;
  name: string;
  description: string;
  body_md: string;
  /** [] = shared across all Tomtes; otherwise scoped to the listed Tomte IDs. */
  tomte_ids: string[];
  enabled: boolean;
  created_at: string;
  updated_at: string;
}

/** REST client surface used by the panel; injected in tests. */
export interface TomteSkillsClient {
  list(): Promise<TomteSkill[]>;
  create(body: CreateSkillBody): Promise<TomteSkill>;
  update(id: string, body: Partial<CreateSkillBody>): Promise<TomteSkill>;
  remove(id: string): Promise<void>;
}

export interface CreateSkillBody {
  name: string;
  description?: string;
  body_md: string;
  tomte_ids?: string[];
  enabled?: boolean;
}

export interface TomteSkillsPanelProps {
  activeTomte: { id: string; name: string };
  allTomtes: Array<{ id: string; name: string }>;
  /** Optional override for tests; defaults to the live REST client. */
  client?: TomteSkillsClient;
  /** Optional seed for tests/SSR (mirrors AntigravityQuota's initialUsage). */
  initialSkills?: TomteSkill[] | null;
}

/** Hard cap for the Markdown body: 32 KiB. */
export const SKILL_BODY_MAX_BYTES = 32 * 1024;

export function skillBodyBytes(body: string): number {
  return new TextEncoder().encode(body).length;
}

function formatBytes(bytes: number): string {
  if (bytes < 1024) return `${bytes} B`;
  return `${(bytes / 1024).toFixed(1)} KiB`;
}

/** Human-readable scope label for a skill. */
export function skillScopeLabel(
  skill: Pick<TomteSkill, "tomte_ids">,
  allTomtes: Array<{ id: string; name: string }>,
): string {
  if (skill.tomte_ids.length === 0) return "All Tomtes";
  const names = skill.tomte_ids.map(
    (id) => allTomtes.find((t) => t.id === id)?.name ?? id,
  );
  return names.join(", ");
}

/** True when the skill applies to the given Tomte (shared or scoped). */
export function skillAppliesToTomte(
  skill: Pick<TomteSkill, "tomte_ids">,
  tomteId: string,
): boolean {
  return skill.tomte_ids.length === 0 || skill.tomte_ids.includes(tomteId);
}

// --- Live REST client ---------------------------------------------------------

async function desktopToken(): Promise<string | null> {
  if (typeof window === "undefined") return null;
  const bridge = window.workbenchDesktop;
  if (!bridge || typeof bridge.getToken !== "function") return null;
  try {
    return await bridge.getToken();
  } catch {
    return null;
  }
}

async function req<T>(path: string, init?: RequestInit): Promise<T> {
  const headers: Record<string, string> = {
    "Content-Type": "application/json",
    ...((init?.headers as Record<string, string>) ?? {}),
  };
  const token = await desktopToken();
  if (token) {
    headers["Authorization"] = "Bearer " + token;
  }
  const resp = await fetch(path, {
    credentials: "same-origin",
    ...init,
    headers,
  });
  const text = await resp.text();
  let body: unknown = null;
  if (text.length > 0) {
    try {
      body = JSON.parse(text);
    } catch {
      body = text;
    }
  }
  if (!resp.ok) {
    const be = body as { error?: string; code?: string } | null;
    throw new Error(be?.error ?? `HTTP ${resp.status}`);
  }
  return body as T;
}

export const defaultTomteSkillsClient: TomteSkillsClient = {
  async list(): Promise<TomteSkill[]> {
    const raw = await req<unknown>("/api/v1/tomte-skills");
    const skills =
      raw && typeof raw === "object" && Array.isArray((raw as { skills?: unknown }).skills)
        ? ((raw as { skills: TomteSkill[] }).skills)
        : [];
    return skills.map((s) => ({ ...s, tomte_ids: Array.isArray(s.tomte_ids) ? s.tomte_ids : [] }));
  },
  create(body: CreateSkillBody): Promise<TomteSkill> {
    return req<TomteSkill>("/api/v1/tomte-skills", {
      method: "POST",
      body: JSON.stringify(body),
    });
  },
  update(id: string, body: Partial<CreateSkillBody>): Promise<TomteSkill> {
    return req<TomteSkill>(`/api/v1/tomte-skills/${encodeURIComponent(id)}`, {
      method: "PATCH",
      body: JSON.stringify(body),
    });
  },
  remove(id: string): Promise<void> {
    return req<void>(`/api/v1/tomte-skills/${encodeURIComponent(id)}`, {
      method: "DELETE",
    });
  },
};

// --- Internal state shapes ------------------------------------------------------

interface SkillFormState {
  name: string;
  description: string;
  body_md: string;
  scopeMode: "all" | "active" | "custom";
  customIds: string[];
}

interface EditFormState {
  name: string;
  description: string;
  body_md: string;
  tomte_ids: string[];
}

function formForSkill(skill: TomteSkill): EditFormState {
  return {
    name: skill.name,
    description: skill.description,
    body_md: skill.body_md,
    tomte_ids: [...skill.tomte_ids],
  };
}

function normalizeSkill(raw: TomteSkill): TomteSkill {
  return {
    ...raw,
    description: raw.description ?? "",
    tomte_ids: Array.isArray(raw.tomte_ids) ? raw.tomte_ids : [],
    enabled: raw.enabled !== false,
  };
}

// --- Component -------------------------------------------------------------------

export function TomteSkillsPanel(props: TomteSkillsPanelProps): React.ReactElement {
  const client = (): TomteSkillsClient => props.client ?? defaultTomteSkillsClient;

  const [skills, setSkills] = useState<TomteSkill[]>(
    () => (props.initialSkills ?? []).map(normalizeSkill),
  );
  const [loading, setLoading] = useState(props.initialSkills == null);
  const [loadError, setLoadError] = useState<string | null>(null);
  const [actionError, setActionError] = useState<string | null>(null);
  const [showAll, setShowAll] = useState(false);
  const [busyId, setBusyId] = useState<string | null>(null);
  const [armedId, setArmedId] = useState<string | null>(null);

  const [creating, setCreating] = useState(false);
  const [newForm, setNewForm] = useState<SkillFormState | null>(null);
  const [editForm, setEditForm] = useState<{ id: string; form: EditFormState } | null>(null);
  const [saving, setSaving] = useState(false);

  // Load on mount (and whenever an injected client is swapped).
  useEffect(() => {
    let cancelled = false;
    setLoading(true);
    setLoadError(null);
    client()
      .list()
      .then((list) => {
        if (!cancelled) setSkills(list.map(normalizeSkill));
      })
      .catch((err: unknown) => {
        if (!cancelled) setLoadError(err instanceof Error ? err.message : String(err));
      })
      .finally(() => {
        if (!cancelled) setLoading(false);
      });
    return () => {
      cancelled = true;
    };
  }, [props.client]);

  const visibleSkills = skills.filter((s) =>
    showAll ? true : skillAppliesToTomte(s, props.activeTomte.id),
  );

  const handleToggle = async (skill: TomteSkill): Promise<void> => {
    setBusyId(skill.id);
    setActionError(null);
    const next = !skill.enabled;
    // Optimistic flip; revert on failure.
    setSkills((prev) =>
      prev.map((s) => (s.id === skill.id ? { ...s, enabled: next } : s)),
    );
    try {
      const updated = normalizeSkill(await client().update(skill.id, { enabled: next }));
      setSkills((prev) => prev.map((s) => (s.id === skill.id ? updated : s)));
    } catch (err) {
      setSkills((prev) =>
        prev.map((s) => (s.id === skill.id ? { ...s, enabled: !next } : s)),
      );
      setActionError(err instanceof Error ? err.message : String(err));
    } finally {
      setBusyId(null);
    }
  };

  const handleDelete = async (skill: TomteSkill): Promise<void> => {
    setBusyId(skill.id);
    setActionError(null);
    try {
      await client().remove(skill.id);
      setSkills((prev) => prev.filter((s) => s.id !== skill.id));
      setArmedId(null);
    } catch (err) {
      setActionError(err instanceof Error ? err.message : String(err));
    } finally {
      setBusyId(null);
    }
  };

  const openNewForm = (): void => {
    setActionError(null);
    setEditForm(null);
    setCreating(true);
    setNewForm({
      name: "",
      description: "",
      body_md: "",
      scopeMode: "all",
      customIds: [],
    });
  };

  const scopeIdsForNewForm = (form: SkillFormState): string[] => {
    if (form.scopeMode === "all") return [];
    if (form.scopeMode === "active") return [props.activeTomte.id];
    return form.customIds;
  };

  const submitNew = async (): Promise<void> => {
    if (!newForm) return;
    setActionError(null);
    if (newForm.name.trim().length === 0) {
      setActionError("Playbook name is required.");
      return;
    }
    const bytes = skillBodyBytes(newForm.body_md);
    if (bytes > SKILL_BODY_MAX_BYTES) {
      setActionError(`Body exceeds ${formatBytes(SKILL_BODY_MAX_BYTES)} limit.`);
      return;
    }
    setSaving(true);
    try {
      const created = normalizeSkill(
        await client().create({
          name: newForm.name.trim(),
          description: newForm.description.trim(),
          body_md: newForm.body_md,
          tomte_ids: scopeIdsForNewForm(newForm),
        }),
      );
      setSkills((prev) => [created, ...prev]);
      setCreating(false);
      setNewForm(null);
    } catch (err) {
      setActionError(err instanceof Error ? err.message : String(err));
    } finally {
      setSaving(false);
    }
  };

  const submitEdit = async (): Promise<void> => {
    if (!editForm) return;
    setActionError(null);
    const bytes = skillBodyBytes(editForm.form.body_md);
    if (editForm.form.name.trim().length === 0) {
      setActionError("Playbook name is required.");
      return;
    }
    if (bytes > SKILL_BODY_MAX_BYTES) {
      setActionError(`Body exceeds ${formatBytes(SKILL_BODY_MAX_BYTES)} limit.`);
      return;
    }
    setSaving(true);
    try {
      const updated = normalizeSkill(
        await client().update(editForm.id, {
          name: editForm.form.name.trim(),
          description: editForm.form.description.trim(),
          body_md: editForm.form.body_md,
          tomte_ids: editForm.form.tomte_ids,
        }),
      );
      setSkills((prev) => prev.map((s) => (s.id === updated.id ? updated : s)));
      setEditForm(null);
    } catch (err) {
      setActionError(err instanceof Error ? err.message : String(err));
    } finally {
      setSaving(false);
    }
  };

  return (
    <div className="tsp-panel" data-tomte-skills-panel>
      <div className="tsp-head">
        <div className="tsp-head-text">
          <h3 className="tsp-title">Playbooks</h3>
          <p className="tsp-subtitle">
            Playbooks and checklists for {props.activeTomte.name}
          </p>
        </div>
        <div className="tsp-head-actions">
          <button
            type="button"
            className="btn btn-quiet tsp-filter-btn"
            data-tsp-filter
            aria-pressed={showAll}
            onClick={() => setShowAll((v) => !v)}
          >
            {showAll ? "Active Tomte only" : "Show all Tomtes"}
          </button>
          <button
            type="button"
            className="btn btn-primary tsp-new-btn"
            data-tsp-new
            disabled={creating}
            onClick={openNewForm}
          >
            + New Playbook
          </button>
        </div>
      </div>

      {loadError !== null && (
        <div className="tsp-banner tsp-banner-error" role="alert" data-tsp-banner="error">
          <span className="tsp-banner-msg">Could not load playbooks: {loadError}</span>
          <button
            type="button"
            className="tsp-banner-dismiss"
            aria-label="Dismiss error"
            onClick={() => setLoadError(null)}
          >
            ×
          </button>
        </div>
      )}
      {actionError !== null && (
        <div className="tsp-banner tsp-banner-error" role="alert" data-tsp-banner="action">
          <span className="tsp-banner-msg">{actionError}</span>
          <button
            type="button"
            className="tsp-banner-dismiss"
            aria-label="Dismiss error"
            onClick={() => setActionError(null)}
          >
            ×
          </button>
        </div>
      )}

      {loading ? (
        <div className="tsp-loading" data-tsp-loading>
          Loading playbooks…
        </div>
      ) : visibleSkills.length === 0 ? (
        <div className="tsp-empty" data-tsp-empty>
          No Tomte playbooks yet — add a playbook or checklist for your Tomtes.
        </div>
      ) : (
        <div className="tsp-list">
          {visibleSkills.map((skill) => {
            const scoped = skill.tomte_ids.length > 0;
            const isEditing = editForm?.id === skill.id;
            return (
              <div
                key={skill.id}
                className={`tsp-card${skill.enabled ? "" : " tsp-card-paused"}`}
                data-tsp-card={skill.id}
              >
                <div className="tsp-card-head">
                  <span className="tsp-card-name">{skill.name}</span>
                  <span
                    className={`tsp-scope-pill${scoped ? " tsp-scope-pill-scoped" : ""}`}
                    data-tsp-scope
                  >
                    {skillScopeLabel(skill, props.allTomtes)}
                  </span>
                  <button
                    type="button"
                    role="switch"
                    aria-checked={skill.enabled}
                    aria-label={`${skill.enabled ? "Pause" : "Activate"} ${skill.name}`}
                    className={`tsp-switch${skill.enabled ? " on" : ""}`}
                    data-tsp-toggle={skill.id}
                    disabled={busyId === skill.id}
                    onClick={() => void handleToggle(skill)}
                  >
                    <span className="tsp-switch-knob" />
                    <span className="tsp-switch-label">
                      {skill.enabled ? "Active" : "Paused"}
                    </span>
                  </button>
                </div>
                {skill.description.length > 0 && (
                  <p className="tsp-card-desc">{skill.description}</p>
                )}
                <div className="tsp-card-actions">
                  <button
                    type="button"
                    className="btn btn-quiet"
                    data-tsp-edit={skill.id}
                    disabled={isEditing}
                    onClick={() => {
                      setActionError(null);
                      setCreating(false);
                      setNewForm(null);
                      setEditForm({ id: skill.id, form: formForSkill(skill) });
                    }}
                  >
                    Edit
                  </button>
                  {armedId === skill.id ? (
                    <>
                      <button
                        type="button"
                        className="btn btn-crit"
                        data-tsp-delete={skill.id}
                        disabled={busyId === skill.id}
                        onClick={() => void handleDelete(skill)}
                      >
                        {busyId === skill.id ? "Deleting…" : "Confirm delete"}
                      </button>
                      <button
                        type="button"
                        className="btn btn-quiet"
                        disabled={busyId === skill.id}
                        onClick={() => setArmedId(null)}
                      >
                        Keep
                      </button>
                    </>
                  ) : (
                    <button
                      type="button"
                      className="btn btn-quiet tsp-delete-btn"
                      data-tsp-delete={skill.id}
                      onClick={() => setArmedId(skill.id)}
                    >
                      Delete
                    </button>
                  )}
                </div>

                {isEditing && editForm && (
                  <div className="tsp-edit-form" data-tsp-edit-form={skill.id}>
                    <label className="tsp-field">
                      <span className="tsp-field-label">Name</span>
                      <input
                        className="tsp-input"
                        value={editForm.form.name}
                        onChange={(e) =>
                          setEditForm({
                            ...editForm,
                            form: { ...editForm.form, name: e.target.value },
                          })
                        }
                      />
                    </label>
                    <label className="tsp-field">
                      <span className="tsp-field-label">Short description</span>
                      <input
                        className="tsp-input"
                        value={editForm.form.description}
                        onChange={(e) =>
                          setEditForm({
                            ...editForm,
                            form: { ...editForm.form, description: e.target.value },
                          })
                        }
                      />
                    </label>
                    <div className="tsp-field">
                      <span className="tsp-field-label">Scope</span>
                      <div className="tsp-scope-checks">
                        <ScopeCheckbox
                          label="All Tomtes (shared)"
                          checked={editForm.form.tomte_ids.length === 0}
                          onChange={() =>
                            setEditForm({
                              ...editForm,
                              form: { ...editForm.form, tomte_ids: [] },
                            })
                          }
                        />
                        {props.allTomtes.map((tomte) => (
                          <ScopeCheckbox
                            key={tomte.id}
                            label={tomte.name}
                            checked={editForm.form.tomte_ids.includes(tomte.id)}
                            onChange={(checked) =>
                              setEditForm({
                                ...editForm,
                                form: {
                                  ...editForm.form,
                                  tomte_ids: checked
                                    ? [...editForm.form.tomte_ids, tomte.id]
                                    : editForm.form.tomte_ids.filter((id) => id !== tomte.id),
                                },
                              })
                            }
                          />
                        ))}
                      </div>
                    </div>
                    <label className="tsp-field">
                      <span className="tsp-field-label">Playbook (Markdown)</span>
                      <textarea
                        className="tsp-textarea"
                        rows={8}
                        value={editForm.form.body_md}
                        onChange={(e) =>
                          setEditForm({
                            ...editForm,
                            form: { ...editForm.form, body_md: e.target.value },
                          })
                        }
                      />
                      <span
                        className={`tsp-size-indicator${
                          skillBodyBytes(editForm.form.body_md) > SKILL_BODY_MAX_BYTES
                            ? " over"
                            : ""
                        }`}
                      >
                        {formatBytes(skillBodyBytes(editForm.form.body_md))} /{" "}
                        {formatBytes(SKILL_BODY_MAX_BYTES)}
                      </span>
                    </label>
                    <div className="tsp-form-actions">
                      <button
                        type="button"
                        className="btn btn-primary"
                        disabled={saving}
                        onClick={() => void submitEdit()}
                      >
                        {saving ? "Saving…" : "Save"}
                      </button>
                      <button
                        type="button"
                        className="btn btn-quiet"
                        disabled={saving}
                        onClick={() => setEditForm(null)}
                      >
                        Cancel
                      </button>
                    </div>
                  </div>
                )}
              </div>
            );
          })}
        </div>
      )}

      {creating && newForm && (
        <div className="tsp-new-form" data-tsp-new-form>
          <div className="tsp-new-form-head">
            <span className="tsp-title">New Playbook</span>
            <button
              type="button"
              className="tsp-banner-dismiss"
              aria-label="Close new playbook form"
              onClick={() => {
                setCreating(false);
                setNewForm(null);
              }}
            >
              ×
            </button>
          </div>
          <label className="tsp-field">
            <span className="tsp-field-label">Name</span>
            <input
              className="tsp-input"
              data-tsp-form-name
              value={newForm.name}
              onChange={(e) => setNewForm({ ...newForm, name: e.target.value })}
            />
          </label>
          <label className="tsp-field">
            <span className="tsp-field-label">Short description</span>
            <input
              className="tsp-input"
              data-tsp-form-desc
              value={newForm.description}
              onChange={(e) => setNewForm({ ...newForm, description: e.target.value })}
            />
          </label>
          <div className="tsp-field">
            <span className="tsp-field-label">Scope</span>
            <div className="tsp-scope-modes">
              <label className="tsp-radio">
                <input
                  type="radio"
                  name="tsp-scope-mode"
                  checked={newForm.scopeMode === "all"}
                  onChange={() => setNewForm({ ...newForm, scopeMode: "all" })}
                />
                All Tomtes (shared)
              </label>
              <label className="tsp-radio">
                <input
                  type="radio"
                  name="tsp-scope-mode"
                  checked={newForm.scopeMode === "active"}
                  onChange={() => setNewForm({ ...newForm, scopeMode: "active" })}
                />
                Only {props.activeTomte.name}
              </label>
              <label className="tsp-radio">
                <input
                  type="radio"
                  name="tsp-scope-mode"
                  checked={newForm.scopeMode === "custom"}
                  onChange={() => setNewForm({ ...newForm, scopeMode: "custom" })}
                />
                Choose Tomtes
              </label>
            </div>
            {newForm.scopeMode === "custom" && (
              <div className="tsp-scope-checks">
                {props.allTomtes.map((tomte) => (
                  <ScopeCheckbox
                    key={tomte.id}
                    label={tomte.name}
                    checked={newForm.customIds.includes(tomte.id)}
                    onChange={(checked) =>
                      setNewForm({
                        ...newForm,
                        customIds: checked
                          ? [...newForm.customIds, tomte.id]
                          : newForm.customIds.filter((id) => id !== tomte.id),
                      })
                    }
                  />
                ))}
              </div>
            )}
          </div>
          <label className="tsp-field">
            <span className="tsp-field-label">Playbook (Markdown)</span>
            <textarea
              className="tsp-textarea"
              rows={8}
              data-tsp-form-body
              value={newForm.body_md}
              onChange={(e) => setNewForm({ ...newForm, body_md: e.target.value })}
            />
            <span
              className={`tsp-size-indicator${
                skillBodyBytes(newForm.body_md) > SKILL_BODY_MAX_BYTES ? " over" : ""
              }`}
            >
              {formatBytes(skillBodyBytes(newForm.body_md))} /{" "}
              {formatBytes(SKILL_BODY_MAX_BYTES)}
            </span>
          </label>
          <div className="tsp-form-actions">
            <button
              type="button"
              className="btn btn-primary"
              data-tsp-form-submit
              disabled={saving}
              onClick={() => void submitNew()}
            >
              {saving ? "Creating…" : "Create Playbook"}
            </button>
            <button
              type="button"
              className="btn btn-quiet"
              disabled={saving}
              onClick={() => {
                setCreating(false);
                setNewForm(null);
              }}
            >
              Cancel
            </button>
          </div>
        </div>
      )}
    </div>
  );
}

function ScopeCheckbox(props: {
  label: string;
  checked: boolean;
  onChange: (checked: boolean) => void;
}): React.ReactElement {
  return (
    <label className="tsp-check">
      <input
        type="checkbox"
        checked={props.checked}
        onChange={(e) => props.onChange(e.target.checked)}
      />
      {props.label}
    </label>
  );
}

export default TomteSkillsPanel;