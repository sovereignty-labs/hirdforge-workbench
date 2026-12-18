// Voice Settings card (Wave 35): the owner/admin surface for the voice stack.
//
// - Provider selector (local / groq / openai / elevenlabs / none) plus base
//   URL, API keys, default voice, and STT/TTS model inputs, persisted through
//   PUT /api/v1/voice/config (GET for the effective, never-secret view).
// - Live status pill: "Connected · <ms>" / "Not configured" / "Unreachable"
//   with the machine-readable reason from GET /api/v1/voice/status.
// - Test Speaker: one-click POST /api/v1/voice/tts + playback with the
//   round-trip milliseconds.
// - Test Mic: one-click 3-second mic recording, POST /api/v1/voice/stt, and
//   the returned transcript with the round-trip milliseconds.
//
// The component takes an injectable client (voiceSettingsClient) so the pure
// Node unit tests can drive it without fetch; the default client is wired to
// the same-origin REST API.

import { useCallback, useEffect, useState } from "react";
import { fetchVoiceStatus, synthesizeSpeech, transcribeAudio } from "./voiceApi";
import {
  loadVoiceSpeed,
  saveVoiceSpeed,
  unlockVoicePlayback,
} from "./voiceClient";

export type VoiceProvider = "local" | "groq" | "openai" | "elevenlabs" | "none";

/** The never-secret effective config view (mirrors voiceConfigView). */
export interface VoiceConfig {
  provider: string;
  base_url: string;
  stt_model: string;
  tts_model: string;
  default_voice: string;
  has_api_key: boolean;
  has_stt_key?: boolean;
  has_tts_key?: boolean;
  source: string; // env | settings | none
}

export interface VoiceConfigPatch {
  provider: string;
  base_url: string;
  stt_model: string;
  tts_model: string;
  default_voice: string;
  /** null/absent = keep the stored key, "" = clear, otherwise replace. */
  stt_api_key?: string;
  tts_api_key?: string;
}

export interface VoiceStatusLike {
  available: boolean;
  url?: string;
  reason?: string; // not_configured | ok | unreachable
  latency_ms?: number;
  provider?: string;
  error?: string;
  stt_configured?: boolean;
  tts_configured?: boolean;
}

export interface VoiceSettingsClient {
  getConfig(signal?: AbortSignal): Promise<VoiceConfig>;
  putConfig(patch: VoiceConfigPatch, signal?: AbortSignal): Promise<VoiceConfig>;
  getStatus(signal?: AbortSignal): Promise<VoiceStatusLike>;
  speak(text: string, voice: string | undefined, signal?: AbortSignal, speed?: number): Promise<Blob>;
  listen(audio: Blob, signal?: AbortSignal): Promise<string>;
}

// --- default client -------------------------------------------------------------------

// Desktop shell bridge token (remote mode), matching api.ts conventions:
// read through a local cast so api.ts's Window augmentation stays canonical.
interface VoiceDesktopBridge {
  getToken?: () => Promise<string | null>;
}

async function desktopToken(): Promise<string | null> {
  // typeof guard keeps this safe in DOM-less contexts (vitest node env).
  if (typeof window === "undefined") return null;
  const bridge = (window as { workbenchDesktop?: VoiceDesktopBridge })
    .workbenchDesktop;
  if (!bridge || typeof bridge.getToken !== "function") return null;
  try {
    return await bridge.getToken();
  } catch {
    return null;
  }
}

// CSRF double-submit: state-changing same-origin requests echo the wb_mcsrf
// cookie value as X-CSRF-Token (same convention as api.ts req()).
function csrfHeaders(method: string): Record<string, string> {
  const upper = method.toUpperCase();
  if (upper === "GET" || upper === "HEAD" || upper === "OPTIONS") return {};
  if (typeof document === "undefined") return {};
  const csrf = document
    .cookie.split(";")
    .map((c) => c.trim())
    .find((c) => c.startsWith("wb_mcsrf="))
    ?.slice("wb_mcsrf=".length);
  return csrf ? { "X-CSRF-Token": csrf } : {};
}

async function voiceReq<T>(
  path: string,
  init: RequestInit & { method?: string } = {},
): Promise<T> {
  const method = (init.method ?? "GET").toUpperCase();
  const headers: Record<string, string> = {
    "Content-Type": "application/json",
    ...csrfHeaders(method),
  };
  const token = await desktopToken();
  if (token) headers["Authorization"] = "Bearer " + token;
  const resp = await fetch(path, {
    method,
    credentials: "same-origin",
    ...init,
    headers,
  });
  if (!resp.ok) {
    let detail = "";
    try {
      detail = (JSON.parse(await resp.text()) as { error?: string }).error ?? "";
    } catch {
      detail = "";
    }
    throw new Error(detail || `HTTP ${resp.status}`);
  }
  return (await resp.json()) as T;
}

