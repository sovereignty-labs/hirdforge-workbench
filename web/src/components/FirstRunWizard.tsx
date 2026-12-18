// Wave A4 / O2 / Wave 3.6 — the first-run onboarding wizard ("Zero to Coding in 60 Seconds").
//
// Three steps during initial account setup: create the owner account (or SSO /
// Solo Local Mode when loopback), multi-select & live-test AI providers (plus
// live CLI harness detection), and phone access / QR pairing before launching
// Workbench.
//
// When opened directly in provider-only mode (initialStep="provider", from
// "Connect your AI" on the home screen or Settings -> Models & Endpoints),
// renders a focused single-view modal with sticky header & footer, top-right
// close button, Cloud/Local filter tabs, inline model selection + live test,
// and direct "Start a chat ->" handoff without a redundant Phone Pairing step.
//
// The CSS (FirstRunWizard.css) uses ONLY the house semantic tokens
// (--ground, --surface, --line, --text, --accent, …) so every theme,
// including the low-glare light skin, renders natively.
import { useEffect, useMemo, useRef, useState } from "react";
import {
  api,
  ApiError,
  safeHttpUrl,
  type HarnessInfo,
  type LlmProviderPreset,
  type SetupStatus,
  type SetupTailscale,
} from "../api";
import { PhonePairingCard, tailscaleServeCommand } from "./PhonePairingCard";
import "./FirstRunWizard.css";

const WIZARD_STEPS = ["account", "provider", "phone"] as const;
export type WizardStep = (typeof WIZARD_STEPS)[number];

export type ProviderFilterTab = "all" | "local" | "cloud";

export type WizardHarnessState =
  | "ready"
  | "needs_auth"
  | "unverified"
  | "error"
  | "not_installed";

// Wave 3.9 (Track D1) + Wave 3.6: official public install docs for CLI coding
// agents the probe reports as not installed. Only clean public URLs.
export const CLI_INSTALL_URLS: Record<string, string> = {
  "claude-code": "https://docs.anthropic.com/en/docs/claude-code/overview",
  codex: "https://github.com/openai/codex",
  "codex-cli": "https://github.com/openai/codex",
  "gemini-cli": "https://github.com/google-gemini/gemini-cli",
  opencode: "https://opencode.ai",
  antigravity: "https://antigravity.google",
};

const PROVIDER_KEY_URL_FALLBACK: Record<string, string> = {
  openrouter: "https://openrouter.ai/keys",
  anthropic: "https://console.anthropic.com/settings/keys",
  openai: "https://platform.openai.com/api-keys",
  gemini: "https://aistudio.google.com/apikey",
  groq: "https://console.groq.com/keys",
};

import {
  filterSelectableChatModels,
  isLikelyNonChatModel,
  pickPreferredChatModel,
} from "../appShared";

export {
  filterSelectableChatModels,
  isLikelyNonChatModel,
  pickPreferredChatModel,
};

export interface ProviderFormState {
  baseUrl: string;
  apiKey: string;
  saving: boolean;
  savedEndpointId?: string;
  hasSavedKey?: boolean;
  status: "idle" | "connected" | "connected_empty" | "saved_warn" | "error";
  modelsCount?: number;
  models?: string[];
  selectedModel?: string;
  hint?: string;
  error?: string;
  testingResponse?: boolean;
  testResponse?: { ok: boolean; message: string };
}

export interface WizardChatSelection {
  endpointId: string;
  model?: string;
}

export function getProviderKeyUrl(p: LlmProviderPreset): string | null {
  return safeHttpUrl(p.key_url ?? PROVIDER_KEY_URL_FALLBACK[p.id] ?? "");
}

export function groupProviders(providers: LlmProviderPreset[]): {
  cloud: LlmProviderPreset[];
  local: LlmProviderPreset[];
} {
  const cloud: LlmProviderPreset[] = [];
  const local: LlmProviderPreset[] = [];
  for (const p of providers) {
    if (p.category === "local") {
      local.push(p);
    } else {
      cloud.push(p);
    }
  }
  return { cloud, local };
}

/**
 * Pure reducer guarding async Test a response completions against stale races
 * after model switches, re-saves, or superseded test requests.
 */
export function reconcileTestResponseResult(
  current: ProviderFormState | undefined,
  req: {
    requestId: number;
    endpointId: string;
    model: string;
    result: { ok: boolean; message: string };
  },
  latestRequestId: number,
): ProviderFormState | undefined {
  if (!current) return current;
  if (req.requestId !== latestRequestId) return current;
  if (current.savedEndpointId !== req.endpointId) return current;
  const currentModel =
    current.selectedModel ?? pickPreferredChatModel(current.models ?? []);
  if (currentModel !== req.model) return current;
  return {
    ...current,
    testingResponse: false,
    testResponse: req.result,
  };
}

/**
 * Honest API key input placeholder: only claims a key is saved when an API key
 * was actually saved (hasSavedKey === true). Keyless local servers stay clearly
 * marked optional.
 */
export function getProviderKeyPlaceholder(
  p: LlmProviderPreset,
  form: Pick<ProviderFormState, "hasSavedKey">,
): string {
  if (form.hasSavedKey) {
    return "Key saved (enter a new key to replace)";
  }
  const requiresKey = p.requires_key !== false && p.category !== "local";
  if (!requiresKey) {
    return "Optional (leave blank if no key required)";
  }
  return p.auth_env_var || "Paste API key...";
}

/**
 * Strip raw markdown backticks for clean snippet display and extract the first
 * backticked command (when present) as the copyable one-liner.
 */
export function formatSetupHint(raw: string): {
  display: string;
  copyText: string;
} {
  const trimmed = raw.trim();
  const cmdMatch = trimmed.match(/`([^`]+)`/);
  const display = trimmed.replace(/`/g, "").replace(/\s*—\s*/g, " - ");
  const copyText = cmdMatch ? cmdMatch[1].trim() : display;
  return { display, copyText };
}

