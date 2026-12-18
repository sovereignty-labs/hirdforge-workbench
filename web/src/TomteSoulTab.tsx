import type { ChangeEvent, FormEvent } from "react";
import type { HarnessInfo, InferenceEndpoint, Project } from "./api";
import { projectDisplayName } from "./appShared";
import type { TomteAutonomy } from "./modesApi";
import { getTomtePreset, TOMTE_PRESETS } from "./tomtePresets";
import type { VoiceOption } from "./voiceApi";

export const WEEKDAYS = ["Sun", "Mon", "Tue", "Wed", "Thu", "Fri", "Sat"] as const;

export const MAX_TIMES_OF_DAY = 12;

export const LOOP_PRESET_OPTIONS: { value: string; label: string }[] = [
  { value: "", label: "Single turn (no loop)" },
  { value: "verify-fix", label: "Verify & fix" },
  { value: "implement-review-fix", label: "Build, review & fix" },
  { value: "audit", label: "Audit only" },
];

export const AUTONOMY_OPTIONS: {
  value: TomteAutonomy;
  label: string;
  hint: string;
}[] = [
  {
    value: "ask_first",
    label: "Ask before acting",
    hint: "Read-first. Edits, shell commands, and external actions hold for approval.",
  },
  {
    value: "chores",
    label: "Small chores, on its own",
    hint: "Local verification and small chores run autonomously; risky steps hold.",
  },
  {
    value: "trusted",
    label: "Broad autonomy",
    hint: "Broad sandbox autonomy across assigned projects; high-risk boundaries stay held.",
  },
];

export type ScheduleFormKind = "none" | "interval" | "fixed_time";

export interface TomteSoulTabProps {
  liveProjects: Project[];
  availableHarnesses: HarnessInfo[];
  liveEndpoints: InferenceEndpoint[];
  defaultModel: string;
  editModelOptions: string[];
  voiceOptions: VoiceOption[];
  name: string;
  role: string;
  soul: string;
  projectIds: string[];
  harness: string;
  endpointId: string;
  model: string;
  // Whether the chosen harness routes through Workbench's LiteLLM endpoint;
  // false for antigravity/claude-code/codex, which carry their own catalog.
  harnessUsesEndpoint: boolean;
  autonomy: TomteAutonomy;
  loopPreset: string;
  voice: string;
  schedKind: ScheduleFormKind;
  intervalMins: number;
  timesOfDay: string[];
  weekdays: number[];
  onChangeName: (v: string) => void;
  onChangeRole: (v: string) => void;
  onChangeSoul: (v: string) => void;
  onChangeProjectIds: (v: string[]) => void;
  onChangeHarness: (v: string) => void;
  onChangeEndpointId: (v: string) => void;
  onChangeModel: (v: string) => void;
  onChangeAutonomy: (v: TomteAutonomy) => void;
  onChangeLoopPreset: (v: string) => void;
  onChangeVoice: (v: string) => void;
  onSchedKindChange: (kind: ScheduleFormKind) => void;
  onIntervalMinsChange: (mins: number) => void;
  onTimesOfDayChange: (times: string[]) => void;
  onWeekdaysChange: (days: number[]) => void;
  // Danger zone & submit state.
  savingSoul: boolean;
  savedFlash: boolean;
  deleteArmed: boolean;
  deleting: boolean;
  onArmDelete: () => void;
  onDisarmDelete: () => void;
  onDelete: () => void;
  onSave: (ev: FormEvent) => void;
}

