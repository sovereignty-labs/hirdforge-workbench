import { useCallback, useEffect, useRef, useState } from "react";
import {
  api,
  apiUpdates,
  safeHttpUrl,
  type ForgeCredentialsStatus,
  type HarnessInfo,
  type InferenceEndpoint,
  type McpServer,
  type SetupTailscale,
  type UpdateApplyResult,
  type UpdatePrefsResponse,
  type UpdateStatus,
} from "./api";
import { writeClipboard } from "./clipboard";
import { HarnessReauthPanel } from "./HarnessReauthPanel";
import { McpCatalogCard } from "./components/McpCatalogCard";
import { PhonePairingCard } from "./components/PhonePairingCard";

const FEEDBACK_URL =
  "https://github.com/sovereignty-labs/hirdforge-workbench/issues/new/choose";

// Wave A4 (Track A4): the quiet feedback link. A plain anchor — no telemetry,
// no tracking, opens the GitHub issue chooser in a new tab.
export function FeedbackFooter() {
  return (
    <div className="card settings-feedback-footer" data-settings-feedback>
      <a
        className="meta"
        href={FEEDBACK_URL}
        target="_blank"
        rel="noopener noreferrer"
        data-feedback-link
      >
        Report Bug / Feature Request
      </a>
    </div>
  );
}


// Wave 3.7 QA (Track Q3): Account & Security section. Rendered only when
// the SPA knows a cookie-backed session exists (multi-user/OIDC sign-in, or
// a legacy token/loopback posture). Clicking Sign out calls POST
// /api/v1/auth/logout (api.logout), then hands back to App which refreshes
// setupStatus and lands on SignInView.
// The hook-free Sign out button (Wave 3.7 QA, Track Q3) — extracted so the
// click contract (api.logout → onSignedOut) is unit-testable in the node
// environment without a renderer.
export function SignOutButton({
  busy,
  onClick,
}: {
  busy: boolean;
  onClick: () => void;
}) {
  return (
    <div className="btn-row">
      <button
        type="button"
        className="btn"
        data-sign-out-btn
        disabled={busy}
        onClick={onClick}
      >
        {busy ? "Signing out…" : "Sign out"}
      </button>
    </div>
  );
}

export function AccountSecuritySection({
  signedIn,
  authMode,
  onSignedOut,
  tailscale = null,
}: {
  signedIn: boolean;
  authMode?: string;
  onSignedOut: () => void;
  /**
   * Wave 3.9 (Track D1): the live Tailscale posture from the setup status
   * probe, forwarded to the Phone Pairing card (optional — degrades
   * gracefully when omitted).
   */
  tailscale?: SetupTailscale | null;
}) {
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState<string | null>(null);
  const modeLabel =
    authMode === "multi_user"
      ? "multi-user session"
      : authMode === "oidc"
        ? "SSO session"
        : authMode === "token"
          ? "token sign-in"
          : authMode === "loopback"
            ? "local session"
            : "session";

  const signOut = async (): Promise<void> => {
    if (busy) return;
    setBusy(true);
    setError(null);
    try {
      await api.logout();
      onSignedOut();
    } catch (err) {
      // Even when the server call fails (expired session, revoked row) the
      // browser-side session is over for the user — land on SignInView
      // anyway instead of stranding them on a dead page.
      setError(err instanceof Error ? err.message : String(err));
      onSignedOut();
    } finally {
      setBusy(false);
    }
  };

  return (
    <div className="card" data-account-security-section>
      <div className="view-sub">
        <div className="label">Account &amp; Security</div>
        <div className="section-desc">
          {signedIn
            ? `You are signed in over ${modeLabel}.`
            : "You are not signed in from this browser."}
        </div>
      </div>
      {signedIn ? (
        <SignOutButton busy={busy} onClick={() => void signOut()} />
      ) : null}
      {error && (
        <div className="meta settings-error-message" data-sign-out-error>
          {error}
        </div>
      )}
      {/* Wave 3.9 (Track D1): Phone Pairing lives here now — right below the
          sign-out/session card. Rendered even when signed out of a
          multi-user session (loopback users pair their phone here too);
          the card itself handles its own token/pairing state. */}
      <div className="settings-pairing-embed" data-account-pairing-embed>
        <PhonePairingCard tailscale={tailscale} />
      </div>
    </div>
  );
}

// Installed harnesses (D40). Probe status, version, what the harness
// advertised, and whether the kernel sandbox can keep a promise. Without
// it a plugin harness runs unmanaged only; anything it does without asking
// is flagged on the turn.
// The guarantee a harness earned (D40, H4), over its last finished turns,
// weakest evidence wins: `routed` — Workbench performed every effect itself,
// through the gate; `asked` — the harness asked before acting, so the promise
// rests on the approval gate; `reported` — something acted without asking.
// Absent means the turns hold no side-effecting evidence to earn from.
function guaranteeNote(guarantee: string): string {
  switch (guarantee) {
    case "routed":
      return "Every effect in its last turns ran through Workbench's gate.";
    case "asked":
      return "It asked before acting; the promise rests on the approval gate.";
    default:
      return "Something in its last turns acted without asking.";
  }
}

function pluginSandboxLine(h: HarnessInfo): string {
  if (h.sandbox === "active") {
    return "Sandboxed. Standard, unmanaged, and managed. Port 443 allows every host on that port.";
  }
  if (h.sandbox_note) return h.sandbox_note;
  return "Not sandboxed. Unmanaged only, until the sandbox exists.";
}

// Wave 3.6 P1-8 — honest capability badge for the Settings harness list.
// A non-native harness with a positive builtin_mcp_tools count bridges the
// Workbench tools (ACP or in-process); a driver-less CLI compatibility
// adapter (codex-cli, gemini-cli) with zero tools runs the external CLI
// directly with no per-turn bridge, and must not imply parity.
export function HarnessCompatBadge({ h }: { h: HarnessInfo }) {
  if ((h.builtin_mcp_tools ?? 0) > 0) {
    return (
      <span
        className="chip mono"
        data-harness-mcp-tools={h.builtin_mcp_tools}
        title={
          h.driver === "native"
            ? "Built-in Workbench tools registered directly in-process"
            : "Built-in Workbench tools automatically bridged over per-turn loopback MCP (same policy & Approval Queue as native)"
        }
      >
        {h.driver === "native"
          ? `built-in · ${h.builtin_mcp_tools} tools`
          : `workbench MCP · ${h.builtin_mcp_tools} tools`}
      </span>
    );
  }
  if (h.driver !== "native" && h.status !== "not_installed") {
    return (
      <span
        className="chip"
        data-harness-cli-compat={h.id}
        title="Runs the external CLI directly. No per-turn Workbench MCP bridge: the built-in tools and Approval Queue routing are not available on this harness."
      >
        CLI compatibility
      </span>
    );
  }
  return null;
}

