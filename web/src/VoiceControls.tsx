// Wave 1B / Voice Controls Declutter (Kit-approved 2-button design):
//
// The composer keeps exactly TWO crisp primary buttons within 1 tap —
// Dictate (mic) and Call (hands-free voice call) — plus a quiet `▾` Voice
// settings popover holding the Auto-Speak toggle, the Plain-Language Summary
// toggle, and the voice <select>. A single live "Speaking · Stop speaking"
// pill appears ONLY while TTS is actively speaking, so the idle composer
// never wastes ~70–80px of phone reading space on five permanent controls.
//
// Voice health rides a shared probe (voiceClient.getSharedVoiceProbe): one
// in-flight request for all mounted instances, with offline recovery (window
// `focus` + every 45s) so a returning voice server heals the UI without a reload.
//
// Styling lands in voiceControls.css using ONLY the locked theme.css
// variables (zero hardcoded hex literals), so it drops into either host
// without touching the shared stylesheets.
import {
  type CSSProperties,
  useEffect,
  useLayoutEffect,
  useRef,
  useState,
} from "react";
import { createPortal } from "react-dom";
import {
  MicIcon,
  PhoneCallIcon,
  SpeakerOffIcon,
  SpeakerWaveIcon,
  StopSquareIcon,
  SummaryLinesIcon,
} from "./appIcons";
import {
  fetchVoices,
  transcribeAudio,
  type VoiceOption,
  type VoiceStatus,
} from "./voiceApi";
import {
  DEFAULT_HANDS_FREE_MIN_SPEECH_MS,
  DEFAULT_HANDS_FREE_SILENCE_MS,
  DEFAULT_HANDS_FREE_SPEECH_THRESHOLD,
  DEFAULT_MAX_UTTERANCE_MS,
  DEFAULT_POST_PLAYBACK_COOLDOWN_MS,
  MIN_STT_AUDIO_BYTES,
  VoiceRecorderController,
  audioFilenameForBlob,
  muteHotkeyFor,
  unlockVoicePlayback,
} from "./voiceClient";
import { useVoiceStatus } from "./VoiceContext";
import "./voiceControls.css";

export interface VoiceControlsProps {
  // Active TTS voice ID (e.g. the Tomte's voice, or the server default).
  voice?: string;
  // Optional pre-fetched voice list; when omitted the picker (if any)
  // fetches the list itself.
  voices?: VoiceOption[];
  // When provided, renders a compact voice dropdown inside the settings popover.
  onChangeVoice?: (voiceId: string) => void;
  // Called after Dictate STT completes so the parent inserts the text.
  onTranscript: (text: string) => void;
  // When provided, the hands-free Voice Call button appears; each finalized
  // utterance is transcribed and sent to the parent immediately.
  onSendUtterance?: (text: string) => void;
  autoSpeak: boolean;
  onToggleAutoSpeak: (next: boolean) => void;
  /** When true, auto-spoken replies speak a plain-language summary aloud. */
  summarize?: boolean;
  onToggleSummarize?: (next: boolean) => void;
  speaking: boolean;
  onStopSpeaking: () => void;
  disabled?: boolean;
  // Tight styling for the <Composer /> toolbar vs full labels for the
  // Tomte Stage dock.
  compact?: boolean;
  // Hide the offline chip cleanly when voice is unavailable (defaults to true
  // in compact composer toolbars so offline voice doesn't clutter the bar).
  hideWhenOffline?: boolean;
  onError?: (msg: string) => void;
  onStatusChange?: (status: VoiceStatus | null) => void;
}

export function shouldHideOfflineVoice(opts: {
  available: boolean | null;
  hasMic: boolean;
  hideWhenOffline: boolean;
  isActive?: boolean;
}): boolean {
  if (opts.isActive) return false;
  const offline = opts.available === false || (!opts.hasMic && opts.available !== null);
  return offline && opts.hideWhenOffline;
}

type MicState = "idle" | "recording" | "transcribing";

/**
 * Compute the fixed-position placement of the portaled voice-settings
 * popover: prefer ABOVE the trigger, flip BELOW when there is no room, and
 * clamp >=8px inside every viewport edge. Pure (rect math only) so plain
 * vitest pins it without a DOM.
 */
