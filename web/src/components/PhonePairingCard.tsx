// Wave A4 (Track A4) — phone pairing card (mounted in Settings).
//
// Shows the HTTPS status of the current origin (mobile mic + PWA install need
// a secure context), offers a one-click "Generate Phone Pairing QR" that
// creates a 5-minute one-shot pairing challenge via POST /api/v1/auth/pair/
// create, renders the pairing link as a structured React <svg> QR (never
// dangerouslySetInnerHTML, never a data: URL), counts the remaining TTL down,
// and copies the pairing link in one click.
//
// The /pair#token=... redemption lives here too as pure helpers so App.tsx
// can run it on mount and the unit tests can drive it without a DOM.

import { useEffect, useRef, useState, type ReactElement } from "react";
import { api, type PhonePairing, type SetupTailscale } from "../api";
import { encodeQr } from "./qrcode";
import { CopyButton } from "../ui";

const PAIR_TTL_SECONDS = 5 * 60;

/**
 * Wave 3.9 (Track D1): the client-side serve hint fallback, used only when the
 * server's setup/status probe did not provide `tailscale.setupCommand`. It
 * derives the port from the CURRENT origin (never a hardcoded 8090) and picks
 * the https+insecure scheme when this page is already served over HTTPS.
 */
export function fallbackTailscaleServeCommand(
  protocol: string,
  port: string,
): string {
  const isHttps = protocol === "https:";
  const scheme = isHttps ? "https+insecure" : "http";
  const p = port !== "" ? port : isHttps ? "443" : "7778";
  return `tailscale serve --bg ${scheme}://127.0.0.1:${p}`;
}

/**
 * The serve command to show the operator: the server's probe result wins (it
 * knows the ACTUAL listening port and scheme); the origin-derived fallback is
 * the degraded path when the probe is absent.
 */
export function tailscaleServeCommand(tailscale?: SetupTailscale | null): string {
  const serverCmd = tailscale?.setupCommand?.trim();
  if (serverCmd !== undefined && serverCmd !== "") return serverCmd;
  const protocol = typeof window !== "undefined" ? window.location.protocol : "http:";
  const port = typeof window !== "undefined" ? window.location.port : "";
  return fallbackTailscaleServeCommand(protocol, port);
}

// --- /pair#token=... redemption helpers (pure, testable) --------------------

/**
 * Parse a pairing token from the current location. Returns the token only
 * when the pathname is exactly /pair and the hash starts with #token=; any
 * other shape yields null (the app never guesses).
 */
