import { useEffect, useMemo, useState, type FormEvent } from "react";
import {
  type CompanionAccess,
  type InferenceEndpoint,
  type Project,
  api,
} from "./api";
import { baseName, projectDisplayName } from "./appShared";
import { CloseIcon, CopyButton } from "./ui";

export function ProjectSettingsModal({
  project,
  allProjects,
  endpoints,
  onClose,
  onRefresh,
  onArchive,
  onUnarchive,
}: {
  project: Project;
  allProjects: Project[];
  endpoints: InferenceEndpoint[] | null;
  onClose: () => void;
  onRefresh: () => Promise<void>;
  onArchive: (id: string) => Promise<void>;
  onUnarchive: (id: string) => Promise<void>;
}) {
  const [fresh, setFresh] = useState<Project>(project);
  const [name, setName] = useState(project.name ?? "");
  const [defaultModel, setDefaultModel] = useState(project.default_model ?? "");
  const [repoURL, setRepoURL] = useState(project.repo_url ?? "");
  const [saving, setSaving] = useState(false);
  const [savedMsg, setSavedMsg] = useState<string | null>(null);
  const [error, setError] = useState<string | null>(null);

  const [attachId, setAttachId] = useState("");
  const [attachAccess, setAttachAccess] = useState<CompanionAccess>("rw");
  const [companionBusy, setCompanionBusy] = useState<string | null>(null);
  const [archiveBusy, setArchiveBusy] = useState(false);

  // Sync from prop when parent list refreshes or another project is opened.
  useEffect(() => {
    setFresh(project);
    setName(project.name ?? "");
    setDefaultModel(project.default_model ?? "");
    setRepoURL(project.repo_url ?? "");
    setSavedMsg(null);
    setError(null);
  }, [project.id, project.name, project.default_model, project.repo_url, project.archived_at, project.git_remote_url, project.companions]);

  // Fetch latest project metadata (including git_remote_url & companions) on open.
  useEffect(() => {
    let cancelled = false;
    api
      .getProject(project.id)
      .then((p) => {
        if (cancelled) return;
        setFresh(p);
        setName(p.name ?? "");
        setDefaultModel(p.default_model ?? "");
        setRepoURL(p.repo_url ?? "");
      })
      .catch(() => {});
    return () => {
      cancelled = true;
    };
  }, [project.id]);

  const modelChoices = useMemo(() => {
    const seen = new Set<string>();
    const out: string[] = [];
    for (const ep of endpoints ?? []) {
      for (const m of ep.models ?? []) {
        if (m && !seen.has(m)) {
          seen.add(m);
          out.push(m);
        }
      }
    }
    return out.sort((a, b) => a.localeCompare(b));
  }, [endpoints]);

  const companions = fresh.companions ?? [];
  const projectById = useMemo(
    () => new Map(allProjects.map((p) => [p.id, p])),
    [allProjects],
  );

  const attachCandidates = useMemo(
    () =>
      allProjects.filter(
        (p) =>
          p.id !== fresh.id &&
          !p.archived_at &&
          p.is_git_repo &&
          !companions.some((c) => c.companion_project_id === p.id),
      ),
    [allProjects, fresh.id, companions],
  );

  useEffect(() => {
    if (attachCandidates.length === 0) {
      setAttachId("");
    } else if (!attachCandidates.some((c) => c.id === attachId)) {
      setAttachId(attachCandidates[0].id);
    }
  }, [attachCandidates, attachId]);

  const reloadOne = async (): Promise<void> => {
    const [updated] = await Promise.all([api.getProject(fresh.id), onRefresh()]);
    setFresh(updated);
  };

  const handleSave = async (ev: FormEvent): Promise<void> => {
    ev.preventDefault();
    if (saving) return;
    setSaving(true);
    setError(null);
    setSavedMsg(null);
    try {
      const updated = await api.updateProject(fresh.id, {
        name: name.trim(),
        default_model: defaultModel.trim(),
        repo_url: repoURL.trim(),
      });
      setFresh(updated);
      setName(updated.name ?? "");
      setDefaultModel(updated.default_model ?? "");
      setRepoURL(updated.repo_url ?? "");
      setSavedMsg("Saved");
      await onRefresh();
    } catch (e) {
      setError(e instanceof Error ? e.message : String(e));
    } finally {
      setSaving(false);
    }
  };

  const handleAttachCompanion = async (): Promise<void> => {
    if (!attachId || companionBusy !== null || fresh.archived_at) return;
    setCompanionBusy("attach");
    setError(null);
    try {
      await api.linkProjectCompanion(fresh.id, attachId, attachAccess);
      await reloadOne();
    } catch (e) {
      setError(e instanceof Error ? e.message : String(e));
    } finally {
      setCompanionBusy(null);
    }
  };

  const handleToggleCompanion = async (
    companionProjectId: string,
    nextAccess: CompanionAccess,
  ): Promise<void> => {
    if (companionBusy !== null || fresh.archived_at) return;
    setCompanionBusy("toggle:" + companionProjectId);
    setError(null);
    try {
      await api.linkProjectCompanion(fresh.id, companionProjectId, nextAccess);
      await reloadOne();
    } catch (e) {
      setError(e instanceof Error ? e.message : String(e));
    } finally {
      setCompanionBusy(null);
    }
  };

  const handleRemoveCompanion = async (companionProjectId: string): Promise<void> => {
    if (companionBusy !== null) return;
    setCompanionBusy("remove:" + companionProjectId);
    setError(null);
    try {
      await api.unlinkProjectCompanion(fresh.id, companionProjectId);
      await reloadOne();
    } catch (e) {
      setError(e instanceof Error ? e.message : String(e));
    } finally {
      setCompanionBusy(null);
    }
  };

  const handleToggleArchive = async (): Promise<void> => {
    if (archiveBusy) return;
    setArchiveBusy(true);
    setError(null);
    try {
      if (fresh.archived_at) {
        await onUnarchive(fresh.id);
      } else {
        await onArchive(fresh.id);
      }
      const updated = await api.getProject(fresh.id);
      setFresh(updated);
    } catch (e) {
      setError(e instanceof Error ? e.message : String(e));
    } finally {
      setArchiveBusy(false);
    }
  };

  const isArchived = Boolean(fresh.archived_at);
  const displayName = projectDisplayName(fresh);

  return (
    <div
      className="dialog-backdrop"
      data-project-settings-backdrop
      onMouseDown={(ev) => {
        if (ev.target === ev.currentTarget) onClose();
      }}
      onKeyDown={(ev) => {
        if (ev.key === "Escape") onClose();
      }}
    >
      <div
        className="dialog proj-settings-dialog"
        role="dialog"
        aria-modal="true"
        aria-label={`Project settings: ${displayName}`}
        data-project-settings-modal={fresh.id}
        onClick={(ev) => ev.stopPropagation()}
      >
        <div className="proj-settings-head">
          <div className="proj-settings-head-title">
            <div className="dialog-title">Project Settings</div>
            <div className="proj-settings-subtitle">
              <span>{displayName}</span>
              {isArchived && <span className="proj-settings-pill proj-settings-pill-warn">archived</span>}
            </div>
          </div>
          <button
            type="button"
            className="btn-ghost proj-settings-close"
            aria-label="Close project settings"
            data-project-settings-close
            onClick={onClose}
          >
            <CloseIcon />
          </button>
        </div>

        {error && (
          <div className="proj-settings-error" role="alert" data-project-settings-error>
            {error}
          </div>
        )}

        <div className="proj-settings-body">
          <section className="proj-settings-section" aria-label="Project identity">
            <div className="proj-settings-section-title">Inspector</div>
            <div className="proj-settings-kv">
              <div className="proj-settings-kv-row">
                <span className="proj-settings-kv-label">Project ID</span>
                <span className="proj-settings-kv-val">
                  <code className="proj-settings-mono" data-proj-id>
                    {fresh.id}
                  </code>
                  <CopyButton text={fresh.id} label="Copy project ID" />
                </span>
              </div>
              <div className="proj-settings-kv-row">
                <span className="proj-settings-kv-label">Disk Path</span>
                <span className="proj-settings-kv-val">
                  <code className="proj-settings-mono" data-proj-path title={fresh.path}>
                    {fresh.path}
                  </code>
                  <CopyButton text={fresh.path} label="Copy local disk path" />
                </span>
              </div>
              <div className="proj-settings-kv-row">
                <span className="proj-settings-kv-label">Git Origin Remote</span>
                <span className="proj-settings-kv-val">
                  {fresh.git_remote_url ? (
                    <>
                      <code
                        className="proj-settings-mono proj-settings-remote"
                        data-proj-git-remote
                        title={fresh.git_remote_url}
                      >
                        {fresh.git_remote_url}
                      </code>
                      <CopyButton text={fresh.git_remote_url} label="Copy git origin remote" />
                    </>
                  ) : (
                    <span className="proj-settings-muted" data-proj-git-remote>
                      {fresh.is_git_repo ? "No origin remote configured" : "Not a git repository"}
                    </span>
                  )}
                </span>
              </div>
            </div>
          </section>

          <form className="proj-settings-section proj-settings-form" onSubmit={(ev) => void handleSave(ev)}>
            <div className="proj-settings-section-title">Configuration</div>
            <div className="field">
              <label className="label" htmlFor="ps-name">
                Display Name
              </label>
              <input
                id="ps-name"
                className="input"
                data-proj-name-input
                value={name}
                placeholder={baseName(fresh.path)}
                onChange={(ev) => {
                  setName(ev.target.value);
                  setSavedMsg(null);
                }}
              />
            </div>
            <div className="field">
              <label className="label" htmlFor="ps-model">
                Default Model
              </label>
              <input
                id="ps-model"
                className="input mono"
                list="ps-model-options"
                data-proj-model-input
                value={defaultModel}
                placeholder="server default"
                onChange={(ev) => {
                  setDefaultModel(ev.target.value);
                  setSavedMsg(null);
                }}
              />
              {modelChoices.length > 0 && (
                <datalist id="ps-model-options">
                  {modelChoices.map((m) => (
                    <option key={m} value={m} />
                  ))}
                </datalist>
              )}
            </div>
            <div className="field">
              <label className="label" htmlFor="ps-repo-url">
                SCM Repo URL (optional)
              </label>
              <input
                id="ps-repo-url"
                className="input mono"
                data-proj-repo-url-input
                value={repoURL}
                placeholder="https://git.example.com/owner/repo"
                onChange={(ev) => {
                  setRepoURL(ev.target.value);
                  setSavedMsg(null);
                }}
              />
            </div>
            <div className="proj-settings-form-actions">
              <button
                type="submit"
                className="btn btn-primary"
                disabled={saving}
                data-proj-save
              >
                {saving ? "Saving…" : "Save changes"}
              </button>
              {savedMsg && (
                <span className="proj-settings-saved" data-proj-saved>
                  {savedMsg}
                </span>
              )}
            </div>
          </form>

          <section className="proj-settings-section" aria-label="Connected companion repositories">
            <div className="proj-settings-section-title">Connected Companion Repos</div>
            {companions.length === 0 ? (
              <div className="proj-settings-muted" data-proj-companions-empty>
                No companion repositories linked.
              </div>
            ) : (
              <ul className="proj-settings-companions" data-proj-companions-list>
                {companions.map((c) => {
                  const cp = projectById.get(c.companion_project_id);
                  const compName = c.name || (cp ? projectDisplayName(cp) : c.companion_project_id);
                  const compPath = c.path || cp?.path || "";
                  const compRemote = c.git_remote_url || cp?.git_remote_url || "";
                  const nextAccess: CompanionAccess = c.access === "rw" ? "ro" : "rw";
                  const busy = companionBusy !== null;
                  return (
                    <li
                      key={c.companion_project_id}
                      className="proj-settings-companion-row"
                      data-proj-companion-item={c.companion_project_id}
                    >
                      <div className="proj-settings-companion-info">
                        <div className="proj-settings-companion-name">{compName}</div>
                        {compPath && (
                          <div className="proj-settings-mono proj-settings-companion-meta" title={compPath}>
                            {compPath}
                          </div>
                        )}
                        {compRemote && (
                          <div
                            className="proj-settings-mono proj-settings-companion-remote"
                            data-proj-companion-remote={c.companion_project_id}
                            title={compRemote}
                          >
                            {compRemote}
                          </div>
                        )}
                      </div>
                      <div className="proj-settings-companion-actions">
                        <button
                          type="button"
                          className={
                            "proj-settings-access-btn " +
                            (c.access === "rw" ? "proj-settings-access-rw" : "proj-settings-access-ro")
                          }
                          disabled={busy || isArchived}
                          data-proj-companion-toggle={c.companion_project_id}
                          title={`Switch ${compName} to ${nextAccess === "rw" ? "read-write (rw)" : "read-only (ro)"}`}
                          onClick={() => void handleToggleCompanion(c.companion_project_id, nextAccess)}
                        >
                          {c.access}
                        </button>
                        <button
                          type="button"
                          className="btn-ghost proj-settings-remove-btn"
                          disabled={busy}
                          data-proj-companion-remove={c.companion_project_id}
                          onClick={() => void handleRemoveCompanion(c.companion_project_id)}
                        >
                          Remove
                        </button>
                      </div>
                    </li>
                  );
                })}
              </ul>
            )}

            <div className="proj-settings-attach-row">
              <select
                className="select proj-settings-attach-select"
                aria-label="Select companion project to attach"
                data-proj-companion-select
                value={attachId}
                disabled={attachCandidates.length === 0 || companionBusy !== null || isArchived}
                onChange={(ev) => setAttachId(ev.target.value)}
              >
                {attachCandidates.length === 0 ? (
                  <option value="">No other active git projects available</option>
                ) : (
                  attachCandidates.map((p) => (
                    <option key={p.id} value={p.id}>
                      {projectDisplayName(p)} — {p.git_remote_url || p.path}
                    </option>
                  ))
                )}
              </select>
              <select
                className="select proj-settings-attach-access"
                aria-label="Companion access mode"
                data-proj-companion-access
                value={attachAccess}
                disabled={companionBusy !== null || isArchived}
                onChange={(ev) => setAttachAccess(ev.target.value as CompanionAccess)}
              >
                <option value="rw">rw</option>
                <option value="ro">ro</option>
              </select>
              <button
                type="button"
                className="btn btn-quiet"
                disabled={!attachId || companionBusy !== null || isArchived}
                data-proj-companion-attach
                onClick={() => void handleAttachCompanion()}
              >
                + Attach companion
              </button>
            </div>
            {isArchived && (
              <div className="proj-settings-muted">
                Unarchive this project to attach or modify companion access.
              </div>
            )}
          </section>

          <section className="proj-settings-footer" aria-label="Archive state">
            <div className="proj-settings-archive-info">
              <span className="proj-settings-kv-label">Archive State</span>
              <span className="proj-settings-muted">
                {isArchived
                  ? `Archived (${fresh.archived_at})`
                  : "Active — visible in the main project rail"}
              </span>
            </div>
            <button
              type="button"
              className={isArchived ? "btn btn-primary" : "btn btn-quiet"}
              disabled={archiveBusy}
              data-proj-archive-toggle
              onClick={() => void handleToggleArchive()}
            >
              {archiveBusy
                ? isArchived
                  ? "Unarchiving…"
                  : "Archiving…"
                : isArchived
                  ? "Unarchive project"
                  : "Archive project"}
            </button>
          </section>
        </div>
      </div>
    </div>
  );
}
