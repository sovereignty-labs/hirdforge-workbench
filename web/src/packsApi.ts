// Phase 4 Workbench Community Packs REST client.
// Follows the same-origin / desktop-bridge Bearer token and ApiError conventions as loopsApi.ts.

import { ApiError } from "./api";

export type PackSource = "builtin" | "user" | "project";

export interface PackThemeEntry {
  id: string;
  file?: string;
  inline?: Record<string, unknown>;
}

export interface PackSkillEntry {
  name: string;
  command: string;
  description?: string;
  file?: string;
  content?: string;
}

export interface PackLoopPreset {
  id: string;
  name: string;
  description?: string;
  kind: string;
  verify_command?: string;
  review_prompt?: string;
  review_harness?: string;
  review_model?: string;
  max_iterations?: number;
  max_wall_clock_seconds?: number;
}

export interface PackAutomationPreset {
  id: string;
  name: string;
  description?: string;
  trigger_event: string;
  filter?: Record<string, unknown>;
  action_kind: string;
  action_config?: Record<string, unknown>;
  cooldown_seconds?: number;
  max_fires_per_hour?: number;
}

export interface PackMCPServerPreset {
  id: string;
  name: string;
  transport: string;
  command?: string;
  args?: string[];
  url?: string;
  description?: string;
  env_keys?: string[];
}

export interface PackSquadRolePreset {
  id: string;
  name: string;
  role: string;
  description?: string;
  harness?: string;
  model?: string;
  best_for?: string[];
}

export interface PackManifest {
  schema_version: number;
  id: string;
  name: string;
  version: string;
  author?: string;
  description?: string;
  homepage?: string;
  themes?: PackThemeEntry[];
  skills?: PackSkillEntry[];
  loops?: PackLoopPreset[];
  automations?: PackAutomationPreset[];
  mcp_servers?: PackMCPServerPreset[];
  squad_roles?: PackSquadRolePreset[];
}

export type PackResolvedTheme = Record<string, unknown> & {
  id?: string;
  name?: string;
  data?: Record<string, unknown>;
};

export interface PackResolvedSkill {
  name: string;
  command: string;
  description?: string;
  content: string;
}

export interface LoadedPack {
  manifest: PackManifest;
  source: PackSource;
  dir?: string;
  resolved_themes?: PackResolvedTheme[];
  resolved_skills?: PackResolvedSkill[];
  load_error?: string;
}

export interface PackLoadWarning {
  kind: string;
  source: string;
  path: string;
  pack_id?: string;
  message: string;
}

export interface ListPacksResponse {
  packs: LoadedPack[];
  warnings: PackLoadWarning[];
  roots?: {
    user_dir?: string;
    project_dir?: string;
  };
}

export interface ValidatePackResponse {
  valid: boolean;
  manifest?: PackManifest;
  error?: string;
}

async function desktopToken(): Promise<string | null> {
  const bridge = window.workbenchDesktop;
  if (!bridge || typeof bridge.getToken !== "function") return null;
  try {
    return await bridge.getToken();
  } catch {
    return null;
  }
}

async function parseResponseBody(resp: Response): Promise<unknown> {
  const text = await resp.text();
  if (text.length === 0) return null;
  try {
    return JSON.parse(text);
  } catch {
    return text;
  }
}

async function req<T>(path: string, init?: RequestInit): Promise<T> {
  const headers: Record<string, string> = {
    "Content-Type": "application/json",
    ...((init?.headers as Record<string, string>) ?? {}),
  };
  const token = await desktopToken();
  if (token) {
    headers["Authorization"] = "Bearer " + token;
  }
  const resp = await fetch(path, {
    ...init,
    headers,
  });
  const body = await parseResponseBody(resp);
  if (!resp.ok) {
    const be = body as { error?: string; code?: string } | null;
    throw new ApiError(
      be?.code ?? "internal",
      be?.error ?? `HTTP ${resp.status}`,
    );
  }
  return body as T;
}

export async function listPacks(projectId?: string): Promise<ListPacksResponse> {
  const query = projectId
    ? `?project_id=${encodeURIComponent(projectId)}`
    : "";
  return req<ListPacksResponse>(`/api/v1/packs${query}`);
}

export async function validatePackManifest(
  rawJson: string,
): Promise<ValidatePackResponse> {
  const headers: Record<string, string> = {
    "Content-Type": "application/json",
  };
  const token = await desktopToken();
  if (token) {
    headers["Authorization"] = "Bearer " + token;
  }
  const resp = await fetch("/api/v1/packs/validate", {
    method: "POST",
    headers,
    body: rawJson,
  });
  const body = await parseResponseBody(resp);
  if (
    body !== null &&
    typeof body === "object" &&
    "valid" in body &&
    typeof (body as { valid?: unknown }).valid === "boolean"
  ) {
    return body as ValidatePackResponse;
  }
  if (!resp.ok) {
    const be = body as { error?: string; code?: string } | null;
    throw new ApiError(
      be?.code ?? "internal",
      be?.error ?? `HTTP ${resp.status}`,
    );
  }
  return body as ValidatePackResponse;
}

export async function importPackManifest(
  rawJson: string,
  overwrite = false,
): Promise<{ pack: LoadedPack }> {
  const query = overwrite ? "?overwrite=true" : "";
  return req<{ pack: LoadedPack }>(`/api/v1/packs/import${query}`, {
    method: "POST",
    body: rawJson,
  });
}

export async function deleteUserPack(
  id: string,
): Promise<{ deleted: boolean; id: string }> {
  return req<{ deleted: boolean; id: string }>(
    `/api/v1/packs/${encodeURIComponent(id)}`,
    {
      method: "DELETE",
    },
  );
}

export async function installPackAutomation(
  packId: string,
  body: {
    automation_id: string;
    project_id?: string;
    enabled?: boolean;
  },
): Promise<{ rule: unknown }> {
  return req<{ rule: unknown }>(
    `/api/v1/packs/${encodeURIComponent(packId)}/install-automation`,
    {
      method: "POST",
      body: JSON.stringify(body),
    },
  );
}

export const packsApi = {
  listPacks,
  validatePackManifest,
  importPackManifest,
  deleteUserPack,
  installPackAutomation,
};
