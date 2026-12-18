import { useCallback, useEffect, useId, useMemo, useRef, useState } from "react";
import {
  type HarnessInfo,
  type HarnessModel,
  type InferenceEndpoint,
  type PathSuggestResponse,
  type PathSuggestion,
  type Project,
  type ProjectWorktreesResponse,
  type WorkspaceStrategy,
  api,
  isAbortError,
} from "./api";
import {
  baseName,
  decodeEndpointModelOption,
  discoveredChatModelOptions,
  encodeEndpointModelOption,
  harnessDefaultModelLabel,
  harnessUsesEndpoint,
  pickDefaultHarness,
  projectDisplayName,
} from "./appShared";

function probedModels(endpoints: InferenceEndpoint[] | null): string[] {
  const seen = new Set<string>();
  const out: string[] = [];
  for (const ep of endpoints ?? []) {
    for (const m of ep.models) {
      if (m !== "" && !seen.has(m)) {
        seen.add(m);
        out.push(m);
      }
    }
  }
  const lead = ["worker", "worker2"];
  out.sort((a, b) => {
    const ia = lead.indexOf(a);
    const ib = lead.indexOf(b);
    if (ia !== -1 || ib !== -1) {
      if (ia === -1) return 1;
      if (ib === -1) return -1;
      return ia - ib;
    }
    return a.localeCompare(b);
  });
  return out;
}

const CUSTOM_MODEL_VALUE = "__custom__";
export const PATH_SUGGEST_DEBOUNCE_MS = 120;

export async function resolveLocalDesktopBrowse(
  bridge?: Window["workbenchDesktop"],
): Promise<boolean> {
  if (!bridge || typeof bridge.chooseDirectory !== "function") {
    return false;
  }
  if (bridge.mode === "remote") {
    return false;
  }
  if (typeof bridge.listProfiles === "function") {
    try {
      const res = await bridge.listProfiles();
      if (res && typeof res.active === "string" && res.active.trim() !== "") {
        return false;
      }
    } catch {
      return false;
    }
  }
  if (typeof bridge.getToken === "function") {
    try {
      const tok = await bridge.getToken();
      if (typeof tok === "string" && tok.trim() !== "") {
        return false;
      }
    } catch {
      // Ignore bridge error and keep conservative check below.
    }
  }
  return true;
}

export function splitPathMatch(
  text: string,
  query: string,
): [string, string, string] {
  const q = query.trim();
  if (!q) return [text, "", ""];
  const segment = q.split(/[\\/]/).filter(Boolean).pop() ?? q;
  if (!segment) return [text, "", ""];
  const idx = text.toLowerCase().indexOf(segment.toLowerCase());
  if (idx < 0) return [text, "", ""];
  return [
    text.slice(0, idx),
    text.slice(idx, idx + segment.length),
    text.slice(idx + segment.length),
  ];
}

export function canPickSuggestionOnEnter(opts: {
  suggestOpen: boolean;
  suggestions: readonly PathSuggestion[];
  activeIdx: number;
  currentPath: string;
  suggestionsQuery: string | null;
}): boolean {
  const { suggestOpen, suggestions, activeIdx, currentPath, suggestionsQuery } =
    opts;
  return (
    suggestOpen &&
    suggestionsQuery === currentPath &&
    activeIdx >= 0 &&
    activeIdx < suggestions.length
  );
}

export interface PathSuggestState {
  suggestions: PathSuggestion[];
  suggestionsQuery: string | null;
  open: boolean;
  activeIdx: number;
}