export function computePopoverPlacement(opts: {
  btn: { top: number; bottom: number; right: number };
  popW: number;
  popH: number;
  vw: number;
  vh: number;
}): { top: number; left: number } {
  const M = 8;
  let top = opts.btn.top - opts.popH - 6;
  if (top < M) top = opts.btn.bottom + 6;
  top = Math.max(M, Math.min(top, opts.vh - opts.popH - M));
  let left = opts.btn.right - opts.popW;
  left = Math.max(M, Math.min(left, opts.vw - opts.popW - M));
  return { top, left };
}

/**
 * Inline style for the portaled popover on the INITIAL unmeasured frame
 * (popoverPos === null, visibility:hidden). The `right: "auto"` /
 * `bottom: "auto"` resets are load-bearing: the base `.vc-pop` CSS sets
 * `right: 0; bottom: calc(100% + 6px)`, so without these resets BOTH left:0
 * (inline) and right:0 (CSS) would be live and the box would stretch to the
 * full viewport width. The width measured on this frame would then be 100vw,
 * computePopoverPlacement would clamp left to 8px, and the popover would be
 * stranded on the far-left edge. Pure so vitest pins it without a DOM.
 */
export function unmeasuredPopoverStyle(): CSSProperties {
  return {
    position: "fixed",
    visibility: "hidden",
    top: 0,
    left: 0,
    right: "auto",
    bottom: "auto",
  };
}

/** Sleek minimal microphone with a slash — Call-mode mic muted. */
function MicOffIcon({ size = 14 }: { size?: number }) {
  return (
    <svg viewBox="0 0 16 16" width={size} height={size} aria-hidden="true">
      <rect
        x="6"
        y="1.8"
        width="4"
        height="8"
        rx="2"
        fill="none"
        stroke="currentColor"
        strokeWidth="1.5"
      />
      <path
        d="M3.4 7.6v1.2a4.6 4.6 0 0 0 9.2 0V7.6M8 13.4v1"
        fill="none"
        stroke="currentColor"
        strokeWidth="1.5"
        strokeLinecap="round"
      />
      <path
        d="m2.2 2.2 11.6 11.6"
        stroke="currentColor"
        strokeWidth="1.5"
        strokeLinecap="round"
      />
    </svg>
  );
}

/** True when the keyboard event originated inside an editable element
 *  (<input>, <textarea>, <select>, or [contenteditable]) — bare `M` must
 *  never hijack typing there. */
function isEditableTarget(target: EventTarget | null): boolean {
  const el = target as HTMLElement | null;
  if (!el || typeof el.tagName !== "string") return false;
  const tag = el.tagName.toUpperCase();
  if (tag === "INPUT" || tag === "TEXTAREA" || tag === "SELECT") return true;
  return Boolean(el.isContentEditable);
}

/** Cancel every in-flight call-mode STT request, advance the generation token,
 *  and reset the delivery chain so stale responses are dropped immediately. */
function abortAllCallStt(
  genRef: { current: number },
  abortsRef: { current: Set<AbortController> },
  chainRef: { current: Promise<void> },
): void {
  genRef.current++;
  for (const ctrl of abortsRef.current) {
    ctrl.abort();
  }
  abortsRef.current.clear();
  chainRef.current = Promise.resolve();
}

