import {
  memo,
  useCallback,
  useEffect,
  useLayoutEffect,
  useMemo,
  useRef,
  useState,
} from "react";
import {
  api,
  type HarnessInfo,
  type HarnessModel,
  type InferenceEndpoint,
  type MessageAttachment,
  type PackSkillRef,
  type Project,
  type QueuedMessage,
  type Thread,
} from "./api";
import { SESSION_MODES, harnessDefaultModelLabel, harnessName, worktreeBranchLabel } from "./appShared";
import { ComposerShell, composerSendHint } from "./ComposerShell";
import "./composerShell.css";
import { clearDraft, loadDraft, saveDraft } from "./draftStorage";
import {
  applyComposerInsertForThread,
  selectComposerInsertForThread,
  type ComposerInsertRequest,
} from "./gitPanelShared";
import {
  resolveEnterAction,
  resolveRunningSendMode,
  resolveVoiceSendMode,
} from "./sendMode";
import { ArrowUpIcon, CloseIcon, PaperclipIcon, StopIcon } from "./ui";
import { loadPreferences, subscribePreferences } from "./preferences";
import { VoiceControls } from "./VoiceControls";
import { useIsPhone } from "./AppTopBar";
import { type VoiceOption } from "./voiceApi";

const LANE_SEP = "\t";

// Wave 2C: switching threads must never wipe and refetch global truth. The
// harness model catalog and the project's branch list are module-level, so a
// second thread on the same harness/project renders from cache instantly.
const HARNESS_MODEL_TTL_MS = 5 * 60 * 1000;
const harnessModelCache = new Map<string, { models: HarnessModel[]; fetchedAt: number }>();
const BRANCH_TTL_MS = 30 * 1000;
const branchCache = new Map<string, { branches: string[]; fetchedAt: number }>();
const branchInflight = new Map<string, Promise<string[]>>();

function laneOptionValue(endpointId: string, model: string): string {
  return endpointId + LANE_SEP + model;
}

function parseLaneOption(
  value: string,
): { endpointId: string; model: string } | null {
  const i = value.indexOf(LANE_SEP);
  if (i <= 0) return null;
  const endpointId = value.slice(0, i);
  const model = value.slice(i + LANE_SEP.length);
  if (endpointId === "" || model === "") return null;
  return { endpointId, model };
}

// The harness's label is "OpenCode Go/Kimi K3". The menu groups by the
// provider and shows the model. A workbench lane id shows the lane.
function harnessModelLabel(value: string, list: HarnessModel[] | null): string {
  const found = list?.find((m) => m.value === value);
  if (found) {
    const slash = found.name.indexOf("/");
    return slash > 0 ? found.name.slice(slash + 1).trim() : found.name;
  }
  if (value.startsWith("workbench/")) return value.slice("workbench/".length);
  return value;
}

// Landlock allows a TCP port, not a host. 80 and 443 are the whole internet
// on that port, which the access word says when the thread's endpoint uses one.
function hostBlindPort(url: string | undefined): number | null {
  if (!url) return null;
  try {
    const u = new URL(url);
    const port =
      u.port === ""
        ? u.protocol === "https:"
          ? 443
          : u.protocol === "http:"
            ? 80
            : 0
        : Number(u.port);
    return port === 80 || port === 443 ? port : null;
  } catch {
    return null;
  }
}

// reasoning_effort on the wire. Off omits the field, which is what local
// lanes want. A stored value outside this list is still offered.
const EFFORT_LEVELS = [
  { value: "", label: "effort: off", hint: "leaves reasoning effort out" },
  { value: "low", label: "effort: low" },
  { value: "medium", label: "effort: medium" },
  { value: "high", label: "effort: high" },
  { value: "xhigh", label: "effort: xhigh" },
];

// A closed control is the current word. Clicking it opens the other choices.
// No bordered select: the row above the transcript should read as text.
function WordMenu({
  menu,
  openMenu,
  setOpenMenu,
  text,
  title,
  value,
  options,
  onPick,
  triggerAttrs,
  optionAttr,
  mono,
  alignEnd,
  footer,
}: {
  menu: string;
  openMenu: string | null;
  setOpenMenu: (menu: string | null) => void;
  text: string;
  title: string;
  value: string;
  options: { value: string; label: string; hint?: string; group?: string; disabled?: boolean }[];
  onPick: (value: string) => void;
  triggerAttrs: string[];
  optionAttr: string;
  mono?: boolean;
  alignEnd?: boolean;
  footer?: React.ReactNode;
}) {
  const open = openMenu === menu;
  const triggerProps: Record<string, string> = {};
  for (const attr of triggerAttrs) {
    triggerProps[attr] = "";
  }
  const items: React.ReactNode[] = [];
  let lastGroup = "";
  for (const o of options) {
    if (o.group && o.group !== lastGroup) {
      lastGroup = o.group;
      items.push(
        <div className="word-group" key={`g-${o.group}`}>
          {o.group}
        </div>,
      );
    }
    items.push(
      <button
        key={o.value === "" ? "__empty" : o.value}
        type="button"
        role="option"
        className={"word-opt" + (o.value === value ? " current" : "")}
        aria-selected={o.value === value}
        aria-disabled={o.disabled === true}
        disabled={o.disabled === true}
        {...{ [optionAttr]: o.value }}
        onClick={() => {
          if (o.disabled) return;
          setOpenMenu(null);
          if (o.value !== value) onPick(o.value);
        }}
      >
        <span>{o.label}</span>
        {o.hint && <span className="word-hint">{o.hint}</span>}
      </button>,
    );
  }
  return (
    <div className="word-menu">
      <button
        type="button"
        className={"word" + (mono ? " mono" : "")}
        title={title}
        aria-haspopup="listbox"
        aria-expanded={open}
        data-value={value}
        {...triggerProps}
        onClick={() => setOpenMenu(open ? null : menu)}
      >
        {text}
      </button>
      {open && (
        <div
          className={
            "word-pop up" + (alignEnd ? " end" : "")
          }
          role="listbox"
        >
          {items}
          {footer}
        </div>
      )}
    </div>
  );
}

