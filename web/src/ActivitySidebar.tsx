import { useEffect, useState } from "react";
import {
  api,
  type ChildTask,
  type Project,
  type PullsResponse,
  type Thread,
} from "./api";
import { HeldCardView } from "./HeldCards";
import type { RailDock } from "./liveState";
import { useThreadTranscript, type ThreadLiveStatus } from "./liveStore";
import { workingSession } from "./threadState";
import { ToolFold } from "./ToolLines";
import { CloseIcon, RefreshIcon } from "./ui";

// The activity sidebar (Task 9.6 layout; Task 9.8 fills the open-PRs pane;
// PR C bounds it): a pull-out opposite the project rail, closed by default.
// The whole pane is a clean full-height flex column:
//   1. header (flex: none),
//   2. a bounded activity body (flex: 1 1 auto; min-height: 0; overflow-y:
//      auto) of collapsible sections — Agent Activity (ToolFold capped by
//      its own internal scroll), Child Tasks, Held Approvals, Pull Requests —
//      so a noisy turn NEVER turns the pane into an endless wall of scroll,
//   3. a pinned Lane Capacity footer (flex: none) anchored right below the
//      activity, visible in every mode the pane renders in.
export function ActivitySidebar({
  dock,
  thread,
  project,
  live,
  threads,
  childTasks,
  onSelectThread,
  onCancelChildTask,
  onClose,
  onDecide,
  onError,
}: {
  dock: RailDock;
  thread: Thread | null;
  project: Project | null;
  live: Record<string, ThreadLiveStatus>;
  threads: Thread[];
  childTasks: ChildTask[];
  onSelectThread: (threadId: string) => void;
  onCancelChildTask: (taskId: string) => Promise<void>;
  onClose: () => void;
  onDecide: (
    decisionId: string,
    body: {
      verdict: "approve" | "reject" | "modify";
      reason?: string;
      modified_args?: Record<string, unknown>;
      grant?: string;
    },
  ) => Promise<boolean>;
  onError: (message: string) => void;
}) {
  // Agent activity: subscribes directly to the selected thread's transcript
  // slice in liveStore only while the sidebar is mounted.
  const liveStatus = thread ? live[thread.id] : undefined;
  const transcript = useThreadTranscript(thread?.id ?? null);
  const tools = transcript.tools;
  // Child task spawns: the selected thread's children, with their status.
  const children = thread
    ? threads.filter(
        (t) => t.parent_thread_id === thread.id || t.launched_by_thread_id === thread.id,
      )
    : [];
  // Held queue: the selected thread's pending decisions (mirrored; the chat
  // renders the full cards, the pane summarizes).
  const held = transcript.held.filter((r) => r.status === "pending");

  return (
    <aside
      className="activity"
      data-activity
      data-activity-dock={dock}
      data-activity-project={project?.id ?? ""}
    >
      <div className="brand">
        <span>Activity</span>
        <button
          type="button"
          className="icon-btn"
          data-activity-close
          aria-label="close activity sidebar"
          onClick={onClose}
          style={{ marginLeft: "auto" }}
        >
          <CloseIcon />
        </button>
      </div>

      {/* Bounded activity body: the only scrollable region of the pane. */}
      <div className="activity-body" data-activity-body>
        <ActivitySection
          id="agent"
          label="Agent activity"
          count={thread === null ? null : tools.length}
        >
          {thread === null ? (
            <div className="meta">select a thread</div>
          ) : tools.length === 0 ? (
            <div className="meta" data-activity-empty>
              no tool activity this turn
            </div>
          ) : (
            <div className="activity-tool-scroll" data-activity-tool-scroll>
              <ToolFold
                key={liveStatus?.session?.id ?? ""}
                tools={tools}
                pinLatest
              />
            </div>
          )}
        </ActivitySection>

        {(childTasks.length > 0 || children.length > 0) && (
          <ActivitySection
            id="children"
            label="Child tasks"
            count={childTasks.length || children.length}
          >
            {childTasks.length > 0
              ? childTasks.map((ct) => {
                  const active = ct.state === "queued" || ct.state === "running";
                  return (
                    <div key={ct.id} className="child-task" data-child-task={ct.id}>
                      <span
                        className={"dot" + (active ? " dot-live" : "")}
                        aria-hidden
                      />
                      <span className="grow">
                        <span className="title" title={ct.prompt}>
                          {ct.prompt}
                        </span>
                      </span>
                      <span className="chip">{ct.state}</span>
                      {ct.child_thread_id && (
                        <button
                          type="button"
                          className="btn-mini"
                          onClick={() => onSelectThread(ct.child_thread_id)}
                        >
                          Open
                        </button>
                      )}
                      {active && (
                        <button
                          type="button"
                          className="btn-mini btn-mini-crit"
                          onClick={() => void onCancelChildTask(ct.id)}
                        >
                          Stop
                        </button>
                      )}
                    </div>
                  );
                })
              : children.map((c) => {
                  const s = workingSession(live, c);
                  return (
                    <div key={c.id} className="child-task" data-child-task={c.id}>
                      <span
                        className={"dot" + (s !== null ? " dot-live" : "")}
                        aria-hidden
                      />
                      <span className="grow">
                        <span className="title">{c.title}</span>
                      </span>
                      <span className="chip">{s?.status ?? "idle"}</span>
                    </div>
                  );
                })}
          </ActivitySection>
        )}

        <ActivitySection
          id="held"
          label="Held approvals"
          count={thread === null ? null : held.length}
        >
          {thread === null ? (
            <div className="meta">select a thread</div>
          ) : held.length === 0 ? (
            <div className="meta" data-held-empty>
              nothing held
            </div>
          ) : (
            held.map((rec) => (
              <HeldCardView
                key={rec.id}
                rec={rec}
                onDecide={onDecide}
                onError={onError}
              />
            ))
          )}
        </ActivitySection>

        {/* Open PRs (Task 9.8): read-only, from the project's forge. */}
        {project !== null && <PullsPane project={project} />}
      </div>
    </aside>
  );
}