// Soul & Schedule tab: the full Tomte editor — identity, harness/endpoint/
// model, loop preset, voice, project scope, autonomy level, schedule editor,
// soul markdown, and the delete danger zone.
export function TomteSoulTab({
  liveProjects,
  availableHarnesses,
  liveEndpoints,
  defaultModel,
  editModelOptions,
  voiceOptions,
  name,
  role,
  soul,
  projectIds,
  harness,
  endpointId,
  model,
  harnessUsesEndpoint,
  autonomy,
  loopPreset,
  voice,
  schedKind,
  intervalMins,
  timesOfDay,
  weekdays,
  onChangeName,
  onChangeRole,
  onChangeSoul,
  onChangeProjectIds,
  onChangeHarness,
  onChangeEndpointId,
  onChangeModel,
  onChangeAutonomy,
  onChangeLoopPreset,
  onChangeVoice,
  onSchedKindChange,
  onIntervalMinsChange,
  onTimesOfDayChange,
  onWeekdaysChange,
  savingSoul,
  savedFlash,
  deleteArmed,
  deleting,
  onArmDelete,
  onDisarmDelete,
  onDelete,
  onSave,
}: TomteSoulTabProps) {
  const toggleProject = (projectId: string): void => {
    if (projectIds.includes(projectId)) {
      onChangeProjectIds(projectIds.filter((id) => id !== projectId));
    } else {
      onChangeProjectIds([...projectIds, projectId]);
    }
  };

  const toggleWeekday = (day: number): void => {
    if (weekdays.includes(day)) {
      onWeekdaysChange(weekdays.filter((d) => d !== day));
    } else {
      onWeekdaysChange([...weekdays, day].sort((a, b) => a - b));
    }
  };

  return (
    <div className="tomte-tab-panel" data-tomte-panel="soul">
      <form className="tomte-form-card" onSubmit={(ev) => onSave(ev)}>
        <div className="tomte-form-head">
          <h3 className="tomte-form-title">Soul &amp; Schedule</h3>
          <div className="tomte-schedule-row">
            <label className="meta" htmlFor="tomte-load-preset-soul">
              Load preset soul:
            </label>
            <select
              id="tomte-load-preset-soul"
              className="input"
              value=""
              onChange={(ev: ChangeEvent<HTMLSelectElement>) => {
                const preset = getTomtePreset(ev.target.value);
                if (preset) {
                  onChangeSoul(preset.soul_md);
                }
              }}
            >
              <option value="">Choose preset…</option>
              {TOMTE_PRESETS.map((p) => (
                <option key={p.id} value={p.id}>
                  {p.label}
                </option>
              ))}
            </select>
          </div>
        </div>

        <div className="tomte-form-grid">
          <div className="field">
            <label className="label" htmlFor="tomte-edit-name">
              Name
            </label>
            <input
              id="tomte-edit-name"
              type="text"
              className="input"
              value={name}
              onChange={(ev) => onChangeName(ev.target.value)}
              required
            />
          </div>

          <div className="field">
            <label className="label" htmlFor="tomte-edit-role">
              Role
            </label>
            <input
              id="tomte-edit-role"
              type="text"
              className="input"
              value={role}
              onChange={(ev) => onChangeRole(ev.target.value)}
              required
            />
          </div>

          <div className="field">
            <label className="label" htmlFor="tomte-edit-harness">
              Harness
            </label>
            <select
              id="tomte-edit-harness"
              className="input"
              value={harness}
              onChange={(ev) => onChangeHarness(ev.target.value)}
            >
              {availableHarnesses.length === 0 ? (
                <option value="native">native</option>
              ) : (
                availableHarnesses.map((h) => (
                  <option key={h.id} value={h.id}>
                    {h.name || h.id}
                  </option>
                ))
              )}
            </select>
          </div>

          {/* The endpoint only routes harnesses that run through Workbench's
              LiteLLM; antigravity/claude-code talk to their own provider API. */}
          {harnessUsesEndpoint && (
            <div className="field">
              <label className="label" htmlFor="tomte-edit-endpoint">
                Endpoint
              </label>
              <select
                id="tomte-edit-endpoint"
                className="input"
                value={endpointId}
                onChange={(ev) => onChangeEndpointId(ev.target.value)}
              >
                <option value="">Server default</option>
                {liveEndpoints.map((ep) => (
                  <option key={ep.id} value={ep.id}>
                    {ep.name}
                  </option>
                ))}
              </select>
            </div>
          )}

          <div className="field">
            <label className="label" htmlFor="tomte-edit-model">
              Model
            </label>
            <select
              id="tomte-edit-model"
              className="input"
              value={model}
              onChange={(ev) => onChangeModel(ev.target.value)}
            >
              <option value="">
                {harnessUsesEndpoint
                  ? defaultModel
                    ? `Default (${defaultModel})`
                    : "Server default"
                  : `${availableHarnesses.find((h) => h.id === harness)?.name || harness} default`}
              </option>
              {editModelOptions.map((m) => (
                <option key={m} value={m}>
                  {m}
                </option>
              ))}
            </select>
          </div>

          <div className="field">
            <label className="label" htmlFor="tomte-edit-loop">
              Loop Preset
            </label>
            <select
              id="tomte-edit-loop"
              className="input"
              value={loopPreset}
              onChange={(ev) => onChangeLoopPreset(ev.target.value)}
            >
              {LOOP_PRESET_OPTIONS.map((opt) => (
                <option key={opt.value} value={opt.value}>
                  {opt.label}
                </option>
              ))}
            </select>
          </div>

          <div className="field">
            <label className="label" htmlFor="tomte-edit-voice">
              Voice
            </label>
            <select
              id="tomte-edit-voice"
              className="input"
              data-tomte-edit-voice
              value={voice}
              onChange={(ev) => onChangeVoice(ev.target.value)}
            >
              <option value="">Server default voice</option>
              {voiceOptions.map((v) => (
                <option key={v.id} value={v.id}>
                  {v.label}
                  {v.engine ? ` (${v.engine})` : ""}
                </option>
              ))}
              {voice !== "" &&
              !voiceOptions.some((v) => v.id === voice) ? (
                <option value={voice}>{voice}</option>
              ) : null}
            </select>
            {voiceOptions.length === 0 ? (
              <div className="meta">
                Voice service offline — the server default voice is used.
              </div>
            ) : null}
          </div>

          <div className="field tomte-field-full">
            <span className="label">Project Scope</span>
            {liveProjects.length === 0 ? (
              <div className="meta">No active projects available.</div>
            ) : (
              <div className="tomte-project-checks">
                {liveProjects.map((p) => {
                  const checked = projectIds.includes(p.id);
                  return (
                    <label
                      key={p.id}
                      className={
                        "tomte-check-label" + (checked ? " checked" : "")
                      }
                    >
                      <input
                        type="checkbox"
                        checked={checked}
                        onChange={() => toggleProject(p.id)}
                      />
                      <span>{projectDisplayName(p)}</span>
                    </label>
                  );
                })}
              </div>
            )}
          </div>

          <div className="field tomte-field-full">
            <label className="label" htmlFor="tomte-edit-autonomy">
              Autonomy Level
            </label>
            <select
              id="tomte-edit-autonomy"
              className="input"
              value={autonomy}
              onChange={(ev) =>
                onChangeAutonomy(ev.target.value as TomteAutonomy)
              }
            >
              {AUTONOMY_OPTIONS.map((opt) => (
                <option key={opt.value} value={opt.value}>
                  {opt.label} — {opt.hint}
                </option>
              ))}
            </select>
            <div className="tomte-autonomy-note">
              Elevated system actions always require your explicit
              confirmation, at every autonomy level.
            </div>
          </div>

          <div className="field tomte-field-full">
            <label className="label" htmlFor="tomte-edit-sched">
              Schedule
            </label>
            <div className="tomte-schedule-row">
              <select
                id="tomte-edit-sched"
                className="input"
                value={schedKind}
                onChange={(ev) =>
                  onSchedKindChange(ev.target.value as ScheduleFormKind)
                }
              >
                <option value="none">None (manual runs only)</option>
                <option value="interval">Every N minutes</option>
                <option value="fixed_time">Daily at HH:MM</option>
              </select>
              {schedKind === "interval" && (
                <>
                  <input
                    type="number"
                    min={1}
                    className="input tomte-schedule-num"
                    value={intervalMins}
                    onChange={(ev) =>
                      onIntervalMinsChange(Number(ev.target.value))
                    }
                    aria-label="Interval minutes"
                  />
                  <span className="meta">minutes</span>
                </>
              )}
              {schedKind === "fixed_time" && (
                <div className="tomte-times-row">
                  {timesOfDay.map((t, idx) => (
                    <span key={idx} className="tomte-time-entry">
                      <input
                        type="time"
                        className="input"
                        value={t}
                        onChange={(ev) => {
                          const next = [...timesOfDay];
                          next[idx] = ev.target.value;
                          onTimesOfDayChange(next);
                        }}
                        aria-label={`Daily run time ${idx + 1}`}
                      />
                      {timesOfDay.length > 1 && (
                        <button
                          type="button"
                          className="btn-mini"
                          aria-label={`Remove time ${idx + 1}`}
                          onClick={() =>
                            onTimesOfDayChange(
                              timesOfDay.filter((_, i) => i !== idx),
                            )
                          }
                        >
                          ×
                        </button>
                      )}
                    </span>
                  ))}
                  {timesOfDay.length < MAX_TIMES_OF_DAY && (
                    <button
                      type="button"
                      className="btn-mini"
                      data-tomte-add-time="edit"
                      onClick={() =>
                        onTimesOfDayChange([...timesOfDay, "06:00"])
                      }
                    >
                      + Add time
                    </button>
                  )}
                </div>
              )}
            </div>
            {schedKind === "fixed_time" && (
              <div className="tomte-weekday-row">
                {WEEKDAYS.map((label, idx) => (
                  <button
                    key={label}
                    type="button"
                    className={
                      "btn-mini " +
                      (weekdays.includes(idx) ? "btn-mini-accent" : "")
                    }
                    onClick={() => {
                      toggleWeekday(idx)
                    }}
                  >
                    {label}
                  </button>
                ))}
                <span className="meta">
                  (leave unselected for every day)
                </span>
              </div>
            )}
          </div>

          <div className="field tomte-field-full">
            <label className="label" htmlFor="tomte-edit-soul">
              Instructions &amp; personality
            </label>
            <textarea
              id="tomte-edit-soul"
              className="input mono tomte-soul-textarea"
              rows={10}
              value={soul}
              onChange={(ev) => onChangeSoul(ev.target.value)}
            />
          </div>
        </div>

        <div className="tomte-form-footer">
          <div className="tomte-danger-zone">
            {deleteArmed ? (
              <>
                <button
                  type="button"
                  className="btn btn-crit"
                  data-tomte-delete
                  disabled={deleting}
                  onClick={onDelete}
                >
                  {deleting ? "Deleting…" : "Confirm Delete"}
                </button>
                <button
                  type="button"
                  className="btn btn-quiet"
                  disabled={deleting}
                  onClick={onDisarmDelete}
                >
                  Keep Tomte
                </button>
              </>
            ) : (
              <button
                type="button"
                className="btn btn-crit"
                data-tomte-delete
                onClick={onArmDelete}
              >
                Delete Tomte
              </button>
            )}
          </div>

          <div className="btn-row">
            {savedFlash && (
              <span className="pill tomte-saved-pill">Saved</span>
            )}
            <button
              type="submit"
              className="btn btn-primary"
              data-tomte-save
              disabled={
                savingSoul || !name.trim() || !role.trim()
              }
            >
              {savingSoul ? "Saving…" : "Save changes"}
            </button>
          </div>
        </div>
      </form>
    </div>
  );
}