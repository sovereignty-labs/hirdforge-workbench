import { useState, type FormEvent } from "react";
import { api, type SetupStatus } from "../api";
import "./SignInView.css";

const TOTP_MENTION_RE = /\b(totp|authenticator|2fa|two[- ]?factor)\b/i;

export function isTotpRequiredError(err: unknown): boolean {
  const msg = err instanceof Error ? err.message : String(err ?? "");
  return TOTP_MENTION_RE.test(msg);
}

export interface SignInViewProps {
  setupStatus: SetupStatus | null;
  banner: string | null;
  signInToken: string;
  onChangeSignInToken: (value: string) => void;
  signInBusy: boolean;
  onSubmitToken: (ev: FormEvent) => void;
  onSignedIn: (user?: { username?: string; role?: string }) => void | Promise<void>;
  initialTotpRequired?: boolean;
}

export function SignInView({
  setupStatus,
  banner,
  signInToken,
  onChangeSignInToken,
  signInBusy,
  onSubmitToken,
  onSignedIn,
  initialTotpRequired = false,
}: SignInViewProps) {
  const multiUserOrOidc = Boolean(
    setupStatus?.multi_user_enabled || setupStatus?.oidc_configured,
  );

  const [username, setUsername] = useState("");
  const [password, setPassword] = useState("");
  const [totp, setTotp] = useState("");
  const [totpRequired, setTotpRequired] = useState(initialTotpRequired);
  const [localBusy, setLocalBusy] = useState(false);
  const [localError, setLocalError] = useState<string | null>(null);

  if (!multiUserOrOidc) {
    return (
      <form className="sign-in" data-sign-in onSubmit={onSubmitToken}>
        <p>
          This server runs elsewhere. Enter its access token once. This browser
          keeps a cookie for 30 days. The token is not stored in the page.
        </p>
        <label className="field">
          access token
          <input
            className="input"
            type="password"
            name="token"
            autoComplete="current-password"
            autoFocus
            data-sign-in-token
            value={signInToken}
            onChange={(ev) => onChangeSignInToken(ev.target.value)}
          />
        </label>
        {banner !== null && <div className="banner">{banner}</div>}
        <button
          className="btn btn-primary"
          type="submit"
          disabled={signInBusy || signInToken.length === 0}
        >
          {signInBusy ? "checking…" : "continue"}
        </button>
      </form>
    );
  }

  const submitLocalLogin = (ev: FormEvent): void => {
    ev.preventDefault();
    if (localBusy) return;
    setLocalBusy(true);
    setLocalError(null);
    void (async () => {
      try {
        const res = await api.login({
          username: username.trim(),
          password,
          ...(totp.trim() ? { totp: totp.trim() } : {}),
        });
        if (res?.totp_required) {
          setTotpRequired(true);
          setLocalError("Enter your 6-digit authenticator code to continue.");
          return;
        }
        setPassword("");
        setTotp("");
        await onSignedIn(
          res?.username || res?.role
            ? { username: res.username, role: res.role }
            : undefined,
        );
      } catch (e) {
        if (isTotpRequiredError(e)) {
          setTotpRequired(true);
        }
        setLocalError(e instanceof Error ? e.message : String(e));
      } finally {
        setLocalBusy(false);
      }
    })();
  };

  const displayError = localError ?? banner;

  return (
    <div className="sign-in sign-in-card card" data-sign-in data-sign-in-multiuser>
      <div className="sign-in-brand">
        <h1 className="sign-in-title">Hirdforge Workbench</h1>
        <div className="sign-in-subtitle">
          Sign in to access your projects, terminals, and AI coding agents.
        </div>
      </div>

      {setupStatus?.oidc_configured && (
        <a
          className="btn btn-primary sign-in-sso-btn"
          href="/api/v1/auth/oidc/start"
          data-sign-in-sso
        >
          Sign in with SSO
        </a>
      )}

      {setupStatus?.oidc_configured && (
        <div className="sign-in-divider" aria-hidden="true">
          or sign in with password
        </div>
      )}

      <form className="form" data-sign-in-form onSubmit={submitLocalLogin}>
        <label className="field">
          <span className="meta">Username</span>
          <input
            className="input"
            type="text"
            name="username"
            autoComplete="username"
            autoFocus={!setupStatus?.oidc_configured}
            data-sign-in-username
            value={username}
            onChange={(ev) => setUsername(ev.target.value)}
          />
        </label>

        <label className="field">
          <span className="meta">Password</span>
          <input
            className="input"
            type="password"
            name="password"
            autoComplete="current-password"
            data-sign-in-password
            value={password}
            onChange={(ev) => setPassword(ev.target.value)}
          />
        </label>

        {totpRequired ? (
          <div className="sign-in-totp-box" data-sign-in-totp-box>
            <label className="field">
              <span className="meta">Authenticator Code (TOTP)</span>
              <input
                className="input mono"
                type="text"
                inputMode="numeric"
                autoComplete="one-time-code"
                placeholder="123456"
                maxLength={12}
                autoFocus
                data-sign-in-totp
                value={totp}
                onChange={(ev) => setTotp(ev.target.value)}
              />
            </label>
            <div className="meta">
              Enter the 6-digit code from your authenticator app.
            </div>
          </div>
        ) : (
          setupStatus?.totp_available && (
            <button
              type="button"
              className="btn-ghost sign-in-2fa-toggle"
              data-sign-in-show-totp
              onClick={() => setTotpRequired(true)}
            >
              Have a 2FA authenticator code?
            </button>
          )
        )}

        {displayError !== null && (
          <div className="banner" data-sign-in-error>
            {displayError}
          </div>
        )}

        <button
          className={
            "btn sign-in-submit" +
            (setupStatus?.oidc_configured ? "" : " btn-primary")
          }
          type="submit"
          data-sign-in-local
          disabled={
            localBusy ||
            username.trim().length === 0 ||
            password.length === 0 ||
            (totpRequired && totp.trim().length === 0)
          }
        >
          {localBusy
            ? "Signing in…"
            : totpRequired
              ? "Verify & Sign in"
              : "Sign in"}
        </button>
      </form>

      <details className="sign-in-token-disclosure" data-sign-in-token-fallback>
        <summary>Use access token instead</summary>
        <form className="sign-in-token-form" onSubmit={onSubmitToken}>
          <label className="field">
            <span className="meta">Access token</span>
            <input
              className="input"
              type="password"
              name="token"
              autoComplete="current-password"
              data-sign-in-token
              value={signInToken}
              onChange={(ev) => onChangeSignInToken(ev.target.value)}
            />
          </label>
          <button
            className="btn"
            type="submit"
            disabled={signInBusy || signInToken.length === 0}
          >
            {signInBusy ? "checking…" : "continue with token"}
          </button>
        </form>
      </details>
    </div>
  );
}