export function createPathSuggestController(opts: {
  suggestPaths: (
    prefix: string,
    reqOpts?: { root?: string; signal?: AbortSignal },
  ) => Promise<PathSuggestResponse>;
  debounceMs?: number;
  onState: (next: PathSuggestState) => void;
}) {
  const debounceMs = opts.debounceMs ?? PATH_SUGGEST_DEBOUNCE_MS;
  let seq = 0;
  let abortCtrl: AbortController | null = null;
  let timer: ReturnType<typeof setTimeout> | null = null;

  const cancelPending = () => {
    if (timer !== null) {
      clearTimeout(timer);
      timer = null;
    }
    abortCtrl?.abort();
    abortCtrl = null;
    seq += 1;
  };

  const dismiss = () => {
    cancelPending();
    opts.onState({
      suggestions: [],
      suggestionsQuery: null,
      open: false,
      activeIdx: -1,
    });
  };

  const schedule = (prefix: string) => {
    cancelPending();
    const runSeq = ++seq;
    timer = setTimeout(() => {
      timer = null;
      const ac = new AbortController();
      abortCtrl = ac;
      opts
        .suggestPaths(prefix, { signal: ac.signal })
        .then((res) => {
          if (ac.signal.aborted || runSeq !== seq) return;
          if (abortCtrl === ac) abortCtrl = null;
          const list = Array.isArray(res?.suggestions) ? res.suggestions : [];
          opts.onState({
            suggestions: list,
            suggestionsQuery: prefix,
            open: list.length > 0,
            activeIdx: list.length > 0 ? 0 : -1,
          });
        })
        .catch((err) => {
          if (ac.signal.aborted || isAbortError(err) || runSeq !== seq) {
            return;
          }
          if (abortCtrl === ac) abortCtrl = null;
          opts.onState({
            suggestions: [],
            suggestionsQuery: null,
            open: false,
            activeIdx: -1,
          });
        });
    }, debounceMs);
  };

  const hasPending = () => timer !== null || abortCtrl !== null;

  const dismissIfOutside = (isInside: boolean): boolean => {
    if (isInside) return false;
    dismiss();
    return true;
  };

  return { cancelPending, dismiss, dismissIfOutside, schedule, hasPending };
}

