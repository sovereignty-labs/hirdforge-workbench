// Tomte Skills REST client — standalone, matching modesApi.ts conventions:
// same-origin requests, desktop-bridge Bearer token, ApiError from api.ts,
// and defensive unwrapping of the `{ "skills": [...] }` envelope.

import { ApiError } from "./api";

export interface TomteSkill {
  id: string;
  name: string;
  description: string;
  body_md: string;
  tomte_ids: string[];
  enabled: boolean;
  created_at: string;
  updated_at: string;
}

export interface CreateTomteSkillRequest {
  name: string;
  description?: string;
  body_md?: string;
  tomte_ids?: string[];
  enabled?: boolean;
}

export interface UpdateTomteSkillRequest {
  name?: string;
  description?: string;
  body_md?: string;
  tomte_ids?: string[];
  enabled?: boolean;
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
    credentials: "same-origin",
    ...init,
    headers,
  });
  const text = await resp.text();
  let body: unknown = null;
  if (text.length > 0) {
    try {
      body = JSON.parse(text);
    } catch {
      body = text;
    }
  }
  if (!resp.ok) {
    const be = body as { error?: string; code?: string } | null;
    throw new ApiError(
      be?.code ?? "internal",
      be?.error ?? `HTTP ${resp.status}`,
    );
  }
  return body as T;
}

function asSkillArray(raw: unknown): TomteSkill[] {
  if (Array.isArray(raw)) return raw as TomteSkill[];
  if (raw && typeof raw === "object") {
    const nested = (raw as Record<string, unknown>)["skills"];
    if (Array.isArray(nested)) return nested as TomteSkill[];
  }
  return [];
}

function normalizeSkill(raw: TomteSkill): TomteSkill {
  if (!raw || typeof raw !== "object") return raw;
  return {
    ...raw,
    tomte_ids: Array.isArray(raw.tomte_ids) ? raw.tomte_ids : [],
  };
}

export const tomteSkillsApi = {
  listSkills: async (tomteId?: string): Promise<TomteSkill[]> => {
    const path =
      tomteId && tomteId !== ""
        ? `/api/v1/tomte-skills?tomte_id=${encodeURIComponent(tomteId)}`
        : "/api/v1/tomte-skills";
    const raw = await req<unknown>(path);
    return asSkillArray(raw).map(normalizeSkill);
  },

  createSkill: async (
    body: CreateTomteSkillRequest,
  ): Promise<TomteSkill> => {
    const raw = await req<TomteSkill>("/api/v1/tomte-skills", {
      method: "POST",
      body: JSON.stringify(body),
    });
    return normalizeSkill(raw);
  },

  updateSkill: async (
    id: string,
    body: UpdateTomteSkillRequest,
  ): Promise<TomteSkill> => {
    const raw = await req<TomteSkill>(
      `/api/v1/tomte-skills/${encodeURIComponent(id)}`,
      {
        method: "PATCH",
        body: JSON.stringify(body),
      },
    );
    return normalizeSkill(raw);
  },

  deleteSkill: async (id: string): Promise<void> => {
    await req<void>(`/api/v1/tomte-skills/${encodeURIComponent(id)}`, {
      method: "DELETE",
    });
  },
};