export function VoiceControls(props: VoiceControlsProps) {
  const {
    voice,
    voices,
    onChangeVoice,
    onTranscript,
    onSendUtterance,
    autoSpeak,
    onToggleAutoSpeak,
    summarize = true,
    onToggleSummarize,
    speaking,
    onStopSpeaking,
    disabled,
    compact,
    hideWhenOffline,
    onError,
    onStatusChange,
  } = props;

  // Voice availability: ONE shared status probe lives in <VoiceProvider>
  // (useVoiceStatus → VoiceContext). Outside a provider (unit tests,
  // standalone previews) the hook falls back to the module-shared probe, so
  // the /api/v1/voice/status request is deduped across every mounted
  // instance either way, and the offline recovery loop (window focus +
  // every 45s) keeps a returning voice server healed without a page reload.
  // A failure never breaks text input — it just mutes the controls.
  const { status } = useVoiceStatus();
  const available = status === null ? null : !!status.available;
  const statusCbRef = useRef(onStatusChange);
  statusCbRef.current = onStatusChange;

  // Stale-closure safety (Kit live catch, Tomte tab): the hands-free call's
  // onUtteranceBlob callback is captured ONCE at startCall time, but the
  // parent's onSendUtterance/onTranscript change identity on every render
  // (activeTomte / thread_id updates mid-call!). Keep both in refs updated
  // every render so the call ALWAYS routes the finalized utterance to the
  // CURRENT parent handler — never a closure frozen at call start.
  const onSendUtteranceRef = useRef(onSendUtterance);
  onSendUtteranceRef.current = onSendUtterance;
  const onTranscriptRef = useRef(onTranscript);
  onTranscriptRef.current = onTranscript;
  useEffect(() => {
    statusCbRef.current?.(status);
  }, [status]);

  // Browser capability: no getUserMedia → offline chip.
  const hasMic =
    typeof navigator !== "undefined" && !!navigator.mediaDevices?.getUserMedia;

  const [micState, setMicState] = useState<MicState>("idle");
  const [callLive, setCallLive] = useState(false);
  // Call-mode mic mute (M / Alt+M + the dedicated button): false on Call
  // entry, reset to false on Call exit / unmount. While true the live
  // MediaStream tracks are hardware-disabled and VAD/auto-send are
  // suppressed — the agent's TTS keeps playing.
  const [micMuted, setMicMuted] = useState(false);
  const callLiveRef = useRef(false);
  const micMutedRef = useRef(false);
  const callSeqRef = useRef(0);
  const callSttAbortsRef = useRef<Set<AbortController>>(new Set());
  const callSttGenRef = useRef(0);
  const sttDeliveryChainRef = useRef<Promise<void>>(Promise.resolve());
  const recorderRef = useRef<VoiceRecorderController | null>(null);
  const busyRef = useRef(false);
  const speakingRef = useRef(speaking);
  speakingRef.current = speaking;

  if (!recorderRef.current) recorderRef.current = new VoiceRecorderController();

  // Keep the recorder controller in sync with TTS playback so hands-free VAD
  // suspends during speech + a short cooldown (half-duplex echo suppression).
  useEffect(() => {
    recorderRef.current?.setPlaybackActive(speaking);
  }, [speaking]);

  // Cleanup on unmount: kill the mic. Audit #2 P2: stopHandsFreeCall() alone
  // only ends the VAD loop — an in-flight push-to-talk MediaRecorder / mic
  // stream survives it, so switching modes or unmounting mid-dictation left
  // the browser mic indicator lit. stopAll() tears down BOTH paths (it is
  // idempotent, so it stays safe when neither is running).
  useEffect(() => {
    return () => {
      callSeqRef.current++;
      callLiveRef.current = false;
      micMutedRef.current = false;
      abortAllCallStt(callSttGenRef, callSttAbortsRef, sttDeliveryChainRef);
      recorderRef.current?.stopAll();
    };
  }, []);

  // --- call-mode mic mute ------------------------------------------------------
  const toggleMicMute = () => {
    const next = !micMutedRef.current;
    micMutedRef.current = next;
    setMicMuted(next);
    recorderRef.current?.setMicMuted(next);
    if (next) {
      abortAllCallStt(callSttGenRef, callSttAbortsRef, sttDeliveryChainRef);
    }
  };

  // Call Mode keybindings (ONLY while a call is live — outside a call neither
  // M nor Alt+M is captured, so typing is never interfered with):
  // - bare `M` toggles mute from anywhere EXCEPT editable elements;
  // - `Alt+M` toggles even from inside the composer textarea.
  // Key-repeat and IME composition events are ignored.
  useEffect(() => {
    if (!callLive) return;
    const onKey = (ev: KeyboardEvent): void => {
      if (ev.isComposing === true || ev.keyCode === 229) return;
      const action = muteHotkeyFor({
        key: ev.key,
        code: ev.code,
        altKey: ev.altKey,
        ctrlKey: ev.ctrlKey,
        metaKey: ev.metaKey,
        repeat: ev.repeat,
        isComposing: ev.isComposing,
        keyCode: ev.keyCode,
        inEditable: isEditableTarget(ev.target),
      });
      if (action === null) return;
      ev.preventDefault();
      toggleMicMute();
    };
    document.addEventListener("keydown", onKey);
    return () => document.removeEventListener("keydown", onKey);
    // toggleMicMute uses refs + setMicMuted only.
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [callLive]);

  // --- Voice settings popover (Auto-Speak / Summary / voice picker) ----------
  // Kit's Tomte-screen fix: the popover used to be `position: absolute` inside
  // the wrap, so any clipping dock/pane (Tomte window, tiled stage) cut it off.
  // It now renders through a React portal into document.body with
  // `position: fixed` anchored to the trigger button, clamped >=8px inside the
  // viewport and flipped below the button when there is no room above.
  const [settingsOpen, setSettingsOpen] = useState(false);
  const settingsWrapRef = useRef<HTMLSpanElement | null>(null);
  const settingsBtnRef = useRef<HTMLButtonElement | null>(null);
  const popoverRef = useRef<HTMLSpanElement | null>(null);
  const [popoverPos, setPopoverPos] = useState<{
    top: number;
    left: number;
  } | null>(null);
  useEffect(() => {
    if (!settingsOpen) return;
    const onKey = (ev: KeyboardEvent): void => {
      if (ev.key === "Escape") {
        ev.stopPropagation();
        setSettingsOpen(false);
        // Return focus to the trigger button so keyboard users keep their place.
        settingsBtnRef.current?.focus();
      }
    };
    const onPointerDown = (ev: MouseEvent): void => {
      const target = ev.target as Node;
      const wrap = settingsWrapRef.current;
      const pop = popoverRef.current;
      // The popover lives in document.body now, so an inside click must check
      // BOTH the trigger wrap AND the portaled popover.
      if (pop !== null && (pop === target || pop.contains(target))) return;
      if (wrap !== null && (wrap === target || wrap.contains(target))) return;
      setSettingsOpen(false);
    };
    window.addEventListener("keydown", onKey, true);
    window.addEventListener("mousedown", onPointerDown, true);
    return () => {
      window.removeEventListener("keydown", onKey, true);
      window.removeEventListener("mousedown", onPointerDown, true);
    };
  }, [settingsOpen]);
  // Placement: measure the trigger (and the popover once mounted) and clamp
  // >=8px inside every viewport edge; prefer above, flip below on tight space.
  useLayoutEffect(() => {
    if (!settingsOpen) {
      setPopoverPos(null);
      return;
    }
    const place = (): void => {
      const btn = settingsBtnRef.current;
      if (btn === null) return;
      const r = btn.getBoundingClientRect();
      const pop = popoverRef.current;
      // Measured from the hidden unmeasured frame: right/bottom are reset to
      // `auto` there (see unmeasuredPopoverStyle), so the box hugs its content
      // and the measured width is the real popover width — never 100vw.
      const pw =
        pop && pop.offsetWidth > 0 ? pop.getBoundingClientRect().width : 232;
      const ph = pop && pop.offsetHeight > 0 ? pop.offsetHeight : 180;
      const next = computePopoverPlacement({
        btn: { top: r.top, bottom: r.bottom, right: r.right },
        popW: pw,
        popH: ph,
        vw: window.innerWidth,
        vh: window.innerHeight,
      });
      setPopoverPos((cur) =>
        cur !== null && cur.top === next.top && cur.left === next.left
          ? cur
          : next,
      );
    };
    place();
    window.addEventListener("resize", place);
    window.addEventListener("scroll", place, true);
    return () => {
      window.removeEventListener("resize", place);
      window.removeEventListener("scroll", place, true);
    };
  }, [settingsOpen]);

  // A transcript is handed back to the parent ONLY — the parent decides
  // whether to insert it AND whether to auto-speak. Speaking it here as well
  // (through a duplicate VoicePlaybackController) echoed the user's own
  // dictated text straight back out of the speakers.
  const handleTranscript = (text: string) => {
    if (!text) return;
    onTranscriptRef.current(text);
  };

  // --- push-to-talk dictate -------------------------------------------------
  const startDictate = async () => {
    if (busyRef.current) return;
    busyRef.current = true;
    // Mobile audio fix: user gesture — prime the TTS audio element so a
    // later auto-spoken reply is not autoplay-blocked on mobile.
    unlockVoicePlayback();
    // Manual Mic click always interrupts active TTS playback immediately.
    if (speakingRef.current) {
      speakingRef.current = false;
      recorderRef.current?.setPlaybackActive(false);
      onStopSpeaking();
    }
    setMicState("recording");
    try {
      await recorderRef.current!.startRecording();
    } catch (err) {
      setMicState("idle");
      busyRef.current = false;
      onError?.(describeMicError(err));
    }
  };

  const stopDictate = async () => {
    setMicState("transcribing");
    let blob: Blob | null = null;
    try {
      blob = await recorderRef.current!.stopRecording();
    } catch {
      blob = null;
    }
    if (!blob || blob.size < MIN_STT_AUDIO_BYTES) {
      // Tiny sub-512-byte accidental clicks never contain decodeable audio;
      // hitting /api/v1/voice/stt with them makes the voice server's PyAV 500.
      setMicState("idle");
      busyRef.current = false;
      return;
    }
    try {
      const text = await transcribeAudio(
        blob,
        audioFilenameForBlob(blob, "dictation"),
      );
      handleTranscript(text);
    } catch (err) {
      onError?.(describeTranscribeError(err));
    } finally {
      setMicState("idle");
      busyRef.current = false;
    }
  };

  // --- hands-free voice call -------------------------------------------------
  const startCall = () => {
    const myCallSeq = ++callSeqRef.current;
    abortAllCallStt(callSttGenRef, callSttAbortsRef, sttDeliveryChainRef);
    callLiveRef.current = true;
    setCallLive(true);
    // A call always starts with the mic LIVE (never inherit a stale mute).
    micMutedRef.current = false;
    setMicMuted(false);
    setSettingsOpen(false);
    // Mobile audio fix: prime the TTS audio element INSIDE this user gesture
    // so async assistant replies (which arrive outside any tap) are not
    // blocked by iOS Safari / Android Chrome autoplay policy.
    unlockVoicePlayback();
    // A call is inherently conversational: force auto-speak on, and stop
    // anything currently playing before listening.
    if (!autoSpeak) onToggleAutoSpeak(true);
    speakingRef.current = false;
    recorderRef.current!.setPlaybackActive(false);
    onStopSpeaking();
    void recorderRef.current!.startHandsFreeCall({
      silenceMs: DEFAULT_HANDS_FREE_SILENCE_MS,
      speechThreshold: DEFAULT_HANDS_FREE_SPEECH_THRESHOLD,
      minSpeechMs: DEFAULT_HANDS_FREE_MIN_SPEECH_MS,
      // Live-echo catch: >=500ms tail after the FINAL chunk ends, so
      // speakerphone TTS never leaks back into the mic between sentences or
      // after the reply finishes.
      postPlaybackCooldownMs: Math.max(DEFAULT_POST_PLAYBACK_COOLDOWN_MS, 500),
      // Kit live catch (Tomte tab): adaptive noise floor + hard 25s
      // max-utterance cutoff so ambient noise can never hold a dictated
      // message unsent forever, and loud rooms still finalize cleanly.
      adaptiveNoiseFloor: true,
      maxUtteranceMs: DEFAULT_MAX_UTTERANCE_MS,
      // Half-duplex while TTS plays (+ cooldown): prevent speakerphone echo from
      // cutting off playback or uploading empty clips to STT.
      isPlaybackActive: () => speakingRef.current,
      onUtteranceBlob: (blob) => {
        if (micMutedRef.current || !callLiveRef.current) return;
        const gen = callSttGenRef.current;
        const ctrl = new AbortController();
        callSttAbortsRef.current.add(ctrl);
        const signal = ctrl.signal;
        // Start STT immediately without aborting prior unmuted utterances,
        // and serialize delivery via sttDeliveryChainRef to keep order.
        const sttResultPromise = transcribeAudio(
          blob,
          audioFilenameForBlob(blob, "call-utterance"),
          signal,
        )
          .then(
            (text) => ({ ok: true as const, text }),
            (err: unknown) => ({ ok: false as const, err }),
          )
          .finally(() => {
            callSttAbortsRef.current.delete(ctrl);
          });

        sttDeliveryChainRef.current = sttDeliveryChainRef.current
          .then(async () => {
            const res = await sttResultPromise;
            if (!res.ok) {
              if (
                gen !== callSttGenRef.current ||
                signal.aborted ||
                isAbortError(res.err)
              ) {
                return;
              }
              onError?.(describeTranscribeError(res.err));
              return;
            }
            if (
              gen !== callSttGenRef.current ||
              signal.aborted ||
              micMutedRef.current ||
              !callLiveRef.current
            ) {
              return;
            }
            if (res.text) {
              // Route through the LIVE refs — this callback is captured once at
              // startCall time and must never hold a stale parent closure.
              const send = onSendUtteranceRef.current;
              if (send) send(res.text);
              else handleTranscript(res.text);
            }
          })
          .catch(() => {
            // Keep the delivery chain intact if a parent handler throws.
          });
      },
      onError: (err) => {
        if (myCallSeq !== callSeqRef.current) return;
        callSeqRef.current++;
        callLiveRef.current = false;
        setCallLive(false);
        micMutedRef.current = false;
        setMicMuted(false);
        abortAllCallStt(callSttGenRef, callSttAbortsRef, sttDeliveryChainRef);
        onError?.(describeMicError(err));
      },
    });
  };

  const endCall = () => {
    callSeqRef.current++;
    callLiveRef.current = false;
    setCallLive(false);
    // Ending the call always returns to an unmuted state; stopHandsFreeCall
    // tears down the (possibly muted) stream entirely.
    micMutedRef.current = false;
    setMicMuted(false);
    abortAllCallStt(callSttGenRef, callSttAbortsRef, sttDeliveryChainRef);
    recorderRef.current?.stopHandsFreeCall();
  };

  // --- voice picker -----------------------------------------------------------
  const [fetchedVoices, setFetchedVoices] = useState<VoiceOption[] | null>(
    null,
  );
  useEffect(() => {
    if (!onChangeVoice || voices) return;
    const abort = new AbortController();
    fetchVoices(abort.signal)
      .then((res) => setFetchedVoices(res.voices ?? []))
      .catch(() => setFetchedVoices([]));
    return () => abort.abort();
  }, [onChangeVoice, voices]);

  const voiceOptions = voices ?? fetchedVoices ?? [];

  // Group the picker: Fast · Kokoro (~0.5s latency) voices first, then
  // Expressive · Orpheus (~10s), so the picker always defaults to snappy
  // speech. Pure fn, exported for unit tests.
  const grouped = groupVoicesByEngine(voiceOptions);

  const muted = disabled || available === false || !hasMic;
  const cls =
    (compact ? "vc vc-compact" : "vc") + (callLive ? " vc-in-call" : "");
  const effectiveHideOffline = hideWhenOffline ?? Boolean(compact);
  const isVoiceActive = micState !== "idle" || callLive || speaking;
  const isOffline = available === false || (!hasMic && available !== null);

  if (isOffline && !isVoiceActive) {
    if (effectiveHideOffline) {
      return null;
    }
    return (
      <span
        className={cls}
        title={
          !hasMic
            ? "This browser has no microphone access."
            : "The voice service is offline."
        }
      >
        <span className="vc-chip vc-offline" aria-label="Voice offline">
          Voice offline
        </span>
      </span>
    );
  }

  // A tiny animated live dot for the active mode (recording / in-call).
  const liveDot = <span className="vc-live-dot" aria-hidden="true" />;

  const showSettings =
    onToggleSummarize !== undefined || voiceOptions.length > 0;

  return (
    <span className={cls} data-speaking={speaking ? "true" : "false"}>
      <span className="vc-bar" role="group" aria-label="Voice controls">
        {/* Primary 1: push-to-talk dictation — always 1 tap away. */}
        <button
          type="button"
          className={`vc-btn vc-dictate${micState === "recording" ? " vc-recording" : ""}${micState === "transcribing" ? " vc-transcribing" : ""}`}
          disabled={
            micState === "recording"
              ? false
              : muted || disabled || micState === "transcribing"
          }
          aria-pressed={micState === "recording"}
          aria-label={micState === "recording" ? "Stop dictation" : "Dictate"}
          title={
            micState === "recording"
              ? "Stop dictation"
              : "Dictate (tap to talk, tap again to stop)"
          }
          onClick={() => {
            if (callLive) endCall();
            if (micState === "recording") void stopDictate();
            else if (micState === "idle") void startDictate();
          }}
        >
          {micState === "recording" ? (
            <>
              {liveDot}
              <StopSquareIcon />
              <span className="vc-label">Stop dictation</span>
            </>
          ) : micState === "transcribing" ? (
            <>
              {liveDot}
              <span className="vc-label vc-label-live">Transcribing…</span>
            </>
          ) : (
            <>
              <MicIcon />
              <span className="vc-label">Dictate</span>
            </>
          )}
        </button>

        {/* Primary 2: hands-free voice call — 1-tap toggle. */}
        {onSendUtterance && (
          <button
            type="button"
            className={`vc-btn vc-call${callLive ? " vc-call-live" : ""}`}
            disabled={callLive ? false : muted || disabled || micState !== "idle"}
            aria-pressed={callLive}
            aria-label={callLive ? "End voice call" : "Start voice call"}
            title={
              callLive ? "End voice call" : "Start a hands-free voice call"
            }
            onClick={() => {
              if (callLive) endCall();
              else {
                if (micState !== "idle") return;
                startCall();
              }
            }}
          >
            {callLive ? liveDot : <PhoneCallIcon />}
            <span className="vc-label">{callLive ? "In Call" : "Call"}</span>
          </button>
        )}

        {/* Call-mode mic mute: 1-tap silence of the USER's mic while the
            agent keeps talking. M / Alt+M toggle it too (see the keydown
            effect above). Hidden entirely outside a call so the idle
            composer keeps its 2-button geometry. */}
        {onSendUtterance && callLive && (
          <button
            type="button"
            className={`vc-btn vc-mute${micMuted ? " vc-mute-on" : ""}`}
            aria-pressed={micMuted}
            aria-label={
              micMuted
                ? "Unmute mic (M / Alt+M)"
                : "Mute mic (M / Alt+M)"
            }
            title={
              micMuted
                ? "Unmute mic (M / Alt+M)"
                : "Mute mic (M / Alt+M)"
            }
            onClick={toggleMicMute}
          >
            {micMuted ? <MicOffIcon /> : <MicIcon />}
            <span className="vc-label">
              {micMuted ? "Unmute" : "Mute"}
            </span>
          </button>
        )}

        {/* Live TTS pill: ONLY rendered while something is actually speaking —
            never a permanent control, and clearly labeled "Stop speaking"
            (never a second ambiguous "Stop"). */}
        {speaking ? (
          <button
            type="button"
            className="vc-btn vc-speaking"
            title="Stop speaking"
            aria-label="Stop speaking"
            onClick={onStopSpeaking}
          >
            <span className="vc-speaking-dot" aria-hidden="true">
              ●
            </span>
            <span className="vc-speaking-stop-icon" aria-hidden="true">
              <StopSquareIcon />
            </span>
            <span className="vc-label">Speaking</span>
            <span className="vc-label vc-speaking-stop">· Stop speaking</span>
          </button>
        ) : null}

        {/* Quiet settings popover: Auto-Speak, Summary mode, voice picker.
            A subtle dot marks the settings button while Auto-Speak is on. */}
        {showSettings ? (
          <span className="vc-settings-wrap" ref={settingsWrapRef}>
            <button
              ref={settingsBtnRef}
              type="button"
              className={
                "vc-btn vc-settings" +
                (autoSpeak ? " vc-settings-armed" : "") +
                (settingsOpen ? " vc-settings-open" : "")
              }
              aria-haspopup="true"
              aria-expanded={settingsOpen}
              aria-label="Voice settings"
              title="Voice settings (Auto-Speak, summary, voice)"
              onClick={() => setSettingsOpen((v) => !v)}
            >
              {autoSpeak ? (
                <span className="vc-active-dot" aria-hidden="true" />
              ) : null}
              <span className="vc-caret" aria-hidden="true">
                ▾
              </span>
            </button>
            {settingsOpen
              ? createPortal(
                  <span
                    className="vc-pop vc-pop-portal"
                    role="group"
                    aria-label="Voice settings"
                    ref={popoverRef}
                    style={
                      popoverPos !== null
                        ? {
                            position: "fixed",
                            top: `${popoverPos.top}px`,
                            left: `${popoverPos.left}px`,
                            right: "auto",
                            bottom: "auto",
                          }
                        : unmeasuredPopoverStyle()
                    }
                  >
                    <button
                      type="button"
                      className={`vc-pop-item vc-autospeak${autoSpeak ? " vc-on" : ""}`}
                      disabled={disabled}
                      aria-pressed={autoSpeak}
                      title={
                        autoSpeak
                          ? "Auto-speak replies is on"
                          : "Speak replies aloud"
                      }
                      // Mobile audio fix: this click is a user gesture — prime
                      // the TTS audio element so later async replies are not
                      // autoplay-blocked on iOS Safari / Android Chrome.
                      onClick={() => {
                        unlockVoicePlayback();
                        onToggleAutoSpeak(!autoSpeak);
                      }}
                    >
                      {autoSpeak ? <SpeakerWaveIcon /> : <SpeakerOffIcon />}
                      <span className="vc-label">Auto-Speak</span>
                      <span className="vc-pop-state">
                        {autoSpeak ? "on" : "off"}
                      </span>
                    </button>
                    {onToggleSummarize ? (
                      <button
                        type="button"
                        className={`vc-pop-item vc-summarize${summarize ? " vc-on" : ""}`}
                        disabled={disabled}
                        aria-pressed={summarize}
                        data-voice-summarize
                        title="Speak plain-language summary instead of full technical text"
                        onClick={() => onToggleSummarize(!summarize)}
                      >
                        <SummaryLinesIcon />
                        <span className="vc-label">Plain-Language Summary</span>
                        <span className="vc-pop-state">
                          {summarize ? "on" : "off"}
                        </span>
                      </button>
                    ) : null}
                    {onChangeVoice && voiceOptions.length > 0 ? (
                      <label className="vc-pop-voice">
                        <span className="vc-pop-voice-label">Voice</span>
                        {/* Explicit empty option: an unset voice reads
                            "Default (server)" — never a phantom "Heart (Kokoro)". */}
                        <select
                          className="vc-select"
                          aria-label="Voice"
                          value={voice ?? ""}
                          disabled={disabled}
                          onChange={(ev) => onChangeVoice(ev.target.value)}
                        >
                          <option value="">Default (server)</option>
                          {grouped.fast.length > 0 && (
                            <optgroup label="Fast · Kokoro (~0.5s)">
                              {grouped.fast.map((v) => (
                                <option key={v.id} value={v.id}>
                                  {v.label}
                                </option>
                              ))}
                            </optgroup>
                          )}
                          {grouped.expressive.length > 0 && (
                            <optgroup label="Expressive · Orpheus (~10s)">
                              {grouped.expressive.map((v) => (
                                <option key={v.id} value={v.id}>
                                  {v.label}
                                </option>
                              ))}
                            </optgroup>
                          )}
                        </select>
                      </label>
                    ) : null}
                  </span>,
                  document.body,
                )
              : null}
          </span>
        ) : null}
      </span>
    </span>
  );
}

/** Orpheus engine markers — the slow, expressive TTS backends. */
const ORPHEUS_ENGINE_MARKERS = ["orpheus"];

export interface GroupedVoices {
  /** Fast · Kokoro (~0.5s) — listed first in the picker. */
  fast: VoiceOption[];
  /** Expressive · Orpheus (~10s) — a second optgroup. */
  expressive: VoiceOption[];
}

/**
 * Split a voice roster into Fast · Kokoro and Expressive · Orpheus buckets
 * (each sorted by id). Anything the roster doesn't recognize as Orpheus is
 * treated as fast, so the snappy group always leads the picker. Pure — no
 * DOM, no fetch — so plain vitest can pin it.
 */
export function groupVoicesByEngine(voices: VoiceOption[]): GroupedVoices {
  const fast: VoiceOption[] = [];
  const expressive: VoiceOption[] = [];
  for (const v of voices) {
    const engine = (v.engine ?? "").toLowerCase();
    const id = v.id.toLowerCase();
    if (
      ORPHEUS_ENGINE_MARKERS.some((m) => engine.includes(m)) ||
      id.startsWith("orpheus_")
    ) {
      expressive.push(v);
    } else {
      fast.push(v);
    }
  }
  const byId = (a: VoiceOption, b: VoiceOption) => a.id.localeCompare(b.id);
  return { fast: fast.sort(byId), expressive: expressive.sort(byId) };
}

function describeMicError(err: unknown): string {
  const e = err as { name?: string; message?: string } | null;
  if (e?.name === "NotAllowedError" || e?.name === "PermissionDeniedError") {
    return "Microphone permission denied.";
  }
  if (e?.name === "NotFoundError") {
    return "No microphone found.";
  }
  return e?.message || "Could not access the microphone.";
}

function isAbortError(err: unknown): boolean {
  const e = err as { name?: string } | null;
  return e?.name === "AbortError";
}

function describeTranscribeError(err: unknown): string {
  const e = err as { message?: string } | null;
  return e?.message || "Transcription failed.";
}