export function NewProjectForm({
  endpoints,
  onCreate,
  onCancel,
  onSubmittingChange,
  suggestPaths = api.suggestPaths,
}: {
  endpoints?: InferenceEndpoint[] | null;
  onCreate: (
    path: string,
    model: string,
    repoUrl?: string,
    endpointId?: string,
  ) => Promise<string | null | void> | string | null | void;
  onCancel: () => void;
  onSubmittingChange?: (submitting: boolean) => void;
  suggestPaths?: (
    prefix: string,
    opts?: { root?: string; signal?: AbortSignal },
  ) => Promise<PathSuggestResponse>;
}) {
  const [path, setPath] = useState("");
  const [repoUrl, setRepoUrl] = useState("");
  const [selectedModel, setSelectedModel] = useState("");
  const [customModel, setCustomModel] = useState("");
  const [submitting, setSubmitting] = useState(false);
  const [error, setError] = useState<string | null>(null);
  const [suggestions, setSuggestions] = useState<PathSuggestion[]>([]);
  const [suggestionsQuery, setSuggestionsQuery] = useState<string | null>(null);
  const [suggestOpen, setSuggestOpen] = useState(false);
  const [activeIdx, setActiveIdx] = useState(-1);
  const [canLocalBrowse, setCanLocalBrowse] = useState(false);
  const [browsing, setBrowsing] = useState(false);
  const submittingRef = useRef(false);
  const suggestPathsRef = useRef(suggestPaths);
  suggestPathsRef.current = suggestPaths;
  const comboWrapRef = useRef<HTMLDivElement>(null);
  const pathInputRef = useRef<HTMLInputElement>(null);
  const listboxId = useId();

  useEffect(() => {
    return () => {
      onSubmittingChange?.(false);
    };
  }, [onSubmittingChange]);

  useEffect(() => {
    let cancelled = false;
    const bridge =
      typeof window !== "undefined" ? window.workbenchDesktop : undefined;
    void resolveLocalDesktopBrowse(bridge).then((ok) => {
      if (!cancelled) setCanLocalBrowse(ok);
    });
    return () => {
      cancelled = true;
    };
  }, []);

  const suggestCtrl = useMemo(
    () =>
      createPathSuggestController({
        suggestPaths: (prefix, reqOpts) =>
          suggestPathsRef.current(prefix, reqOpts),
        onState: (next) => {
          setSuggestions(next.suggestions);
          setSuggestionsQuery(next.suggestionsQuery);
          setSuggestOpen(next.open);
          setActiveIdx(next.activeIdx);
        },
      }),
    [],
  );

  const dismissSuggestions = useCallback(() => {
    suggestCtrl.dismiss();
  }, [suggestCtrl]);

  useEffect(() => suggestCtrl.cancelPending, [suggestCtrl]);

  const scheduleSuggest = useCallback(
    (prefix: string) => {
      suggestCtrl.schedule(prefix);
    },
    [suggestCtrl],
  );

  // B8: Keep outside-click dismissal active whenever the form is mounted (not
  // only after suggestOpen becomes true!) so clicking outside mid-debounce or
  // while a fetch is in flight cancels the timer + AbortController and can
  // never reopen the dropdown later.
  const suggestOpenRef = useRef(false);
  suggestOpenRef.current = suggestOpen;
  useEffect(() => {
    const onOutside = (ev: MouseEvent) => {
      if (!suggestOpenRef.current && !suggestCtrl.hasPending()) return;
      const inside =
        comboWrapRef.current !== null &&
        ev.target instanceof Node &&
        comboWrapRef.current.contains(ev.target);
      suggestCtrl.dismissIfOutside(inside);
    };
    document.addEventListener("mousedown", onOutside);
    return () => document.removeEventListener("mousedown", onOutside);
  }, [suggestCtrl]);

  const pickSuggestion = useCallback(
    (item: PathSuggestion) => {
      dismissSuggestions();
      setPath(item.path);
      if (error) setError(null);
      pathInputRef.current?.focus();
    },
    [dismissSuggestions, error],
  );

  const handleBrowse = async (): Promise<void> => {
    const chooser = window.workbenchDesktop?.chooseDirectory;
    if (!canLocalBrowse || typeof chooser !== "function" || browsing) return;
    setBrowsing(true);
    try {
      const chosen = await chooser();
      if (typeof chosen === "string" && chosen.trim() !== "") {
        dismissSuggestions();
        setPath(chosen.trim());
        if (error) setError(null);
        pathInputRef.current?.focus();
      }
    } catch (e) {
      setError(e instanceof Error ? e.message : String(e));
    } finally {
      setBrowsing(false);
    }
  };

  const handlePathKeyDown = (ev: React.KeyboardEvent<HTMLInputElement>): void => {
    if (ev.key === "Escape") {
      const hadPendingOrOpen = suggestOpen || suggestCtrl.hasPending();
      dismissSuggestions();
      if (hadPendingOrOpen) {
        ev.preventDefault();
        ev.stopPropagation();
      }
      return;
    }
    if (!suggestOpen || suggestions.length === 0 || suggestionsQuery !== path) {
      if (
        ev.key === "ArrowDown" &&
        suggestions.length > 0 &&
        suggestionsQuery === path
      ) {
        ev.preventDefault();
        setSuggestOpen(true);
        setActiveIdx(0);
      }
      return;
    }
    if (ev.key === "ArrowDown") {
      ev.preventDefault();
      setActiveIdx((cur) => (cur + 1) % suggestions.length);
      return;
    }
    if (ev.key === "ArrowUp") {
      ev.preventDefault();
      setActiveIdx((cur) => (cur <= 0 ? suggestions.length - 1 : cur - 1));
      return;
    }
    if (
      ev.key === "Enter" &&
      canPickSuggestionOnEnter({
        suggestOpen,
        suggestions,
        activeIdx,
        currentPath: path,
        suggestionsQuery,
      })
    ) {
      ev.preventDefault();
      pickSuggestion(suggestions[activeIdx]!);
    }
  };

  const modelOptions = discoveredChatModelOptions(endpoints);
  const showEndpointTag =
    new Set(modelOptions.map((o) => o.endpointId)).size > 1;
  const isCustomModel = selectedModel === CUSTOM_MODEL_VALUE;
  const hasPath = path.trim() !== "";
  const hasRepoUrl = repoUrl.trim() !== "";

  const handleSubmit = async (ev: React.FormEvent): Promise<void> => {
    ev.preventDefault();
    if (submittingRef.current) return;
    if (!hasPath && !hasRepoUrl) {
      setError("Enter a local folder path or a repository URL.");
      return;
    }
    let effectiveModel = "";
    let effectiveEndpointId: string | undefined;
    if (isCustomModel) {
      effectiveModel = customModel.trim();
    } else if (selectedModel !== "") {
      const decoded = decodeEndpointModelOption(selectedModel);
      if (decoded) {
        effectiveModel = decoded.model;
        effectiveEndpointId = decoded.endpointId;
      } else {
        effectiveModel = selectedModel.trim();
      }
    }
    submittingRef.current = true;
    setSubmitting(true);
    onSubmittingChange?.(true);
    setError(null);
    try {
      const result = await onCreate(
        hasPath ? path.trim() : "",
        effectiveModel,
        hasRepoUrl ? repoUrl.trim() : undefined,
        effectiveEndpointId,
      );
      if (typeof result === "string" && result.trim() !== "") {
        setError(result.trim());
      }
    } catch (e) {
      setError(e instanceof Error ? e.message : String(e));
    } finally {
      submittingRef.current = false;
      setSubmitting(false);
      onSubmittingChange?.(false);
    }
  };

  return (
    <form
      className="form dialog-form"
      onSubmit={(ev) => {
        void handleSubmit(ev);
      }}
    >
      <div className="dialog-title">Add project</div>
      <div className="field">
        <label className="label" htmlFor="np-path">
          Local folder (absolute path)
        </label>
        <div className="path-suggest-wrap" ref={comboWrapRef}>
          <div className="path-input-row">
            <input
              ref={pathInputRef}
              id="np-path"
              className="input mono"
              role="combobox"
              aria-autocomplete="list"
              aria-expanded={suggestOpen}
              aria-controls={listboxId}
              aria-activedescendant={
                suggestOpen && activeIdx >= 0
                  ? `${listboxId}-opt-${activeIdx}`
                  : undefined
              }
              autoFocus
              autoComplete="off"
              disabled={submitting}
              value={path}
              placeholder="/home/dev/src/repo"
              onFocus={() => {
                if (suggestions.length > 0 && suggestionsQuery === path) {
                  setSuggestOpen(true);
                } else {
                  scheduleSuggest(path);
                }
              }}
              onChange={(ev) => {
                const next = ev.target.value;
                setPath(next);
                if (error) setError(null);
                // B8: Immediately invalidate stale suggestions on edit so
                // pressing Enter before the debounced fetch finishes can never
                // pick a suggestion from the previous prefix.
                dismissSuggestions();
                scheduleSuggest(next);
              }}
              onKeyDown={handlePathKeyDown}
            />
            {canLocalBrowse && (
              <button
                type="button"
                className="btn btn-quiet path-browse-btn"
                data-path-browse
                disabled={submitting || browsing}
                onClick={() => {
                  void handleBrowse();
                }}
              >
                {browsing ? "Browsing…" : "Browse…"}
              </button>
            )}
          </div>
          {suggestOpen && suggestions.length > 0 && (
            <div
              id={listboxId}
              role="listbox"
              className="path-suggest-list"
              data-path-suggestions
              aria-label="Folder suggestions"
            >
              {suggestions.map((item, idx) => {
                const isActive = idx === activeIdx;
                const [pre, hit, post] = splitPathMatch(item.name, path);
                return (
                  <button
                    key={item.path}
                    id={`${listboxId}-opt-${idx}`}
                    type="button"
                    role="option"
                    aria-selected={isActive}
                    className={
                      "path-suggest-item" + (isActive ? " is-active" : "")
                    }
                    data-path-suggestion={item.path}
                    onMouseEnter={() => setActiveIdx(idx)}
                    onMouseDown={(ev) => {
                      ev.preventDefault();
                      pickSuggestion(item);
                    }}
                  >
                    <div className="path-suggest-main">
                      <span className="path-suggest-name mono">
                        {pre}
                        {hit !== "" && (
                          <mark className="path-suggest-match">{hit}</mark>
                        )}
                        {post}
                      </span>
                      <span className="path-suggest-badges">
                        {item.recent && (
                          <span
                            className="path-badge path-badge-recent"
                            data-path-badge="recent"
                          >
                            Recent
                          </span>
                        )}
                        <span
                          className={
                            "path-badge " +
                            (item.is_git_repo
                              ? "path-badge-git"
                              : "path-badge-folder")
                          }
                          data-path-badge={item.is_git_repo ? "git" : "folder"}
                        >
                          {item.is_git_repo ? "⑂ Git repo" : "▱ Folder"}
                        </span>
                      </span>
                    </div>
                    <div className="path-suggest-full mono">{item.path}</div>
                  </button>
                );
              })}
            </div>
          )}
        </div>
      </div>
      <div className="field">
        <label className="label" htmlFor="np-repo-url">
          Repository URL (optional)
        </label>
        <input
          id="np-repo-url"
          className="input mono"
          disabled={submitting}
          value={repoUrl}
          placeholder="https://github.com/owner/repo"
          onChange={(ev) => {
            setRepoUrl(ev.target.value);
            if (error) setError(null);
          }}
        />
        <div className="meta">
          Leave the local folder empty to clone a repo from GitHub or Gitea
          instead.
        </div>
      </div>
      <div className="field">
        <label className="label" htmlFor="np-model">
          Default model (optional)
        </label>
        <select
          id="np-model"
          className="input mono"
          data-project-model-select
          disabled={submitting}
          value={selectedModel}
          onChange={(ev) => {
            setSelectedModel(ev.target.value);
            if (error) setError(null);
          }}
        >
          <option value="">Auto (server default)</option>
          {modelOptions.map((opt) => {
            const val = encodeEndpointModelOption(opt.endpointId, opt.model);
            return (
              <option key={val} value={val}>
                {showEndpointTag
                  ? `${opt.model} (${opt.endpointName})`
                  : opt.model}
              </option>
            );
          })}
          <option value={CUSTOM_MODEL_VALUE}>Custom model…</option>
        </select>
        {isCustomModel && (
          <input
            id="np-model-custom"
            className="input mono"
            data-project-model-custom
            disabled={submitting}
            value={customModel}
            placeholder="Enter model name"
            aria-label="Custom default model"
            onChange={(ev) => {
              setCustomModel(ev.target.value);
              if (error) setError(null);
            }}
          />
        )}
      </div>
      {error && (
        <div className="dialog-error" role="alert" data-dialog-error>
          {error}
        </div>
      )}
      <div className="btn-row">
        <button
          className="btn btn-primary"
          type="submit"
          disabled={submitting}
        >
          {submitting ? "Adding…" : "Add project"}
        </button>
        <button
          className="btn-ghost"
          type="button"
          disabled={submitting}
          onClick={() => {
            dismissSuggestions();
            onCancel();
          }}
        >
          Cancel
        </button>
      </div>
    </form>
  );
}

