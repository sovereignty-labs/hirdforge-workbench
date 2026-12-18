// One definition of "is this thread working".
//
// The UI learns a thread's session from two places: the REST thread list
// (`thread.session`, a snapshot) and the event stream (`live[id].session`,
// the running truth once a stream is attached). The rail, the sub-agent
// counts, the command palette and the activity pane each used to combine the
// two in their own way — some asked "is there a session object", others "is
// its status still running" — so a session that had just ended could count
// as working in one place and not in another.
//
// Everything that needs the answer asks here.

interface HasStatus {
  status: string;
}

type LiveMap<S> = Record<string, { session: S | null; held: boolean } | undefined>;

interface ThreadLike<S> {
  id: string;
  session: S | null;
}

// A session object can outlive its run for a moment (the terminal frame
// arrives before the list refresh that drops it). Terminal statuses are
// not working.
export function isSessionWorking(
  s: { status: string } | null | undefined,
): boolean {
  return Boolean(
    s &&
      s.status !== "finished" &&
      s.status !== "error" &&
      s.status !== "cancelled" &&
      s.status !== "stopped",
  );
}

// The session to show for a thread: the stream's when it has one, else the
// REST snapshot's.
export function threadSession<L extends HasStatus, T extends HasStatus>(
  live: LiveMap<L>,
  t: ThreadLike<T>,
): L | T | null {
  return live[t.id]?.session ?? t.session ?? null;
}

// The thread's session if it is still running, else null.
export function workingSession<L extends HasStatus, T extends HasStatus>(
  live: LiveMap<L>,
  t: ThreadLike<T>,
): L | T | null {
  const s = threadSession(live, t);
  return isSessionWorking(s) ? s : null;
}

export function isThreadWorking<L extends HasStatus, T extends HasStatus>(
  live: LiveMap<L>,
  t: ThreadLike<T>,
): boolean {
  return workingSession(live, t) !== null;
}

// A thread wants attention in the rail when it is working or holds a step
// for the operator.
export function isThreadLive<L extends HasStatus, T extends HasStatus>(
  live: LiveMap<L>,
  t: ThreadLike<T>,
): boolean {
  return isThreadWorking(live, t) || live[t.id]?.held === true;
}
