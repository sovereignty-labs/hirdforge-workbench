import { useCallback, useEffect, useId, useRef, useState } from "react";
import { safeHttpUrl, api, type HarnessAuthSession, type HarnessInfo } from "./api";
import { writeClipboard } from "./clipboard";

interface HarnessReauthPanelProps {
  harness: HarnessInfo;
  onCompleted: () => void;
  onClose: () => void;
  onReturnToChat?: () => void;
}

export function HarnessReauthPanel({
  harness,
  onCompleted,
  onClose,
  onReturnToChat,
}: HarnessReauthPanelProps) {
  if (harness.reauth_mode === "cli") {
    return (
      <div
        className="harness-reauth-panel"
        data-harness-reauth-panel={harness.id}
        data-harness-reauth-cli={harness.id}
      >
        <div className="harness-reauth-head">
          <strong>Sign in to {harness.name} via CLI</strong>
        </div>
        <div className="meta">
          {harness.auth_hint ||
            `Authenticate ${harness.name} from a terminal on this machine, then click refresh.`}
        </div>
        <div className="harness-reauth-actions">
          <button
            type="button"
            className="btn btn-ghost"
            onClick={onClose}
            data-harness-reauth-cancel={harness.id}
          >
            close
          </button>
        </div>
      </div>
    );
  }
  if (harness.reauth_mode === "api_key") {
    return (
      <OpenCodeAuthPanel
        harness={harness}
        onCompleted={onCompleted}
        onClose={onClose}
        onReturnToChat={onReturnToChat}
      />
    );
  }
  return (
    <OAuthReauthPanel
      harness={harness}
      onCompleted={onCompleted}
      onClose={onClose}
      onReturnToChat={onReturnToChat}
    />
  );
}