/**
 * Filter coding agents for the wizard strip: omit built-in `native` and hide
 * legacy `codex` (ACP manifest) when `codex-cli` is present and `codex` is not
 * installed so users never see Codex and Codex CLI side-by-side.
 */
export function filterWizardHarnesses(harnesses: HarnessInfo[]): HarnessInfo[] {
  const hasCodexCli = harnesses.some((h) => h.id === "codex-cli");
  return harnesses.filter((h) => {
    if (h.id === "native") return false;
    if (h.id === "codex" && hasCodexCli && h.status === "not_installed") {
      return false;
    }
    return true;
  });
}

export function classifyWizardHarness(h: HarnessInfo): WizardHarnessState {
  if (h.status === "not_installed") return "not_installed";
  if (h.status !== "ready") return "error";
  if (h.auth_configured === true) return "ready";
  if (h.auth_configured === false || Boolean(h.reauth_mode)) {
    return "needs_auth";
  }
  return "unverified";
}

export async function saveAndTestProviderPreset(
  preset: LlmProviderPreset,
  form: {
    baseUrl: string;
    apiKey: string;
    savedEndpointId?: string;
    hasSavedKey?: boolean;
  },
): Promise<{
  endpointId?: string;
  hasSavedKey?: boolean;
  status: "connected" | "connected_empty" | "saved_warn" | "error";
  modelsCount?: number;
  models?: string[];
  selectedModel?: string;
  hint?: string;
  error?: string;
}> {
  const baseUrl = (form.baseUrl || preset.default_base_url || "").trim();
  const apiKey = form.apiKey.trim();
  if (!baseUrl) {
    return { status: "error", error: "Base URL is required." };
  }

  let endpointId = form.savedEndpointId;
  let hasSavedKey = Boolean(form.hasSavedKey);
  try {
    if (endpointId) {
      const ep = await api.updateEndpoint(endpointId, {
        name: preset.name,
        base_url: baseUrl,
        ...(apiKey ? { api_key: apiKey } : {}),
      });
      endpointId = ep.id;
      hasSavedKey =
        apiKey.length > 0 ||
        (Boolean(ep.auth_ref) && ep.auth_ref !== "none") ||
        hasSavedKey;
    } else {
      const ep = await api.createEndpoint({
        name: preset.name,
        base_url: baseUrl,
        ...(apiKey ? { api_key: apiKey } : {}),
      });
      endpointId = ep.id;
      hasSavedKey =
        apiKey.length > 0 || (Boolean(ep.auth_ref) && ep.auth_ref !== "none");
    }
  } catch (e) {
    return {
      status: "error",
      error: e instanceof Error ? e.message : String(e),
    };
  }

  try {
    const probe = await api.probeEndpoint(endpointId);
    const models = Array.isArray(probe?.models)
      ? probe.models
          .map((m) => (typeof m === "string" ? m.trim() : ""))
          .filter((m) => m.length > 0)
      : [];
    const count = models.length;
    if (count === 0) {
      const zeroModelsHint =
        preset.category === "local"
          ? `Connected to ${preset.name}, but 0 models found. Pull a model (e.g. ollama pull llama3.2) and click Save & Test again.`
          : `Connected to ${preset.name}, but 0 models found. Verify your API key permissions or model access, then click Save & Test again.`;
      return {
        endpointId,
        hasSavedKey,
        status: "connected_empty",
        modelsCount: 0,
        models: [],
        hint: zeroModelsHint,
      };
    }
    return {
      endpointId,
      hasSavedKey,
      status: "connected",
      modelsCount: count,
      models,
      selectedModel: pickPreferredChatModel(models),
    };
  } catch (e) {
    const msg = e instanceof Error ? e.message : String(e);
    const localHint =
      preset.category === "local"
        ? `Make sure ${preset.name} is running at ${baseUrl} (${msg}).`
        : `Check your API key or base URL (${msg}).`;
    return {
      endpointId,
      hasSavedKey,
      status: "saved_warn",
      hint: localHint,
    };
  }
}

export async function testProviderResponse(
  endpointId: string,
  model?: string,
): Promise<{ ok: boolean; message: string }> {
  try {
    const res = await api.testEndpoint(endpointId, model);
    if (res?.ok !== true || (res.error && res.error.trim().length > 0)) {
      return {
        ok: false,
        message: res?.error?.trim() || "Model did not return a valid response.",
      };
    }
    const rawPreview = (
      res.reply ??
      res.content ??
      res.text ??
      res.message ??
      ""
    ).trim();
    const preview =
      rawPreview.length > 80 ? `${rawPreview.slice(0, 77)}...` : rawPreview;
    const usedModel = res.model || model || "default model";
    const latency =
      typeof res.latency_ms === "number" && res.latency_ms >= 0
        ? ` in ${Math.round(res.latency_ms)}ms`
        : "";
    return {
      ok: true,
      message: preview
        ? `Response OK (${usedModel}${latency}): "${preview}"`
        : `Response OK (${usedModel}${latency}).`,
    };
  } catch (e) {
    const msg = e instanceof Error ? e.message : String(e);
    const isUnsupported =
      (e instanceof ApiError &&
        (e.status === 404 ||
          e.status === 405 ||
          e.code === "not_found" ||
          e.code === "method_not_allowed" ||
          /\b(404|405)\b/.test(e.message))) ||
      /\b(404|405)\b/.test(msg);
    if (isUnsupported) {
      return {
        ok: false,
        message:
          "Live response test is not enabled on this server yet. Click Start a chat to test directly.",
      };
    }
    return {
      ok: false,
      message: `Test failed: ${msg}`,
    };
  }
}

