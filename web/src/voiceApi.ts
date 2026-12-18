// REST client for the live voice endpoints (Wave 1 / Lane 4).
// Follows the same conventions as api.ts: same-origin, no credentials beyond
// the desktop bridge's bearer token (remote mode), FormData bodies carry no
// Content-Type so the browser sets the multipart boundary itself.

export interface VoiceStatus {
  available: boolean;
  url?: string;
  reason?: string;
  latency_ms?: number;
  provider?: string;
  stt_loaded?: boolean;
  tts_loaded?: boolean;
  tts_backend?: string;
  tts_default_voice?: string;
  kokoro_fallback?: boolean;
  error?: string;
}

export interface VoiceOption {
  id: string;
  label: string;
  engine?: string;
}

export interface VoiceListResponse {
  available: boolean;
  default_voice?: string;
  voices: VoiceOption[];
}

export interface VoiceSummarizeResponse {
  text: string;
  summarized: boolean;
  model?: string;
  ms?: number;
}

export class VoiceApiError extends Error {
  constructor(
    public readonly status: number,
    message: string,
  ) {
    super(message);
    this.name = "VoiceApiError";
  }
}

// The desktop shell's bridge token, matching api.ts: absent in a plain
// browser, a bearer header in remote mode. api.ts already declares the
// global Window.workbenchDesktop augmentation, so read it through a local
// cast instead of redeclaring the interface (duplicate declarations must
// match exactly).
interface VoiceDesktopBridge {
  getToken?: () => Promise<string | null>;
}

async function desktopToken(): Promise<string | null> {
  const bridge = (window as { workbenchDesktop?: VoiceDesktopBridge })
    .workbenchDesktop;
  if (!bridge || typeof bridge.getToken !== "function") return null;
  try {
    return await bridge.getToken();
  } catch {
    return null;
  }
}

function csrfHeaders(method?: string): Record<string, string> {
  const upper = (method ?? "GET").toUpperCase();
  if (upper === "GET" || upper === "HEAD" || upper === "OPTIONS") return {};
  if (typeof document === "undefined") return {};
  const csrf = document.cookie
    .split(";")
    .map((c) => c.trim())
    .find((c) => c.startsWith("wb_mcsrf="))
    ?.slice("wb_mcsrf=".length);
  return csrf ? { "X-CSRF-Token": csrf } : {};
}

async function req<T>(path: string, init?: RequestInit): Promise<T> {
  const multipart = init?.body instanceof FormData;
  const headers: Record<string, string> = {
    ...(multipart ? {} : { "Content-Type": "application/json" }),
    ...csrfHeaders(init?.method),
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
  if (!resp.ok) {
    let detail = "";
    try {
      detail = (JSON.parse(await resp.text()) as { error?: string }).error ?? "";
    } catch {
      detail = "";
    }
    throw new VoiceApiError(resp.status, detail || `HTTP ${resp.status}`);
  }
  return (await resp.json()) as T;
}

export async function fetchVoiceStatus(
  signal?: AbortSignal,
): Promise<VoiceStatus> {
  return req<VoiceStatus>("/api/v1/voice/status", { signal });
}

export async function fetchVoices(
  signal?: AbortSignal,
): Promise<VoiceListResponse> {
  return req<VoiceListResponse>("/api/v1/voice/voices", { signal });
}

// Push-to-talk dictation: POST the recorded audio as multipart form data,
// get back the transcribed text (trimmed).
export async function transcribeAudio(
  audioBlob: Blob,
  filename?: string,
  signal?: AbortSignal,
): Promise<string> {
  const form = new FormData();
  form.append("file", audioBlob, filename ?? "utterance.webm");
  const body = await req<{ text?: string } | string>("/api/v1/voice/stt", {
    method: "POST",
    body: form,
    signal,
  });
  const text =
    typeof body === "string" ? body : (body?.text ?? "");
  return text.trim();
}

export interface SynthesizeSpeechOptions {
  summarize?: boolean;
  /**
   * Native speech speed forwarded to Kokoro/OpenAI (`speed` on
   * POST /api/v1/voice/tts). Values outside 0.75..1.50 are clamped; when
   * omitted the server default cadence is used.
   */
  speed?: number;
}

// Clamp a speech speed into the 0.75..1.50 range the TTS backends accept;
// non-finite values fall back to undefined (server default cadence).
export function clampSpeechSpeed(speed?: number): number | undefined {
  if (speed === undefined || !Number.isFinite(speed)) return undefined;
  return Math.min(1.5, Math.max(0.75, speed));
}

// Summarize a long or technical assistant reply into 1-3 plain-English
// spoken sentences so the client can pipeline TTS sentence-by-sentence.
export async function summarizeSpeech(
  text: string,
  signal?: AbortSignal,
): Promise<VoiceSummarizeResponse> {
  return req<VoiceSummarizeResponse>("/api/v1/voice/summarize", {
    method: "POST",
    body: JSON.stringify({ text }),
    signal,
  });
}

// Text-to-speech: POST JSON { text, voice?, summarize?, speed? }, get back an
// audio Blob.
export async function synthesizeSpeech(
  text: string,
  voice?: string,
  signal?: AbortSignal,
  opts?: SynthesizeSpeechOptions,
): Promise<Blob> {
  const headers: Record<string, string> = {
    ...csrfHeaders("POST"),
  };
  const token = await desktopToken();
  if (token) {
    headers["Authorization"] = "Bearer " + token;
  }
  const payload: {
    text: string;
    voice?: string;
    summarize?: boolean;
    speed?: number;
  } = {
    text,
  };
  if (voice) payload.voice = voice;
  if (opts?.summarize) payload.summarize = true;
  const speed = clampSpeechSpeed(opts?.speed);
  if (speed !== undefined) payload.speed = speed;
  const resp = await fetch("/api/v1/voice/tts", {
    method: "POST",
    credentials: "same-origin",
    headers: { ...headers, "Content-Type": "application/json" },
    body: JSON.stringify(payload),
    signal,
  });
  if (!resp.ok) {
    let detail = "";
    try {
      detail = (JSON.parse(await resp.text()) as { error?: string }).error ?? "";
    } catch {
      detail = "";
    }
    throw new VoiceApiError(resp.status, detail || `HTTP ${resp.status}`);
  }
  return resp.blob();
}