export function NewThreadForm({
  projects,
  endpoints,
  harnesses,
  selectedProject,
  onCreate,
  onCancel,
}: {
  projects: Project[];
  endpoints: InferenceEndpoint[] | null;
  harnesses: HarnessInfo[] | null;
  selectedProject: string | null;
  onCreate: (
    projectId: string,
    title: string,
    model: string,
    workspaceStrategy?: WorkspaceStrategy,
    harnessId?: string,
  ) => void;
  onCancel: () => void;
}) {
  const models = probedModels(endpoints);
  const readyHarnesses = (harnesses ?? []).filter((h) => h.status === "ready");
  const showHarnessPicker =
    readyHarnesses.length > 1 ||
    readyHarnesses.some((h) => h.id !== "native");
  const [projectId, setProjectId] = useState(
    selectedProject ?? projects[0]?.id ?? "",
  );
  const [harnessId, setHarnessId] = useState(() =>
    pickDefaultHarness(harnesses, endpoints),
  );
  // Smart default sync: while the form is open, if harness probing finishes
  // (or endpoints change) and the operator has not manually picked a harness,
  // follow the computed default — and drop any native-prefilled model so a
  // non-native default never carries "worker" into the thread.
  const harnessTouchedRef = useRef(false);
  useEffect(() => {
    if (harnessTouchedRef.current) return;
    const next = pickDefaultHarness(harnesses, endpoints);
    setHarnessId(next);
    if (next !== "native") setModel("");
  }, [harnesses, endpoints]);
  // Only default to the native server's model when the smart default harness
  // is native; a CLI default must never prefill "worker".
  const [model, setModel] = useState(() =>
    pickDefaultHarness(harnesses, endpoints) === "native" &&
    models.includes("worker")
      ? "worker"
      : "",
  );
  const [harnessModels, setHarnessModels] = useState<HarnessModel[] | null>(null);
  const [loadingHarnessModels, setLoadingHarnessModels] = useState(false);
  const harnessModelCache = useRef<Record<string, HarnessModel[]>>({});
  const [title, setTitle] = useState("");
  const [strategyType, setStrategyType] = useState<WorkspaceStrategy["type"]>("worktree");
  const [baseRef, setBaseRef] = useState("");
  const [branchName, setBranchName] = useState("");
  const [startFromOrigin, setStartFromOrigin] = useState(false);
  const [existingPath, setExistingPath] = useState("");
  const [wtInfo, setWtInfo] = useState<ProjectWorktreesResponse | null>(null);

  const selectedProj = projects.find((p) => p.id === projectId) ?? null;
  const selectedHarness = readyHarnesses.find((h) => h.id === harnessId) ?? null;
  const isPluginHarness = harnessId !== "native";
  const harnessUsesLanes = harnessUsesEndpoint(selectedHarness ?? harnessId, harnesses);
  // An external CLI harness with no model catalog (still loading, probe
  // failed, or an empty catalog — codex-cli/gemini-cli answer with []) runs
  // on whatever its own CLI is configured with — never claim the native
  // server's default ("worker"/swarm1…) as the model for such a thread.
  const externalHarnessNoCatalog =
    isPluginHarness &&
    (harnessModels === null || harnessModels.length === 0) &&
    !loadingHarnessModels;

  useEffect(() => {
    if (!isPluginHarness) {
      setHarnessModels(null);
      setLoadingHarnessModels(false);
      return;
    }
    const cached = harnessModelCache.current[harnessId];
    if (cached) {
      setHarnessModels(cached);
      setLoadingHarnessModels(false);
      return;
    }
    let cancel = false;
    setHarnessModels(null);
    setLoadingHarnessModels(true);
    api
      .harnessModels(harnessId)
      .then((list) => {
        if (cancel) return;
        harnessModelCache.current[harnessId] = list;
        setHarnessModels(list);
        setLoadingHarnessModels(false);
      })
      .catch(() => {
        if (cancel) return;
        setHarnessModels([]);
        setLoadingHarnessModels(false);
      });
    return () => {
      cancel = true;
    };
  }, [harnessId, isPluginHarness]);

  const selectHarness = (next: string) => {
    if (next === harnessId) return;
    harnessTouchedRef.current = true;
    setHarnessId(next);
    setModel(next === "native" && models.includes("worker") ? "worker" : "");
  };

  const groupedHarnessModels: { group: string; items: { value: string; label: string }[] }[] = [];
  if (isPluginHarness && harnessModels && harnessModels.length > 0) {
    const byGroup = new Map<string, { value: string; label: string }[]>();
    const fallbackGroup = selectedHarness?.name ?? harnessId;
    for (const m of harnessModels) {
      const slash = m.name.indexOf("/");
      const label = slash > 0 ? m.name.slice(slash + 1).trim() : m.name || m.value;
      const group =
        slash > 0
          ? m.name.slice(0, slash).trim()
          : m.value.includes("/")
            ? m.value.split("/")[0]
            : fallbackGroup;
      const arr = byGroup.get(group) ?? [];
      arr.push({ value: m.value, label });
      byGroup.set(group, arr);
    }
    for (const [group, items] of byGroup) {
      groupedHarnessModels.push({ group, items });
    }
  }

  useEffect(() => {
    let cancel = false;
    setWtInfo(null);
    setBaseRef("");
    setExistingPath("");
    if (!projectId || !selectedProj?.is_git_repo) {
      return;
    }
    api
      .listProjectWorktrees(projectId)
      .then((res) => {
        if (cancel) return;
        setWtInfo(res);
        const firstNonRoot = res.worktrees.find((w) => !w.is_root) ?? res.worktrees[0];
        if (firstNonRoot) {
          setExistingPath(firstNonRoot.path);
        }
      })
      .catch(() => {
        if (!cancel) setWtInfo(null);
      });
    return () => {
      cancel = true;
    };
  }, [projectId, selectedProj?.is_git_repo]);

  const canSubmit =
    projectId !== "" &&
    (!selectedProj?.is_git_repo ||
      strategyType !== "existing_worktree" ||
      existingPath !== "");

  const buildStrategy = (): WorkspaceStrategy | undefined => {
    if (!selectedProj?.is_git_repo) return undefined;
    if (strategyType === "root") {
      return { type: "root" };
    }
    if (strategyType === "existing_worktree") {
      return { type: "existing_worktree", worktree_path: existingPath };
    }
    if (baseRef === "" && branchName.trim() === "" && !startFromOrigin) {
      return undefined;
    }
    return {
      type: "worktree",
      ...(baseRef !== "" ? { base_ref: baseRef } : {}),
      ...(branchName.trim() !== "" ? { branch: branchName.trim() } : {}),
      ...(startFromOrigin ? { start_from_origin: true } : {}),
    };
  };

  return (
    <form
      className="form dialog-form"
      onSubmit={(ev) => {
        ev.preventDefault();
        if (!canSubmit) return;
        onCreate(projectId, title.trim(), model, buildStrategy(), harnessId);
      }}
    >
      <div className="dialog-title">New thread</div>
      <div className="field">
        <label className="label" htmlFor="nt-title">
          title (optional — otherwise named from your first message)
        </label>
        <input
          id="nt-title"
          className="input"
          value={title}
          autoFocus
          placeholder="what this thread is for"
          onChange={(ev) => setTitle(ev.target.value)}
        />
      </div>
      <div className="field">
        <label className="label" htmlFor="nt-project">
          project
        </label>
        <select
          id="nt-project"
          className="input"
          data-thread-project
          value={projectId}
          onChange={(ev) => setProjectId(ev.target.value)}
        >
          {projects.map((p) => (
            <option key={p.id} value={p.id}>
              {projectDisplayName(p)}
            </option>
          ))}
        </select>
      </div>
      {showHarnessPicker && (
        <div className="field" data-thread-harness-group>
          <span className="label">harness</span>
          <div className="ws-seg" role="radiogroup" aria-label="harness">
            {readyHarnesses.map((h) => (
              <button
                key={h.id}
                type="button"
                role="radio"
                aria-checked={harnessId === h.id}
                data-thread-harness={h.id}
                className={`ws-seg-btn${harnessId === h.id ? " active" : ""}`}
                onClick={() => selectHarness(h.id)}
              >
                {h.name}
              </button>
            ))}
          </div>
        </div>
      )}
      <div className="field">
        <label className="label" htmlFor="nt-model">
          model
        </label>
        <select
          id="nt-model"
          className="input mono"
          data-thread-model
          value={externalHarnessNoCatalog ? "" : model}
          onChange={(ev) => setModel(ev.target.value)}
        >
          <option value="">
            {!harnessUsesLanes
              ? harnessDefaultModelLabel(harnessId, harnesses)
              : "project default"}
          </option>
          {!isPluginHarness &&
            models.map((m) => (
              <option key={m} value={m}>
                {m}
              </option>
            ))}
          {isPluginHarness && loadingHarnessModels && (
            <option disabled value="__loading__">
              Loading {selectedHarness?.name ?? harnessId} models…
            </option>
          )}
          {isPluginHarness &&
            groupedHarnessModels.map((g) => (
              <optgroup key={g.group} label={g.group}>
                {g.items.map((item) => (
                  <option key={item.value} value={item.value}>
                    {item.label}
                  </option>
                ))}
              </optgroup>
            ))}
          {isPluginHarness && harnessUsesLanes && models.length > 0 && (
            <optgroup label="Workbench">
              {models.map((m) => (
                <option key={`wb-${m}`} value={`workbench/${m}`}>
                  {m}
                </option>
              ))}
            </optgroup>
          )}
        </select>
      </div>
      {selectedProj?.is_git_repo && (
        <div className="field ws-strategy-group" data-workspace-strategy>
          <span className="label">workspace</span>
          <div className="ws-seg" role="radiogroup" aria-label="workspace strategy">
            {(
              [
                ["worktree", "New worktree"],
                ["existing_worktree", "Existing worktree"],
                ["root", "Project root"],
              ] as const
            ).map(([val, lbl]) => (
              <button
                key={val}
                type="button"
                role="radio"
                aria-checked={strategyType === val}
                data-strategy-option={val}
                className={`ws-seg-btn${strategyType === val ? " active" : ""}`}
                onClick={() => setStrategyType(val)}
              >
                {lbl}
              </button>
            ))}
          </div>
          {strategyType === "worktree" && (
            <div className="ws-strategy-sub">
              <div className="ws-sub-row">
                <label className="label" htmlFor="nt-base-ref">
                  base branch
                </label>
                <select
                  id="nt-base-ref"
                  className="input mono"
                  data-workspace-base
                  value={baseRef}
                  onChange={(ev) => setBaseRef(ev.target.value)}
                >
                  <option value="">current HEAD</option>
                  {(wtInfo?.branches ?? []).map((b) => (
                    <option key={`l-${b}`} value={b}>
                      {b}
                    </option>
                  ))}
                  {(wtInfo?.remote_branches ?? []).map((b) => (
                    <option key={`r-${b}`} value={b}>
                      {b}
                    </option>
                  ))}
                </select>
              </div>
              <div className="ws-sub-row">
                <label className="label" htmlFor="nt-branch">
                  branch name (optional)
                </label>
                <input
                  id="nt-branch"
                  className="input mono"
                  data-workspace-branch
                  value={branchName}
                  placeholder="auto: wb/<project>/<thread>"
                  onChange={(ev) => setBranchName(ev.target.value)}
                />
              </div>
              <label className="ws-check-row">
                <input
                  type="checkbox"
                  data-workspace-origin
                  checked={startFromOrigin}
                  onChange={(ev) => setStartFromOrigin(ev.target.checked)}
                />
                <span>fetch latest from origin before branching</span>
              </label>
            </div>
          )}
          {strategyType === "existing_worktree" && (
            <div className="ws-strategy-sub">
              <label className="label" htmlFor="nt-existing-wt">
                attached worktree
              </label>
              <select
                id="nt-existing-wt"
                className="input mono"
                data-workspace-existing
                value={existingPath}
                onChange={(ev) => setExistingPath(ev.target.value)}
              >
                {(wtInfo?.worktrees ?? []).map((w) => {
                  const count = w.attached_thread_ids?.length ?? 0;
                  const tags = [
                    w.is_root ? "root" : null,
                    count > 0 ? `${count} thread${count === 1 ? "" : "s"}` : null,
                  ]
                    .filter(Boolean)
                    .join(", ");
                  return (
                    <option key={w.path} value={w.path}>
                      {(w.branch || w.head?.slice(0, 7) || "detached") +
                        " · " +
                        baseName(w.path) +
                        (tags ? ` (${tags})` : "")}
                    </option>
                  );
                })}
              </select>
              <div className="meta">
                External checkout — deleting this thread will never remove the worktree directory.
              </div>
            </div>
          )}
          {strategyType === "root" && (
            <div className="ws-root-note" data-workspace-root-note>
              Runs directly in the project root checkout (
              <span className="mono">{wtInfo?.project_root ?? selectedProj.path}</span>
              ). Deleting this thread will never remove your project folder; you can hand off to an isolated worktree later from the Git panel.
            </div>
          )}
        </div>
      )}
      <div className="btn-row">
        <button className="btn btn-primary" type="submit" disabled={!canSubmit}>
          create thread
        </button>
        <button className="btn-ghost" type="button" onClick={onCancel}>
          cancel
        </button>
      </div>
    </form>
  );
}
