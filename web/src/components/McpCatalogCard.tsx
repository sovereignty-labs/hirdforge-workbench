// Wave A4 (Track A4) — one-click MCP catalog (mounted in Settings → MCP).
//
// Loads GET /api/v1/catalog/mcp-presets, groups the presets by category
// (GitHub, Linear, Sentry, Slack, Postgres, AWS, Google Workspace, Notion,
// Playwright, …), lets the operator pick one, fill its required env (secret
// env renders as type="password" — masked, never echoed), validate through
// POST /api/v1/catalog/mcp-presets/{id}/validate, and copy the generated
// MCP server config.
//
// The catalog is additive: when the endpoint is absent (404) the card says
// so quietly and the existing MCP servers section keeps working untouched.

import { useCallback, useEffect, useMemo, useState } from "react";
import { api, type McpPreset, type McpPresetValidation } from "../api";
import { CopyButton } from "../ui";

export function McpCatalogCard() {
  const [presets, setPresets] = useState<McpPreset[] | null>(null);
  const [error, setError] = useState<string | null>(null);
  const [selectedId, setSelectedId] = useState<string | null>(null);
  const [env, setEnv] = useState<Record<string, string>>({});
  const [validation, setValidation] = useState<McpPresetValidation | null>(null);
  const [busy, setBusy] = useState(false);

  const refresh = useCallback(async (): Promise<void> => {
    try {
      const list = await api.listMcpPresets();
      setPresets(Array.isArray(list) ? list : []);
      setError(null);
    } catch (e) {
      // 404 / no catalog yet: quiet, not an error banner.
      setPresets([]);
      setError(null);
    }
  }, []);

  useEffect(() => {
    void refresh();
  }, [refresh]);

  const groups = useMemo(() => {
    const byCategory = new Map<string, McpPreset[]>();
    for (const p of presets ?? []) {
      const list = byCategory.get(p.category) ?? [];
      list.push(p);
      byCategory.set(p.category, list);
    }
    return [...byCategory.entries()].sort(([a], [b]) => a.localeCompare(b));
  }, [presets]);

  const selected = presets?.find((p) => p.id === selectedId) ?? null;

  const pick = (p: McpPreset): void => {
    setSelectedId(p.id);
    setEnv({});
    setValidation(null);
  };

  const validate = async (): Promise<void> => {
    if (selected === null || busy) return;
    setBusy(true);
    setError(null);
    try {
      setValidation(await api.validateMcpPreset(selected.id, env));
    } catch (e) {
      setValidation({ valid: false, error: e instanceof Error ? e.message : String(e) });
    } finally {
      setBusy(false);
    }
  };

  // The config to copy: the server's validated render, else the template
  // with the filled env substituted locally (secrets stay masked in the UI
  // but the copied config carries the real value — it is the operator's
  // own credential going into their own config).
  const generatedConfig = useMemo(() => {
    if (validation?.config) return validation.config;
    if (selected?.config_template === undefined) return null;
    let out = selected.config_template;
    for (const [name, value] of Object.entries(env)) {
      out = out.split(`{{${name}}}`).join(value);
    }
    return out;
  }, [validation, selected, env]);

  return (
    <div className="card" data-mcp-catalog-card>
      <div className="view-sub">
        <div className="label">MCP catalog</div>
        <button
          className="btn btn-ghost"
          style={{ marginLeft: "auto" }}
          onClick={() => void refresh()}
          data-mcp-catalog-refresh
        >
          refresh
        </button>
      </div>
      <div className="section-desc">
        One-click presets for the MCP servers people actually wire up. Pick
        one, fill its credentials (they stay masked here), validate, and copy
        the generated config into the MCP servers list above.
      </div>

      {presets === null && <div className="meta">loading catalog…</div>}
      {presets !== null && presets.length === 0 && !error && (
        <div className="meta" data-mcp-catalog-empty>
          no MCP catalog presets available on this server
        </div>
      )}
      {error !== null && (
        <div className="banner" data-mcp-catalog-error>
          {error}
        </div>
      )}

      {groups.map(([category, items]) => (
        <div key={category} data-mcp-catalog-category={category}>
          <div className="label">{category}</div>
          {items.map((p) => (
            <div
              key={p.id}
              className={"profile-row" + (selectedId === p.id ? " selected" : "")}
              data-mcp-preset={p.id}
            >
              <div className="grow">
                <div className="project-name">
                  {p.name}
                  <span className="chip mono">{p.id}</span>
                </div>
                {p.description !== undefined && p.description !== "" && (
                  <div className="meta">{p.description}</div>
                )}
              </div>
              <div className="btn-row">
                <button
                  type="button"
                  className="btn"
                  data-mcp-pick-preset={p.id}
                  aria-pressed={selectedId === p.id}
                  onClick={() => pick(p)}
                >
                  {selectedId === p.id ? "selected" : "select"}
                </button>
              </div>
            </div>
          ))}
        </div>
      ))}

      {selected !== null && (
        <div className="form" data-mcp-preset-form={selected.id}>
          <div className="label">
            {selected.name} — required credentials
          </div>
          {selected.required_env.length === 0 && (
            <div className="meta">no credentials needed</div>
          )}
          {selected.required_env.map((field) => (
            <div className="field" key={field.name}>
              <label className="meta" htmlFor={`mcp-env-${selected.id}-${field.name}`}>
                {field.label ?? field.name}
                {field.secret === true && <span className="chip">secret</span>}
              </label>
              <input
                id={`mcp-env-${selected.id}-${field.name}`}
                className="input mono"
                // Secrets render masked; plain env (URLs, regions) stays visible.
                type={field.secret === true ? "password" : "text"}
                autoComplete="off"
                spellCheck={false}
                data-mcp-env-input={field.name}
                value={env[field.name] ?? ""}
                onChange={(ev) =>
                  setEnv((prev) => ({ ...prev, [field.name]: ev.target.value }))
                }
              />
            </div>
          ))}
          <div className="btn-row">
            <button
              type="button"
              className="btn btn-primary"
              data-mcp-validate-preset={selected.id}
              disabled={busy}
              onClick={() => void validate()}
            >
              {busy ? "validating…" : "validate"}
            </button>
            {generatedConfig !== null && (
              <CopyButton text={generatedConfig} label="copy MCP config" className="btn" />
            )}
          </div>
          {validation !== null && (
            <div data-mcp-validation-result>
              {validation.valid ? (
                <div className="meta" data-mcp-validation-ok>
                  config valid
                </div>
              ) : (
                <div className="banner" data-mcp-validation-error>
                  {validation.error ?? "invalid configuration"}
                </div>
              )}
              {validation.config !== undefined && validation.config !== "" && (
                <textarea
                  className="input mono"
                  rows={8}
                  readOnly
                  value={validation.config}
                  data-mcp-generated-config
                />
              )}
            </div>
          )}
        </div>
      )}
    </div>
  );
}