// CLI-authenticated harnesses (reauth_mode === "cli", e.g. codex-cli via
// `codex login` or OPENAI_API_KEY) expose auth status so Settings and
// pickDefaultHarness know whether they are signed in, but do not have an
// in-browser Workbench re-auth endpoint.
export function canBrowserReauth(h: HarnessInfo): boolean {
  return (
    Boolean(h.reauth_mode) &&
    h.reauth_mode !== "cli" &&
    h.status !== "not_installed"
  );
}

export function harnessAuthStatusTitle(h: HarnessInfo): string {
  if (h.reauth_mode === "cli") {
    if (h.auth_configured) {
      return "Signed in via local CLI credentials or environment API key";
    }
    return h.auth_hint
      ? `Not signed in — ${h.auth_hint}`
      : "Not signed in — authenticate using the CLI on this machine";
  }
  return h.auth_configured
    ? `Live credentials persist in the Workbench data directory across restarts (${h.auth_storage || `harness-state/${h.id}`})`
    : "No credentials saved yet — click Sign in to authenticate";
}

export function HarnessRow({
  h,
  isReauthOpen,
  onToggleReauth,
  onReauthCompleted,
  onCloseReauth,
  onReturnToChat,
}: {
  h: HarnessInfo;
  isReauthOpen: boolean;
  onToggleReauth: () => void;
  onReauthCompleted: () => void;
  onCloseReauth: () => void;
  onReturnToChat?: () => void;
}) {
  const canReauth = canBrowserReauth(h);
  const showReauthPanel = isReauthOpen && canReauth;
  return (
    <div className="profile-row harness-row" data-harness-row={h.id}>
      <div className="grow">
        <div className="project-name">
          {h.name}
          <span className="chip" data-harness-status={h.status}>
            {h.status === "not_installed" ? "not installed" : h.status}
          </span>
          {h.version && (
            <span className="chip mono" data-harness-version>
              {h.version}
            </span>
          )}
          {h.reauth_mode && (
            <span
              className={`chip ${h.auth_configured ? "chip-auth-ok" : "chip-auth-missing"}`}
              data-harness-auth-status={
                h.auth_configured ? "configured" : "missing"
              }
              title={harnessAuthStatusTitle(h)}
            >
              {h.auth_configured ? "signed in" : "not signed in"}
            </span>
          )}
          {h.guarantee && (
            <span
              className="chip"
              data-harness-guarantee={h.guarantee}
              title={guaranteeNote(h.guarantee)}
            >
              {h.guarantee}
            </span>
          )}
          <HarnessCompatBadge h={h} />
          {canReauth && (
            <button
              type="button"
              className={`btn ${h.auth_configured ? "btn-ghost" : "btn-primary"}`}
              style={{ marginLeft: "auto" }}
              onClick={onToggleReauth}
              data-harness-reauth-btn={h.id}
            >
              {showReauthPanel
                ? "close"
                : h.auth_configured
                  ? "Re-auth"
                  : "Sign in"}
            </button>
          )}
        </div>
        <div className="meta" data-harness-sandbox>
          {h.driver === "native"
            ? "In-process. Standard, unmanaged, and managed."
            : pluginSandboxLine(h)}
        </div>
        {h.error && (
          <div className="meta mono probe-error" data-harness-probe>
            {h.error}
          </div>
        )}
        {(h.capabilities ?? []).length > 0 && (
          <div className="meta" data-harness-capabilities>
            {(h.capabilities ?? []).join(", ")}
          </div>
        )}
        {h.auth_hint && (
          <div className="meta" data-harness-auth>
            auth: {h.auth_hint}
          </div>
        )}
        {h.auth_storage && (
          <div className="meta" data-harness-auth-file>
            credentials persist in the Workbench data directory across restarts:{" "}
            <code className="mono">{h.auth_storage}</code>
          </div>
        )}
        {h.homepage && (
          <div className="meta mono" data-harness-homepage>
            {h.homepage.startsWith("https://") ? (
              <a href={h.homepage} target="_blank" rel="noreferrer">
                {h.homepage}
              </a>
            ) : (
              h.homepage
            )}
          </div>
        )}
        {showReauthPanel && (
          <HarnessReauthPanel
            harness={h}
            onCompleted={onReauthCompleted}
            onClose={onCloseReauth}
            onReturnToChat={onReturnToChat}
          />
        )}
      </div>
    </div>
  );
}