function OAuthReauthPanel({
  harness,
  onCompleted,
  onClose,
  onReturnToChat,
}: HarnessReauthPanelProps) {
  const [session, setSession] = useState<HarnessAuthSession | null>(null);
  const [busy, setBusy] = useState<"starting" | "completing" | null>("starting");
  const [error, setError] = useState<string | null>(null);
  const [callbackInput, setCallbackInput] = useState("");
  const [reveal, setReveal] = useState(false);
  const [copied, setCopied] = useState(false);
  const activeSessionRef = useRef<HarnessAuthSession | null>(null);
  const onCompletedRef = useRef(onCompleted);

  useEffect(() => {
    onCompletedRef.current = onCompleted;
  }, [onCompleted]);

  useEffect(() => {
    activeSessionRef.current = session;
  }, [session]);

  const startFlow = useCallback(async () => {
    setBusy("starting");
    setError(null);
    setCallbackInput("");
    try {
      const s = await api.startHarnessAuth(harness.id);
      setSession(s);
      if (s.status === "failed" && s.error) {
        setError(s.error);
      } else if (s.status === "completed") {
        onCompletedRef.current();
      }
    } catch (e) {
      setError(e instanceof Error ? e.message : String(e));
    } finally {
      setBusy(null);
    }
  }, [harness.id]);

  useEffect(() => {
    void startFlow();
    return () => {
      const cur = activeSessionRef.current;
      if (cur && (cur.status === "starting" || cur.status === "awaiting_callback")) {
        void api.cancelHarnessAuth(harness.id).catch(() => {});
      }
    };
  }, [harness.id, startFlow]);

  // Poll while the CLI is still emitting its OAuth URL.
  useEffect(() => {
    if (!session || session.status !== "starting") return;
    let alive = true;
    const timer = window.setInterval(() => {
      void api
        .harnessAuthStatus(harness.id, session.session_id)
        .then((next) => {
          if (!alive) return;
          setSession(next);
          if (next.status === "failed" && next.error) {
            setError(next.error);
          } else if (next.status === "completed") {
            onCompletedRef.current();
          }
        })
        .catch(() => {});
    }, 1000);
    return () => {
      alive = false;
      window.clearInterval(timer);
    };
  }, [harness.id, session]);

  const submitCallback = async () => {
    if (!session || !callbackInput.trim()) return;
    setBusy("completing");
    setError(null);
    try {
      const next = await api.completeHarnessAuth(
        harness.id,
        session.session_id,
        callbackInput.trim(),
      );
      setSession(next);
      if (next.status === "completed") {
        setCallbackInput("");
        onCompletedRef.current();
      } else if (next.status === "failed") {
        setError(next.error || "Sign-in failed. Click Restart to try again.");
      }
    } catch (e) {
      setError(e instanceof Error ? e.message : String(e));
    } finally {
      setBusy(null);
    }
  };

  const handleCancel = async () => {
    try {
      await api.cancelHarnessAuth(harness.id);
    } catch {
      // Ignore cancel errors on already-finished sessions.
    }
    setCallbackInput("");
    onClose();
  };

  const placeholder =
    harness.id === "claude-code"
      ? "Paste http://localhost:.../callback?code=... or authorization code"
      : "Paste authorization code or https://antigravity.google/oauth-callback?...";

  // Audit #2 P1: never render/copy a non-HTTP(S) URL (e.g. a compromised or
  // malformed backend response carrying `javascript:` / `data:`). Anything
  // that fails the safeHttpUrl guard degrades to "no link" — the user can
  // still paste the code manually below.
  const authUrl = safeHttpUrl(session?.auth_url ?? "") ?? "";
  const isCompleted = session?.status === "completed";

  return (
    <div
      className="harness-reauth-panel"
      data-harness-reauth-panel={harness.id}
    >
      <div className="harness-reauth-head">
        <strong>Sign in to {harness.name}</strong>
        <span className="meta">
          Persists on PVC ({harness.auth_storage || `harness-state/${harness.id}`})
        </span>
      </div>

      {busy === "starting" && !authUrl && (
        <div className="meta">Starting {harness.name} sign-in flow…</div>
      )}

      {isCompleted ? (
        <div className="harness-reauth-ok" data-harness-reauth-success={harness.id}>
          <span>
            Signed in. Live credentials are stored on the persistent PVC and will
            survive pod restarts.
          </span>
          <div className="harness-reauth-ok-actions">
            {onReturnToChat && (
              <button
                type="button"
                className="btn btn-primary"
                data-harness-reauth-return={harness.id}
                onClick={onReturnToChat}
              >
                Return to chat
              </button>
            )}
            <button type="button" className="btn btn-ghost" onClick={onClose}>
              done
            </button>
          </div>
        </div>
      ) : (
        <>
          {authUrl && (
            <div className="harness-reauth-step">
              <div className="harness-reauth-actions">
                <a
                  href={authUrl}
                  target="_blank"
                  rel="noopener noreferrer"
                  className="btn btn-primary"
                  data-harness-reauth-link={harness.id}
                >
                  Open {harness.name} sign-in ↗
                </a>
                <button
                  type="button"
                  className="btn btn-ghost"
                  onClick={() => {
                    void writeClipboard(authUrl);
                    setCopied(true);
                    window.setTimeout(() => setCopied(false), 1800);
                  }}
                >
                  {copied ? "copied" : "copy link"}
                </button>
              </div>
              {session?.hint && <div className="meta">{session.hint}</div>}
            </div>
          )}

          {error && (
            <div className="meta probe-error" data-harness-reauth-error={harness.id}>
              {error}
            </div>
          )}

          {session && session.status !== "failed" && session.status !== "cancelled" && (
            <form
              className="harness-reauth-form"
              autoComplete="off"
              onSubmit={(e) => {
                e.preventDefault();
                void submitCallback();
              }}
            >
              <div className="harness-reauth-input-row">
                <input
                  type="text"
                  className={"input mono grow" + (reveal ? "" : " secret-masked")}
                  name={`wb-opaque-${session.session_id}`}
                  value={callbackInput}
                  onChange={(e) => setCallbackInput(e.target.value)}
                  placeholder={placeholder}
                  autoComplete="off"
                  autoCorrect="off"
                  autoCapitalize="off"
                  spellCheck={false}
                  aria-autocomplete="none"
                  data-lpignore="true"
                  data-1p-ignore="true"
                  data-bwignore="true"
                  data-form-type="other"
                  disabled={busy !== null}
                  data-harness-reauth-input={harness.id}
                />
                <button
                  type="button"
                  className="btn btn-ghost"
                  onClick={() => setReveal((v) => !v)}
                >
                  {reveal ? "hide" : "show"}
                </button>
              </div>
              <div className="harness-reauth-actions">
                <button
                  type="submit"
                  className="btn btn-primary"
                  disabled={busy !== null || callbackInput.trim() === ""}
                  data-harness-reauth-submit={harness.id}
                >
                  {busy === "completing" ? "Completing…" : "Complete sign-in"}
                </button>
                <button
                  type="button"
                  className="btn btn-ghost"
                  disabled={busy !== null}
                  onClick={() => void startFlow()}
                >
                  restart
                </button>
                <button
                  type="button"
                  className="btn btn-ghost"
                  onClick={() => void handleCancel()}
                  data-harness-reauth-cancel={harness.id}
                >
                  cancel
                </button>
              </div>
            </form>
          )}

          {(!session || session.status === "failed" || session.status === "cancelled") && (
            <div className="harness-reauth-actions">
              <button
                type="button"
                className="btn btn-primary"
                disabled={busy !== null}
                onClick={() => void startFlow()}
              >
                Try again
              </button>
              <button
                type="button"
                className="btn btn-ghost"
                onClick={() => void handleCancel()}
              >
                close
              </button>
            </div>
          )}
        </>
      )}
    </div>
  );
}