// Model, effort, permissions, the worktree branch, and the base branch.
// They sit at the top of the prompt. The endpoint word is the inference
// server; with only the migrated "default" server it is not a choice, so it
// stays hidden until a second server exists.
function ThreadSelectors({
  thread,
  project,
  endpoints,
  harnesses,
  harnessLocked,
  gitRefreshTick,
  onPatch,
  onRefreshProbe,
  onConnect,
  onError,
}: {
  thread: Thread;
  project: Project;
  endpoints: InferenceEndpoint[] | null;
  harnesses: HarnessInfo[] | null;
  harnessLocked: boolean;
  // Optional (Wave 2C): the parent's git refresh tick. When it changes the
  // cached project branch list is invalidated so the base menu re-reads.
  gitRefreshTick?: number;
  onPatch: (body: Record<string, unknown>) => void;
  onRefreshProbe: (id: string) => void;
  onConnect: (name: string, url: string, key: string) => Promise<void>;
  onError: (message: string) => void;
}) {
  const [connectOpen, setConnectOpen] = useState(false);
  const [branches, setBranches] = useState<string[]>([]);
  const [openMenu, setOpenMenu] = useState<string | null>(null);
  const [harnessModels, setHarnessModels] = useState<HarnessModel[] | null>(null);
  const [connecting, setConnecting] = useState(false);
  const [connectForm, setConnectForm] = useState({
    name: "litellm",
    url: "http://localhost:4000/v1",
    key: "",
  });
  const barRef = useRef<HTMLDivElement>(null);
  const settingsBtnRef = useRef<HTMLButtonElement>(null);
  useEffect(() => {
    setOpenMenu(null);
    setConnectOpen(false);
  }, [thread.id]);
  // Branch lists are per-project truth, not per-thread: cache module-level so
  // switching threads inside a project never wipes and refetches. The git
  // refresh tick (or a 30s TTL) invalidates. A cancelled flag plus a key ref
  // guard the async set so a stale response can never overwrite state.
  const branchKey = `${thread.project_id}:${thread.id}:${gitRefreshTick ?? 0}`;
  const branchKeyRef = useRef(branchKey);
  branchKeyRef.current = branchKey;
  useEffect(() => {
    const projectId = thread.project_id;
    let cancel = false;
    const cached = branchCache.get(projectId);
    if (cached !== undefined && Date.now() - cached.fetchedAt < BRANCH_TTL_MS) {
      setBranches(cached.branches);
      return;
    }
    let inflight = branchInflight.get(projectId);
    if (inflight === undefined) {
      inflight = api
        .listBranches(thread.id)
        .then((res) => res.branches)
        .finally(() => {
          branchInflight.delete(projectId);
        });
      branchInflight.set(projectId, inflight);
    }
    inflight
      .then((list) => {
        branchCache.set(projectId, { branches: list, fetchedAt: Date.now() });
        if (!cancel && branchKeyRef.current === branchKey) setBranches(list);
      })
      .catch(() => {
        if (!cancel && branchKeyRef.current === branchKey) setBranches([]);
      });
    return () => {
      cancel = true;
    };
    // The tick is the invalidation knob; thread.id rides along only so the
    // very first fetch has an id to ask with.
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [thread.project_id, thread.id, gitRefreshTick]);
  useEffect(() => {
    if (openMenu === null) return;
    const onDoc = (ev: MouseEvent): void => {
      const t = ev.target;
      if (barRef.current && t instanceof Node && !barRef.current.contains(t)) {
        setOpenMenu(null);
      }
    };
    const onKey = (ev: KeyboardEvent): void => {
      if (ev.key === "Escape") {
        const wasSettings = openMenu === "settings";
        setOpenMenu(null);
        if (wasSettings) {
          settingsBtnRef.current?.focus();
        }
      }
    };
    document.addEventListener("mousedown", onDoc);
    document.addEventListener("keydown", onKey);
    return () => {
      document.removeEventListener("mousedown", onDoc);
      document.removeEventListener("keydown", onKey);
    };
  }, [openMenu]);

  const eps = endpoints ?? [];
  const laneGroups = eps
    .map((ep) => ({ ep, models: ep.models }))
    .filter((g) => g.models.length > 0);
  const currentModel = thread.model_override ?? "";
  const harnessId = thread.harness_id && thread.harness_id !== "" ? thread.harness_id : "native";
  const pluginHarness = harnessId !== "native";
  // A signed-out opencode cannot answer, and its /harnesses/opencode/models
  // probe 400s — listing it on a native thread would log that 400 to the
  // console before the operator ever picked it (ci / e2e regression).
  const opencodeReady = (harnesses ?? []).some(
    (h) => h.id === "opencode" && h.status === "ready" && !(h.reauth_mode && !h.auth_configured),
  );
  // Go and Zen stay in the model menu on a new thread, the way T3 lists
  // them. A thread that already has turns cannot change harness.
  const catalogHarnessId = pluginHarness
    ? harnessId
    : opencodeReady && !harnessLocked
      ? "opencode"
      : "";
  // Harness model catalogs are global truth: cache module-level with a 5m
  // TTL so switching threads (or remounting the selector) renders from cache
  // instantly instead of wiping and refetching. The cancelled flag and a key
  // ref guard the async set so a stale response can never overwrite state.
  const modelsKeyRef = useRef(catalogHarnessId);
  modelsKeyRef.current = catalogHarnessId;
  useEffect(() => {
    if (catalogHarnessId === "") {
      setHarnessModels(null);
      return;
    }
    const cached = harnessModelCache.get(catalogHarnessId);
    if (cached !== undefined && Date.now() - cached.fetchedAt < HARNESS_MODEL_TTL_MS) {
      setHarnessModels(cached.models);
      return;
    }
    let cancel = false;
    api
      .harnessModels(catalogHarnessId)
      .then((list) => {
        harnessModelCache.set(catalogHarnessId, { models: list, fetchedAt: Date.now() });
        if (!cancel && modelsKeyRef.current === catalogHarnessId) setHarnessModels(list);
      })
      .catch(() => {
        if (!cancel && modelsKeyRef.current === catalogHarnessId) setHarnessModels([]);
      });
    return () => {
      cancel = true;
    };
  }, [catalogHarnessId]);
  // The word joins the row only when there is a real choice. A manifest whose
  // binary is missing is not installed, so it does not count — Settings
  // still lists it.
  const showHarness =
    (harnesses ?? []).filter((h) => h.status === "ready" || h.id === harnessId).length > 1;
  const sandboxHint = "needs the sandbox: this harness can act without asking";
  const pluginInfo = (harnesses ?? []).find((h) => h.id === harnessId);
  const sandboxActive = pluginHarness && pluginInfo?.sandbox === "active";
  const accessOptions = SESSION_MODES.map((m) =>
    pluginHarness && !sandboxActive && m.value !== "unmanaged"
      ? { ...m, disabled: true, hint: sandboxHint }
      : m,
  );
  const harnessOptions = (harnesses ?? []).map((h) => {
    const lockedOut = harnessLocked && h.id !== harnessId;
    const unavailable = h.status !== "ready";
    return {
      value: h.id,
      label: h.name,
      disabled: lockedOut || unavailable,
      hint: lockedOut
        ? "start a new thread to switch"
        : unavailable
          ? h.error || "not installed"
          : h.driver === "native"
            ? "in-process"
            : h.sandbox === "active"
              ? "sandboxed"
              : "unmanaged only",
    };
  });
  const access = thread.access_mode ?? "standard";
  const endpointValue = thread.endpoint_id ?? "";
  const encodedLane =
    endpointValue !== "" && currentModel !== ""
      ? laneOptionValue(endpointValue, currentModel)
      : "";
  const laneKnown = laneGroups.some((g) =>
    g.models.some((m) => laneOptionValue(g.ep.id, m) === encodedLane),
  );
  const laneSelectValue = laneKnown
    ? encodedLane
    : currentModel !== ""
      ? currentModel
      : "";
  const selectedEndpoint =
    endpointValue === ""
      ? eps.find((ep) => ep.name === "default")
      : eps.find((ep) => ep.id === endpointValue);
  const blindPort = hostBlindPort(selectedEndpoint?.base_url);
  const refreshId =
    endpointValue !== ""
      ? endpointValue
      : eps.length === 1
        ? eps[0].id
        : (selectedEndpoint?.id ?? "");
  const showEndpoint =
    eps.length >= 2 ||
    (eps.length === 1 && eps[0].name !== "default") ||
    endpointValue !== "";
  const modelText =
    currentModel !== ""
      ? currentModel
      : pluginHarness
        ? harnessDefaultModelLabel(harnessId, harnesses)
        : project.default_model !== ""
          ? project.default_model
          : "model";
  const effortValue = thread.effort ?? "";
  const effortChoices = EFFORT_LEVELS.some((e) => e.value === effortValue)
    ? EFFORT_LEVELS
    : [...EFFORT_LEVELS, { value: effortValue, label: effortValue }];
  const accessHint = accessOptions.find((m) => m.value === access)?.hint ?? "";
  const baseOptions =
    thread.base_branch !== "" && !branches.includes(thread.base_branch)
      ? [thread.base_branch, ...branches]
      : branches.length > 0
        ? branches
        : thread.base_branch !== ""
          ? [thread.base_branch]
          : [];

  const onEndpointChange = (id: string): void => {
    const next =
      id === ""
        ? eps.find((ep) => ep.name === "default")
        : eps.find((ep) => ep.id === id);
    if (currentModel !== "" && next && !next.models.includes(currentModel)) {
      onPatch({ endpoint_id: id, model: "" });
      return;
    }
    onPatch({ endpoint_id: id });
  };
  const onLaneChange = (value: string): void => {
    const parsed = parseLaneOption(value);
    if (parsed !== null) {
      onPatch({ endpoint_id: parsed.endpointId, model: parsed.model });
      return;
    }
    if (value === "") onPatch({ model: "" });
  };

  const harnessUsesLanes = !pluginHarness || harnessId === "opencode";
  const defaultModelLabel = !harnessUsesLanes
    ? `${harnessName(harnessId, harnesses)} default`
    : project.default_model
      ? `project default (${project.default_model})`
      : "server default";
  // A plugin harness lists its own models (opencode/big-pickle, gemini-4-neon, opus…).
  // OpenCode also routes to the thread's endpoint as workbench/<lane>.
  const useHarnessCatalog = pluginHarness && (harnessModels?.length ?? 0) > 0;
  const offerOpenCode =
    !pluginHarness && catalogHarnessId === "opencode" && (harnessModels?.length ?? 0) > 0;
  const modelOptions: { value: string; label: string; group?: string }[] = [
    { value: "", label: defaultModelLabel },
  ];
  if (useHarnessCatalog) {
    const fallbackGroup = harnessName(harnessId, harnesses);
    for (const m of harnessModels ?? []) {
      const slash = m.name.indexOf("/");
      modelOptions.push({
        value: m.value,
        label: slash > 0 ? m.name.slice(slash + 1).trim() : m.name || m.value,
        group:
          slash > 0
            ? m.name.slice(0, slash).trim()
            : m.value.includes("/")
              ? m.value.split("/")[0]
              : fallbackGroup,
      });
    }
    if (harnessUsesLanes) {
      const have = new Set(modelOptions.map((o) => o.value));
      for (const m of selectedEndpoint?.models ?? []) {
        const value = "workbench/" + m;
        if (!have.has(value)) {
          modelOptions.push({ value, label: m, group: "Workbench" });
        }
      }
    }
  } else {
    for (const g of laneGroups) {
      for (const m of g.models) {
        modelOptions.push({
          value: laneOptionValue(g.ep.id, m),
          label: m,
          ...(laneGroups.length > 1 ? { group: g.ep.name } : {}),
        });
      }
    }
    if (offerOpenCode) {
      for (const m of harnessModels ?? []) {
        const slash = m.name.indexOf("/");
        modelOptions.push({
          value: m.value,
          label: slash > 0 ? m.name.slice(slash + 1).trim() : m.name || m.value,
          group: slash > 0 ? m.name.slice(0, slash).trim() : m.value.split("/")[0],
        });
      }
    }
  }
  if (
    currentModel !== "" &&
    !modelOptions.some((o) => o.value === currentModel) &&
    (useHarnessCatalog || !laneKnown)
  ) {
    modelOptions.push({ value: currentModel, label: currentModel });
  }

  const submitConnect = async (): Promise<void> => {
    const url = connectForm.url.trim();
    if (url === "") {
      onError("base url is required");
      return;
    }
    setConnecting(true);
    try {
      await onConnect(connectForm.name.trim() || "litellm", url, connectForm.key);
      setConnectForm((f) => ({ ...f, key: "" }));
      setConnectOpen(false);
    } catch (e) {
      onError(e instanceof Error ? e.message : String(e));
    } finally {
      setConnecting(false);
    }
  };

  const isUnmanaged = access === "unmanaged";
  const isSharedRoot = thread.workspace_ownership === "root";
  const sharedThreads = thread.shared_workspace_threads ?? 0;
  const isSharedWorkspace = isSharedRoot || sharedThreads > 1;
  const isInternalWorktreeBranch = Boolean(
    thread.branch && thread.branch.startsWith("wb/"),
  );
  const settingsActive =
    effortValue !== "" ||
    pluginHarness ||
    endpointValue !== "";
  const settingsOpen = openMenu === "settings";

  return (
    <div ref={barRef}>
      <div className="thread-bar" data-selectors-row>
        <WordMenu
          menu="model"
          openMenu={openMenu}
          setOpenMenu={setOpenMenu}
          text={
            useHarnessCatalog && currentModel !== ""
              ? harnessModelLabel(currentModel, harnessModels)
              : modelText
          }
          title={
            useHarnessCatalog || offerOpenCode
              ? "model for the next turn. OpenCode Go and Zen run through OpenCode; a lane uses this thread's endpoint"
              : "model for the next turn"
          }
          value={useHarnessCatalog ? currentModel : pluginHarness ? "" : laneSelectValue}
          options={modelOptions}
          onPick={
            useHarnessCatalog
              ? (model) => onPatch({ model })
              : (value) => {
                  if (
                    offerOpenCode &&
                    parseLaneOption(value) === null &&
                    value.includes("/")
                  ) {
                    onPatch({ harness_id: "opencode", model: value });
                    return;
                  }
                  onLaneChange(value);
                }
          }
          triggerAttrs={["data-model-select", "data-lane-select"]}
          optionAttr="data-lane-option"
          mono
          footer={
            <div className="word-foot">
              <button
                type="button"
                className="word-opt"
                data-picker-refresh
                disabled={refreshId === ""}
                onClick={() => {
                  setOpenMenu(null);
                  if (refreshId !== "") onRefreshProbe(refreshId);
                }}
              >
                refresh lanes
              </button>
              <button
                type="button"
                className="word-opt"
                data-lane-connect-toggle
                onClick={() => {
                  setOpenMenu(null);
                  setConnectOpen((o) => !o);
                }}
              >
                {connectOpen ? "hide connect" : "connect a server"}
              </button>
            </div>
          }
        />
        <div className={"composer-access-wrap" + (isUnmanaged ? " is-unmanaged" : "")}>
          <WordMenu
            menu="access"
            openMenu={openMenu}
            setOpenMenu={setOpenMenu}
            text={isUnmanaged ? "unmanaged · unattended" : access}
            title={
              !pluginHarness
                ? accessHint || "permissions for the next turn"
                : !sandboxActive
                  ? `${accessHint}. ${sandboxHint}`
                  : blindPort
                    ? `${accessHint}. port ${blindPort} allows every host on that port`
                    : accessHint || "permissions for the next turn"
            }
            value={access}
            options={accessOptions}
            onPick={(access_mode) => onPatch({ access_mode })}
            triggerAttrs={[
              "data-access-select",
              "data-mode-select",
              ...(isUnmanaged ? ["data-unmanaged-warning"] : []),
            ]}
            optionAttr="data-mode-option"
          />
        </div>
        <div className="word-menu composer-settings-menu">
          <button
            ref={settingsBtnRef}
            type="button"
            className={"word composer-settings-btn" + (settingsActive ? " has-active" : "")}
            data-composer-settings-toggle
            aria-haspopup="dialog"
            aria-expanded={settingsOpen}
            title="Turn settings: endpoint, harness, and reasoning effort"
            onClick={() => setOpenMenu(settingsOpen ? null : "settings")}
          >
            <span aria-hidden="true">⚙</span>
            <span>Settings</span>
            {settingsActive && (
              <span
                className="composer-settings-dot"
                data-composer-settings-active
                aria-hidden="true"
              />
            )}
          </button>
          {settingsOpen && (
            <div
              className="word-pop up composer-settings-pop"
              role="dialog"
              aria-label="Turn settings"
              data-composer-settings-popover
            >
              {showEndpoint && (
                <div className="composer-settings-row">
                  <label className="composer-settings-label" htmlFor="cs-endpoint">
                    Endpoint
                  </label>
                  <select
                    id="cs-endpoint"
                    className="input mono composer-settings-select"
                    data-endpoint-select
                    data-value={endpointValue}
                    value={endpointValue}
                    onChange={(ev) => onEndpointChange(ev.target.value)}
                  >
                    <option value="" data-endpoint-option="">
                      {eps.some((ep) => ep.name === "default") ? "default" : "server"}
                    </option>
                    {eps.map((ep) => (
                      <option
                        key={ep.id}
                        value={ep.id}
                        data-endpoint-option={ep.id}
                      >
                        {ep.name}
                      </option>
                    ))}
                  </select>
                </div>
              )}
              {showHarness && (
                <div className="composer-settings-row">
                  <label className="composer-settings-label" htmlFor="cs-harness">
                    Harness
                  </label>
                  <select
                    id="cs-harness"
                    className="input composer-settings-select"
                    data-harness-select
                    data-value={harnessId}
                    value={harnessId}
                    title={
                      harnessLocked
                        ? "This thread's harness is fixed. Start a new thread to switch."
                        : "Which loop runs this thread"
                    }
                    onChange={(ev) => {
                      if (harnessLocked) return;
                      onPatch({ harness_id: ev.target.value });
                    }}
                  >
                    {harnessOptions.map((h) => (
                      <option
                        key={h.value}
                        value={h.value}
                        data-harness-option={h.value}
                        disabled={h.disabled}
                      >
                        {h.label}
                        {h.hint ? ` (${h.hint})` : ""}
                      </option>
                    ))}
                  </select>
                </div>
              )}
              <div className="composer-settings-row">
                <label className="composer-settings-label" htmlFor="cs-effort">
                  Effort
                </label>
                <select
                  id="cs-effort"
                  className="input composer-settings-select"
                  data-effort-input
                  data-value={effortValue}
                  value={effortValue}
                  onChange={(ev) => onPatch({ effort: ev.target.value })}
                >
                  {effortChoices.map((e) => (
                    <option
                      key={e.value || "__off"}
                      value={e.value}
                      data-effort-option={e.value}
                    >
                      {e.label.replace(/^effort:\s*/i, "")}
                    </option>
                  ))}
                </select>
              </div>
              <div className="word-foot composer-settings-foot">
                <button
                  type="button"
                  className="word-opt"
                  disabled={refreshId === ""}
                  onClick={() => {
                    setOpenMenu(null);
                    if (refreshId !== "") onRefreshProbe(refreshId);
                  }}
                >
                  refresh lanes
                </button>
                <button
                  type="button"
                  className="word-opt"
                  onClick={() => {
                    setOpenMenu(null);
                    setConnectOpen((o) => !o);
                  }}
                >
                  {connectOpen ? "hide connect" : "connect a server"}
                </button>
              </div>
            </div>
          )}
        </div>
        <span className="thread-facts">
          {isSharedWorkspace ? (
            <span
              className="thread-fact thread-fact-warn"
              data-shared-workspace-warning
              data-composer-branch
              data-value={thread.branch ?? ""}
              title={
                isSharedRoot
                  ? "This thread writes directly in the shared project root (not an isolated worktree)."
                  : `${sharedThreads} threads share this worktree directory.`
              }
            >
              {isSharedRoot
                ? "Shared project root"
                : `Shared worktree (${sharedThreads} threads)`}
            </span>
          ) : (
            <span
              className="thread-fact"
              data-composer-branch
              data-value={thread.branch ?? ""}
              title={
                thread.branch
                  ? `Worktree branch ${thread.branch}. This checkout stays isolated from ${thread.base_branch || "main"}.`
                  : "No branch"
              }
            >
              {isInternalWorktreeBranch
                ? thread.workspace_ownership === "external"
                  ? "Existing worktree · based on"
                  : "Isolated worktree · based on"
                : thread.branch
                  ? `${worktreeBranchLabel(thread.branch, thread.base_branch) ?? thread.branch} · based on`
                  : "No branch"}
            </span>
          )}
          {baseOptions.length === 0 ? (
            <span className="thread-fact mono" data-base-branch data-value="">
              {thread.base_branch || "main"}
            </span>
          ) : (
            <WordMenu
              menu="base"
              openMenu={openMenu}
              setOpenMenu={setOpenMenu}
              alignEnd
              text={thread.base_branch || "main"}
              title="Base branch for update and merge. This worktree stays on its own branch."
              value={thread.base_branch}
              options={baseOptions.map((b) => ({ value: b, label: b }))}
              onPick={(base_branch) => onPatch({ base_branch })}
              triggerAttrs={["data-base-branch"]}
              optionAttr="data-base-option"
              mono
            />
          )}
        </span>
      </div>
      {harnessUsesLanes && selectedEndpoint?.probe_error && (
        <div className="meta mono probe-error" data-lane-probe-error>
          <span>
            {selectedEndpoint.name}: {selectedEndpoint.probe_error}
          </span>
          {selectedEndpoint.id !== "" && (
            <button
              type="button"
              className="btn-xs"
              data-lane-probe-retry
              onClick={() => onRefreshProbe(selectedEndpoint.id)}
            >
              retry
            </button>
          )}
        </div>
      )}
      {harnessUsesLanes &&
        selectedEndpoint &&
        !selectedEndpoint.probe_error &&
        selectedEndpoint.models.length === 0 && (
          <div className="meta" data-lane-empty>
            {selectedEndpoint.name} has no probed lanes yet. Open the model and
            refresh, or check that the base answers /v1/models.
          </div>
        )}
      {connectOpen && (
        <div className="lane-connect" data-lane-connect>
          <div className="field">
            <label className="meta">name</label>
            <input
              className="input"
              data-lane-connect-name
              value={connectForm.name}
              onChange={(ev) =>
                setConnectForm({ ...connectForm, name: ev.target.value })
              }
            />
          </div>
          <div className="field">
            <label className="meta">base url</label>
            <input
              className="input mono"
              data-lane-connect-url
              placeholder="http://localhost:4000/v1"
              value={connectForm.url}
              onChange={(ev) =>
                setConnectForm({ ...connectForm, url: ev.target.value })
              }
            />
          </div>
          <div className="field">
            <label className="meta">api key (optional)</label>
            <input
              className="input mono"
              type="password"
              data-lane-connect-key
              value={connectForm.key}
              onChange={(ev) =>
                setConnectForm({ ...connectForm, key: ev.target.value })
              }
            />
          </div>
          <button
            className="btn btn-primary"
            data-lane-connect-submit
            disabled={connecting}
            onClick={() => void submitConnect()}
          >
            {connecting ? "connecting…" : "connect"}
          </button>
        </div>
      )}
    </div>
  );
}

// Wave 2C: memoized so keystrokes in the composer textarea never re-render
// the selector bar. The callbacks Composer passes down are stabilized with
// useCallback (ref-mediated, so parent inline lambdas cannot defeat the
// memo), and the cached model/branch fetches keep thread switches cheap.
const MemoThreadSelectors = memo(ThreadSelectors);

/**
 * Production hook owning pending `Ask ↗` composer insertions.
 * Allocates strictly monotonic nonces from a ref independent of pending state
 * so consuming/clearing an insertion never resets the next nonce back to 1.
 */
export function useComposerInsertQueue() {
  const [pendingInsert, setPendingInsert] =
    useState<ComposerInsertRequest | null>(null);
  const nextInsertNonceRef = useRef(0);
  const enqueueInsert = useCallback((threadId: string, text: string) => {
    const nonce = ++nextInsertNonceRef.current;
    setPendingInsert({ threadId, nonce, text });
  }, []);
  const consumeInsert = useCallback((nonce: number) => {
    setPendingInsert((prev) => (prev && prev.nonce === nonce ? null : prev));
  }, []);
  const insertForThread = useCallback(
    (threadId: string) => selectComposerInsertForThread(pendingInsert, threadId),
    [pendingInsert],
  );
  return { pendingInsert, enqueueInsert, consumeInsert, insertForThread };
}

// The composer (Task 9.5): the prompt docked at the bottom. Model, effort,
// and permissions are the words along its top, above the text field.
// Attachments upload on pick (the ids ride the next message). While a turn
// runs, the prompt stays editable: send queues a follow-up and stop is
// still there.
export function Composer({
  thread,
  project,
  endpoints,
  harnesses,
  harnessLocked,
  running,
  queued,
  packSkills = [],
  onEditQueue,
  onCancelQueue,
  onReorderQueue,
  onPromoteQueue,
  onSend,
  onPatch,
  onRefreshProbe,
  onConnect,
  onError,
  onStop,
  voiceAutoSpeak = false,
  onToggleVoiceAutoSpeak,
  voiceSummarize = true,
  onToggleVoiceSummarize,
  voiceSpeaking = false,
  onStopVoiceSpeaking,
  voice,
  voices,
  onChangeVoice,
  insertRequest,
  onConsumeInsert,
}: {
  thread: Thread;
  project: Project;
  endpoints: InferenceEndpoint[] | null;
  harnesses: HarnessInfo[] | null;
  harnessLocked: boolean;
  running: boolean;
  queued: QueuedMessage[];
  packSkills?: PackSkillRef[];
  onEditQueue: (queueId: string, text: string) => Promise<void>;
  onCancelQueue: (queueId: string) => Promise<void>;
  onReorderQueue: (itemIds: string[]) => Promise<void>;
  onPromoteQueue: (queueId: string) => Promise<void>;
  onSend: (
    text: string,
    attachments: MessageAttachment[],
    mode?: "steer" | "queue",
  ) => Promise<boolean>;
  onPatch: (body: Record<string, unknown>) => void;
  onRefreshProbe: (id: string) => void;
  onConnect: (name: string, url: string, key: string) => Promise<void>;
  onError: (message: string) => void;
  onStop: () => void;
  /** Wave 2: live voice (dictate / hands-free call / auto-speak). */
  voiceAutoSpeak?: boolean;
  onToggleVoiceAutoSpeak?: (next: boolean) => void;
  voiceSummarize?: boolean;
  onToggleVoiceSummarize?: (next: boolean) => void;
  voiceSpeaking?: boolean;
  onStopVoiceSpeaking?: () => void;
  /** Active TTS voice ID for voice picker. */
  voice?: string;
  /** Pre-fetched voice list. */
  voices?: VoiceOption[];
  /** Voice picker change handler. */
  onChangeVoice?: (voiceId: string) => void;
  /** External text insertion (e.g. Worktree Review Drawer `Ask ↗`). Bound to threadId, consumed once, never auto-sends. */
  insertRequest?: ComposerInsertRequest | null;
  /** Called immediately after insertRequest is applied so remounts or thread switches never replay it. */
  onConsumeInsert?: (nonce: number) => void;
}) {
  // Pre-alpha phone declutter: on <= 760px the full-width selectors row
  // collapses behind the inline options toggle and VoiceControls rides compact
  // inline in the composer bar.
  const isPhone = useIsPhone();
  // Wave 2C: the send-key preference is read once and kept in a ref via the
  // preferences subscription — Enter keydown must never hit localStorage +
  // JSON.parse.
  const sendKeyRef = useRef(loadPreferences().sendKey);
  useEffect(
    () =>
      subscribePreferences((prefs) => {
        sendKeyRef.current = prefs.sendKey;
      }),
    [],
  );
  const [text, setText] = useState("");
  const [pending, setPending] = useState<MessageAttachment[]>([]);
  const [uploading, setUploading] = useState(false);
  const [dragging, setDragging] = useState(false);
  // The field grows with what is typed. The grip on the top edge sets the
  // floor: dragging up makes a taller prompt that stays tall; dragging down
  // returns it to one line. Growth stops at a share of the window so the
  // transcript never disappears behind the prompt.
  // 2-line composer floor: every composer (Projects, Chat, Design) starts
  // at min-height 54px and grows from there. Phones (<= 760px) get the
  // compact single-row floor (36px) so the composer stays a slim bar.
  const phoneFloor = isPhone ? 36 : 54;
  const [minHeight, setMinHeight] = useState(phoneFloor);
  const [contentHeight, setContentHeight] = useState(phoneFloor);
  // The floor follows the breakpoint: crossing 760px clamps the inline
  // height state so phones never carry the desktop 54px floor around.
  useEffect(() => {
    setMinHeight(phoneFloor);
    setContentHeight(phoneFloor);
  }, [phoneFloor]);
  const resizeDrag = useRef<{ y: number; h: number } | null>(null);
  const fileRef = useRef<HTMLInputElement>(null);
  const inputRef = useRef<HTMLTextAreaElement>(null);
  useEffect(() => {
    setPending([]);
  }, [thread.id]);
  useEffect(() => {
    inputRef.current?.focus();
  }, [thread.id]);
  // Stage F: persistent per-thread draft. Switching threads never wipes a
  // typed prompt — the field hydrates from localStorage for the new thread,
  // every keystroke saves, and only a successful send (or emptying the
  // field) clears the stored draft.
  const draftKey = `project:${thread.id}`;
  useEffect(() => {
    setText(loadDraft(draftKey));
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [thread.id]);
  const updateText = (next: string): void => {
    setText(next);
    saveDraft(draftKey, next);
  };
  const lastInsertNonceRef = useRef<number>(0);
  const pendingInsertFocusRef = useRef<{ threadId: string } | null>(null);
  const [insertFocusTick, setInsertFocusTick] = useState(0);
  useEffect(() => {
    if (
      !insertRequest ||
      insertRequest.threadId !== thread.id ||
      insertRequest.nonce === lastInsertNonceRef.current
    ) {
      return;
    }
    const prevNonce = lastInsertNonceRef.current;
    const hasInsertText = insertRequest.text.trim() !== "";
    if (hasInsertText) {
      setText((cur) => {
        const outcome = applyComposerInsertForThread({
          threadId: thread.id,
          currentDraft: cur,
          request: insertRequest,
          lastAppliedNonce: prevNonce,
        });
        if (!outcome.applied) return cur;
        saveDraft(draftKey, outcome.nextDraft);
        return outcome.nextDraft;
      });
      pendingInsertFocusRef.current = { threadId: thread.id };
      setInsertFocusTick((n) => n + 1);
    }
    lastInsertNonceRef.current = insertRequest.nonce;
    onConsumeInsert?.(insertRequest.nonce);
  }, [insertRequest, thread.id, draftKey, onConsumeInsert]);

  // Focus the textarea after an `Ask ↗` insert commits (including after an
  // expanded Split drawer un-expands and unhides `.thread-stage`). We focus
  // immediately when visible AND schedule a cancelable RAF fallback so late
  // layout commits or button click-focus on the same tick can never leave
  // `document.activeElement` stranded on the `Ask ↗` button.
  useEffect(() => {
    if (insertFocusTick === 0) return;
    const pendingFocus = pendingInsertFocusRef.current;
    if (!pendingFocus || pendingFocus.threadId !== thread.id) return;

    let cancelled = false;
    let rafId: number | null = null;
    let rafId2: number | null = null;

    const focusAndPlaceCaret = (): boolean => {
      if (cancelled) return true;
      const ta = inputRef.current;
      if (!ta || !ta.isConnected) return false;
      ta.focus();
      const caretPos = ta.value.length;
      try {
        ta.setSelectionRange(caretPos, caretPos);
      } catch {
        // Non-selectable input state; focus alone is sufficient.
      }
      return typeof document !== "undefined" ? document.activeElement === ta : true;
    };

    // 1. Focus immediately once the committed textarea is visible/focusable.
    focusAndPlaceCaret();

    // 2. Re-verify on the next animation frame (and one follow-up frame if
    //    the textarea was still settling from display:none -> visible) without
    //    disturbing the user's caret if focus already stuck on the textarea.
    if (typeof requestAnimationFrame === "function") {
      rafId = requestAnimationFrame(() => {
        rafId = null;
        if (cancelled) return;
        const ta = inputRef.current;
        if (!ta || !ta.isConnected) {
          pendingInsertFocusRef.current = null;
          return;
        }
        if (typeof document === "undefined" || document.activeElement !== ta) {
          const ok = focusAndPlaceCaret();
          if (!ok) {
            rafId2 = requestAnimationFrame(() => {
              rafId2 = null;
              if (!cancelled) {
                const retryTa = inputRef.current;
                if (
                  retryTa &&
                  retryTa.isConnected &&
                  (typeof document === "undefined" ||
                    document.activeElement !== retryTa)
                ) {
                  focusAndPlaceCaret();
                }
                pendingInsertFocusRef.current = null;
              }
            });
            return;
          }
        }
        pendingInsertFocusRef.current = null;
      });
    } else {
      pendingInsertFocusRef.current = null;
    }

    return () => {
      cancelled = true;
      if (rafId !== null && typeof cancelAnimationFrame === "function") {
        cancelAnimationFrame(rafId);
      }
      if (rafId2 !== null && typeof cancelAnimationFrame === "function") {
        cancelAnimationFrame(rafId2);
      }
    };
  }, [insertFocusTick, thread.id]);

  // Clear any pending insert focus request when switching threads so an old
  // thread's insert can never steal focus after switching back.
  useEffect(() => {
    return () => {
      pendingInsertFocusRef.current = null;
    };
  }, [thread.id]);
  // Wave 2C: auto-grow without a forced synchronous layout on every
  // keystroke. Short single-line inputs take the fast path (set the floor
  // height directly — no "0px" reset, no scrollHeight read). Multi-line
  // input mutates el.style.height directly instead of setting React state,
  // so a height change never triggers a second render of the composer.
  useLayoutEffect(() => {
    const el = inputRef.current;
    if (el === null) return;
    if (!text.includes("\n") && text.length < 40) {
      if (el.style.height !== `${minHeight}px`) el.style.height = `${minHeight}px`;
      return;
    }
    const prev = el.style.height;
    el.style.height = "0px";
    const measured = el.scrollHeight;
    el.style.height = prev;
    const maxCap = Math.max(isPhone ? phoneFloor : 160, Math.round(window.innerHeight * 0.4));
    const capped = Math.min(maxCap, Math.max(minHeight, measured));
    if (el.style.height !== `${capped}px`) el.style.height = `${capped}px`;
    setContentHeight((cur) => (cur === measured ? cur : measured));
  }, [text, minHeight, phoneFloor, isPhone]);
  const viewportHeight =
    typeof window !== "undefined" ? window.innerHeight : 800;
  const maxHeight = Math.max(isPhone ? phoneFloor : 160, Math.round(viewportHeight * 0.4));
  const inputHeight = Math.min(maxHeight, Math.max(minHeight, contentHeight));

  const onFiles = async (files: FileList | File[] | null): Promise<void> => {
    if (files === null || files.length === 0) {
      return;
    }
    setUploading(true);
    try {
      for (const f of Array.from(files)) {
        const a = await api.uploadAttachment(thread.id, f);
        setPending((p) => [...p, a]);
      }
    } catch (e) {
      onError(e instanceof Error ? e.message : String(e));
    } finally {
      setUploading(false);
      if (fileRef.current) {
        fileRef.current.value = "";
      }
    }
  };

  const [editingQueueId, setEditingQueueId] = useState<string | null>(null);
  const [editingQueueText, setEditingQueueText] = useState("");
  const [sending, setSending] = useState(false);
  const [slashDismissed, setSlashDismissed] = useState(false);
  const [slashIndex, setSlashIndex] = useState(0);
  const slashItemRefs = useRef<(HTMLButtonElement | null)[]>([]);

  const visiblePackSkills = useMemo(
    () => packSkills.filter((s) => s.shadowed !== true),
    [packSkills],
  );
  const slashCandidate =
    !slashDismissed &&
    visiblePackSkills.length > 0 &&
    /^\/[a-zA-Z0-9_-]*$/.test(text);
  const slashQuery = slashCandidate ? text.slice(1).toLowerCase() : "";
  const slashMatches = useMemo(() => {
    if (!slashCandidate) return [];
    if (!slashQuery) return visiblePackSkills;
    return visiblePackSkills.filter(
      (s) =>
        s.command.toLowerCase().includes(slashQuery) ||
        s.name.toLowerCase().includes(slashQuery) ||
        (s.description ?? "").toLowerCase().includes(slashQuery),
    );
  }, [slashCandidate, slashQuery, visiblePackSkills]);
  const slashMenuOpen = slashCandidate && slashMatches.length > 0;
  const activeSlashIndex =
    slashMatches.length > 0
      ? Math.min(slashIndex, slashMatches.length - 1)
      : 0;

  useEffect(() => {
    // Only reset the highlight while the slash menu is actually open —
    // typing ordinary text must not churn state on every keystroke.
    if (slashMenuOpen) setSlashIndex(0);
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [text, packSkills]);

  useEffect(() => {
    if (!slashMenuOpen) return;
    const el = slashItemRefs.current[activeSlashIndex];
    if (el && typeof el.scrollIntoView === "function") {
      el.scrollIntoView({ block: "nearest" });
    }
  }, [slashMenuOpen, activeSlashIndex]);

  const selectSlashSkill = (skill: PackSkillRef): void => {
    const cmd = skill.command.startsWith("/") ? skill.command : `/${skill.command}`;
    const nextText = `${cmd} `;
    setText(nextText);
    setSlashDismissed(false);
    setSlashIndex(0);
    window.requestAnimationFrame(() => {
      const el = inputRef.current;
      if (el) {
        el.focus();
        el.setSelectionRange(nextText.length, nextText.length);
      }
    });
  };
  const sendingRef = useRef(false);
  useEffect(() => {
    sendingRef.current = false;
    setSending(false);
  }, [thread.id]);

  // Wave 2C: stable, ref-mediated callbacks for the memoized selector bar.
  // The parent passes fresh inline lambdas each render; routing them through
  // refs keeps these identities constant so a keystroke in the textarea never
  // re-renders ThreadSelectors.
  const selectorPropsRef = useRef({ onPatch, onRefreshProbe, onConnect, onError });
  selectorPropsRef.current = { onPatch, onRefreshProbe, onConnect, onError };
  const stableOnPatch = useCallback((body: Record<string, unknown>): void => {
    selectorPropsRef.current.onPatch(body);
  }, []);
  const stableOnRefreshProbe = useCallback((id: string): void => {
    selectorPropsRef.current.onRefreshProbe(id);
  }, []);
  const stableOnConnect = useCallback(
    (name: string, url: string, key: string): Promise<void> =>
      selectorPropsRef.current.onConnect(name, url, key),
    [],
  );
  const stableOnError = useCallback((message: string): void => {
    selectorPropsRef.current.onError(message);
  }, []);

  const send = (mode?: "steer" | "queue"): void => {
    if (sendingRef.current) return;
    const t = text.trim();
    if (running) {
      if (t === "") return;
      // Stage F: while running, the plain default is the safe, editable,
      // cancellable QUEUE — only an explicit steer intent steers.
      const runMode = resolveRunningSendMode(mode);
      sendingRef.current = true;
      setSending(true);
      setText("");
      clearDraft(draftKey);
      void onSend(t, [], runMode)
        .then((ok) => {
          if (!ok) {
            setText((cur) => (cur === "" ? t : cur));
            saveDraft(draftKey, t);
          }
        })
        .finally(() => {
          sendingRef.current = false;
          setSending(false);
        });
      return;
    }
    if (t === "" && pending.length === 0) {
      return;
    }
    const sentAttachments = pending;
    sendingRef.current = true;
    setSending(true);
    setText("");
    clearDraft(draftKey);
    setPending([]);
    void onSend(t, sentAttachments)
      .then((ok) => {
        if (!ok) {
          setText((cur) => (cur === "" ? t : cur));
          saveDraft(draftKey, t);
          setPending((cur) => (cur.length === 0 ? sentAttachments : cur));
        }
      })
      .finally(() => {
        sendingRef.current = false;
        setSending(false);
      });
  };

  const moveQueueItem = (idx: number, delta: -1 | 1): void => {
    const target = idx + delta;
    if (target < 0 || target >= queued.length) return;
    const ids = queued.map((q) => q.id);
    const tmp = ids[idx];
    ids[idx] = ids[target];
    ids[target] = tmp;
    void onReorderQueue(ids).catch((e: unknown) =>
      onError(e instanceof Error ? e.message : String(e)),
    );
  };

  const onResizePointerDown = (ev: React.PointerEvent<HTMLDivElement>): void => {
    ev.preventDefault();
    ev.currentTarget.setPointerCapture(ev.pointerId);
    resizeDrag.current = { y: ev.clientY, h: inputHeight };
  };
  const onResizePointerMove = (ev: React.PointerEvent<HTMLDivElement>): void => {
    const drag = resizeDrag.current;
    if (drag === null) return;
    const next = drag.h + (drag.y - ev.clientY);
    setMinHeight(Math.min(maxHeight, Math.max(phoneFloor, next)));
  };
  const onResizePointerUp = (): void => {
    resizeDrag.current = null;
  };

  // Files can arrive three ways: the paperclip, a drop on the prompt, or a
  // paste of an image/file. All three take the same upload path. A queued
  // follow-up carries no attachments, so none of them apply while running.
  const canAttach = !running && !uploading;
  const sendable = !sending && (running ? text.trim() !== "" : text.trim() !== "" || pending.length > 0);

  // Wave 3A: the shared <ComposerShell> owns the box geometry (one box,
  // one radius, 2-line floor, aligned voice slot, phone layout). The
  // composer keeps every external hook: the .composer class, drag/drop
  // handlers, data-* attributes, the resize grip, the slash overlay, and
  // the exact textarea/button DOM inside the slots.
  const queuedBanner =
    queued.length > 0 ? (
      <div className="queued-notes" data-queued>
        {queued.map((item, i) => (
          <div className="queue-row" key={item.id} data-queued-line={item.id}>
            <span
              className={
                "queued-tag" + (item.mode === "steer" ? " queue-tag-steer" : "")
              }
              data-queue-mode={item.mode}
            >
              {item.mode === "steer" ? "steer" : "next"}
            </span>
            {editingQueueId === item.id ? (
              <>
                <input
                  className="queue-row-edit"
                  value={editingQueueText}
                  data-queue-edit-input={item.id}
                  onChange={(ev) => setEditingQueueText(ev.target.value)}
                  onKeyDown={(ev) => {
                    if (ev.key === "Enter") {
                      ev.preventDefault();
                      const next = editingQueueText.trim();
                      if (next !== "") {
                        void onEditQueue(item.id, next)
                          .then(() => setEditingQueueId(null))
                          .catch((e: unknown) =>
                            onError(e instanceof Error ? e.message : String(e)),
                          );
                      }
                    } else if (ev.key === "Escape") {
                      setEditingQueueId(null);
                    }
                  }}
                />
                <div className="queue-row-actions">
                  <button
                    type="button"
                    className="queue-btn"
                    data-queue-edit-save={item.id}
                    onClick={() => {
                      const next = editingQueueText.trim();
                      if (next !== "") {
                        void onEditQueue(item.id, next)
                          .then(() => setEditingQueueId(null))
                          .catch((e: unknown) =>
                            onError(e instanceof Error ? e.message : String(e)),
                          );
                      }
                    }}
                  >
                    save
                  </button>
                  <button
                    type="button"
                    className="queue-btn"
                    onClick={() => setEditingQueueId(null)}
                  >
                    cancel
                  </button>
                </div>
              </>
            ) : (
              <>
                <span className="queue-row-text" title={item.text}>
                  {item.text}
                </span>
                <div className="queue-row-actions">
                  {i > 0 && (
                    <button
                      type="button"
                      className="queue-btn"
                      aria-label="move up"
                      data-queue-up={item.id}
                      onClick={() => moveQueueItem(i, -1)}
                    >
                      ↑
                    </button>
                  )}
                  {i < queued.length - 1 && (
                    <button
                      type="button"
                      className="queue-btn"
                      aria-label="move down"
                      data-queue-down={item.id}
                      onClick={() => moveQueueItem(i, 1)}
                    >
                      ↓
                    </button>
                  )}
                  <button
                    type="button"
                    className="queue-btn"
                    data-queue-edit={item.id}
                    onClick={() => {
                      setEditingQueueId(item.id);
                      setEditingQueueText(item.text);
                    }}
                  >
                    edit
                  </button>
                  {item.mode === "queue" && (
                    <button
                      type="button"
                      className="queue-btn"
                      data-queue-promote={item.id}
                      title="Promote to steer mid-turn before the next model call"
                      onClick={() =>
                        void onPromoteQueue(item.id).catch((e: unknown) =>
                          onError(e instanceof Error ? e.message : String(e)),
                        )
                      }
                    >
                      steer
                    </button>
                  )}
                  <button
                    type="button"
                    className="queue-btn"
                    aria-label="cancel queued message"
                    data-queue-cancel={item.id}
                    onClick={() =>
                      void onCancelQueue(item.id).catch((e: unknown) =>
                        onError(e instanceof Error ? e.message : String(e)),
                      )
                    }
                  >
                    ×
                  </button>
                </div>
              </>
            )}
          </div>
        ))}
      </div>
    ) : null;
  const attachmentsBanner =
    pending.length > 0 ? (
      <div className="attachments" data-pending-attachments>
        {pending.map((a) => (
          <span className="chip mono attachment-chip" key={a.id} data-pending-attachment={a.id}>
            <PaperclipIcon />
            {a.name}
            <button
              className="chip-x"
              aria-label={`drop ${a.name}`}
              data-attachment-drop={a.id}
              onClick={() => setPending((p) => p.filter((x) => x.id !== a.id))}
            >
              <CloseIcon />
            </button>
          </span>
        ))}
      </div>
    ) : null;
  const topBanner =
    queuedBanner !== null || attachmentsBanner !== null ? (
      <>
        {queuedBanner}
        {attachmentsBanner}
      </>
    ) : null;
  const slashOverlay =
    slashMenuOpen && (
      <div
        className="slash-menu"
        data-slash-menu
        role="listbox"
        aria-label="Pack slash commands"
      >
        {slashMatches.map((skill, idx) => {
          const isActive = idx === activeSlashIndex;
          return (
            <button
              key={`${skill.pack_id}:${skill.command}`}
              ref={(el) => {
                slashItemRefs.current[idx] = el;
              }}
              type="button"
              className={"slash-item" + (isActive ? " active" : "")}
              data-slash-item={skill.command}
              role="option"
              aria-selected={isActive}
              onMouseEnter={() => setSlashIndex(idx)}
              onMouseDown={(ev) => ev.preventDefault()}
              onClick={() => selectSlashSkill(skill)}
            >
              <code className="mono">{skill.command}</code>
              <span className="slash-item-name">{skill.name}</span>
              <span className="chip slash-item-source">{skill.pack_source}</span>
              {skill.overrides && skill.overrides.trim() !== "" && (
                <span
                  className="pill pill-muted slash-item-source"
                  data-slash-item-overrides={skill.overrides}
                  title={`Overrides ${skill.overrides}`}
                >
                  overrides {skill.overrides}
                </span>
              )}
              {skill.description && (
                <span className="slash-item-desc" title={skill.description}>
                  {skill.description}
                </span>
              )}
            </button>
          );
        })}
      </div>
    );

  return (
    <ComposerShell
      formClassName={
        "composer" + (dragging ? " dragging" : "") + (running ? " is-running" : "")
      }
      formProps={{
        // data-* rides through formProps; the cast keeps attribute-name
        // typing strict while letting the shell spread it onto the form.
        ...({ "data-composer": "" } as React.ComponentProps<"form">),
        onDragOver: (ev) => {
          if (!canAttach || !Array.from(ev.dataTransfer.types).includes("Files")) return;
          ev.preventDefault();
          setDragging(true);
        },
        onDragLeave: (ev) => {
          if (ev.currentTarget.contains(ev.relatedTarget as Node | null)) return;
          setDragging(false);
        },
        onDrop: (ev) => {
          if (!canAttach || ev.dataTransfer.files.length === 0) return;
          ev.preventDefault();
          setDragging(false);
          void onFiles(ev.dataTransfer.files);
        },
      }}
      selectors={
        <MemoThreadSelectors
          thread={thread}
          project={project}
          endpoints={endpoints}
          harnesses={harnesses}
          harnessLocked={harnessLocked}
          onPatch={stableOnPatch}
          onRefreshProbe={stableOnRefreshProbe}
          onConnect={stableOnConnect}
          onError={stableOnError}
        />
      }
      collapsibleSelectorsOnMobile={isPhone}
      topBanner={topBanner}
      overlay={slashOverlay}
      leading={
        <button
          type="button"
          className="icon-btn"
          data-attach-btn
          disabled={!canAttach}
          aria-label="attach files"
          title={running ? "attachments go with the next prompt, not a queued one" : "attach files (or drop / paste them)"}
          onClick={() => fileRef.current?.click()}
        >
          {uploading ? <span className="spinner" aria-hidden /> : <PaperclipIcon />}
        </button>
      }
      textarea={
        <textarea
          ref={inputRef}
          className="composer-input"
          data-composer-input
          // Wave 3.7 QA (Track Q3 fix 5): explicit spellcheck + no contextmenu
          // suppression, so the browser/WebView right-click spellcheck menu
          // works on the composer. (No onContextMenu/preventDefault handler on
          // purpose; the paste handler above preventDefaults only paste.)
          spellCheck={true}
          style={{ height: inputHeight }}
          value={text}
          rows={2}
          placeholder="Talk to the agent"
          onChange={(ev) => {
            setSlashDismissed(false);
            const next = ev.target.value;
            updateText(next);
            if (next.trim() === "") clearDraft(draftKey);
          }}
          onPaste={(ev) => {
            if (!canAttach) return;
            const files = Array.from(ev.clipboardData.files);
            if (files.length === 0) return;
            ev.preventDefault();
            void onFiles(files);
          }}
          onKeyDown={(ev) => {
            if (slashMenuOpen && !ev.nativeEvent.isComposing) {
              if (ev.key === "ArrowDown") {
                ev.preventDefault();
                setSlashIndex((i) => (i + 1) % slashMatches.length);
                return;
              }
              if (ev.key === "ArrowUp") {
                ev.preventDefault();
                setSlashIndex((i) => (i - 1 + slashMatches.length) % slashMatches.length);
                return;
              }
              if (ev.key === "Escape") {
                ev.preventDefault();
                ev.stopPropagation();
                setSlashDismissed(true);
                return;
              }
              if (
                (ev.key === "Enter" &&
                  !ev.shiftKey &&
                  !ev.ctrlKey &&
                  !ev.metaKey &&
                  !ev.altKey) ||
                ev.key === "Tab"
              ) {
                ev.preventDefault();
                const chosen = slashMatches[activeSlashIndex];
                if (chosen) {
                  selectSlashSkill(chosen);
                }
                return;
              }
            }
            if (ev.key === "Enter" && !ev.nativeEvent.isComposing) {
              // Stage F: while running, plain Enter queues (safe, editable,
              // cancellable) and only Alt/Ctrl/Cmd+Enter steers. Idle keeps
              // the send-key preference exactly as before — resolveEnterAction
              // and the shell's shouldSubmitOnKeyDown share one contract.
              const action = resolveEnterAction({
                running,
                shiftKey: ev.shiftKey,
                altKey: ev.altKey,
                ctrlKey: ev.ctrlKey,
                metaKey: ev.metaKey,
                sendKey: sendKeyRef.current,
              });
              if (action.kind === "send") {
                ev.preventDefault();
                send();
              } else if (action.kind === "queue") {
                ev.preventDefault();
                send("queue");
              } else if (action.kind === "steer") {
                ev.preventDefault();
                send("steer");
              }
            }
          }}
        />
      }
      voice={
        onToggleVoiceAutoSpeak ? (
          <VoiceControls
            compact
            hideWhenOffline
            autoSpeak={voiceAutoSpeak}
            onToggleAutoSpeak={onToggleVoiceAutoSpeak}
            summarize={voiceSummarize}
            onToggleSummarize={onToggleVoiceSummarize}
            speaking={voiceSpeaking}
            onStopSpeaking={() => onStopVoiceSpeaking?.()}
            onTranscript={(t) => {
              updateText(text === "" ? t : `${text} ${t}`);
            }}
            onSendUtterance={(t) => {
              // Live-bug fix (Kit, 2026-06): a modeless voice send during a
              // running turn showed up as BOTH a normal queued chip (the
              // optimistic UI defaults to "queue") AND a steered injection
              // (the server defaults empty mode to "steer" while running).
              // Voice rides the same explicit-mode contract as the keyboard:
              // safe queue while running, fresh turn when idle.
              if (sendingRef.current) return;
              const runMode = resolveVoiceSendMode({
                intent: undefined,
                running,
              });
              sendingRef.current = true;
              setSending(true);
              setText("");
              clearDraft(draftKey);
              void onSend(t, [], runMode)
                .then((ok) => {
                  if (!ok) {
                    setText((cur) => (cur === "" ? t : cur));
                    saveDraft(draftKey, t);
                  }
                })
                .finally(() => {
                  sendingRef.current = false;
                  setSending(false);
                });
            }}
            onError={(m) => onError(m)}
            voice={voice}
            voices={voices}
            onChangeVoice={onChangeVoice}
          />
        ) : null
      }
      hint={
        uploading
          ? "uploading…"
          : running
            ? "Enter to queue · Shift+Enter newline · Alt+Enter to steer"
            : composerSendHint(sendKeyRef.current)
      }
      actions={
        <>
          {running && (
            <button
              type="button"
              className="btn btn-stop btn-icon-text"
              data-stop-btn
              aria-label="stop"
              title="stop the running turn"
              onClick={onStop}
            >
              <StopIcon />
              <span className="btn-label">stop</span>
            </button>
          )}
          {running && (
            <button
              type="button"
              className="send-btn queue"
              data-queue-btn
              data-send-btn
              aria-label="queue"
              title="Queue as an editable follow-up for the next turn (Enter)"
              disabled={!sendable}
              onClick={() => send("queue")}
            >
              <span className="send-label">queue</span>
            </button>
          )}
          {running && (
            <button
              type="button"
              className="btn btn-quiet"
              data-steer-btn
              title="Steer the running turn mid-flight (Alt+Enter)"
              disabled={!sendable}
              onClick={() => send("steer")}
            >
              steer
            </button>
          )}
          {!running && (
            <button
              className="send-btn"
              data-send-btn
              // B1 (peer review, PR #155): type="button" — the click is the
              // one and only send trigger (onClick -> send). A type="submit"
              // button would fire both onClick and the form's submit event;
              // the shell preventDefaults it, but there is no reason to
              // rely on that: zero double-send, zero page reloads.
              type="button"
              aria-label="send"
              title="send"
              disabled={!sendable}
              onClick={() => send(undefined)}
            >
              <ArrowUpIcon />
            </button>
          )}
        </>
      }
    >
      <div
        className="composer-resize"
        data-composer-resize
        role="separator"
        aria-orientation="horizontal"
        aria-label="resize the prompt"
        title="drag to resize the prompt"
        onPointerDown={onResizePointerDown}
        onPointerMove={onResizePointerMove}
        onPointerUp={onResizePointerUp}
        onDoubleClick={() => setMinHeight(phoneFloor === 36 ? 36 : 44)}
      />
      <input
        ref={fileRef}
        type="file"
        multiple
        hidden
        data-attach-file
        onChange={(ev) => void onFiles(ev.target.files)}
      />
      {dragging && <div className="drop-hint" aria-hidden>Drop to attach</div>}
    </ComposerShell>
  );
}