export function HarnessesSection({
  initialReauthHarness = null,
  onReturnToChat,
  onAuthCompleted,
}: {
  initialReauthHarness?: string | null;
  onReturnToChat?: () => void;
  onAuthCompleted?: (harnessId: string) => void;
}) {
  const [list, setList] = useState<HarnessInfo[] | null>(null);
  const [error, setError] = useState<string | null>(null);
  const [reauthHarnessId, setReauthHarnessId] = useState<string | null>(
    initialReauthHarness,
  );
  const sectionRef = useRef<HTMLDivElement | null>(null);

  const refresh = useCallback(async (): Promise<void> => {
    try {
      setList(await api.listHarnesses());
      setError(null);
    } catch (e) {
      setError(e instanceof Error ? e.message : String(e));
    }
  }, []);

  useEffect(() => {
    void refresh();
  }, [refresh]);

  useEffect(() => {
    if (!initialReauthHarness) return;
    setReauthHarnessId(initialReauthHarness);
    sectionRef.current?.scrollIntoView({ behavior: "smooth", block: "nearest" });
  }, [initialReauthHarness]);

  return (
    <div className="card" ref={sectionRef} data-harness-section>
      <div className="view-sub">
        <div className="label">Harnesses</div>
        <button
          className="btn btn-ghost"
          style={{ marginLeft: "auto" }}
          onClick={() => void refresh()}
          data-harness-refresh
        >
          refresh
        </button>
      </div>
      <div className="section-desc">
        The loops a thread can run on. The choice is fixed after the first
        turn; a new thread is how you switch. A plugin harness runs standard
        and managed only while the sandbox is active, because without it the
        harness can act without asking. Anything it does without asking is
        flagged on the turn. The chip is the guarantee its last turns earned:
        routed (Workbench performed every effect), asked (it asked first), or
        reported (something acted without asking). No chip means those turns
        held nothing that had to be guaranteed.
      </div>
      {error && <div className="banner" data-harness-error>{error}</div>}
      {list === null && error === null && <div className="meta">loading…</div>}
      {list?.map((h) => (
        <HarnessRow
          key={h.id}
          h={h}
          isReauthOpen={reauthHarnessId === h.id}
          onToggleReauth={() =>
            setReauthHarnessId((cur) => (cur === h.id ? null : h.id))
          }
          onReauthCompleted={() => {
            void refresh();
            onAuthCompleted?.(h.id);
          }}
          onCloseReauth={() => setReauthHarnessId(null)}
          onReturnToChat={onReturnToChat}
        />
      ))}
    </div>
  );
}