export const defaultVoiceSettingsClient: VoiceSettingsClient = {
  getConfig: (signal) => voiceReq<VoiceConfig>("/api/v1/voice/config", { signal }),
  putConfig: (patch, signal) =>
    voiceReq<VoiceConfig>("/api/v1/voice/config", {
      method: "PUT",
      body: JSON.stringify(patch),
      signal,
    }),
  getStatus: (signal) => fetchVoiceStatus(signal),
  speak: (text, voice, signal, speed) =>
    synthesizeSpeech(text, voice, signal, { speed }),
  listen: (audio, signal) => transcribeAudio(audio, "utterance.webm", signal),
};

// --- pure helpers (unit-testable) ------------------------------------------------------

/** Crisp speed label for the settings slider / dock pills, e.g. "1.15×". */
export function speedLabel(speed: number): string {
  return `${speed.toFixed(2)}×`;
}

export const VOICE_PROVIDERS: { value: VoiceProvider; label: string }[] = [
  { value: "local", label: "Local (Whisper + Kokoro / Speaches)" },
  { value: "groq", label: "Groq Whisper (Free Tier Cloud STT)" },
  { value: "openai", label: "OpenAI Cloud STT/TTS" },
  { value: "elevenlabs", label: "ElevenLabs TTS" },
  { value: "none", label: "None (disabled)" },
];

/** The status pill label: exact reason, latency, or "Not configured". */
export function statusPillLabel(status: VoiceStatusLike | null): string {
  if (!status) return "Checking…";
  if (status.available && status.reason === "ok") {
    const ms = typeof status.latency_ms === "number" ? status.latency_ms : 0;
    return `Connected · ${ms}ms`;
  }
  if (status.reason === "not_configured") return "Not configured";
  if (status.reason === "unreachable") {
    const ms = typeof status.latency_ms === "number" ? status.latency_ms : 0;
    return `Unreachable · ${ms}ms`;
  }
  return "Checking…";
}

/** Pill tone class: good / warn / neutral. */
export function statusPillTone(status: VoiceStatusLike | null): string {
  if (!status) return "neutral";
  if (status.available && status.reason === "ok") return "good";
  if (status.reason === "unreachable") return "warn";
  return "neutral";
}

/**
 * The Test Mic error copy for a media capture failure: non-HTTPS origins and
 * blocked permissions each get an exact, actionable message.
 */
export function micErrorMessage(err: unknown): string {
  const name = err instanceof Error ? err.name : "";
  switch (name) {
    case "NotAllowedError":
    case "PermissionDeniedError":
      return "Microphone access was blocked. Allow mic permission for this site (and it requires HTTPS or localhost).";
    case "NotFoundError":
    case "DevicesNotFoundError":
      return "No microphone was found on this device.";
    case "NotReadableError":
      return "The microphone is already in use by another application.";
    case "SecurityError":
      return "Microphone requires a secure context — open Workbench over HTTPS or localhost.";
    default:
      return err instanceof Error ? err.message : String(err);
  }
}

/** The Test Speaker / Test Mic result line: round-trip ms or the exact error. */
export function roundTripLabel(ms: number | null, error: string | null): string {
  if (error) return error;
  if (ms === null) return "";
  return `round-trip ${ms}ms`;
}

/**
 * The friendly, never-leaky setup guidance shown when a test is attempted
 * before any voice backend exists (Wave 40 QA P2 #07): raw server errors may
 * name internal environment variables — the UI must not.
 */
export const VOICE_SETUP_GUIDANCE =
  "Voice is not set up yet — choose a provider, fill in the fields above, and save before testing audio.";

/**
 * True when a raw error string leaks an internal environment variable name
 * (HIRDFORGE_WORKBENCH_VOICE_URL and friends) that must never surface in the
 * UI. The raw text is replaced with plain-English setup guidance instead.
 */
export function scrubVoiceError(raw: string): string {
  return /HIRDFORGE_WORKBENCH_VOICE_URL/i.test(raw) ? VOICE_SETUP_GUIDANCE : raw;
}

// --- component --------------------------------------------------------------------------

export interface VoiceSettingsCardProps {
  /** Injectable client (unit tests); defaults to the same-origin REST client. */
  client?: VoiceSettingsClient;
  /**
   * Initial effective config, skipping the GET when the caller already has it
   * (test-friendly, matching AntigravityQuota's initialUsage prop).
   */
  initialConfig?: VoiceConfig | null;
}

