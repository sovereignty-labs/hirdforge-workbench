import type { TomteMood } from "./tomte";

// What the tomte shows for a thread. Every input is something the server
// recorded — a running session, a pending held step or question, how the
// last turn ended. Nothing here reads model output.
export interface TomteFacts {
  // A turn is in flight (threadState.isThreadWorking).
  working: boolean;
  // Something is waiting on the operator: a held step, a question, a
  // secret request.
  needsOperator: boolean;
  // How the most recent turn ended, if there has been one.
  lastTurn?: {
    state: string; // "finished" | "error" | "cancelled" | ...
    stopReason?: string | null; // e.g. "max_turns_reached"
  } | null;
}

// Stop reasons that mean the turn ended without an error but did not finish
// its work (the native loop's abnormal exits).
const ABNORMAL_STOPS = new Set([
  "max_turns_reached",
  "repeated_tool_call",
  "tool_errors_exhausted",
  "no_actionable_output",
]);

// The order is the priority. The operator's attention comes first: a thread
// that is working *and* holding a step for you needs you. A failure outranks
// "done": a turn that errored or stopped at its limit is never drawn happy.
export function tomteMood(f: TomteFacts): TomteMood {
  if (f.needsOperator) return "needs";
  if (f.working) return "working";
  const last = f.lastTurn;
  if (!last) return "asleep";
  if (last.state === "error") return "unwell";
  if (last.stopReason && ABNORMAL_STOPS.has(last.stopReason)) return "unwell";
  if (last.state === "finished") return "done";
  // Cancelled by the operator, or a state this does not know: at rest.
  return "asleep";
}