// Per-host Gitea / forge credentials backed by the server's sealed or OS
// keychain. Tokens are write-only from this UI: the server never echoes them
// back, and each host resolves independently (e.g. forge.example.org vs
// git.example.com).
export function ForgeCredentialsSection() {
  const [status, setStatus] = useState<ForgeCredentialsStatus | null>(null);
  const [error, setError] = useState<string | null>(null);
  const [notice, setNotice] = useState<string | null>(null);
  const [editingHost, setEditingHost] = useState<string | null>(null);
  const [editingOperatorHost, setEditingOperatorHost] = useState<string | null>(null);
  const [inlineToken, setInlineToken] = useState("");
  const [operatorToken, setOperatorToken] = useState("");
  const [host, setHost] = useState("");
  const [token, setToken] = useState("");
  const [busy, setBusy] = useState(false);

  const refresh = useCallback(async (): Promise<void> => {
    try {
      setStatus(await api.getForgeCredentials());
      setError(null);
    } catch (e) {
      setError(e instanceof Error ? e.message : String(e));
    }
  }, []);

  useEffect(() => {
    void refresh();
  }, [refresh]);

  const saveHostToken = async (
    targetHost: string,
    targetToken: string,
    fromInline: boolean,
    scope?: "default" | "operator",
  ): Promise<void> => {
    if (!targetHost.trim() || !targetToken.trim() || busy) return;
    setBusy(true);
    setError(null);
    setNotice(null);
    try {
      const res = await api.saveForgeCredential(
        targetHost.trim(),
        targetToken.trim(),
        scope,
      );
      if (fromInline) {
        if (scope === "operator") {
          setOperatorToken("");
          setEditingOperatorHost(null);
        } else {
          setInlineToken("");
          setEditingHost(null);
        }
      } else {
        setToken("");
        setHost("");
      }
      setNotice(
        scope === "operator"
          ? `Saved Operator Merge Token for ${res.display_host} in the server keychain.`
          : `Saved token for ${res.display_host} in the server keychain.`,
      );
      await refresh();
    } catch (err) {
      setError(err instanceof Error ? err.message : String(err));
    } finally {
      setBusy(false);
    }
  };

  const remove = async (
    h: string,
    display: string,
    scope?: "default" | "operator",
  ): Promise<void> => {
    if (busy) return;
    setBusy(true);
    setError(null);
    setNotice(null);
    try {
      await api.deleteForgeCredential(h, scope);
      if (editingHost === h) {
        setEditingHost(null);
        setInlineToken("");
      }
      if (editingOperatorHost === h) {
        setEditingOperatorHost(null);
        setOperatorToken("");
      }
      setNotice(
        scope === "operator"
          ? `Removed the Operator Merge Token for ${display}; the host token is untouched.`
          : `Removed stored token for ${display}.`,
      );
      await refresh();
    } catch (err) {
      setError(err instanceof Error ? err.message : String(err));
    } finally {
      setBusy(false);
    }
  };

  const sourceLabel = (s: "env" | "keychain" | "git" | "none"): string => {
    switch (s) {
      case "keychain":
        return "keychain";
      case "env":
        return "global env";
      case "git":
        return "git helper";
      default:
        return "not configured";
    }
  };

  return (
    <div className="card" data-forge-credentials-section>
      <div className="view-sub">
        <div className="label">Forge credentials</div>
        {status && (
          <span
            className={"pill " + (status.available ? "pill-live" : "pill-held")}
            data-forge-keychain-status
          >
            {status.available
              ? status.backend === "sealed"
                ? "sealed keychain"
                : status.backend === "os"
                  ? "OS keychain"
                  : "keychain ready"
              : "keychain unavailable"}
          </span>
        )}
        <button
          type="button"
          className="btn btn-ghost"
          style={{ marginLeft: "auto" }}
          onClick={() => void refresh()}
          data-forge-credentials-refresh
        >
          refresh
        </button>
      </div>
      <div className="section-desc">
        Per-host Gitea personal access tokens used by <code>push-branch</code>{" "}
        and <code>open-pull-request</code>. Tokens are stored encrypted on the
        server and never displayed again.
      </div>
      {status && !status.available && status.unavailable_reason && (
        <div className="banner" data-forge-keychain-unavailable>
          {status.unavailable_reason}
        </div>
      )}
      {status?.env_token_set && (
        <div className="meta" data-forge-env-note>
          <code>HIRDFORGE_WORKBENCH_GITEA_TOKEN</code> is set globally on the
          server and takes precedence over per-host keychain entries.
        </div>
      )}
      {error && (
        <div className="banner" data-forge-credentials-error>
          {error}
        </div>
      )}
      {notice && (
        <div className="meta" data-forge-credentials-notice>
          {notice}
        </div>
      )}
      {status === null && <div className="meta">loading…</div>}
      {status !== null && status.hosts.length === 0 && (
        <div className="meta">
          no forge hosts configured yet — add a host below (e.g.{" "}
          <code>forge.example.org</code>)
        </div>
      )}
      {status?.hosts.map((item) => {
        const isEditing = editingHost === item.host;
        return (
          <div
            key={item.host}
            className="profile-row"
            data-forge-host-row={item.host}
          >
            <div className="grow">
              <div
                style={{
                  display: "flex",
                  alignItems: "center",
                  justifyContent: "space-between",
                  gap: 12,
                  flexWrap: "wrap",
                }}
              >
                <div>
                  <div className="project-name mono">
                    {item.display_host}
                    <span
                      className={
                        "pill " +
                        (item.source === "none" ? "pill-held" : "pill-live")
                      }
                      style={{ marginLeft: 8 }}
                      data-forge-host-source={item.source}
                    >
                      {sourceLabel(item.source)}
                    </span>
                  </div>
                  {item.projects.length > 0 && (
                    <div className="meta">
                      projects: {item.projects.join(", ")}
                    </div>
                  )}
                </div>
                <div className="btn-row">
                  <button
                    type="button"
                    className="btn"
                    disabled={busy || !status.available}
                    onClick={() => {
                      if (isEditing) {
                        setEditingHost(null);
                        setInlineToken("");
                      } else {
                        setEditingHost(item.host);
                        setInlineToken("");
                        setError(null);
                        setNotice(null);
                      }
                    }}
                    data-forge-host-edit={item.host}
                  >
                    {isEditing
                      ? "cancel"
                      : item.stored
                        ? "update token"
                        : "set token"}
                  </button>
                  {item.stored && (
                    <button
                      type="button"
                      className="btn btn-stop"
                      disabled={busy || !status.available}
                      onClick={() => void remove(item.host, item.display_host)}
                      data-forge-host-delete={item.host}
                    >
                      remove
                    </button>
                  )}
                  <button
                    type="button"
                    className="btn"
                    disabled={busy || !status.available}
                    onClick={() => {
                      if (editingOperatorHost === item.host) {
                        setEditingOperatorHost(null);
                        setOperatorToken("");
                      } else {
                        setEditingOperatorHost(item.host);
                        setOperatorToken("");
                        setEditingHost(null);
                        setInlineToken("");
                        setError(null);
                        setNotice(null);
                      }
                    }}
                    data-forge-host-edit-operator={item.host}
                  >
                    {editingOperatorHost === item.host
                      ? "cancel"
                      : item.has_operator_token
                        ? "update operator token"
                        : "set operator token"}
                  </button>
                  {item.has_operator_token && (
                    <button
                      type="button"
                      className="btn btn-stop"
                      disabled={busy || !status.available}
                      onClick={() =>
                        void remove(item.host, item.display_host, "operator")
                      }
                      data-forge-host-delete-operator={item.host}
                    >
                      clear operator token
                    </button>
                  )}
                </div>
              </div>
              {isEditing && (
                <form
                  className="harness-reauth-panel"
                  data-forge-inline-editor={item.host}
                  onSubmit={(e) => {
                    e.preventDefault();
                    void saveHostToken(item.display_host, inlineToken, true);
                  }}
                >
                  <div className="harness-reauth-head">
                    <span className="meta mono">
                      {item.stored ? "Update" : "Set"} token for{" "}
                      {item.display_host}
                    </span>
                  </div>
                  <div className="harness-reauth-input-row">
                    <input
                      className="input mono"
                      style={{ flex: 1, minWidth: 220 }}
                      type="password"
                      autoComplete="off"
                      autoFocus
                      value={inlineToken}
                      placeholder="paste Gitea personal access token (repo write scope)"
                      disabled={busy}
                      data-forge-inline-token-input={item.host}
                      onChange={(e) => setInlineToken(e.target.value)}
                    />
                    <button
                      type="submit"
                      className="btn btn-primary"
                      disabled={busy || inlineToken.trim() === ""}
                      data-forge-inline-save={item.host}
                    >
                      {busy ? "saving…" : "save token"}
                    </button>
                  </div>
                </form>
              )}
              {editingOperatorHost === item.host && (
                <form
                  className="harness-reauth-panel"
                  data-forge-inline-editor-operator={item.host}
                  onSubmit={(e) => {
                    e.preventDefault();
                    void saveHostToken(
                      item.display_host,
                      operatorToken,
                      true,
                      "operator",
                    );
                  }}
                >
                  <div className="harness-reauth-head">
                    <span className="meta mono">
                      Operator merge token (optional) for {item.display_host}
                    </span>
                  </div>
                  <div className="meta" style={{ marginBottom: 6 }}>
                    Used only when you click Merge/Review in the UI; never
                    exposed to agents or git push.
                  </div>
                  <div className="harness-reauth-input-row">
                    <input
                      className="input mono"
                      style={{ flex: 1, minWidth: 220 }}
                      type="password"
                      autoComplete="off"
                      autoFocus
                      value={operatorToken}
                      placeholder="paste your personal token (repo write scope)"
                      disabled={busy}
                      data-forge-inline-operator-token-input={item.host}
                      onChange={(e) => setOperatorToken(e.target.value)}
                    />
                    <button
                      type="submit"
                      className="btn btn-primary"
                      disabled={busy || operatorToken.trim() === ""}
                      data-forge-inline-operator-save={item.host}
                    >
                      {busy ? "saving…" : "save operator token"}
                    </button>
                  </div>
                </form>
              )}
            </div>
          </div>
        );
      })}
      <form
        className="form"
        style={{ marginTop: 12 }}
        onSubmit={(e) => {
          e.preventDefault();
          void saveHostToken(host, token, false);
        }}
        data-forge-credential-form
      >
        <div className="label">Add another forge host</div>
        <div className="field">
          <label className="meta">forge host or repo URL</label>
          <input
            className="input mono"
            value={host}
            placeholder="forge.example.org"
            disabled={busy || status?.available === false}
            data-forge-host-input
            onChange={(e) => setHost(e.target.value)}
          />
        </div>
        <div className="field">
          <label className="meta">personal access token (write-only)</label>
          <input
            className="input mono"
            type="password"
            autoComplete="off"
            value={token}
            placeholder="paste Gitea token with repo write scope"
            disabled={busy || status?.available === false}
            data-forge-token-input
            onChange={(e) => setToken(e.target.value)}
          />
        </div>
        <div className="btn-row">
          <button
            type="submit"
            className="btn btn-primary"
            disabled={
              busy ||
              status?.available === false ||
              host.trim() === "" ||
              token.trim() === ""
            }
            data-forge-credential-save
          >
            {busy ? "saving…" : "save token"}
          </button>
          {(host !== "" || token !== "") && (
            <button
              type="button"
              className="btn"
              disabled={busy}
              onClick={() => {
                setHost("");
                setToken("");
              }}
            >
              clear
            </button>
          )}
        </div>
      </form>
    </div>
  );
}