const KEEP_KEY = "*";

export function VoiceSettingsCard({
  client = defaultVoiceSettingsClient,
  initialConfig = null,
}: VoiceSettingsCardProps) {
  const [config, setConfig] = useState<VoiceConfig | null>(initialConfig);
  const [status, setStatus] = useState<VoiceStatusLike | null>(null);
  // P2 #07: seed the provider from initialConfig so the test buttons are
  // enabled immediately when the caller already holds a configured config
  // (previously they stayed disabled until the async effect ran).
  const [provider, setProvider] = useState<string>(
    initialConfig?.provider || "none",
  );
  const [baseUrl, setBaseUrl] = useState(initialConfig?.base_url ?? "");
  const [sttModel, setSttModel] = useState(initialConfig?.stt_model ?? "");
  const [ttsModel, setTtsModel] = useState(initialConfig?.tts_model ?? "");
  const [defaultVoice, setDefaultVoice] = useState(
    initialConfig?.default_voice ?? "",
  );
  const [sttKey, setSttKey] = useState("");
  const [ttsKey, setTtsKey] = useState("");
  const [saving, setSaving] = useState(false);
  const [savedAt, setSavedAt] = useState(false);
  const [error, setError] = useState<string | null>(null);

  // Speech cadence speed (Wave 36): persisted in localStorage `wb.voiceSpeed`,
  // default 1.15x; Test Speaker synthesizes at the current speed.
  const [speed, setSpeedState] = useState<number>(() => loadVoiceSpeed());
  const setSpeed = (next: number): void => {
    saveVoiceSpeed(next);
    setSpeedState(loadVoiceSpeed());
  };

  // Speaker test state.
  const [testingSpeaker, setTestingSpeaker] = useState(false);
  const [speakerResult, setSpeakerResult] = useState<string>("");
  const [speakerError, setSpeakerError] = useState<string | null>(null);

  // Mic test state.
  const [testingMic, setTestingMic] = useState(false);
  const [micTranscript, setMicTranscript] = useState<string>("");
  const [micMs, setMicMs] = useState<number | null>(null);
  const [micError, setMicError] = useState<string | null>(null);

  const applyConfig = useCallback((cfg: VoiceConfig): void => {
    setConfig(cfg);
    setProvider(cfg.provider || "none");
    setBaseUrl(cfg.base_url ?? "");
    setSttModel(cfg.stt_model ?? "");
    setTtsModel(cfg.tts_model ?? "");
    setDefaultVoice(cfg.default_voice ?? "");
  }, []);

  const refresh = useCallback(async (): Promise<void> => {
    try {
      const cfg = await client.getConfig();
      applyConfig(cfg);
    } catch (e) {
      setError(e instanceof Error ? e.message : String(e));
    }
  }, [applyConfig, client]);

  const refreshStatus = useCallback(async (): Promise<void> => {
    try {
      setStatus(await client.getStatus());
    } catch {
      // A failed status probe is not fatal; the pill stays as-is.
    }
  }, [client]);

  useEffect(() => {
    if (initialConfig === null) {
      void refresh();
    }
    void refreshStatus();
  }, [initialConfig, refresh, refreshStatus]);

  const save = async (): Promise<void> => {
    setSaving(true);
    setError(null);
    setSavedAt(false);
    try {
      // Key fields: empty input means "keep the stored key" (send "*"), a
      // non-empty input replaces it. The raw key is never echoed back.
      const patch: VoiceConfigPatch = {
        provider,
        base_url: baseUrl.trim(),
        stt_model: sttModel.trim(),
        tts_model: ttsModel.trim(),
        default_voice: defaultVoice.trim(),
        ...(sttKey === "" ? { stt_api_key: KEEP_KEY } : { stt_api_key: sttKey }),
        ...(ttsKey === "" ? { tts_api_key: KEEP_KEY } : { tts_api_key: ttsKey }),
      };
      const saved = await client.putConfig(patch);
      setSttKey("");
      setTtsKey("");
      applyConfig(saved);
      setSavedAt(true);
      await refreshStatus();
    } catch (e) {
      setError(e instanceof Error ? e.message : String(e));
    } finally {
      setSaving(false);
    }
  };

  const testSpeaker = async (): Promise<void> => {
    unlockVoicePlayback();
    setTestingSpeaker(true);
    setSpeakerResult("");
    setSpeakerError(null);
    const started = Date.now();
    try {
      const audio = await client.speak(
        "Voice check complete.",
        defaultVoice.trim() || undefined,
        undefined,
        speed,
      );
      const ms = Date.now() - started;
      try {
        const url = URL.createObjectURL(audio);
        const player = new Audio(url);
        player.play().catch(() => {
          // Autoplay policies can block playback; the round trip still proves
          // the TTS leg works, so report the timing regardless.
        });
        player.onended = () => URL.revokeObjectURL(url);
      } catch {
        // Playback unsupported in this context (e.g. unit-test DOM): the
        // successful round trip is what we report.
      }
      setSpeakerResult(`Voice check complete. · ${roundTripLabel(ms, null)}`);
    } catch (e) {
      setSpeakerError(e instanceof Error ? e.message : String(e));
    } finally {
      setTestingSpeaker(false);
    }
  };

  const testMic = async (): Promise<void> => {
    setTestingMic(true);
    setMicTranscript("");
    setMicMs(null);
    setMicError(null);
    let stream: MediaStream | null = null;
    try {
      stream = await navigator.mediaDevices.getUserMedia({ audio: true });
      const recorder = new MediaRecorder(stream);
      const chunks: Blob[] = [];
      recorder.ondataavailable = (ev) => {
        if (ev.data.size > 0) chunks.push(ev.data);
      };
      const started = Date.now();
      const stopped = new Promise<void>((resolve) => {
        recorder.onstop = () => resolve();
      });
      recorder.start();
      window.setTimeout(() => {
        if (recorder.state !== "inactive") recorder.stop();
      }, 3000);
      await stopped;
      const blob = new Blob(chunks, { type: recorder.mimeType || "audio/webm" });
      const text = await client.listen(blob);
      setMicTranscript(text);
      setMicMs(Date.now() - started);
    } catch (e) {
      setMicError(micErrorMessage(e));
    } finally {
      stream?.getTracks().forEach((t) => t.stop());
      setTestingMic(false);
    }
  };

  // P2 #07: Voice is configured when EITHER a provider/URL is set in the
  // form/config OR the server reports an env-configured or healthy backend
  // (e.g. HIRDFORGE_WORKBENCH_VOICE_URL set without an explicit provider).
  // Otherwise test buttons stay disabled with a plain-English setup tooltip.
  const hasProvider = provider !== "none" && provider !== "";
  const hasConfiguredUrl =
    baseUrl.trim() !== "" || (config?.base_url ?? "").trim() !== "";
  const hasEnvConfig = config?.source === "env";
  const statusConfigured = Boolean(
    status &&
      status.reason !== "not_configured" &&
      (status.available ||
        status.reason === "ok" ||
        status.stt_configured ||
        status.tts_configured ||
        (status.url ?? "").trim() !== "" ||
        ((status.provider ?? "") !== "" && status.provider !== "none")),
  );
  const voiceConfigured =
    hasProvider || hasConfiguredUrl || hasEnvConfig || statusConfigured;
  const testButtonsDisabled = !voiceConfigured || status?.reason === "not_configured";
  const testButtonsTitle = !testButtonsDisabled
    ? undefined
    : "Configure a local or cloud speech endpoint above and save before testing audio";

  const hasKey = Boolean(config?.has_api_key);
  const keyHint = hasKey
    ? "•••• configured"
    : "not configured — keys are stored server-side, never echoed";

  return (
    <div className="card" data-voice-settings-card>
      <div className="view-sub">
        <div className="label">Voice</div>
        <span
          className={
            statusPillTone(status) === "good"
              ? "pill pill-live"
              : statusPillTone(status) === "warn"
                ? "pill pill-failed"
                : "pill"
          }
          data-voice-status-pill={status?.reason ?? "checking"}
        >
          {statusPillLabel(status)}
        </span>
        {config?.source && config.source !== "none" && (
          <span className="chip" data-voice-config-source>
            source: {config.source}
          </span>
        )}
      </div>
      {status?.reason === "unreachable" && status.error && (
        <div className="meta" data-voice-status-error>
          {scrubVoiceError(status.error)}
        </div>
      )}
      {status?.reason === "not_configured" && (
        <div className="meta" data-voice-status-reason>
          No voice backend configured yet — set a provider below and save
          before testing audio.
        </div>
      )}
      <div className="form">
        <div className="field">
          <label className="meta" htmlFor="voice-provider">
            provider
          </label>
          <select
            id="voice-provider"
            className="input"
            data-voice-provider
            value={provider}
            onChange={(e) => setProvider(e.target.value)}
          >
            {VOICE_PROVIDERS.map((p) => (
              <option key={p.value} value={p.value}>
                {p.label}
              </option>
            ))}
          </select>
        </div>
        <div className="field">
          <label className="meta" htmlFor="voice-base-url">
            base URL (local / custom endpoint)
          </label>
          <input
            id="voice-base-url"
            className="input mono"
            data-voice-base-url
            placeholder="http://host:8100"
            value={baseUrl}
            onChange={(e) => setBaseUrl(e.target.value)}
          />
        </div>
        <div className="field">
          <label className="meta" htmlFor="voice-stt-key">
            STT API key <span data-voice-key-hint>({keyHint})</span>
          </label>
          <input
            id="voice-stt-key"
            className="input mono"
            type="password"
            autoComplete="off"
            data-voice-stt-key
            placeholder={hasKey ? "•••• configured (leave blank to keep)" : "api key"}
            value={sttKey}
            onChange={(e) => setSttKey(e.target.value)}
          />
        </div>
        <div className="field">
          <label className="meta" htmlFor="voice-tts-key">
            TTS API key <span data-voice-tts-key-hint>({keyHint})</span>
          </label>
          <input
            id="voice-tts-key"
            className="input mono"
            type="password"
            autoComplete="off"
            data-voice-tts-key
            placeholder={hasKey ? "•••• configured (leave blank to keep)" : "api key"}
            value={ttsKey}
            onChange={(e) => setTtsKey(e.target.value)}
          />
        </div>
        <div className="field">
          <label className="meta" htmlFor="voice-default-voice">
            default voice
          </label>
          <input
            id="voice-default-voice"
            className="input"
            data-voice-default-voice
            placeholder="e.g. af_sky / Rachel voice id"
            value={defaultVoice}
            onChange={(e) => setDefaultVoice(e.target.value)}
          />
        </div>
        <div className="field">
          <label className="meta" htmlFor="voice-stt-model">
            STT model
          </label>
          <input
            id="voice-stt-model"
            className="input"
            data-voice-stt-model
            placeholder="whisper-1 / Systran/faster-whisper-large-v3"
            value={sttModel}
            onChange={(e) => setSttModel(e.target.value)}
          />
        </div>
        <div className="field">
          <label className="meta" htmlFor="voice-tts-model">
            TTS model
          </label>
          <input
            id="voice-tts-model"
            className="input"
            data-voice-tts-model
            placeholder="tts-1 / kokoro"
            value={ttsModel}
            onChange={(e) => setTtsModel(e.target.value)}
          />
        </div>
        <div className="field">
          <label className="meta" htmlFor="voice-speed">
            speech speed · <span data-voice-speed-label>
              {speedLabel(speed)}
            </span>
          </label>
          <input
            id="voice-speed"
            className="input"
            data-voice-speed
            type="range"
            min={0.85}
            max={1.4}
            step={0.05}
            value={speed}
            onChange={(e) => setSpeed(Number(e.target.value))}
            title="Native Kokoro/OpenAI speech speed — saved locally as wb.voiceSpeed"
          />
          <span className="meta">
            0.85× – 1.40× · default 1.15× (snappier natural cadence, no pitch
            distortion)
          </span>
        </div>
        <div className="btn-row">
          <button
            className="btn btn-primary"
            data-voice-save
            disabled={saving}
            onClick={() => void save()}
          >
            {saving ? "saving…" : savedAt ? "saved ✓" : "save"}
          </button>
          <button
            className="btn"
            data-voice-test-speaker
            disabled={testingSpeaker || testButtonsDisabled}
            title={testButtonsTitle}
            onClick={() => void testSpeaker()}
          >
            {testingSpeaker ? "testing…" : "🔊 Test Speaker"}
          </button>
          <button
            className="btn"
            data-voice-test-mic
            disabled={testingMic || testButtonsDisabled}
            title={testButtonsTitle}
            onClick={() => void testMic()}
          >
            {testingMic ? "recording 3s…" : "🎙 Test Mic"}
          </button>
        </div>
        {error && (
          <div className="meta" data-voice-error style={{ color: "var(--crit)" }}>
            {scrubVoiceError(error)}
          </div>
        )}
        {speakerError && (
          <div className="meta" data-voice-speaker-error style={{ color: "var(--crit)" }}>
            {scrubVoiceError(speakerError)}
          </div>
        )}
        {speakerResult && (
          <div className="meta" data-voice-speaker-result>
            {speakerResult}
          </div>
        )}
        {micError && (
          <div className="meta" data-voice-mic-error style={{ color: "var(--crit)" }}>
            {scrubVoiceError(micError)}
          </div>
        )}
        {(micTranscript || micMs !== null) && (
          <div className="meta" data-voice-mic-result>
            transcript: “{micTranscript}” · {roundTripLabel(micMs, null)}
          </div>
        )}
      </div>
    </div>
  );
}

export default VoiceSettingsCard;