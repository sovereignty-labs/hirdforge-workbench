import type { HarnessInfo, InferenceEndpoint, Project } from "../api";

/**
 * Pure predicate: true when at least one external CLI harness is ready and
 * affirmatively authenticated (`auth_configured === true`).
 * Note: Go's `omitempty` omits `auth_configured` when false or unprobed (e.g.
 * gemini-cli), so `undefined` must never count as authenticated.
 */
export function hasReadyAuthenticatedCliHarness(
  harnesses: HarnessInfo[] | null | undefined,
): boolean {
  return (harnesses ?? []).some(
    (h) =>
      h.id !== "native" &&
      h.status === "ready" &&
      h.auth_configured === true,
  );
}

/**
 * Pure predicate: true when at least one active (non-archived) inference
 * endpoint probed cleanly and exposes at least one usable model.
 * An endpoint with 0 models or a probe_error does NOT count as usable.
 */
export function hasUsableInferenceEndpoint(
  endpoints: InferenceEndpoint[] | null | undefined,
): boolean {
  return (endpoints ?? []).some(
    (ep) =>
      !ep.archived_at &&
      !ep.probe_error &&
      Array.isArray(ep.models) &&
      ep.models.some((m) => typeof m === "string" && m.trim().length > 0),
  );
}

/**
 * Pure predicate: true when the workspace has at least one usable AI
 * connection — either a ready authenticated CLI harness or an active
 * inference endpoint with at least one discovered model.
 */
export function hasUsableAiConnection(
  endpoints: InferenceEndpoint[] | null | undefined,
  harnesses: HarnessInfo[] | null | undefined,
): boolean {
  return (
    hasUsableInferenceEndpoint(endpoints) ||
    hasReadyAuthenticatedCliHarness(harnesses)
  );
}

/**
 * Pure predicate: true when the Projects landing screen (no selected thread)
 * must fetch /api/v1/harnesses to evaluate onboarding eligibility. Covers
 * both zero-project cold starts and workspaces with existing projects that do
 * not yet have a usable inference endpoint.
 */
export function needsHarnessesForProjectsLanding(
  projects: Project[] | null | undefined,
  endpoints: InferenceEndpoint[] | null | undefined,
): boolean {
  if (projects == null) return false;
  if (projects.length === 0) return true;
  return !hasUsableInferenceEndpoint(endpoints);
}

/**
 * Pure predicate: true when the user has no usable AI connection yet.
 * Stays false while projects, endpoints, or harnesses are still loading (null)
 * so the nudge never flashes transiently, and stays true even after a project
 * is added until an endpoint with >= 1 model or a ready authenticated CLI
 * harness is available.
 */
export function shouldShowFirstRunModelNudge(
  projects: Project[] | null | undefined,
  endpoints: InferenceEndpoint[] | null | undefined,
  harnesses: HarnessInfo[] | null | undefined,
): boolean {
  if (projects == null || endpoints == null || harnesses == null) return false;
  return !hasUsableAiConnection(endpoints, harnesses);
}

export interface FirstRunModelNudgeProps {
  projects: Project[] | null | undefined;
  endpoints: InferenceEndpoint[] | null | undefined;
  harnesses: HarnessInfo[] | null | undefined;
  onConnectAi: () => void;
  onOpenModelSettings?: () => void;
  compact?: boolean;
  dismissed?: boolean;
  onDismiss?: () => void;
}

export function FirstRunModelNudge({
  projects,
  endpoints,
  harnesses,
  onConnectAi,
  onOpenModelSettings,
  compact = false,
  dismissed = false,
  onDismiss,
}: FirstRunModelNudgeProps) {
  if (dismissed || !shouldShowFirstRunModelNudge(projects, endpoints, harnesses)) {
    return null;
  }

  const activeEndpoints = (endpoints ?? []).filter((ep) => !ep.archived_at);
  const hasProbeError = activeEndpoints.some((ep) => Boolean(ep.probe_error));
  const hasEmptyEndpoint =
    activeEndpoints.length > 0 && !hasProbeError;

  const title = hasProbeError
    ? "Your AI endpoint could not be reached."
    : hasEmptyEndpoint
      ? "Connected endpoint has 0 models ready."
      : "No AI model connected yet.";

  const body = hasProbeError
    ? "Check your server connection or connect a local server (Ollama, llama.cpp, LM Studio, vLLM) or a cloud API key."
    : hasEmptyEndpoint
      ? "Pull a model (for example, ollama pull llama3.2), check your API key permissions, or add another provider."
      : "Connect a local server (Ollama, llama.cpp, LM Studio, vLLM) or a cloud API key to start chatting.";

  return (
    <div
      className={
        "empty-model-nudge" + (compact ? " empty-model-nudge-compact" : "")
      }
      data-first-run-model-nudge
      data-first-run-model-nudge-compact={compact ? "true" : undefined}
      role="status"
    >
      <div className="empty-model-nudge-text">
        <div className="empty-model-nudge-title">{title}</div>
        <div className="empty-model-nudge-body">{body}</div>
      </div>
      <div className="empty-model-nudge-actions">
        <button
          type="button"
          className="btn btn-primary"
          data-first-run-model-nudge-connect
          data-first-run-model-nudge-btn
          onClick={onConnectAi}
        >
          Connect your AI
        </button>
        {onOpenModelSettings && (
          <button
            type="button"
            className="btn btn-ghost"
            data-first-run-model-nudge-settings
            onClick={onOpenModelSettings}
          >
            Settings
          </button>
        )}
        {onDismiss && (
          <button
            type="button"
            className="btn btn-ghost"
            data-first-run-model-nudge-dismiss
            onClick={onDismiss}
          >
            Dismiss for now
          </button>
        )}
      </div>
    </div>
  );
}

export interface ProjectsEmptyLandingProps {
  onAddProject: () => void;
  onStartChat: () => void;
  creatingChat?: boolean;
}

export function ProjectsEmptyLanding({
  onAddProject,
  onStartChat,
  creatingChat = false,
}: ProjectsEmptyLandingProps) {
  return (
    <>
      <div className="empty-title">What would you like to work on?</div>
      <div className="empty-sub">
        Start a standalone chat right away, or add a local git folder / repo URL
        so coding threads run in isolated worktrees.
      </div>
      <div className="empty-actions" data-empty-landing-actions>
        <button
          type="button"
          className="btn btn-primary"
          data-empty-add-project
          onClick={onAddProject}
        >
          Add project
        </button>
        <button
          type="button"
          className="btn"
          data-empty-start-chat
          disabled={creatingChat}
          onClick={onStartChat}
        >
          {creatingChat ? "Starting chat…" : "Start a chat"}
        </button>
      </div>
    </>
  );
}

export default FirstRunModelNudge;