export function formatEndpointModelsStatus(ep: InferenceEndpoint): {
  text: string;
  emptyProbed: boolean;
} {
  const models = (ep.models ?? []).filter(
    (m) => typeof m === "string" && m.trim().length > 0,
  );
  if (models.length > 0) {
    return { text: models.join(", "), emptyProbed: false };
  }
  if (ep.probed_at) {
    return {
      text: "Connected, but 0 models found. Pull a model (e.g. ollama pull ...) or verify your API key permissions.",
      emptyProbed: true,
    };
  }
  return { text: "models not probed", emptyProbed: false };
}

// The connected-inference-endpoints section (Task 9.4): server-side CRUD
// over /api/v1/endpoints (no bridge — it works in a plain browser too).
// The API key is written only to the OS keychain: the form shows whether a
// key is stored, never the key. Each row carries the picker's last-known
// model probe; an unreachable endpoint is loud in its probe line (crit —
// the machine's fault, not the operator's), and the others still list.
export function EndpointsSection({
  onOpenProviderWizard,
  refreshSignal = 0,
}: {
  onOpenProviderWizard?: () => void;
  refreshSignal?: number;
} = {}) {
  const [endpoints, setEndpoints] = useState<InferenceEndpoint[] | null>(null);
  const [error, setError] = useState<string | null>(null);
  // editing is the id of the endpoint being edited, or null when adding.
  const [editing, setEditing] = useState<string | null>(null);
  const [form, setForm] = useState({ name: "", url: "", key: "" });
  // P2 #20 declutter: with at least one endpoint already configured the
  // inline create/edit form stays collapsed until "+ new endpoint" (or an
  // edit) is clicked, so the list leads. Zero endpoints keeps it expanded —
  // first-time setup stays zero-friction.
  const [formOpen, setFormOpen] = useState(false);

  const refresh = useCallback(async (): Promise<void> => {
    try {
      setEndpoints(await api.listEndpoints());
    } catch (e) {
      setError(e instanceof Error ? e.message : String(e));
    }
  }, []);

  useEffect(() => {
    void refresh();
  }, [refresh, refreshSignal]);

  const resetForm = (): void => {
    setEditing(null);
    setForm({ name: "", url: "", key: "" });
    setError(null);
  };

  const startAdd = (): void => {
    resetForm();
    setFormOpen(true);
  };

  const cancelForm = (): void => {
    resetForm();
    setFormOpen(false);
  };

  const startEdit = (ep: InferenceEndpoint): void => {
    setEditing(ep.id);
    setForm({ name: ep.name, url: ep.base_url, key: "" });
    setError(null);
    setFormOpen(true);
  };

  const submit = async (): Promise<void> => {
    try {
      if (editing) {
        await api.updateEndpoint(editing, {
          name: form.name,
          base_url: form.url,
          ...(form.key ? { api_key: form.key } : {}),
        });
      } else {
        await api.createEndpoint({
          name: form.name,
          base_url: form.url,
          ...(form.key ? { api_key: form.key } : {}),
        });
      }
      setEditing(null);
      setForm({ name: "", url: "", key: "" });
      setFormOpen(false);
      await refresh();
    } catch (e) {
      setError(e instanceof Error ? e.message : String(e));
    }
  };

  const clearKey = async (id: string): Promise<void> => {
    try {
      await api.updateEndpoint(id, { api_key: "" });
      await refresh();
    } catch (e) {
      setError(e instanceof Error ? e.message : String(e));
    }
  };

  const remove = async (id: string): Promise<void> => {
    try {
      await api.archiveEndpoint(id);
      if (editing === id) cancelForm();
      await refresh();
    } catch (e) {
      setError(e instanceof Error ? e.message : String(e));
    }
  };

  const probe = async (id: string): Promise<void> => {
    try {
      await api.refreshEndpointModels(id);
      setError(null);
    } catch (e) {
      setError(e instanceof Error ? e.message : String(e));
    }
    await refresh();
  };

  const editingEp = endpoints?.find((e) => e.id === editing);
  const hasEndpoints = (endpoints?.length ?? 0) > 0;
  const showForm = formOpen || !hasEndpoints;

  return (
    <div className="card" data-endpoint-section>
      <div className="view-sub">
        <div className="label">Connected endpoints</div>
        <div className="btn-row" style={{ marginLeft: "auto" }}>
          {onOpenProviderWizard && (
            <button
              type="button"
              className="btn"
              data-open-provider-wizard
              onClick={onOpenProviderWizard}
            >
              Add AI Providers (Guided Setup)
            </button>
          )}
          <button
            type="button"
            className="btn btn-ghost"
            data-endpoint-new
            onClick={startAdd}
          >
            + new endpoint
          </button>
        </div>
      </div>
      <div className="section-desc">
        The model sources this server runs turns against. A LiteLLM base
        (http://host:4000/v1) lists its roles as lanes in the composer. API
        keys live in the OS keychain; only their references are shown here.
      </div>

      {error && <div className="banner" data-endpoint-error>{error}</div>}

      {endpoints === null && <div className="meta">loading…</div>}
      {endpoints !== null && endpoints.length === 0 && (
        <div className="meta">no endpoints yet</div>
      )}
      {endpoints?.map((ep) => {
        const modelStatus = formatEndpointModelsStatus(ep);
        return (
        <div key={ep.id} className="profile-row" data-endpoint-row={ep.id}>
          <div className="grow">
            <div className="project-name">
              {ep.name}
              <span className="chip">{ep.auth_ref === "none" ? "no key" : "key stored"}</span>
            </div>
            <div className="meta mono">{ep.base_url}</div>
            {ep.probe_error ? (
              <div className="meta mono probe-error" data-probe-error>
                {ep.probe_error}
              </div>
            ) : (
              <div
                className={
                  modelStatus.emptyProbed
                    ? "meta endpoint-empty-models"
                    : "meta mono"
                }
                data-endpoint-models
                data-endpoint-empty-models={
                  modelStatus.emptyProbed ? "true" : undefined
                }
              >
                {modelStatus.text}
              </div>
            )}
          </div>
          <div className="btn-row">
            <button className="btn" onClick={() => void probe(ep.id)} data-endpoint-refresh={ep.id}>
              refresh models
            </button>
            <button className="btn" onClick={() => startEdit(ep)} data-endpoint-edit={ep.id}>
              edit
            </button>
            {ep.auth_ref !== "none" && (
              <button className="btn" onClick={() => void clearKey(ep.id)} data-endpoint-clear-key={ep.id}>
                clear key
              </button>
            )}
            <button className="btn btn-stop" onClick={() => void remove(ep.id)} data-endpoint-remove={ep.id}>
              delete
            </button>
          </div>
        </div>
        );
      })}

      {showForm && (
        <>
          <div className="label">
            {editing ? `Edit "${editingEp?.name ?? editing}"` : "Add endpoint"}
          </div>
          <div className="form" data-endpoint-form>
        <div className="field">
          <label className="meta">name</label>
          <input
            className="input"
            value={form.name}
            data-endpoint-name
            onChange={(e) => setForm({ ...form, name: e.target.value })}
          />
        </div>
        <div className="field">
          <label className="meta">base url</label>
          <input
            className="input mono"
            value={form.url}
            data-endpoint-url
            placeholder="http://host:4000/v1"
            onChange={(e) => setForm({ ...form, url: e.target.value })}
          />
        </div>
        <div className="field">
          <label className="meta">
            api key {editing ? "(leave blank to keep the current one)" : "(optional)"}
          </label>
          <input
            className="input mono"
            type="password"
            value={form.key}
            data-endpoint-key
            onChange={(e) => setForm({ ...form, key: e.target.value })}
          />
        </div>
        <div className="btn-row">
          <button className="btn btn-primary" onClick={() => void submit()} data-endpoint-save>
            {editing ? "save" : "add"}
          </button>
          <button
            type="button"
            className="btn"
            data-endpoint-cancel
            onClick={cancelForm}
          >
            cancel
          </button>
        </div>
          </div>
        </>
      )}
    </div>
  );
}

// The MCP-servers section (Task 9.9): server-side CRUD over
// /api/v1/mcp-servers (no bridge — it works in a plain browser too). The
// transport picks the field (http → url, stdio → command); allow_unmanaged
// gates the free tier. The "test" action runs discovery now and is loud on an
// unreachable server (the 502's error renders in the row's probe line).
export function McpServersSection() {
  const [servers, setServers] = useState<McpServer[] | null>(null);
  const [error, setError] = useState<string | null>(null);
  // editing is the id of the server being edited, or null when adding.
  const [editing, setEditing] = useState<string | null>(null);
  const [form, setForm] = useState({
    name: "",
    transport: "http" as "http" | "stdio",
    url: "",
    command: "",
    allow_unmanaged: false,
  });
  // The last probe answer for one server: the tool list, or the loud error.
  const [probe, setProbe] = useState<{ id: string; tools: string[] | null; error: string | null } | null>(null);

  const refresh = useCallback(async (): Promise<void> => {
    try {
      setServers(await api.listMcpServers());
    } catch (e) {
      setError(e instanceof Error ? e.message : String(e));
    }
  }, []);

  useEffect(() => {
    void refresh();
  }, [refresh]);

  const startAdd = (): void => {
    setEditing(null);
    setForm({ name: "", transport: "http", url: "", command: "", allow_unmanaged: false });
    setError(null);
  };

  const startEdit = (s: McpServer): void => {
    setEditing(s.id);
    setForm({
      name: s.name,
      transport: s.transport,
      url: s.url ?? "",
      command: s.command ?? "",
      allow_unmanaged: s.allow_unmanaged,
    });
    setError(null);
  };

  const submit = async (): Promise<void> => {
    try {
      const args = {
        name: form.name,
        transport: form.transport,
        ...(form.transport === "http" ? { url: form.url } : { command: form.command }),
        allow_unmanaged: form.allow_unmanaged,
      };
      if (editing) {
        await api.updateMcpServer(editing, args);
      } else {
        await api.createMcpServer(args);
      }
      setEditing(null);
      setForm({ name: "", transport: "http", url: "", command: "", allow_unmanaged: false });
      setProbe(null);
      await refresh();
    } catch (e) {
      setError(e instanceof Error ? e.message : String(e));
    }
  };

  const remove = async (id: string): Promise<void> => {
    try {
      await api.archiveMcpServer(id);
      if (editing === id) startAdd();
      await refresh();
    } catch (e) {
      setError(e instanceof Error ? e.message : String(e));
    }
  };

  const test = async (id: string): Promise<void> => {
    try {
      const res = await api.probeMcpServer(id);
      setProbe({ id, tools: res.tools.map((t) => t.name), error: null });
      setError(null);
    } catch (e) {
      setProbe({ id, tools: null, error: e instanceof Error ? e.message : String(e) });
    }
  };

  const editingSrv = servers?.find((s) => s.id === editing);

  return (
    <>
    <div className="card" data-mcp-section>
      <div className="view-sub">
        <div className="label">MCP servers</div>
        <button
          className="btn btn-ghost"
          style={{ marginLeft: "auto" }}
          onClick={startAdd}
        >
          + new server
        </button>
      </div>

      {error && <div className="banner" data-mcp-error>{error}</div>}

      {servers === null && <div className="meta">loading…</div>}
      {servers !== null && servers.length === 0 && (
        <div className="meta">no MCP servers yet</div>
      )}
      {servers?.map((s) => (
        <div key={s.id} className="profile-row" data-mcp-row={s.id}>
          <div className="grow">
            <div className="project-name">
              {s.name}
              <span className="chip">{s.transport}</span>
              {s.allow_unmanaged && <span className="chip">unmanaged-free</span>}
            </div>
            <div className="meta mono">{s.transport === "http" ? s.url : s.command}</div>
            {probe?.id === s.id &&
              (probe.error ? (
                <div className="meta mono probe-error" data-mcp-probe-error>
                  {probe.error}
                </div>
              ) : (
                <div className="meta mono" data-mcp-probe-tools>
                  {probe.tools && probe.tools.length > 0
                    ? probe.tools.join(", ")
                    : "no tools"}
                </div>
              ))}
          </div>
          <div className="btn-row">
            <button className="btn" onClick={() => void test(s.id)} data-mcp-test={s.id}>
              test
            </button>
            <button className="btn" onClick={() => startEdit(s)} data-mcp-edit={s.id}>
              edit
            </button>
            <button className="btn btn-stop" onClick={() => void remove(s.id)} data-mcp-remove={s.id}>
              delete
            </button>
          </div>
        </div>
      ))}

      <div className="label">
        {editing ? `Edit "${editingSrv?.name ?? editing}"` : "Add MCP server"}
      </div>
      <div className="form" data-mcp-form>
        <div className="field">
          <label className="meta">name</label>
          <input
            className="input"
            value={form.name}
            data-mcp-name
            onChange={(e) => setForm({ ...form, name: e.target.value })}
          />
        </div>
        <div className="field">
          <label className="meta">transport</label>
          <select
            className="input"
            value={form.transport}
            data-mcp-transport
            onChange={(e) =>
              setForm({ ...form, transport: e.target.value as "http" | "stdio" })
            }
          >
            <option value="http">http</option>
            <option value="stdio">stdio</option>
          </select>
        </div>
        {form.transport === "http" ? (
          <div className="field">
            <label className="meta">url</label>
            <input
              className="input mono"
              value={form.url}
              data-mcp-url
              placeholder="http://host:8080/mcp"
              onChange={(e) => setForm({ ...form, url: e.target.value })}
            />
          </div>
        ) : (
          <div className="field">
            <label className="meta">command</label>
            <input
              className="input mono"
              value={form.command}
              data-mcp-command
              placeholder="npx -y some-mcp-server"
              onChange={(e) => setForm({ ...form, command: e.target.value })}
            />
          </div>
        )}
        <div className="field">
          <label className="meta">
            <input
              type="checkbox"
              checked={form.allow_unmanaged}
              data-mcp-allow-unmanaged
              onChange={(e) => setForm({ ...form, allow_unmanaged: e.target.checked })}
            />{" "}
            allow unmanaged (free tier: runs without a hold in unmanaged mode)
          </label>
        </div>
        <div className="btn-row">
          <button className="btn btn-primary" onClick={() => void submit()} data-mcp-save>
            {editing ? "save" : "add"}
          </button>
          <button className="btn" onClick={startAdd}>
            cancel
          </button>
        </div>
      </div>
    </div>
      {/* Wave A4: the one-click MCP catalog lives with the MCP section; the
          feedback link is the settings footer. Wave 3.9 (Track D1): the
          Phone Pairing card moved to Account & Security. */}
      <McpCatalogCard />
      <FeedbackFooter />
    </>
  );
}

// --- Tier 1 opt-in release updates ------------------------------------------
// GET /api/updates/status is cached state: reading it NEVER triggers an
// outbound request. The only server-side HTTP calls are the explicit
// "Check now" click (POST /api/updates/check) and the opt-in 12-hour ticker,
// which runs only while opt_in is true (server: cmd/workbench-server/updates.go).

export interface UpdatesClient {
  getStatus(): Promise<UpdateStatus>;
  setPrefs(optIn: boolean): Promise<UpdatePrefsResponse>;
  check(): Promise<UpdateStatus>;
  apply(): Promise<UpdateApplyResult>;
}

export const defaultUpdatesClient: UpdatesClient = {
  getStatus: () => apiUpdates.getStatus(),
  setPrefs: (optIn) => apiUpdates.setPrefs(optIn),
  check: () => apiUpdates.check(),
  apply: () => apiUpdates.apply(),
};

function formatLastChecked(iso: string): string {
  if (!iso) return "";
  const d = new Date(iso);
  if (Number.isNaN(d.getTime())) return iso;
  return d.toLocaleString();
}

export function UpdatesSection({
  client = defaultUpdatesClient,
  onAvailableChange,
}: {
  client?: UpdatesClient;
  // Tier 1 UI: notify the host (App top bar) when update_available flips,
  // so the subtle "Update available" chip can appear/disappear with it.
  onAvailableChange?: (available: boolean) => void;
}) {
  const [status, setStatus] = useState<UpdateStatus | null>(null);
  const [loadError, setLoadError] = useState<string | null>(null);
  const [busy, setBusy] = useState<"" | "check" | "apply" | "prefs">("");
  const [actionError, setActionError] = useState<string | null>(null);
  const [confirming, setConfirming] = useState(false);
  const [applyResult, setApplyResult] = useState<UpdateApplyResult | null>(
    null,
  );
  const [copiedCmd, setCopiedCmd] = useState<"" | "docker" | "msi">("");

  useEffect(() => {
    let cancelled = false;
    client
      .getStatus()
      .then((st) => {
        if (!cancelled) setStatus(st);
      })
      .catch((e) => {
        if (!cancelled)
          setLoadError(e instanceof Error ? e.message : String(e));
      });
    return () => {
      cancelled = true;
    };
  }, [client]);

  useEffect(() => {
    if (status) {
      onAvailableChange?.(Boolean(status.update_available));
    }
  }, [status, onAvailableChange]);

  const toggleOptIn = async (): Promise<void> => {
    if (!status || busy) return;
    setBusy("prefs");
    setActionError(null);
    try {
      const next = !status.opt_in;
      const res = await client.setPrefs(next);
      setStatus({ ...status, opt_in: res.opt_in });
    } catch (e) {
      setActionError(e instanceof Error ? e.message : String(e));
    } finally {
      setBusy("");
    }
  };

  const checkNow = async (): Promise<void> => {
    if (busy) return;
    setBusy("check");
    setActionError(null);
    try {
      setStatus(await client.check());
    } catch (e) {
      setActionError(e instanceof Error ? e.message : String(e));
    } finally {
      setBusy("");
    }
  };

  const apply = async (): Promise<void> => {
    if (!status || busy) return;
    setBusy("apply");
    setActionError(null);
    setConfirming(false);
    try {
      const res = await client.apply();
      setApplyResult(res);
      setStatus(await client.getStatus().catch(() => status));
    } catch (e) {
      // ApiError carries the HTTP status: 409 = the idle gate said no.
      const msg = e instanceof Error ? e.message : String(e);
      const status409 = (e as { status?: number } | null)?.status === 409;
      setActionError(
        status409
          ? `Server is busy — ${msg}. Wait for running work to finish, then try again.`
          : msg,
      );
    } finally {
      setBusy("");
    }
  };

  const copyCommand = (kind: "docker" | "msi", cmd: string): void => {
    if (!cmd) return;
    void writeClipboard(cmd).then(() => {
      setCopiedCmd(kind);
      setTimeout(() => setCopiedCmd(""), 1500);
    });
  };

  const platformLabel = status ? `${status.platform} · ${status.arch}` : "";

  return (
    <div className="card" data-updates-section>
      <div className="view-sub">
        <div className="label">Updates</div>
      </div>
      <div className="section-desc" data-updates-privacy>
        Off by default — zero phone-home unless you enable checks or click Check
        now.
      </div>
      {loadError && (
        <div className="section-desc" data-updates-error>
          Failed to load update status: {loadError}
        </div>
      )}
      {!status && !loadError && (
        <div className="section-desc">Checking local update status…</div>
      )}
      {status && (
        <>
          <div className="section-desc" data-updates-readout>
            Current version <strong>{status.current_version}</strong>
            {platformLabel ? ` on ${platformLabel}` : ""}
            {status.in_docker ? " (Docker)" : ""}
          </div>

          <label className="updates-optin-row" data-updates-optin-row>
            <input
              type="checkbox"
              data-updates-optin
              checked={status.opt_in}
              disabled={busy !== ""}
              onChange={() => void toggleOptIn()}
            />
            <span>Check for updates automatically (every 12 hours)</span>
          </label>

          <div className="btn-row">
            <button
              type="button"
              className="btn btn-ghost"
              data-updates-check
              disabled={busy !== "" || status.checking}
              onClick={() => void checkNow()}
            >
              {busy === "check" || status.checking ? "Checking…" : "Check now"}
            </button>
            {status.last_checked_at && (
              <span className="section-desc" data-updates-last-checked>
                Last checked {formatLastChecked(status.last_checked_at)}
              </span>
            )}
          </div>

          {status.error && (
            <div className="section-desc" data-updates-check-error>
              Check failed: {status.error}
            </div>
          )}
          {!status.error &&
            status.last_checked_at &&
            !status.update_available && (
              <div className="section-desc" data-updates-up-to-date>
                You are on the latest release.
              </div>
            )}

          {status.update_available && (
            <div className="card updates-available-card" data-updates-available>
              <div className="view-sub">
                <span className="label">Update available</span>
                <span
                  className="updates-version-pill"
                  data-updates-version-pill
                >
                  {status.latest_version}
                </span>
              </div>
              {status.release_notes && (
                <div className="section-desc" data-updates-release-notes>
                  {status.release_notes.slice(0, 600)}
                </div>
              )}
              {safeHttpUrl(status.release_url) && (
                <div className="btn-row">
                  <a
                    className="meta"
                    href={safeHttpUrl(status.release_url)!}
                    target="_blank"
                    rel="noopener noreferrer"
                    data-updates-release-link
                  >
                    View release on GitHub
                  </a>
                </div>
              )}
              {status.in_docker ? (
                <div className="updates-docker-row" data-updates-docker>
                  <div className="section-desc">
                    Docker updates are applied with compose (no in-place swap):
                  </div>
                  <code className="mono" data-updates-docker-command>
                    {status.docker_command}
                  </code>
                  <button
                    type="button"
                    className="btn btn-quiet"
                    data-updates-docker-copy
                    onClick={() => copyCommand("docker", status.docker_command)}
                  >
                    {copiedCmd === "docker" ? "Copied" : "Copy command"}
                  </button>
                </div>
              ) : (
                <div className="btn-row">
                  {!confirming ? (
                    <button
                      type="button"
                      className="btn btn-primary"
                      data-updates-apply
                      disabled={busy !== "" || !status.can_apply}
                      title={
                        status.can_apply
                          ? undefined
                          : "Not available right now (server busy or platform unsupported)"
                      }
                      onClick={() => setConfirming(true)}
                    >
                      Back up &amp; Install Update
                    </button>
                  ) : (
                    <>
                      <button
                        type="button"
                        className="btn btn-primary"
                        data-updates-apply-confirm
                        disabled={busy !== ""}
                        onClick={() => void apply()}
                      >
                        {busy === "apply"
                          ? "Backing up & installing…"
                          : "Confirm: back up database, verify SHA-256, install"}
                      </button>
                      <button
                        type="button"
                        className="btn"
                        data-updates-apply-cancel
                        disabled={busy !== ""}
                        onClick={() => setConfirming(false)}
                      >
                        Cancel
                      </button>
                    </>
                  )}
                </div>
              )}
              {applyResult?.ok && (
                <div className="section-desc" data-updates-apply-result>
                  <div>{applyResult.message ?? "Update applied."}</div>
                  {applyResult.staged_msi && (
                    <div className="meta mono" data-updates-staged-msi>
                      Staged installer: {applyResult.staged_msi}
                    </div>
                  )}
                  {applyResult.msiexec_command && (
                    <div className="updates-docker-row" data-updates-msi-row>
                      <code className="mono" data-updates-msiexec-command>
                        {applyResult.msiexec_command}
                      </code>
                      <button
                        type="button"
                        className="btn btn-quiet"
                        data-updates-msi-copy
                        onClick={() =>
                          copyCommand("msi", applyResult.msiexec_command!)
                        }
                      >
                        {copiedCmd === "msi" ? "Copied" : "Copy command"}
                      </button>
                    </div>
                  )}
                </div>
              )}
            </div>
          )}

          {actionError && (
            <div className="section-desc" data-updates-action-error>
              {actionError}
            </div>
          )}
        </>
      )}
    </div>
  );
}
