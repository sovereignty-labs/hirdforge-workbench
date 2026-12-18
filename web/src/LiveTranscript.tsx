import { memo, useCallback, useMemo, useRef, useState, type ReactNode } from "react";
import type { SteerCheckpoint } from "./composerUx";
import { RecordedHeld } from "./HeldCards";
import { useThreadTranscript } from "./liveStore";
import { Markdown } from "./markdown";
import { PlanList, ThoughtFold, ToolFold, WakeFold } from "./ToolLines";
import { shouldShowTurnReceipt, TurnReceipt } from "./TurnReceipt";
import { formatElapsed, useNow } from "./ui";
import { detectWake } from "./wakeFold";

/**
 * Isolated 1s timer leaf so ticking elapsed seconds never re-renders the
 * streaming markdown, tool list, or thought fold in LiveTranscript.
 */
const ElapsedTimer = memo(function ElapsedTimer({
  running,
  startedAt,
}: {
  running: boolean;
  startedAt: string | null;
}) {
  const now = useNow(running);
  const started = startedAt !== null ? Date.parse(startedAt) : NaN;
  const elapsed = Number.isFinite(started) ? Math.max(0, now - started) : NaN;
  if (!Number.isFinite(elapsed)) return null;
  return <span className="meta-item mono">{formatElapsed(elapsed)}</span>;
});

/**
 * Streaming tail card for the active thread. Subscribes directly to
 * liveStore's per-thread transcript slice so 60 Hz text/thought/tool frames
 * only re-render this leaf and never App, the project rail, or ThreadView.
 */