/**
 * One collapsible section of the bounded activity body: a toggleable header
 * with a live count badge over a collapsible content region. Sections start
 * open; collapsing one never collapses the pane.
 */
function ActivitySection({
  id,
  label,
  count,
  children,
}: {
  id: string;
  label: string;
  count: number | null;
  children: React.ReactNode;
}) {
  const [open, setOpen] = useState(true);
  return (
    <section className="activity-section" data-activity-section={id}>
      <button
        type="button"
        className="label label-row activity-section-head"
        data-activity-section-toggle={id}
        aria-expanded={open}
        onClick={() => setOpen((o) => !o)}
      >
        <span className="fold-chev" aria-hidden data-open={open ? "true" : "false"}>
          <svg viewBox="0 0 16 16" width="10" height="10">
            <path
              d="m5 3.5 5 4.5-5 4.5"
              fill="none"
              stroke="currentColor"
              strokeWidth="1.5"
              strokeLinecap="round"
              strokeLinejoin="round"
            />
          </svg>
        </span>
        <span>{label}</span>
        {count !== null && count > 0 && (
          <span className="chip activity-section-count" data-count={count}>
            {count}
          </span>
        )}
      </button>
      {open && <div className="activity-section-body">{children}</div>}
    </section>
  );
}

// The Open PRs pane (Task 9.8): the forge's open pull requests for the
// selected project's repo_url — a glance list, nothing more: no merge, no
// push, no comment (scm_write stays denied; the click that acts on a PR is
// a future surface). The three states each render as themselves: a listing,
// an EXPLAINED empty (local project / no credential — the why is the point,
// the operator must never infer), and a loud failure (the forge's own
// words, with a retry).
export function PullsPane({ project }: { project: Project }) {
  const [state, setState] = useState<
    | { phase: "loading" }
    | { phase: "error"; message: string }
    | { phase: "ready"; body: PullsResponse }
  >({ phase: "loading" });
  const [tick, setTick] = useState(0);

  useEffect(() => {
    let cancelled = false;
    setState({ phase: "loading" });
    api
      .listPulls(project.id)
      .then((body) => {
        if (!cancelled) setState({ phase: "ready", body });
      })
      .catch((e: unknown) => {
        // A failed listing is loud in the pane — never a silent empty.
        if (!cancelled)
          setState({
            phase: "error",
            message: e instanceof Error ? e.message : String(e),
          });
      });
    return () => {
      cancelled = true;
    };
  }, [project.id, tick]);

  return (
    <section className="activity-section" data-activity-section="pulls">
      <div data-pulls-pane>
        <div className="label label-row">
          Open PRs
          <button
            type="button"
            className="icon-btn"
            data-pulls-refresh
            aria-label="refresh pull requests"
            title="refresh"
            onClick={() => setTick((t) => t + 1)}
          >
            <RefreshIcon />
          </button>
        </div>
        {state.phase === "loading" && (
          <div className="meta">asking the forge…</div>
        )}
        {state.phase === "error" && (
          <div className="meta probe-error" data-pulls-error>
            {state.message}
          </div>
        )}
        {state.phase === "ready" && !state.body.available && (
          <div className="meta" data-pulls-unavailable>
            {state.body.reason ?? "not available"}
          </div>
        )}
        {state.phase === "ready" &&
          state.body.available &&
          state.body.pulls.length === 0 && (
            <div className="meta" data-pulls-none>
              no open pull requests
            </div>
          )}
        {state.phase === "ready" &&
          state.body.available &&
          state.body.pulls.map((p) => (
            <div key={p.number} className="pull-row" data-pull={p.number}>
              <span className="chip mono">#{p.number}</span>
              <span className="grow">
                <span className="title">{p.title}</span>
                <span className="meta" style={{ display: "block" }}>
                  {p.author} · {p.created_at}
                </span>
              </span>
              <span className="pill pill-live" data-pull-state={p.state}>
                {p.state}
              </span>
            </div>
          ))}
      </div>
    </section>
  );
}

export default ActivitySidebar;