export function FirstRunWizard({
  status,
  tailscale,
  initialStep = "account",
  onComplete,
  onStartChat,
  onSkip,
  onEndpointsChanged,
  onOpenSettings,
  onAccountCreated,
  initialProviders,
  initialHarnesses,
  initialProviderForms,
  initialSelectedProviders,
}: {
  status: SetupStatus;
  /**
   * Wave 3.9 (Track D1): the live Tailscale posture from the setup status
   * probe (optional — omitted degrades to the origin-derived serve hint).
   */
  tailscale?: SetupTailscale | null;
  initialStep?: WizardStep;
  onComplete?: () => void;
  onStartChat?: (selection?: WizardChatSelection) => void;
  onSkip?: () => void;
  onEndpointsChanged?: () => void;
  onOpenSettings?: (tab: string) => void;
  onAccountCreated?: (user: { username?: string; role?: string }) => void;
  /** Optional initial state overrides for unit tests. */
  initialProviders?: LlmProviderPreset[];
  initialHarnesses?: HarnessInfo[];
  initialProviderForms?: Record<string, ProviderFormState>;
  initialSelectedProviders?: Record<string, boolean>;
}) {
  const isProviderOnly = initialStep === "provider";
  const [step, setStep] = useState<WizardStep>(initialStep);
  const [username, setUsername] = useState("");
  const [password, setPassword] = useState("");
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState<string | null>(null);
  const [providers, setProviders] = useState<LlmProviderPreset[] | null>(
    initialProviders ?? null,
  );
  const [providersError, setProvidersError] = useState<string | null>(null);
  const [providerTab, setProviderTab] = useState<ProviderFilterTab>("all");
  const [selectedProviders, setSelectedProviders] = useState<
    Record<string, boolean>
  >(initialSelectedProviders ?? {});
  const [providerForms, setProviderForms] = useState<
    Record<string, ProviderFormState>
  >(initialProviderForms ?? {});
  const [lastConnectedProviderId, setLastConnectedProviderId] = useState<
    string | null
  >(null);
  const [harnesses, setHarnesses] = useState<HarnessInfo[] | null>(
    initialHarnesses ?? null,
  );
  // Monotonic per-provider request token so stale async Test a response
  // completions are discarded after a model switch or re-save.
  const testReqSeqRef = useRef<Record<string, number>>({});
  // True only when an owner account was actually created on Step 1.
  const [accountDone, setAccountDone] = useState(false);

  const showSoloLocal = status.auth_mode === "loopback";
  const canPairPhone = accountDone || Boolean(status.multi_user_enabled);

  useEffect(() => {
    if (step !== "provider") return;
    const ctrl = new AbortController();
    if (providers === null) {
      api
        .listProviderPresets({ signal: ctrl.signal })
        .then((list) => {
          const items = Array.isArray(list) ? list : [];
          setProviders(items);
          setProviderForms((prev) => {
            const next = { ...prev };
            for (const p of items) {
              if (!next[p.id]) {
                next[p.id] = {
                  baseUrl: p.default_base_url ?? "",
                  apiKey: "",
                  saving: false,
                  hasSavedKey: false,
                  status: "idle",
                };
              }
            }
            return next;
          });
        })
        .catch((e) => {
          if (ctrl.signal.aborted) return;
          setProviders([]);
          setProvidersError(
            e instanceof Error ? e.message : "provider catalog unavailable",
          );
        });
    }
    if (harnesses === null) {
      api
        .listHarnesses({ signal: ctrl.signal })
        .then((list) => {
          if (!ctrl.signal.aborted) {
            setHarnesses(Array.isArray(list) ? list : []);
          }
        })
        .catch(() => {
          if (!ctrl.signal.aborted) setHarnesses([]);
        });
    }
    return () => ctrl.abort();
  }, [step, providers, harnesses]);

  const skipAccount = (): void => {
    // "Continue in Solo Local Mode": no account is created; the wizard just
    // moves on. The server's setup status is left for the operator.
    setError(null);
    setStep("provider");
  };

  const submitAccount = async (): Promise<void> => {
    if (busy) return;
    setBusy(true);
    setError(null);
    try {
      const created = await api.completeSetup({ username, password });
      setAccountDone(true);
      onAccountCreated?.({
        username: created?.username ?? username.trim(),
        role: created?.role ?? "owner",
      });
      setStep("provider");
    } catch (e) {
      setError(e instanceof Error ? e.message : String(e));
    } finally {
      setBusy(false);
    }
  };

  const toggleProvider = (p: LlmProviderPreset): void => {
    setSelectedProviders((prev) => ({ ...prev, [p.id]: !prev[p.id] }));
    setProviderForms((prev) => {
      if (prev[p.id]) return prev;
      return {
        ...prev,
        [p.id]: {
          baseUrl: p.default_base_url ?? "",
          apiKey: "",
          saving: false,
          hasSavedKey: false,
          status: "idle",
        },
      };
    });
  };

  const updateProviderField = (
    id: string,
    patch: Partial<ProviderFormState>,
  ): void => {
    setProviderForms((prev) => ({
      ...prev,
      [id]: {
        ...(prev[id] ?? {
          baseUrl: "",
          apiKey: "",
          saving: false,
          hasSavedKey: false,
          status: "idle",
        }),
        ...patch,
      },
    }));
  };

  const handleSaveAndTest = async (p: LlmProviderPreset): Promise<void> => {
    const cur = providerForms[p.id] ?? {
      baseUrl: p.default_base_url ?? "",
      apiKey: "",
      saving: false,
      hasSavedKey: false,
      status: "idle" as const,
    };
    if (cur.saving) return;
    testReqSeqRef.current[p.id] = (testReqSeqRef.current[p.id] ?? 0) + 1;
    updateProviderField(p.id, {
      saving: true,
      testingResponse: false,
      error: undefined,
      hint: undefined,
      testResponse: undefined,
    });
    const res = await saveAndTestProviderPreset(p, cur);
    const nextModels = res.models ?? cur.models;
    const nextChatModels = filterSelectableChatModels(nextModels ?? []);
    const nextSelectedModel =
      res.selectedModel && nextChatModels.includes(res.selectedModel)
        ? res.selectedModel
        : cur.selectedModel && nextChatModels.includes(cur.selectedModel)
          ? cur.selectedModel
          : nextChatModels[0];
    testReqSeqRef.current[p.id] = (testReqSeqRef.current[p.id] ?? 0) + 1;
    updateProviderField(p.id, {
      saving: false,
      testingResponse: false,
      savedEndpointId: res.endpointId ?? cur.savedEndpointId,
      hasSavedKey: res.hasSavedKey ?? cur.hasSavedKey ?? false,
      status: res.status,
      modelsCount: res.modelsCount,
      models: nextModels,
      selectedModel: nextSelectedModel,
      hint: res.hint,
      error: res.error,
      ...(res.status !== "error" ? { apiKey: "" } : {}),
    });
    if (res.status === "connected" && nextChatModels.length > 0) {
      setLastConnectedProviderId(p.id);
    }
    if (
      res.status === "connected" ||
      res.status === "connected_empty" ||
      res.status === "saved_warn"
    ) {
      onEndpointsChanged?.();
    }
  };

  const handleTestResponse = async (p: LlmProviderPreset): Promise<void> => {
    const cur = providerForms[p.id];
    const chatModels = filterSelectableChatModels(cur?.models ?? []);
    const targetModel =
      cur?.selectedModel && chatModels.includes(cur.selectedModel)
        ? cur.selectedModel
        : chatModels[0];
    if (
      !cur?.savedEndpointId ||
      !targetModel ||
      cur.testingResponse ||
      cur.saving
    ) {
      return;
    }
    const endpointId = cur.savedEndpointId;
    const requestId = (testReqSeqRef.current[p.id] ?? 0) + 1;
    testReqSeqRef.current[p.id] = requestId;
    updateProviderField(p.id, {
      testingResponse: true,
      testResponse: undefined,
    });
    const result = await testProviderResponse(endpointId, targetModel);
    setProviderForms((prev) => {
      const next = reconcileTestResponseResult(
        prev[p.id],
        { requestId, endpointId, model: targetModel, result },
        testReqSeqRef.current[p.id] ?? 0,
      );
      if (!next || next === prev[p.id]) return prev;
      return { ...prev, [p.id]: next };
    });
  };

  const finish = (): void => {
    setPassword("");
    onComplete?.();
  };

  const skipWizard = (): void => {
    setPassword("");
    if (accountDone) {
      onComplete?.();
    } else {
      onSkip?.();
    }
  };

  const stepIndex = WIZARD_STEPS.indexOf(step);
  // Wave 3.9 (Track D1): the serve hint for the phone step — the server's
  // probe command (real listen port) when present, else origin-derived.
  const serveCmd = tailscaleServeCommand(tailscale);
  // The loopback port for the Caddy / Cloudflare snippets: the page's own
  // port (the origin serving this UI IS the Workbench listener), falling
  // back to the same client-side default the serve hint uses — never a
  // hardcoded port.
  const originPort = serveCmd.match(/127\.0\.0\.1:(\d+)/)?.[1] ?? "7778";
  const grouped = useMemo(
    () => groupProviders(providers ?? []),
    [providers],
  );
  const visibleHarnesses = useMemo(
    () => filterWizardHarnesses(harnesses ?? []),
    [harnesses],
  );
  const connectedCount = useMemo(
    () =>
      Object.values(providerForms).filter((f) => {
        if (f.status !== "connected") return false;
        if (Array.isArray(f.models)) {
          return filterSelectableChatModels(f.models).length > 0;
        }
        return (f.modelsCount ?? 0) > 0;
      }).length,
    [providerForms],
  );
  const embeddingOnlyCount = useMemo(
    () =>
      Object.values(providerForms).filter(
        (f) =>
          f.status === "connected" &&
          Array.isArray(f.models) &&
          f.models.length > 0 &&
          filterSelectableChatModels(f.models).length === 0,
      ).length,
    [providerForms],
  );
  const emptyConnectedCount = useMemo(
    () =>
      Object.values(providerForms).filter((f) => f.status === "connected_empty")
        .length,
    [providerForms],
  );
  const savedWarnCount = useMemo(
    () =>
      Object.values(providerForms).filter((f) => f.status === "saved_warn")
        .length,
    [providerForms],
  );

  const preferredChatSelection = useMemo<WizardChatSelection | undefined>(() => {
    const orderedIds = lastConnectedProviderId
      ? [
          lastConnectedProviderId,
          ...Object.keys(providerForms).filter(
            (id) => id !== lastConnectedProviderId,
          ),
        ]
      : Object.keys(providerForms);
    for (const id of orderedIds) {
      const f = providerForms[id];
      if (!f || f.status !== "connected" || !f.savedEndpointId) continue;
      const chatModels = filterSelectableChatModels(f.models ?? []);
      if (chatModels.length === 0) continue;
      const model =
        f.selectedModel && chatModels.includes(f.selectedModel)
          ? f.selectedModel
          : chatModels[0];
      return {
        endpointId: f.savedEndpointId,
        model,
      };
    }
    return undefined;
  }, [lastConnectedProviderId, providerForms]);

  const handleStartChat = (): void => {
    setPassword("");
    if (onStartChat) {
      onStartChat(preferredChatSelection);
    } else {
      onComplete?.();
    }
  };

  const renderProviderCard = (p: LlmProviderPreset) => {
    const isSelected = Boolean(selectedProviders[p.id]);
    const form = providerForms[p.id] ?? {
      baseUrl: p.default_base_url ?? "",
      apiKey: "",
      saving: false,
      hasSavedKey: false,
      status: "idle" as const,
    };
    const keyUrl = getProviderKeyUrl(p);
    const requiresKey = p.requires_key !== false && p.category !== "local";
    const discoveredModels = form.models ?? [];
    const chatModels = filterSelectableChatModels(discoveredModels);
    const hasChatModels = chatModels.length > 0;
    const isConnected = form.status === "connected" && discoveredModels.length > 0;
    const onlyNonChatModels = isConnected && !hasChatModels;
    const activeModel = hasChatModels
      ? form.selectedModel && chatModels.includes(form.selectedModel)
        ? form.selectedModel
        : chatModels[0]
      : "";
    const hintFormatted =
      (p.setup_hint ?? "").trim() !== ""
        ? formatSetupHint(p.setup_hint ?? "")
        : null;

    return (
      <div
        key={p.id}
        className={
          "frw-provider-card" +
          (isSelected ? " selected" : "") +
          (isConnected ? " connected" : "")
        }
        data-frw-provider={p.id}
      >
        <div className="frw-provider-head">
          <div className="grow">
            <div className="frw-provider-title">
              <strong>{p.name}</strong>
              <span className="chip mono">{p.id}</span>
              {form.status === "connected" && !onlyNonChatModels && (
                <span
                  className="pill frw-pill-good"
                  data-frw-provider-status={p.id}
                >
                  ✓ Connected · {hasChatModels ? chatModels.length : (form.modelsCount ?? discoveredModels.length)}{" "}
                  {(hasChatModels ? chatModels.length : (form.modelsCount ?? discoveredModels.length)) === 1
                    ? "model"
                    : "models"}{" "}
                  ready
                </span>
              )}
              {onlyNonChatModels && (
                <span
                  className="pill frw-pill-warn"
                  data-frw-provider-status={p.id}
                >
                  Connected · no chat models ready
                </span>
              )}
              {form.status === "connected_empty" && (
                <span
                  className="pill frw-pill-warn"
                  data-frw-provider-status={p.id}
                >
                  Connected · 0 models found
                </span>
              )}
              {form.status === "saved_warn" && (
                <span
                  className="pill frw-pill-warn"
                  data-frw-provider-status={p.id}
                >
                  ✓ Saved
                </span>
              )}
            </div>
            {(p.description ?? "") !== "" && (
              <div className="meta frw-provider-desc">{p.description}</div>
            )}
          </div>
          <button
            type="button"
            className={"btn" + (isSelected ? " btn-primary" : "")}
            data-frw-pick-provider={p.id}
            aria-pressed={isSelected}
            onClick={() => toggleProvider(p)}
          >
            {isSelected ? "selected" : "select"}
          </button>
        </div>

        {isConnected && (
          <div
            className="frw-connected-panel"
            data-frw-provider-models={p.id}
          >
            <div className="frw-model-chips">
              {discoveredModels.slice(0, 4).map((m) => (
                <span
                  key={m}
                  className={
                    "chip mono frw-model-chip" +
                    (m === activeModel ? " active" : "")
                  }
                >
                  {m}
                </span>
              ))}
              {discoveredModels.length > 4 && (
                <span className="meta">
                  +{discoveredModels.length - 4} more
                </span>
              )}
            </div>

            {onlyNonChatModels && (
              <div
                className="meta frw-hint-warn"
                data-frw-embedding-only={p.id}
              >
                Only embedding models detected: load a chat model to start
                chatting.
              </div>
            )}

            <div className="frw-connected-actions">
              {chatModels.length > 1 && (
                <div className="frw-model-select-wrap">
                  <label
                    className="meta"
                    htmlFor={`frw-model-select-${p.id}`}
                  >
                    Chat model
                  </label>
                  <select
                    id={`frw-model-select-${p.id}`}
                    className="input mono frw-model-select"
                    data-frw-model-select={p.id}
                    value={activeModel}
                    disabled={
                      Boolean(form.testingResponse) || Boolean(form.saving)
                    }
                    onChange={(ev) => {
                      testReqSeqRef.current[p.id] =
                        (testReqSeqRef.current[p.id] ?? 0) + 1;
                      setLastConnectedProviderId(p.id);
                      updateProviderField(p.id, {
                        selectedModel: ev.target.value,
                        testingResponse: false,
                        testResponse: undefined,
                      });
                    }}
                  >
                    {chatModels.map((m) => (
                      <option key={m} value={m}>
                        {m}
                      </option>
                    ))}
                  </select>
                </div>
              )}
              {form.savedEndpointId && (
                <button
                  type="button"
                  className="btn frw-test-response-btn"
                  data-frw-test-response={p.id}
                  disabled={
                    Boolean(form.testingResponse) ||
                    Boolean(form.saving) ||
                    !hasChatModels
                  }
                  onClick={() => void handleTestResponse(p)}
                >
                  {form.testingResponse ? "Testing..." : "Test a response"}
                </button>
              )}
            </div>

            {form.testResponse && (
              <div
                className={
                  "meta frw-test-result " +
                  (form.testResponse.ok ? "frw-text-good" : "frw-hint-warn")
                }
                data-frw-test-result={p.id}
              >
                {form.testResponse.message}
              </div>
            )}
          </div>
        )}

        {isSelected && (
          <div className="frw-provider-tray" data-frw-provider-tray={p.id}>
            <div className="frw-tray-top">
              <span className="meta">
                {requiresKey
                  ? "Connect your API key and verify models"
                  : "Point to your local server URL"}
              </span>
              {keyUrl !== null && (
                <a
                  className="btn frw-key-link"
                  href={keyUrl}
                  target="_blank"
                  rel="noopener noreferrer"
                  data-frw-get-key={p.id}
                >
                  Get API Key ↗
                </a>
              )}
            </div>

            <div className="field">
              <label className="meta" htmlFor={`frw-url-${p.id}`}>
                Base URL
              </label>
              <input
                id={`frw-url-${p.id}`}
                className="input mono"
                data-frw-provider-url={p.id}
                value={form.baseUrl}
                placeholder={p.default_base_url ?? "https://..."}
                onChange={(ev) =>
                  updateProviderField(p.id, { baseUrl: ev.target.value })
                }
              />
            </div>

            <div className="field">
              <label className="meta" htmlFor={`frw-key-${p.id}`}>
                {requiresKey ? "API Key" : "API Key (optional)"}
              </label>
              <input
                id={`frw-key-${p.id}`}
                className="input mono"
                type="password"
                autoComplete="off"
                data-frw-provider-key={p.id}
                value={form.apiKey}
                placeholder={getProviderKeyPlaceholder(p, form)}
                onChange={(ev) =>
                  updateProviderField(p.id, { apiKey: ev.target.value })
                }
              />
              <div className="frw-helper-text">
                {requiresKey
                  ? "Saved encrypted in Workbench's keychain and never sent anywhere else."
                  : "Leave blank for keyless local servers. Any key entered is saved encrypted in Workbench's keychain."}
              </div>
            </div>

            {form.error && (
              <div className="banner" data-frw-provider-error={p.id}>
                {form.error}
              </div>
            )}
            {form.hint && (
              <div
                className={
                  "meta" +
                  (form.status === "connected_empty" ||
                  form.status === "saved_warn"
                    ? " frw-hint-warn"
                    : "")
                }
                data-frw-provider-hint={p.id}
              >
                {form.hint}
              </div>
            )}

            <div className="btn-row">
              <button
                type="button"
                className="btn btn-primary"
                data-frw-save-provider={p.id}
                disabled={form.saving || form.baseUrl.trim().length === 0}
                onClick={() => void handleSaveAndTest(p)}
              >
                {form.saving ? "Testing…" : "Save & Test"}
              </button>
            </div>

            {hintFormatted !== null && (
              <div className="field" data-frw-setup-hint>
                <div className="frw-setup-hint-head">
                  <span className="meta">Setup hint: {p.name}</span>
                  <CopyHint text={hintFormatted.copyText} />
                </div>
                <pre className="frw-setup-hint-code">
                  <code>{hintFormatted.display}</code>
                </pre>
              </div>
            )}
          </div>
        )}
      </div>
    );
  };

  const showCloudGroup =
    grouped.cloud.length > 0 &&
    (providerTab === "all" || providerTab === "cloud");
  const showLocalGroup =
    grouped.local.length > 0 &&
    (providerTab === "all" || providerTab === "local");

  return (
    <div className="frw-overlay" data-first-run-wizard>
      <div
        className="frw-modal card"
        role="dialog"
        aria-modal="true"
        aria-label={isProviderOnly ? "Connect your AI" : "first-run setup"}
      >
        {isProviderOnly ? (
          <div className="frw-header frw-header-single" data-frw-header>
            <div className="frw-header-copy">
              <h2 className="frw-hero-title">Connect your AI</h2>
              <div className="section-desc">
                Select a local server or cloud API key, test it live, or
                configure providers anytime in Settings.
              </div>
            </div>
            <button
              type="button"
              className="btn btn-ghost frw-close-btn"
              data-frw-close
              aria-label="Close"
              onClick={skipWizard}
            >
              ×
            </button>
          </div>
        ) : (
          <div className="frw-header" data-frw-header>
            <div className="frw-steps" data-frw-steps>
              {WIZARD_STEPS.map((s, i) => {
                const isDone =
                  i < stepIndex || (s === "account" && accountDone);
                return (
                  <span
                    key={s}
                    className={
                      "frw-step-dot" +
                      (i === stepIndex ? " active" : isDone ? " done" : "")
                    }
                    data-frw-step={s}
                    aria-current={i === stepIndex ? "step" : undefined}
                  >
                    {s === "account"
                      ? "1 · Account"
                      : s === "provider"
                        ? "2 · Connect AI"
                        : "3 · Phone & Launch"}
                  </span>
                );
              })}
            </div>
          </div>
        )}

        <div className="frw-body" data-frw-body>
          {step === "account" && (
            <div data-frw-account-step>
              <h2 className="frw-hero-title">Welcome to Hirdforge Workbench</h2>
              <div className="section-desc">
                Create your owner account to get started in under a minute — you
                control users, AI providers, and mobile pairing from here.
              </div>

              {status.oidc_configured && (
                <div className="frw-sso-callout" data-frw-sso-callout>
                  <div className="meta">
                    Single sign-on is configured on this server.
                  </div>
                  <a
                    className="btn btn-primary frw-sso-link"
                    href="/api/v1/auth/oidc/start"
                    data-frw-oidc-sso
                  >
                    Or sign in directly with SSO →
                  </a>
                </div>
              )}

              <div className="form" data-frw-account-form>
                <div className="field">
                  <label className="meta" htmlFor="frw-username">
                    username
                  </label>
                  <input
                    id="frw-username"
                    className="input"
                    name="username"
                    autoComplete="username"
                    data-frw-username
                    value={username}
                    onChange={(ev) => setUsername(ev.target.value)}
                  />
                </div>
                <div className="field">
                  <label className="meta" htmlFor="frw-password">
                    password (min 8 characters)
                  </label>
                  <input
                    id="frw-password"
                    className="input"
                    type="password"
                    name="password"
                    autoComplete="new-password"
                    data-frw-password
                    value={password}
                    onChange={(ev) => setPassword(ev.target.value)}
                  />
                </div>
                {error !== null && (
                  <div className="banner" data-frw-error>
                    {error}
                  </div>
                )}
                <div className="btn-row">
                  <button
                    type="button"
                    className="btn btn-primary"
                    data-frw-create-account
                    disabled={
                      busy ||
                      username.trim().length === 0 ||
                      password.length < 8
                    }
                    onClick={() => void submitAccount()}
                  >
                    {busy ? "creating…" : "Create Owner Account →"}
                  </button>
                  {showSoloLocal && (
                    <button
                      type="button"
                      className="btn"
                      data-frw-solo-local
                      onClick={skipAccount}
                    >
                      Continue in Solo Local Mode
                    </button>
                  )}
                </div>
              </div>
            </div>
          )}

          {step === "provider" && (
            <div data-frw-provider-step>
              {!isProviderOnly && (
                <>
                  <h2 className="frw-hero-title">Connect your AI</h2>
                  <div className="section-desc">
                    Toggle on as many cloud APIs or local servers as you want,
                    test them live, or skip and configure them anytime in
                    Settings.
                  </div>
                </>
              )}

              {providers === null && !providersError && (
                <div className="meta">loading providers…</div>
              )}
              {providersError !== null && (
                <div className="meta" data-frw-providers-error>
                  {providersError}
                </div>
              )}

              {providers !== null && providers.length > 0 && (
                <>
                  <div
                    className="frw-provider-tabs"
                    role="tablist"
                    aria-label="Provider categories"
                    data-frw-provider-tabs
                  >
                    <button
                      type="button"
                      role="tab"
                      aria-selected={providerTab === "all"}
                      className={
                        "frw-tab-btn" + (providerTab === "all" ? " active" : "")
                      }
                      data-frw-provider-tab="all"
                      onClick={() => setProviderTab("all")}
                    >
                      All ({providers.length})
                    </button>
                    <button
                      type="button"
                      role="tab"
                      aria-selected={providerTab === "local"}
                      className={
                        "frw-tab-btn" +
                        (providerTab === "local" ? " active" : "")
                      }
                      data-frw-provider-tab="local"
                      onClick={() => setProviderTab("local")}
                    >
                      Local / Self-Hosted ({grouped.local.length})
                    </button>
                    <button
                      type="button"
                      role="tab"
                      aria-selected={providerTab === "cloud"}
                      className={
                        "frw-tab-btn" +
                        (providerTab === "cloud" ? " active" : "")
                      }
                      data-frw-provider-tab="cloud"
                      onClick={() => setProviderTab("cloud")}
                    >
                      Cloud APIs ({grouped.cloud.length})
                    </button>
                  </div>

                  <div className="frw-provider-groups">
                    {showLocalGroup && (
                      <div data-frw-provider-group="local">
                        <div className="frw-group-title">
                          Local / Self-Hosted
                        </div>
                        <div className="frw-provider-list">
                          {grouped.local.map(renderProviderCard)}
                        </div>
                      </div>
                    )}
                    {showCloudGroup && (
                      <div data-frw-provider-group="cloud">
                        <div className="frw-group-title">Cloud APIs</div>
                        <div className="frw-provider-list">
                          {grouped.cloud.map(renderProviderCard)}
                        </div>
                      </div>
                    )}
                  </div>
                </>
              )}

              {harnesses !== null && visibleHarnesses.length > 0 && (
                <div className="frw-harnesses-strip" data-frw-harnesses-strip>
                  <div className="label">Installed Coding Agents</div>
                  <div className="meta">
                    Local CLI agents detected on this machine, ready to run
                    alongside your endpoints.
                  </div>
                  <div className="frw-harness-chips">
                    {visibleHarnesses.map((h) => {
                      const state = classifyWizardHarness(h);
                      const installUrl =
                        safeHttpUrl(CLI_INSTALL_URLS[h.id] ?? "") ?? "";
                      return (
                        <div
                          key={h.id}
                          className="frw-harness-item"
                          data-frw-harness={h.id}
                          data-frw-harness-state={state}
                        >
                          <span>{h.name}</span>
                          {state === "ready" ? (
                            <span
                              className="pill frw-pill-good"
                              data-frw-harness-ready={h.id}
                            >
                              ✓ Ready
                            </span>
                          ) : state === "needs_auth" ||
                            state === "unverified" ||
                            state === "error" ? (
                            <>
                              <span className="pill frw-pill-warn">
                                {state === "error"
                                  ? "Unavailable"
                                  : state === "unverified"
                                    ? "Auth unverified"
                                    : "Sign in required"}
                              </span>
                              <button
                                type="button"
                                className="btn-ghost"
                                data-frw-harness-settings={h.id}
                                onClick={() => {
                                  finish();
                                  if (onOpenSettings) {
                                    onOpenSettings("harnesses");
                                  } else if (typeof window !== "undefined") {
                                    window.location.hash = "#settings/harnesses";
                                  }
                                }}
                              >
                                Connect in Settings
                              </button>
                            </>
                          ) : (
                            <>
                              <span className="chip">Not installed</span>
                              {installUrl !== "" && (
                                <a
                                  className="btn-ghost"
                                  href={installUrl}
                                  target="_blank"
                                  rel="noopener noreferrer"
                                  data-frw-harness-install={h.id}
                                >
                                  Install ↗
                                </a>
                              )}
                            </>
                          )}
                        </div>
                      );
                    })}
                  </div>
                </div>
              )}
            </div>
          )}

          {step === "phone" && (
            <div data-frw-phone-step>
              <h2 className="frw-hero-title">Phone access &amp; launch</h2>
              <div className="section-desc">
                Code from anywhere on your phone over HTTPS, or jump straight
                into Workbench.
              </div>

              {canPairPhone && (
                <details
                  open
                  className="frw-pairing-details"
                  data-frw-pairing-embed
                >
                  <summary>Pair your phone by QR code</summary>
                  <div className="frw-pairing-inner">
                    <PhonePairingCard tailscale={tailscale} />
                  </div>
                </details>
              )}

              <div className="frw-phone-options">
                <div className="card frw-phone-option" data-frw-phone-tailscale>
                  <div className="frw-phone-option-head">
                    <div className="label">Tailscale</div>
                    <CopyOneLiner text={serveCmd} />
                  </div>
                  {tailscale?.running === true &&
                    (tailscale.dnsName ?? "").trim() !== "" && (
                      <div className="btn-row" data-frw-phone-tailscale-status>
                        <span
                          className="pill frw-pill-good"
                          data-frw-phone-tailscale-dns
                        >
                          Tailscale: {(tailscale.dnsName ?? "").trim()}
                        </span>
                        {tailscale.serveActive === true &&
                        (tailscale.httpsUrl ?? "").trim() !== "" ? (
                          <a
                            className="pill frw-pill-good"
                            href={(tailscale.httpsUrl ?? "").trim()}
                            target="_blank"
                            rel="noopener noreferrer"
                            data-frw-phone-tailscale-serve-active
                          >
                            Serve active ✓
                          </a>
                        ) : (
                          <span
                            className="chip"
                            data-frw-phone-tailscale-serve-inactive
                          >
                            Serve not active — run the command to expose this
                            box to your phone.
                          </span>
                        )}
                      </div>
                    )}
                  <div className="meta mono">{serveCmd}</div>
                  <div className="meta">
                    Private tailnet HTTPS, zero certificates to manage.
                  </div>
                </div>
                <div className="card frw-phone-option" data-frw-phone-caddy>
                  <div className="frw-phone-option-head">
                    <div className="label">Caddy</div>
                    <CopyOneLiner
                      text={`reverse_proxy 127.0.0.1:${originPort}`}
                    />
                  </div>
                  <div className="meta mono">
                    reverse_proxy 127.0.0.1:{originPort} {"//"} automatic HTTPS
                  </div>
                  <div className="meta">
                    Caddy obtains and renews the certificate for you.
                  </div>
                </div>
                <div
                  className="card frw-phone-option"
                  data-frw-phone-cloudflare
                >
                  <div className="frw-phone-option-head">
                    <div className="label">Cloudflare Tunnel</div>
                    <CopyOneLiner
                      text={`cloudflared tunnel --url http://127.0.0.1:${originPort}`}
                    />
                  </div>
                  <div className="meta mono">
                    cloudflared tunnel --url http://127.0.0.1:{originPort}
                  </div>
                  <div className="meta">
                    A public HTTPS hostname without opening any port.
                  </div>
                </div>
              </div>

              <div className="section-desc">
                {status.needs_setup
                  ? accountDone
                    ? "You're all set — welcome aboard!"
                    : "You skipped account creation; you can finish setup anytime from Settings."
                  : connectedCount > 0
                    ? "Your AI providers are ready."
                    : emptyConnectedCount > 0 || savedWarnCount > 0
                      ? "Your endpoint is saved. Pull a model or check your API key in Settings to start chatting."
                      : "You can add or update AI providers anytime in Settings."}
              </div>
            </div>
          )}
        </div>

        <div className="frw-footer" data-frw-sticky-footer>
          {step === "provider" && (
            <>
              <span
                className={
                  "pill frw-footer-summary " +
                  (connectedCount > 0
                    ? "frw-pill-good"
                    : embeddingOnlyCount > 0 ||
                        emptyConnectedCount > 0 ||
                        savedWarnCount > 0
                      ? "frw-pill-warn"
                      : "")
                }
                data-frw-connected-summary
              >
                {connectedCount > 0
                  ? `${connectedCount} ${connectedCount === 1 ? "provider" : "providers"} ready`
                  : embeddingOnlyCount > 0
                    ? "Only embedding models detected: load a chat model to start chatting"
                    : emptyConnectedCount > 0
                      ? "Connected, but 0 models found: pull a model or check API key"
                      : savedWarnCount > 0
                        ? `${savedWarnCount} ${savedWarnCount === 1 ? "provider" : "providers"} saved: check connection`
                        : "Optional: add providers anytime"}
              </span>
              <div className="btn-row frw-footer-actions">
                <button
                  type="button"
                  className="btn btn-ghost"
                  data-frw-dismiss
                  onClick={skipWizard}
                >
                  dismiss
                </button>
                {!accountDone && !isProviderOnly && (
                  <button
                    type="button"
                    className="btn"
                    data-frw-provider-back
                    onClick={() => setStep("account")}
                  >
                    back
                  </button>
                )}
                {isProviderOnly ? (
                  preferredChatSelection !== undefined ? (
                    <>
                      <button
                        type="button"
                        className="btn"
                        data-frw-done
                        onClick={finish}
                      >
                        Done
                      </button>
                      <button
                        type="button"
                        className="btn btn-primary"
                        data-frw-start-chat
                        data-frw-provider-next
                        onClick={handleStartChat}
                      >
                        Start a chat →
                      </button>
                    </>
                  ) : (
                    <button
                      type="button"
                      className="btn btn-primary"
                      data-frw-done
                      data-frw-provider-next
                      onClick={finish}
                    >
                      Done
                    </button>
                  )
                ) : (
                  <button
                    type="button"
                    className="btn btn-primary"
                    data-frw-provider-next
                    onClick={() => setStep("phone")}
                  >
                    Continue →
                  </button>
                )}
              </div>
            </>
          )}

          {step === "account" && (
            <div className="btn-row frw-footer-actions frw-footer-right">
              <button
                type="button"
                className="btn btn-ghost"
                data-frw-dismiss
                onClick={skipWizard}
              >
                dismiss
              </button>
            </div>
          )}

          {step === "phone" && (
            <>
              <div className="btn-row">
                {status.needs_setup && !accountDone && (
                  <button
                    type="button"
                    className="btn"
                    data-frw-phone-back
                    onClick={() => setStep("account")}
                  >
                    back
                  </button>
                )}
                <button
                  type="button"
                  className="btn btn-ghost"
                  data-frw-dismiss
                  onClick={skipWizard}
                >
                  dismiss
                </button>
              </div>
              <div className="btn-row frw-footer-actions">
                <button
                  type="button"
                  className="btn btn-primary frw-launch-btn"
                  data-frw-done
                  onClick={finish}
                >
                  Launch Workbench →
                </button>
              </div>
            </>
          )}
        </div>
      </div>
    </div>
  );
}