function OpenCodeAuthPanel({
  harness,
  onCompleted,
  onClose,
  onReturnToChat,
}: HarnessReauthPanelProps) {
  const fieldId = useId();
  const [credential, setCredential] = useState("");
  const [integrationId, setIntegrationId] = useState("opencode");
  const [jsonMode, setJsonMode] = useState(false);
  const [reveal, setReveal] = useState(false);
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState<string | null>(null);
  const [success, setSuccess] = useState<string | null>(null);

  const submit = async () => {
    if (!credential.trim()) return;
    setBusy(true);
    setError(null);
    setSuccess(null);
    try {
      const res = await api.importHarnessAuth(
        harness.id,
        credential.trim(),
        integrationId.trim() || "opencode",
      );
      setCredential("");
      setSuccess(res.summary || "Credentials imported into PVC state DB.");
      onCompleted();
    } catch (e) {
      setError(e instanceof Error ? e.message : String(e));
    } finally {
      setBusy(false);
    }
  };

  return (
    <div
      className="harness-reauth-panel"
      data-harness-reauth-panel={harness.id}
    >
      <div className="harness-reauth-head">
        <strong>Configure {harness.name} credentials</strong>
        <span className="meta">
          Imports directly into PVC ({harness.auth_storage || "harness-state/opencode/data/opencode/opencode.db"})
        </span>
      </div>

      <div className="meta">
        Paste an OpenCode API key, or paste the JSON output from{" "}
        <code className="mono">opencode auth export --standalone</code>. Secrets
        are piped via stdin and never logged.
      </div>

      {success && (
        <div className="harness-reauth-ok" data-harness-reauth-success={harness.id}>
          <span>{success}</span>
          <div className="harness-reauth-ok-actions">
            {onReturnToChat && (
              <button
                type="button"
                className="btn btn-primary"
                data-harness-reauth-return={harness.id}
                onClick={onReturnToChat}
              >
                Return to chat
              </button>
            )}
            <button type="button" className="btn btn-ghost" onClick={onClose}>
              done
            </button>
          </div>
        </div>
      )}

      {error && (
        <div className="meta probe-error" data-harness-reauth-error={harness.id}>
          {error}
        </div>
      )}

      <form
        className="harness-reauth-form"
        autoComplete="off"
        onSubmit={(e) => {
          e.preventDefault();
          void submit();
        }}
      >
        <div className="harness-reauth-actions">
          <button
            type="button"
            className={`btn ${!jsonMode ? "btn-primary" : "btn-ghost"}`}
            onClick={() => setJsonMode(false)}
          >
            API key
          </button>
          <button
            type="button"
            className={`btn ${jsonMode ? "btn-primary" : "btn-ghost"}`}
            onClick={() => setJsonMode(true)}
          >
            auth export JSON
          </button>
        </div>

        {!jsonMode ? (
          <>
            <div className="harness-reauth-input-row">
              <input
                type="text"
                className={"input mono grow" + (reveal ? "" : " secret-masked")}
                name={`wb-opaque-${fieldId}`}
                value={credential}
                onChange={(e) => setCredential(e.target.value)}
                placeholder="Paste OpenCode API key (or JSON export)"
                autoComplete="off"
                autoCorrect="off"
                autoCapitalize="off"
                spellCheck={false}
                aria-autocomplete="none"
                data-lpignore="true"
                data-1p-ignore="true"
                data-bwignore="true"
                data-form-type="other"
                disabled={busy}
                data-harness-reauth-input={harness.id}
              />
              <button
                type="button"
                className="btn btn-ghost"
                onClick={() => setReveal((v) => !v)}
              >
                {reveal ? "hide" : "show"}
              </button>
            </div>
            <div className="harness-reauth-input-row">
              <label className="meta" htmlFor="opencode-integration-id">
                integration:
              </label>
              <input
                id="opencode-integration-id"
                type="text"
                className="input mono"
                style={{ width: "160px" }}
                value={integrationId}
                onChange={(e) => setIntegrationId(e.target.value)}
                placeholder="opencode"
                autoComplete="off"
                spellCheck={false}
                disabled={busy}
              />
              <span className="meta">
                (e.g. <code>opencode</code>, <code>opencode-go</code> — ignored when pasting JSON)
              </span>
            </div>
          </>
        ) : (
          <textarea
            className="input mono"
            name={`wb-opaque-json-${fieldId}`}
            rows={4}
            value={credential}
            onChange={(e) => setCredential(e.target.value)}
            placeholder='[{"id":"opencode","integrationID":"opencode","label":"...","active":true,"value":{"type":"key","key":"..."}}]'
            autoComplete="off"
            autoCorrect="off"
            autoCapitalize="off"
            spellCheck={false}
            aria-autocomplete="none"
            data-lpignore="true"
            data-1p-ignore="true"
            data-bwignore="true"
            data-form-type="other"
            disabled={busy}
            data-harness-reauth-input={harness.id}
          />
        )}

        <div className="harness-reauth-actions">
          <button
            type="submit"
            className="btn btn-primary"
            disabled={busy || credential.trim() === ""}
            data-harness-reauth-submit={harness.id}
          >
            {busy ? "Importing…" : "Save credentials"}
          </button>
          <button
            type="button"
            className="btn btn-ghost"
            onClick={() => {
              setCredential("");
              onClose();
            }}
            data-harness-reauth-cancel={harness.id}
          >
            cancel
          </button>
        </div>
      </form>
    </div>
  );
}
