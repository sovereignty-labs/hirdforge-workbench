// Opus P1-10b Part 1: the SINGLE voice status probe for the whole app.
//
// Before this, every mounted <VoiceControls /> subscribed to the shared
// probe and kicked its own on-mount probe + status callback — the same
// /api/v1/voice/status burst replayed once per instance, with the offline
// 45s / window-focus recovery loop owned implicitly by the store.
//
// <VoiceProvider> now owns that loop in one place: exactly one probe on
// mount, one subscription, and React-state replay of the cached status for
// late subscribers. Consumers read it through useVoiceStatus(); any
// consumer that renders OUTSIDE a provider (unit tests, standalone
// previews) falls back to the module-shared probe so its behavior is
// identical — safe fallback, no context required.
import {
  createContext,
  useCallback,
  useContext,
  useEffect,
  useMemo,
  useState,
  type ReactNode,
} from "react";
import type { VoiceStatus } from "./voiceApi";
import {
  getSharedVoiceProbe,
  loadVoiceSpeed,
  saveVoiceSpeed,
} from "./voiceClient";

export interface VoiceStatusContextValue {
  /**
   * Latest voice-service status: null while unknown, null also caches a
   * failed probe (offline); `available` says whether the mic/TTS path is up.
   */
  status: VoiceStatus | null;
  /**
   * Native speech cadence speed (Kokoro/OpenAI `speed`), persisted in
   * localStorage under `wb.voiceSpeed`. Defaults to 1.15x: a snappier
   * natural cadence on Kokoro `af_heart` without pitch distortion.
   */
  speed: number;
  /** Update + persist the speech speed (clamped to 0.75..1.50). */
  setSpeed: (next: number) => void;
}

export const VoiceStatusContext = createContext<VoiceStatusContextValue | null>(null);

/**
 * Root-level provider: owns the one status probe + the offline recovery
 * loop (window focus + every 45s, inside voiceClient's shared store).
 * Pure of fetch/DOM beyond the shared store, so it is trivially testable.
 */
// Module-level broadcast: VoiceProvider and every standalone useVoiceStatus()
// consumer keep their local `speed` state in sync when setSpeed fires anywhere
// (one source of truth, no context required in unit tests or previews).
const speedListeners = new Set<(speed: number) => void>();

/** Read the persisted speech speed (localStorage `wb.voiceSpeed`, default 1.15x). */
export function getVoiceSpeed(): number {
  return loadVoiceSpeed();
}

// Persist a new speed and broadcast the clamped value to every subscribed
// consumer (provider state + standalone hooks), one source of truth.
function commitSpeed(next: number): number {
  saveVoiceSpeed(next);
  const clamped = loadVoiceSpeed();
  for (const l of [...speedListeners]) {
    try {
      l(clamped);
    } catch {
      // one bad listener must not break the broadcast
    }
  }
  return clamped;
}

export function VoiceProvider({ children }: { children: ReactNode }) {
  const [status, setStatus] = useState<VoiceStatus | null>(() => {
    const cached = getSharedVoiceProbe().get();
    return cached === null ? null : cached;
  });
  const [speed, setSpeedState] = useState<number>(loadVoiceSpeed);

  useEffect(() => {
    const probe = getSharedVoiceProbe();
    const unsub = probe.subscribe((next) => {
      setStatus(next);
    });
    const cached = probe.get();
    if (cached !== null) setStatus(cached);
    void probe.probe();
    return unsub;
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, []);

  const setSpeed = useCallback((next: number): void => {
    setSpeedState(commitSpeed(next));
  }, []);

  // Follow speed changes made from any other consumer (standalone hook or
  // direct saveVoiceSpeed caller) via the module broadcast.
  useEffect(() => {
    const listener = (next: number): void => setSpeedState(next);
    speedListeners.add(listener);
    return () => {
      speedListeners.delete(listener);
    };
  }, []);

  const value = useMemo(
    () => ({ status, speed, setSpeed }),
    [status, speed, setSpeed],
  );

  return (
    <VoiceStatusContext.Provider value={value}>
      {children}
    </VoiceStatusContext.Provider>
  );
}

/**
 * The app's single voice status + speech speed. Inside a <VoiceProvider> this
 * is the provider's state (one probe for the tree); outside any provider —
 * unit tests, isolated previews — it falls back to subscribing to the
 * module-shared probe directly, so VoiceControls stays safe standalone.
 */
export function useVoiceStatus(): VoiceStatusContextValue {
  const ctx = useContext(VoiceStatusContext);
  return useVoiceStatusStandalone(ctx);
}

/** Standalone fallback: subscribe to the shared probe without a provider. */
function useVoiceStatusStandalone(
  ctx: VoiceStatusContextValue | null,
): VoiceStatusContextValue {
  const [status, setStatus] = useState<VoiceStatus | null>(() => {
    const cached = getSharedVoiceProbe().get();
    return cached === null ? null : cached;
  });
  const [speed, setSpeedState] = useState<number>(loadVoiceSpeed);

  useEffect(() => {
    if (ctx !== null) return undefined;
    const probe = getSharedVoiceProbe();
    const unsub = probe.subscribe((next) => {
      setStatus(next);
    });
    const cached = probe.get();
    if (cached !== null) setStatus(cached);
    void probe.probe();
    return unsub;
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [ctx]);

  // Follow speed changes made from any other useVoiceStatus consumer.
  useEffect(() => {
    const listener = (next: number): void => setSpeedState(next);
    speedListeners.add(listener);
    return () => {
      speedListeners.delete(listener);
    };
  }, []);

  const setSpeed = useCallback((next: number): void => {
    setSpeedState(commitSpeed(next));
  }, []);

  // When a provider is present its value wins outright; the standalone
  // subscription simply stays parked.
  if (ctx !== null) return ctx;
  return useMemo(() => ({ status, speed, setSpeed }), [status, speed, setSpeed]);
}