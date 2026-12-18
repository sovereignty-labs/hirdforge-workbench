import { lazy, Suspense, useCallback, useEffect, useState } from "react";
import {
  api,
  type Profile,
  type Project,
  type SetupTailscale,
} from "./api";
import { projectDisplayName } from "./appShared";
import { PacksSection } from "./PacksPanel";
import { VoiceSettingsCard } from "./VoiceSettingsCard";
import {
  AccountSecuritySection,
  EndpointsSection,
  ForgeCredentialsSection,
  HarnessesSection,
  McpServersSection,
  UpdatesSection,
} from "./SettingsSections";
import { SettingsShell, type SettingsTabId } from "./SettingsStudio";

const AutomationsSection = lazy(() => import("./AutomationsSection"));

// The settings screen (Task 7.3): the client-side profile store. It talks to
// the main process only via the window.workbenchDesktop bridge (no direct
// keychain access from the renderer). The token is never shown or stored
// here — only the token_ref and the pin (server_id + tls_fingerprint).
export function SettingsView({
  initialReauthHarness = null,
  initialTab,
  returnThreadId = null,
  onAuthCompleted,
  onOpenProviderWizard,
  endpointsRefreshSignal = 0,
  accountSignedIn = false,
  accountAuthMode,
  onAccountSignedOut,
  setupTailscale = null,
  onUpdateAvailableChange,
}: {
  initialReauthHarness?: string | null;
  initialTab?: SettingsTabId;
  returnThreadId?: string | null;
  onAuthCompleted?: (harnessId: string) => void;
  onOpenProviderWizard?: () => void;
  endpointsRefreshSignal?: number;
  // Wave 3.7 QA (Track Q3): Sign out wiring from App — the Account &
  // Security section only renders when the SPA knows a cookie session
  // exists, and onSignedOut drops the UI back to SignInView.
  accountSignedIn?: boolean;
  accountAuthMode?: string;
  onAccountSignedOut?: () => void;
  // Wave 3.9 (Track D1): the live Tailscale posture from the setup status
  // probe, forwarded to AccountSecuritySection's Phone Pairing card.
  setupTailscale?: SetupTailscale | null;
  /** Tier 1 update checker: reports update_available flips to App. */
  onUpdateAvailableChange?: (available: boolean) => void;
}) {
  const bridge =
    typeof window !== "undefined" ? window.workbenchDesktop : undefined;
  const [profiles, setProfiles] = useState<Profile[] | null>(null);
  const [settingsProjects, setSettingsProjects] = useState<Project[]>([]);
  const [selectedProjectId, setSelectedProjectId] = useState<string>("");
  const [error, setError] = useState<string | null>(null);
  // The add/edit form. editing is the name of the profile being edited, or
  // null when adding a new one.
  const [editing, setEditing] = useState<string | null>(null);
  const [form, setForm] = useState({ name: "", url: "", token: "", ca: "" });

  const refresh = useCallback(async (): Promise<void> => {
    if (!bridge?.listProfiles) return;
    try {
      const res = await bridge.listProfiles();
      setProfiles(res.profiles);
    } catch (e) {
      setError(e instanceof Error ? e.message : String(e));
    }
  }, [bridge]);

  useEffect(() => {
    void refresh();
  }, [refresh]);

  useEffect(() => {
    let cancelled = false;
    api
      .listProjects()
      .then((list) => {
        if (!cancelled) setSettingsProjects((list ?? []).filter((p) => !p.archived_at));
      })
      .catch((e) => {
        if (!cancelled) {
          setSettingsProjects([]);
          setError(
            `Failed to load projects: ${e instanceof Error ? e.message : String(e)}`,
          );
        }
      });
    return () => {
      cancelled = true;
    };
  }, []);

  const hasBridge = bridge !== undefined && bridge.listProfiles !== undefined;

  const startAdd = (): void => {
    setEditing(null);
    setForm({ name: "", url: "", token: "", ca: "" });
    setError(null);
  };

  const startEdit = (p: Profile): void => {
    setEditing(p.name);
    setForm({ name: p.name, url: p.url, token: "", ca: "" });
    setError(null);
  };

  const submit = async (): Promise<void> => {
    try {
      if (!bridge) throw new Error("the desktop bridge is absent");
      if (editing) {
        await bridge.editProfile!({
          name: editing,
          ...(form.name !== editing ? { newName: form.name } : {}),
          ...(form.url ? { url: form.url } : {}),
          ...(form.token ? { token: form.token } : {}),
          ...(form.ca ? { ca: form.ca } : {}),
        });
      } else {
        await bridge.createProfile!({
          name: form.name,
          url: form.url,
          token: form.token,
          ...(form.ca ? { ca: form.ca } : {}),
        });
      }
      setEditing(null);
      setForm({ name: "", url: "", token: "", ca: "" });
      await refresh();
    } catch (e) {
      setError(e instanceof Error ? e.message : String(e));
    }
  };

  const remove = async (name: string): Promise<void> => {
    try {
      if (!bridge) throw new Error("the desktop bridge is absent");
      await bridge.deleteProfile!(name);
      await refresh();
    } catch (e) {
      setError(e instanceof Error ? e.message : String(e));
    }
  };

  const makeActive = async (name: string): Promise<void> => {
    try {
      if (!bridge) throw new Error("the desktop bridge is absent");
      await bridge.setActiveProfile!(name);
      await refresh();
    } catch (e) {
      setError(e instanceof Error ? e.message : String(e));
    }
  };

  const profilesNode = hasBridge ? (
    <>
      <div className="card" data-profile-list>
        <div className="view-sub">
          <div className="label">Profiles</div>
          <button
            className="btn btn-ghost"
            style={{ marginLeft: "auto" }}
            onClick={startAdd}
          >
            + new profile
          </button>
        </div>
        {profiles === null && <div className="meta">loading…</div>}
        {profiles !== null && profiles.length === 0 && (
          <div className="meta">no profiles yet</div>
        )}
        {profiles?.map((p) => (
          <div key={p.name} className="profile-row" data-profile-row={p.name}>
            <div className="grow">
              <div className="project-name">
                {p.name}
                {p.active && (
                  <span className="pill pill-live" data-active-profile>
                    active
                  </span>
                )}
              </div>
              <div className="meta mono">{p.url}</div>
              <div className="meta">
                pin:{" "}
                {p.server_id ? (
                  <span className="chip" data-pin-server-id>
                    {p.server_id}
                  </span>
                ) : (
                  <span className="chip">—</span>
                )}{" "}
                {p.tls_fingerprint ? (
                  <span className="chip" data-pin-fingerprint>
                    {p.tls_fingerprint.slice(0, 16)}…
                  </span>
                ) : (
                  <span className="chip">—</span>
                )}
              </div>
            </div>
            <div className="btn-row">
              {!p.active && (
                <button
                  className="btn"
                  onClick={() => void makeActive(p.name)}
                >
                  set active
                </button>
              )}
              <button className="btn" onClick={() => startEdit(p)}>
                edit
              </button>
              <button
                className="btn btn-stop"
                onClick={() => void remove(p.name)}
              >
                delete
              </button>
            </div>
          </div>
        ))}
      </div>

      <div className="card" data-profile-form>
        <div className="label">
          {editing ? `Edit "${editing}"` : "Add profile"}
        </div>
        <div className="form">
          <div className="field">
            <label className="meta">name</label>
            <input
              className="input"
              value={form.name}
              data-profile-name
              onChange={(e) => setForm({ ...form, name: e.target.value })}
            />
          </div>
          <div className="field">
            <label className="meta">url</label>
            <input
              className="input mono"
              value={form.url}
              placeholder="https://host:port"
              data-profile-url
              onChange={(e) => setForm({ ...form, url: e.target.value })}
            />
          </div>
          <div className="field">
            <label className="meta">
              token {editing ? "(leave blank to keep the current one)" : ""}
            </label>
            <input
              className="input mono"
              type="password"
              value={form.token}
              data-profile-token
              onChange={(e) => setForm({ ...form, token: e.target.value })}
            />
          </div>
          <div className="field">
            <label className="meta">CA PEM (optional)</label>
            <textarea
              className="input mono"
              value={form.ca}
              data-profile-ca
              onChange={(e) => setForm({ ...form, ca: e.target.value })}
            />
          </div>
          <div className="btn-row">
            <button className="btn btn-primary" onClick={() => void submit()}>
              {editing ? "save" : "add"}
            </button>
            <button className="btn" onClick={startAdd} data-profile-cancel>
              cancel
            </button>
          </div>
        </div>
      </div>
    </>
  ) : (
    <div className="card settings-note" data-profiles-desktop-only>
      <div className="label">Profiles</div>
      <div className="section-desc">
        Profiles (connecting to a remote Workbench server) are configured
        in the desktop app.
      </div>
    </div>
  );

  const projectOptions = settingsProjects.map((p) => ({
    id: p.id,
    label: projectDisplayName(p) || p.id,
  }));

  const handleBack = useCallback(() => {
    if (returnThreadId) {
      window.location.hash = `#thread/${encodeURIComponent(returnThreadId)}`;
    } else {
      window.location.hash = "";
    }
  }, [returnThreadId]);

  return (
    <SettingsShell
      onBack={handleBack}
      backLabel={returnThreadId ? "Back to chat" : "Back"}
      error={error}
      projects={projectOptions}
      selectedProjectId={selectedProjectId}
      onSelectProject={setSelectedProjectId}
      harnessesNode={
        <HarnessesSection
          initialReauthHarness={initialReauthHarness}
          onReturnToChat={handleBack}
          onAuthCompleted={onAuthCompleted}
        />
      }
      forgeNode={<ForgeCredentialsSection />}
      endpointsNode={
        <>
          <EndpointsSection
            onOpenProviderWizard={onOpenProviderWizard}
            refreshSignal={endpointsRefreshSignal}
          />
          <VoiceSettingsCard />
        </>
      }
      mcpNode={<McpServersSection />}
      automationsNode={
        <Suspense fallback={null}>
          <AutomationsSection projectId={selectedProjectId || undefined} />
        </Suspense>
      }
      updatesNode={
        <UpdatesSection onAvailableChange={onUpdateAvailableChange} />
      }
      packsNode={<PacksSection projectId={selectedProjectId || undefined} />}
      profilesNode={profilesNode}
      hasProfiles={hasBridge}
      initialTab={initialTab}
      accountNode={
        // Wave 3.9 (Track D1): Account & Security is ALWAYS visible — it now
        // hosts the Phone Pairing card, so loopback users (no cookie session)
        // must still be able to reach it. The Sign out button inside remains
        // gated on accountSignedIn.
        <AccountSecuritySection
          signedIn={accountSignedIn}
          authMode={accountAuthMode}
          onSignedOut={() => onAccountSignedOut?.()}
          tailscale={setupTailscale}
        />
      }
    />
  );
}

export default SettingsView;
