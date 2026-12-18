// How long ago an archived thread settled, in the rail's short form.
export function relativeAge(iso: string): string {
  const then = Date.parse(iso);
  if (Number.isNaN(then)) return "";
  const sec = Math.max(0, Math.floor((Date.now() - then) / 1000));
  if (sec < 60) return "now";
  const min = Math.floor(sec / 60);
  if (min < 60) return `${min}m`;
  const hr = Math.floor(min / 60);
  if (hr < 24) return `${hr}h`;
  const day = Math.floor(hr / 24);
  if (day < 7) return `${day}d`;
  const week = Math.floor(day / 7);
  if (week < 5) return `${week}w`;
  const month = Math.floor(day / 30);
  return `${Math.max(1, month)}mo`;
}

// The one argument that says what a call is about: the command for exec,
// the path for file tools, the pattern for searches. The excerpt can be
// clipped mid-JSON by the server, so a failed parse falls back to pulling
// the field out of the raw text, and failing that, the excerpt itself.
const TARGET_KEYS = [
  "command",
  "path",
  "file_path",
  "pattern",
  "url",
  "query",
  "description",
  "name",
];

export function toolTarget(excerpt: string): string {
  const raw = excerpt.trim();
  if (raw === "") return "";
  let args: Record<string, unknown> | null = null;
  try {
    const v: unknown = JSON.parse(raw);
    if (v !== null && typeof v === "object" && !Array.isArray(v)) {
      args = v as Record<string, unknown>;
    }
  } catch {
    args = null;
  }
  for (const k of TARGET_KEYS) {
    if (args !== null) {
      const v = args[k];
      if (typeof v === "string" && v.trim() !== "") return oneLine(v);
      continue;
    }
    const m = raw.match(new RegExp(`"${k}"\\s*:\\s*"((?:[^"\\\\]|\\\\.)*)`));
    if (m && m[1] !== "") {
      return oneLine(m[1].replace(/\\n/g, " ").replace(/\\"/g, '"').replace(/\\\\/g, "\\"));
    }
  }
  return raw.startsWith("{") ? "" : oneLine(raw);
}

function oneLine(s: string): string {
  return s.replace(/\s+/g, " ").trim();
}

// A short turn stays open (one write is the whole story). A long turn starts
// folded: the reply stays on screen, and the tool names are one click away.
// While the turn is running, the newest call stays visible so the work is
// still apparent.
export const toolFoldAfter = 2;