// Copyable setup hint (the shared CopyButton lives in ui.tsx; a tiny local
// copy keeps the wizard's data attributes self-describing for tests).
function CopyHint({ text }: { text: string }) {
  const [done, setDone] = useState(false);
  return (
    <button
      type="button"
      className="btn btn-ghost frw-copy-hint-btn"
      data-frw-copy-hint
      onClick={() => {
        void navigator.clipboard?.writeText(text).then(
          () => setDone(true),
          () => setDone(false),
        );
      }}
    >
      {done ? "copied" : "copy hint"}
    </button>
  );
}

function CopyOneLiner({ text }: { text: string }) {
  const [done, setDone] = useState(false);
  return (
    <button
      type="button"
      className="btn btn-ghost"
      onClick={() => {
        void navigator.clipboard?.writeText(text).then(
          () => setDone(true),
          () => setDone(false),
        );
      }}
    >
      {done ? "copied" : "copy"}
    </button>
  );
}

// True when the wizard should render: only an explicit needs_setup. A 404,
// an ApiError, or anything else means "do not show" (existing installs and
// Playwright tests never see the wizard).
export function shouldShowFirstRun(
  err: unknown,
  status: SetupStatus | null,
): boolean {
  if (err instanceof ApiError) return false;
  return status?.needs_setup === true;
}