export function parsePairToken(pathname: string, hash: string): string | null {
  if (pathname !== "/pair") return null;
  if (!hash.startsWith("#token=")) return null;
  const token = hash.slice("#token=".length).trim();
  // Tokens are opaque server strings; reject anything with URL structure or
  // whitespace that could smuggle a different navigation.
  if (token.length === 0 || token.length > 512) return null;
  if (/[#/?\s\u0000-\u001f]/.test(token)) return null;
  return token;
}

/**
 * Run the pairing redemption once, on app mount: scrub the token from the
 * URL IMMEDIATELY (history.replaceState — the token must never survive in
 * the address bar, history, or a Referer), redeem it, then land on "/".
 * `deps` is injectable for tests; App.tsx passes the real one.
 */
export async function runPairRedemption(
  loc: { pathname: string; hash: string },
  deps: {
    replaceState: (state: unknown, unusedUrl: string, url: string) => void;
    redeem: (token: string) => Promise<unknown>;
    navigate: (url: string) => void;
  },
): Promise<"redeemed" | "invalid" | "error" | null> {
  const token = parsePairToken(loc.pathname, loc.hash);
  if (token === null) return null;
  // Scrub first: remove the hash (and the token inside it) before anything
  // else can observe it.
  deps.replaceState(null, "", "/");
  try {
    await deps.redeem(token);
    deps.navigate("/");
    return "redeemed";
  } catch {
    deps.navigate("/");
    return "error";
  }
}

// --- countdown formatting (pure, testable) -----------------------------------

/** Whole seconds left until `expiresAt` from `nowMs`, clamped to [0, TTL]. */
export function pairCountdownSeconds(expiresAt: string, nowMs: number): number {
  const expiry = Date.parse(expiresAt);
  if (Number.isNaN(expiry)) return 0;
  return Math.max(0, Math.min(PAIR_TTL_SECONDS, Math.round((expiry - nowMs) / 1000)));
}

/** mm:ss for the countdown readout. */
export function formatPairCountdown(seconds: number): string {
  const s = Math.max(0, Math.floor(seconds));
  const m = Math.floor(s / 60);
  return `${m}:${String(s % 60).padStart(2, "0")}`;
}

// --- the QR (structured React svg; fixed light bg + dark modules) ------------

function QrSvg({ text }: { text: string }) {
  const matrix = encodeQr(text);
  if (matrix === null) return null;
  const { size, modules } = matrix;
  // ISO/IEC 18004 mandates a 4-module light quiet zone around the symbol and
  // a light background with dark modules — explicit white/black here so
  // dark-mode page theming can never invert the QR and kill scannability.
  const quiet = 4;
  const dim = size + 2 * quiet;
  const rects: ReactElement[] = [];
  for (let r = 0; r < size; r++) {
    for (let c = 0; c < size; c++) {
      if (modules[r][c]) {
        rects.push(
          <rect
            key={`${r}-${c}`}
            x={c + quiet}
            y={r + quiet}
            width={1}
            height={1}
            fill="#000000"
          />,
        );
      }
    }
  }
  return (
    <svg
      className="pair-qr"
      data-pair-qr
      viewBox={`0 0 ${dim} ${dim}`}
      width={210}
      height={210}
      role="img"
      aria-label="phone pairing QR code"
      shapeRendering="crispEdges"
    >
      <rect width="100%" height="100%" fill="#ffffff" />
      {rects}
    </svg>
  );
}

// --- the card -----------------------------------------------------------------

export function PhonePairingCard({
  tailscale,
}: {
  /**
   * Wave 3.9 (Track D1): the live Tailscale posture from
   * GET /api/v1/setup/status. Optional — when omitted the card degrades to
   * the origin-derived serve hint with no status chip.
   */
  tailscale?: SetupTailscale | null;
} = {}) {
  const https = typeof window !== "undefined" && window.location.protocol === "https:";
  const [pairing, setPairing] = useState<PhonePairing | null>(null);
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState<string | null>(null);
  const [nowMs, setNowMs] = useState(() => Date.now());
  const timer = useRef<number | null>(null);

  // Tick the countdown once a pairing exists; stop when it expires.
  useEffect(() => {
    if (pairing === null) return;
    const tick = (): void => {
      const now = Date.now();
      setNowMs(now);
      if (pairCountdownSeconds(pairing.expires_at, now) <= 0) {
        if (timer.current !== null) window.clearInterval(timer.current);
        timer.current = null;
      }
    };
    timer.current = window.setInterval(tick, 1000);
    return () => {
      if (timer.current !== null) window.clearInterval(timer.current);
      timer.current = null;
    };
  }, [pairing]);

  const generate = async (): Promise<void> => {
    if (busy) return;
    setBusy(true);
    setError(null);
    try {
      const res = await api.createPhonePairing();
      setPairing(res);
      setNowMs(Date.now());
    } catch (e) {
      setError(e instanceof Error ? e.message : String(e));
    } finally {
      setBusy(false);
    }
  };

  const remaining =
    pairing !== null ? pairCountdownSeconds(pairing.expires_at, nowMs) : 0;
  const expired = pairing !== null && remaining <= 0;

  // Wave 3.9 (Track D1): the serve command + live Tailscale status chip.
  // The server's setupCommand (built from the ACTUAL listen port) wins; the
  // origin-derived fallback is the degraded path. The status chip shows the
  // MagicDNS name and, when serve is already active, a clickable https URL.
  const serveCmd = tailscaleServeCommand(tailscale);
  const tsRunning = tailscale?.running === true;
  const tsDnsName = tailscale?.dnsName?.trim() ?? "";
  const tsServing = tailscale?.serveActive === true;
  const tsHttpsUrl = tailscale?.httpsUrl?.trim() ?? "";

  return (
    <div className="card" data-phone-pairing-card>
      <div className="view-sub">
        <div className="label">Phone access</div>
        <span
          className={"chip " + (https ? "chip-auth-ok" : "chip-auth-missing")}
          data-pair-https={https ? "https" : "http"}
        >
          {https ? "HTTPS" : "HTTP"}
        </span>
      </div>
      {tsRunning && tsDnsName !== "" && (
        <div className="btn-row" data-pair-tailscale-status>
          <span className="chip chip-auth-ok" data-pair-tailscale-dns>
            Tailscale: {tsDnsName}
          </span>
          {tsServing && tsHttpsUrl !== "" ? (
            <a
              className="chip chip-auth-ok"
              href={tsHttpsUrl}
              target="_blank"
              rel="noopener noreferrer"
              data-pair-tailscale-serve-active
            >
              Serve active ✓
            </a>
          ) : (
            <span className="chip" data-pair-tailscale-serve-inactive>
              Serve not active — run the command below to expose this box to
              your phone over Tailscale.
            </span>
          )}
        </div>
      )}
      {!https && (
        <div className="section-desc" data-pair-https-tip>
          This page is served over plain HTTP. Mobile browsers only allow the
          microphone and PWA installation in a secure context — serve
          Workbench over HTTPS (Tailscale is the quickest way):
          <div className="btn-row" style={{ marginTop: 6 }}>
            <code className="meta mono">{serveCmd}</code>
            <CopyButton text={serveCmd} label="copy tailscale serve command" />
          </div>
        </div>
      )}

      {error !== null && (
        <div className="banner" data-pair-error>
          {error}
        </div>
      )}

      {pairing === null ? (
        <div className="btn-row">
          <button
            type="button"
            className="btn btn-primary"
            data-pair-generate
            disabled={busy}
            onClick={() => void generate()}
          >
            {busy ? "generating…" : "Generate Phone Pairing QR"}
          </button>
        </div>
      ) : (
        <div data-pair-active>
          <div className="pair-qr-wrap">
            <QrSvg text={pairing.link} />
            {encodeQr(pairing.link) === null && (
              <div className="meta" data-pair-qr-fallback>
                QR too large to render — copy the pairing link instead.
              </div>
            )}
          </div>
          <div className="meta" data-pair-countdown>
            {expired ? "Pairing expired — generate a new QR." : `Expires in ${formatPairCountdown(remaining)}`}
          </div>
          <div className="btn-row">
            <CopyButton text={pairing.link} label="copy pairing link" className="btn" />
            <button
              type="button"
              className="btn"
              data-pair-regenerate
              disabled={busy}
              onClick={() => void generate()}
            >
              new QR
            </button>
          </div>
          <div className="section-desc">
            Scan the QR on your phone (it opens /pair#token=… which redeems
            once and signs the phone in). The link works for one device and
            expires in 5 minutes.
          </div>
        </div>
      )}
    </div>
  );
}