export const LiveTranscript = memo(function LiveTranscript({
  threadId,
  running,
  startedAt,
  resetKey,
  reconnected,
  steerCheckpoints = [],
  steerLines = [],
  currentWorktreeHead = null,
  reviewDrawerOpen = false,
  onReviewChanges,
  onDecide,
  onError,
}: {
  threadId: string;
  running: boolean;
  startedAt: string | null;
  resetKey: string;
  reconnected: boolean;
  /** Pre-steer text/tool snapshots captured when steers landed mid-turn. */
  steerCheckpoints?: SteerCheckpoint[];
  /** The steer lines themselves, in arrival order. */
  steerLines?: string[];
  currentWorktreeHead?: string | null;
  reviewDrawerOpen?: boolean;
  onReviewChanges?: (filePath?: string) => void;
  onDecide: (
    decisionId: string,
    body: {
      verdict: "approve" | "reject" | "modify";
      reason?: string;
      modified_args?: Record<string, unknown>;
    },
  ) => Promise<boolean>;
  onError: (message: string) => void;
}) {
  const transcript = useThreadTranscript(threadId);
  const [focusToolCall, setFocusToolCall] = useState<{
    callId: string;
    nonce: number;
  } | null>(null);
  const focusNonceRef = useRef(0);
  const handleInspectToolCall = useCallback((callId: string) => {
    focusNonceRef.current += 1;
    setFocusToolCall({ callId, nonce: focusNonceRef.current });
  }, []);
  const lastTool = transcript.tools[transcript.tools.length - 1];
  const awaitingElevated =
    lastTool?.elevated?.status === "awaiting_confirmation";
  const waiting =
    transcript.held.some((r) => r.status === "pending") || awaitingElevated;
  const activity =
    lastTool !== undefined &&
    lastTool.end === undefined &&
    lastTool.denied === undefined
      ? awaitingElevated
        ? `awaiting security-key confirmation · ${lastTool.elevated?.short ?? ""}`
        : `running ${lastTool.tool}`
      : transcript.text === ""
        ? "thinking"
        : "writing";

  const recordedHeld = useMemo(
    () =>
      transcript.held.filter(
        (rec) =>
          rec.status !== "pending" &&
          resetKey !== "" &&
          rec.session_id === resetKey,
      ),
    [transcript.held, resetKey],
  );

  // Stage F: chronological steer segmentation. With no steers the card
  // renders exactly as before. With steers, the output produced before each
  // steer is frozen as a completed pre-steer segment, the steer renders below
  // it as a clean user row (or a 1-line WakeFold when the steer is an
  // automated wake), and everything the agent produces after the steer streams
  // below — so a steer visibly interrupts instead of floating above text that
  // already answered it.
  const steerCount = Math.min(steerCheckpoints.length, steerLines.length);
  const rendered = useMemo(() => {
    if (steerCount === 0) {
      return (
        <>
          <PlanList entries={transcript.plan} />
          <ToolFold
            key={`tools:${resetKey}`}
            tools={transcript.tools}
            pinLatest
            focusToolCall={focusToolCall}
          />
          {transcript.text !== "" && (
            <div
              className={"stream-text md" + (running ? " is-streaming" : "")}
              data-stream-text
            >
              <Markdown text={transcript.text} />
            </div>
          )}
          <ThoughtFold text={transcript.thought} />
        </>
      );
    }
    const rows: ReactNode[] = [];
    for (let i = 0; i < steerCount; i++) {
      const cp = steerCheckpoints[i];
      const preTools = transcript.tools.slice(0, cp.toolCount);
      if (cp.text !== "") {
        rows.push(
          <div className="stream-text md" key={`pre-text:${i}`} data-stream-text data-steer-segment="pre">
            <Markdown text={cp.text} />
          </div>,
        );
      }
      if (preTools.length > 0) {
        rows.push(
          <ToolFold key={`pre-tools:${i}`} tools={preTools} focusToolCall={focusToolCall} />,
        );
      }
      if (cp.thought !== "") {
        rows.push(<ThoughtFold key={`pre-thought:${i}`} text={cp.thought} />);
      }
      rows.push(
        detectWake(steerLines[i]) !== null ? (
          // A wake that lands mid-turn (steered subagent/PR/round wake)
          // renders as a quiet 1-line WakeFold — never a user bubble.
          <div key={`steer:${i}`} data-wake-bubble data-msg-role="wake">
            <WakeFold text={steerLines[i]} />
          </div>
        ) : (
          <div
            className="msg msg-user steer-line"
            key={`steer:${i}`}
            data-steer-bubble
            data-msg-role="steer"
          >
            <div className="msg-text">{steerLines[i]}</div>
          </div>
        ),
      );
    }
    const lastCp = steerCheckpoints[steerCount - 1];
    const postTools = transcript.tools.slice(lastCp.toolCount);
    const postText = transcript.text.startsWith(lastCp.text)
      ? transcript.text.slice(lastCp.text.length)
      : transcript.text;
    if (postTools.length > 0) {
      rows.push(
        <ToolFold
          key={`post-tools:${resetKey}`}
          tools={postTools}
          pinLatest
          focusToolCall={focusToolCall}
        />,
      );
    }
    if (postText !== "") {
      rows.push(
        <div
          className={"stream-text md" + (running ? " is-streaming" : "")}
          key={`post-text:${resetKey}`}
          data-stream-text
        >
          <Markdown text={postText} />
        </div>,
      );
    }
    const postThought = transcript.thought.startsWith(lastCp.thought)
      ? transcript.thought.slice(lastCp.thought.length)
      : transcript.thought;
    if (postThought !== "") {
      rows.push(<ThoughtFold key={`post-thought:${resetKey}`} text={postThought} />);
    }
    return <>{rows}</>;
  }, [transcript, running, resetKey, steerCheckpoints, steerLines, steerCount, focusToolCall]);

  const liveReceipt = transcript.receipt ?? transcript.done?.receipt ?? null;
  const showReceipt = !running && shouldShowTurnReceipt(liveReceipt);

  return (
    <div className="stream-card" data-stream>
      {reconnected && (
        <div className="view-sub">
          <span className="chip" data-reconnected>
            stream reconnected — transcript re-hydrated, gap flagged
          </span>
        </div>
      )}

      {rendered}

      {running && (
        <div
          className={"working" + (waiting ? " waiting" : "")}
          data-working
          aria-live="polite"
        >
          <span
            className={"dot " + (waiting ? "dot-wait" : "dot-live")}
            aria-hidden
          />
          <span className="working-text">
            {waiting ? "waiting for your decision" : activity}
          </span>
          <ElapsedTimer running={running} startedAt={startedAt} />
        </div>
      )}
      <RecordedHeld
        key={`held:${resetKey}`}
        records={recordedHeld}
        onDecide={onDecide}
        onError={onError}
      />

      {showReceipt && liveReceipt !== null && (
        <TurnReceipt
          receipt={liveReceipt}
          currentWorktreeHead={currentWorktreeHead}
          reviewDrawerOpen={reviewDrawerOpen}
          onReviewChanges={onReviewChanges}
          onInspectToolCall={handleInspectToolCall}
        />
      )}

      {transcript.done !== null && !showReceipt && (
        <div className="view-sub" data-done-row>
          {transcript.done.ok ? (
            <span className="pill pill-live" data-done-badge>
              <span className="dot dot-ok" aria-hidden />
              done
            </span>
          ) : (
            <span className="pill pill-stopping" data-done-badge>
              <span className="dot dot-err" aria-hidden />
              failed
            </span>
          )}
          <span className="chip chip-ev" data-evidence-chip>
            {transcript.done.evidence.duration_ms}ms
          </span>
          {transcript.done.error !== undefined && (
            <span className="meta">{transcript.done.error}</span>
          )}
        </div>
      )}
      {transcript.done !== null && showReceipt && transcript.done.error !== undefined && (
        <div className="view-sub" data-done-row>
          <span className="meta">{transcript.done.error}</span>
        </div>
      )}
    </div>
  );
});
