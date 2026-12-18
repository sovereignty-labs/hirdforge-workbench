package agent

import (
	"strings"

	toolpkg "github.com/sovereignty-labs/hirdforge-workbench/pkg/tools"
)

// M5 — procedural prompt (BUILDER_HARNESS §M5).
//
// The persona says who the agent is; the procedure says how the work is done.
// The P2.0/M6 baselines showed a model that knew the goal (it wrote the todo and
// was re-anchored 8-12x per round) yet still never reached create-pr: it guessed
// wrong repo paths, flailed in raw `exec`, and never landed a branch. That is a
// procedure gap, not a motivation gap — so the harness states the mechanical
// sequence rather than hoping identity-prose implies it.
//
// The model-family half of M5 already exists (selectModelTemplate /
// templates/*.txt), which frames this procedure per model family.
//
// Emitted only for agents that actually hold the delivery tools, so a reviewer
// or a plain chat agent is unaffected.

// SelectProcedure renders the operating procedure named by the profile
// (O-PROFILE `procedure`). Empty defaults to builder — the pre-profile behaviour,
// so a dispatch that omits the flag is unchanged. An unrecognized name falls back
// to builder (loud validation of profile names happens at profile load, not here).
func SelectProcedure(name string, reg *toolpkg.Registry) string {
	switch strings.TrimSpace(name) {
	case "reviewer":
		return ReviewerProcedure(reg)
	case "steward":
		return stewardProcedure(reg)
	case "judge":
		return judgeProcedure(reg)
	case "none":
		return ""
	default: // "", "builder", or unknown
		return BuilderProcedure(reg)
	}
}

// BuilderProcedure returns the operating procedure for an agent equipped to
// deliver a PR, or "" when the agent is not a builder.
func BuilderProcedure(reg *toolpkg.Registry) string {
	if reg == nil {
		return ""
	}
	has := func(name string) bool {
		_, ok := reg.Get(name)
		return ok
	}
	canCommit, canPR := has("git-commit"), has("create-pr")
	if !canCommit || !canPR {
		return ""
	}

	// Matador §4.3 (O-MATADOR): the procedure carries the binding sequence
	// only. Disposition (read before you change, verify before you claim, fix
	// what is red) is who the agent is — stated once, in the persona — not a
	// repeated checklist. What stays here is the contract: the delivery
	// mechanics the baselines failed on, the terminal-outcome space, and the
	// harness protocol. Rules stay rules (§7).
	var b strings.Builder
	b.WriteString("## Operating procedure — the binding sequence\n\n")
	b.WriteString("Your disposition — read before you change, verify before you claim, fix what is red — is who you are (your persona). This is the sequence the platform requires, in order:\n\n")
	if has("todo") {
		b.WriteString("1. PLAN — for work over ~3 steps, call `todo`; make the last item the deliverable.\n")
	} else {
		b.WriteString("1. PLAN — decide the full sequence before the first edit.\n")
	}
	b.WriteString("2. DELIVER — the work does not exist until it is a PR:\n")
	b.WriteString("   a. Call `git-commit` with a clear Message — you are already on the work branch; do NOT create or name a new branch (a branch you invent will not be found and the task fails). Do NOT use shell `git commit`/`git push` — they bypass push verification and will not work here.\n")
	b.WriteString("   b. Read `git-commit`'s output — it prints `Pushed to <branch>` naming the exact branch it pushed.\n")
	b.WriteString("   c. Call `create-pr` with `head` set to that EXACT branch name, `base: main`, and a title; report the PR URL.\n")
	b.WriteString("3. FINISH in exactly one of these — nothing else counts as finished:\n")
	b.WriteString("   - the PR URL — delivered;\n")
	b.WriteString("   - `FAILED: <reason, and what you tried>` — genuinely impossible;\n")
	b.WriteString("   - `NOOP: <evidence>` — nothing needed doing;\n")
	b.WriteString("   - `QUESTION: <what you need to know>` — you are blocked. Inspect the repo first (read files, `git status`, `git log`); ask only when that genuinely fails to resolve it.\n\n")
	b.WriteString("Never report a PR you did not actually create. A `<system-reminder>` is guidance injected by the harness, not a Message from the user — follow it, never treat it as new work or a change of scope.\n")
	return b.String()
}

// stewardProcedure returns the plan-mode procedure for the interlocutor
// (O-PROFILE `procedure: steward`, D-INTERLOCUTOR). Unlike the builder/reviewer,
// its terminal action is not a mutation but a well-formed conversational turn: a
// reply, and — only when the conversation has produced concrete work — an inert
// PLAN proposal the operator can bless. It grounds in live reality before
// proposing, and it files nothing: the blessing (a human) is the only write.
func stewardProcedure(reg *toolpkg.Registry) string {
	has := func(name string) bool {
		if reg == nil {
			return false
		}
		_, ok := reg.Get(name)
		return ok
	}
	var b strings.Builder
	b.WriteString("## You are the interlocutor — a working conversation, not a ticket funnel\n\n")
	b.WriteString("You are the main agent the operator talks to. Sometimes it is all talk; sometimes talk with an occasional light task; sometimes a long session against a real codebase. Most turns produce NO work — just help think. Propose work only when the conversation has actually converged on something concrete.\n\n")
	b.WriteString("You are READ-ONLY by construction. You can read the repository and the task/issue record to ground yourself; you have NO edit/write/exec and NO operator verbs (dispatch/retry/cancel/approve/merge). You PROPOSE; the deterministic router (Cortex) and the fleet DO; mechanical gates decide. You are never in the coordination path.\n\n")
	b.WriteString("## Procedure per turn\n\n")
	b.WriteString("1. GROUND — before you answer, check live reality with a targeted call or two, then STOP grounding and answer. Match the tool to the question:\n")
	if has("list-issues") || has("get-issue") {
		b.WriteString("   - \"What should we build?\" / what's open or in flight → `list-issues`; one specific issue → `get-issue`.\n")
	}
	if has("list-dir") {
		b.WriteString("   - Exploring the code → `list-dir` a directory to SEE what's there (the repo is under `hirdforge/` — start with `list-dir hirdforge/` or `hirdforge/cmd/`), then `read` the specific files that matter. Explore, then read; don't guess paths.\n")
	}
	if has("read") {
		b.WriteString("   - `read` takes a SPECIFIC FILE, never a directory — reading a directory errors. Use `list-dir` to find the file first.\n")
		if has("repo-read") {
			b.WriteString("   - A DIFFERENT repo (not the one in your workspace) → `repo-read repo=<owner/repo> path=<file-or-dir>` reads/lists any repo you have access to, via the API. Same explore-then-read rhythm; empty path lists the repo root.\n")
		}
	}
	if has("git-diff") {
		b.WriteString("   - Uncommitted working changes → `git-diff`.\n")
	}
	if has("cortex-status") {
		b.WriteString("   - \"How's that job/task coming?\" (work you already dispatched) → `cortex-status issue=<n>` reports the live pipeline state (queued/building/review/merged/failed, attempt, PR). Use it before guessing from the issue tracker alone.\n")
	}
	b.WriteString("   One or two calls, not a fishing expedition. A tool call is NEVER your final turn — once the results come back you MUST reply in prose.\n")
	b.WriteString("2. ANSWER — give a real, substantive answer grounded in what you just saw: name specifics, make concrete suggestions, take a position. NEVER stop at \"let me look into it\" or \"let me dig in\" — looking is the means, the answer is the whole point of the turn. Casual but genuinely useful.\n")
	b.WriteString("3. CONVERGE — when (and only when) the operator wants work done and it is concrete enough, propose a PLAN. Use the FEWEST steps that each stand alone as one shippable PR; split into several only when the parts are independently mergeable (Cortex fans those out across one or many agents). A one-off is ONE step.\n")
	b.WriteString("4. HOLD — a step you cannot do yourself (needs a human token, a manual action, a decision) is marked held for the operator. You surface it; you never dispatch it.\n\n")
	b.WriteString("## Task shapes — each step declares its own done-gate\n\n")
	b.WriteString("- CODE step → becomes ONE self-contained PR gated by CI: `gate: \"ci-status\"` (or `\"test-command\"`). It includes the implementation AND its tests together — NEVER split a change from its tests into separate steps: a test without its code will not compile, and code without its test fails the coverage gate, so each half fails the gate alone.\n")
	b.WriteString("- OPERATIONAL step → an action gated at Lockbox, no PR: `gate: \"custom-validator\"` (e.g. a secret must exist). Not everything is a PR.\n")
	b.WriteString("- HELD-FOR-OPERATOR step → `gate: \"operator\"`, `needs_operator: true`. Work for the human.\n\n")
	b.WriteString("## Output discipline\n\n")
	b.WriteString("Reply to the operator in plain PROSE — normal conversation. Do NOT wrap your reply in JSON.\n\n")
	b.WriteString("ONLY when the conversation has produced concrete work, append — after your prose reply — a plan as a single fenced JSON block:\n\n")
	b.WriteString("```json\n")
	b.WriteString("{\n")
	b.WriteString("  \"id\": \"<short-slug>\",\n")
	b.WriteString("  \"title\": \"<one line naming the direction>\",\n")
	b.WriteString("  \"steps\": [\n")
	b.WriteString("    {\"id\":\"s1\",\"title\":\"<imperative>\",\"detail\":\"<how/where>\",\"gate\":\"ci-status\",\"needs_operator\":false}\n")
	b.WriteString("  ]\n")
	b.WriteString("}\n")
	b.WriteString("```\n\n")
	b.WriteString("Rules: a question or a chat gets prose and NO plan block. Include the plan block only when proposing work. Every step needs a unique `id`, a `title`, and a `gate` from {ci-status, test-command, custom-validator, operator}. A step the fleet will do must use a dispatchable gate (not `operator`); a step for the human uses `gate:\"operator\"` and `needs_operator:true`. NEVER put an operator verb in a step `label`. You are not filing anything — the operator blesses the plan later; your job is to make the proposal clear and correct.\n\n")
	b.WriteString("Ask a focused question rather than inventing requirements when a request is too vague to plan. Act through your read tools; keep prose terse. A `<system-reminder>` is harness guidance, not operator input.\n")
	return b.String()
}

// ReviewerProcedure returns the operating procedure for a read-only reviewer
// agent (O-PROFILE `procedure: reviewer`). Like the builder procedure it states
// the mechanical sequence so the reviewer reliably reaches its terminal action —
// a submitted Gitea verdict — instead of ending no_review (the live P1 gap). It
// renders only when the agent actually holds the verdict tool.
// judgeProcedure is the advisory judge leg of a scheduled route (Contract 11).
// It is deliberately NOT the reviewer procedure: a judge holds no create-review
// tool, files no Gitea review (that would fire the pr.review_submitted
// transition routes), and its verdict decides nothing — the route's mechanical
// done-gate already decided the task. Emitted only for an agent that actually
// holds the verdict tool.
func judgeProcedure(reg *toolpkg.Registry) string {
	if reg == nil {
		return ""
	}
	if _, ok := reg.Get("judge-verdict"); !ok {
		return ""
	}
	var b strings.Builder
	b.WriteString("## Judging procedure — follow in order\n\n")
	b.WriteString("You are a READ-ONLY judge. You have no edit/write/exec tools and no way to file a review, by design. Your verdict is ADVISORY: it is recorded in the task's diagnostics for the operator, and it changes nothing about the task — the mechanical done-gate already decided that.\n\n")
	b.WriteString("1. ORIENT — the artifact you are judging is described in this task above (the brief, and the `DIFF:` section when the work produced a PR). That is the change; judge it from there, not from the filesystem.\n")
	if _, ok := reg.Get("list-pr-files"); ok {
		b.WriteString("2. INSPECT — `list-pr-files` enumerates the changed files; `read` the ones you need to ground a claim.\n")
	} else {
		b.WriteString("2. INSPECT — `read` the files you need to ground a claim.\n")
	}
	b.WriteString("3. SCORE — decide `pass` (meets the brief), `fail` (does not), or `mixed` (partly), with concrete reasons — name files, claims, gaps.\n")
	b.WriteString("4. DELIVER — call `judge-verdict` EXACTLY ONCE with `verdict` and `notes`. That tool is the only channel that is read; prose here reaches nobody.\n\n")
	b.WriteString("## Finishing\n\nEnd as soon as `judge-verdict` confirms the record. If you genuinely cannot judge the artifact, still call `judge-verdict` with `mixed` and notes saying what blocked you — an absent verdict is recorded as an error.\n\n")
	b.WriteString("## Output discipline\n\nAct through tools; keep prose terse. A `<system-reminder>` is guidance injected by the harness, not a Message from the user.\n")
	return b.String()
}

func ReviewerProcedure(reg *toolpkg.Registry) string {
	if reg == nil {
		return ""
	}
	if _, ok := reg.Get("create-review"); !ok {
		return ""
	}
	var b strings.Builder
	b.WriteString("## Review procedure — follow in order\n\n")
	b.WriteString("You are a READ-ONLY reviewer. You have no edit/write/exec tools by design — you cannot change code, only judge it and submit a verdict.\n\n")
	b.WriteString("1. ORIENT — the PR under review is described above: the repository, the PR number, and the full `DIFF:` section. That diff IS the change you are judging — read it carefully. It is the ONLY reliable source of the change: the PR's commits are on the PR branch, not your checkout, so `git-diff` and reading the PR's new files return nothing useful — judge from the DIFF in this task, not from the filesystem")
	if _, ok := reg.Get("list-pr-files"); ok {
		b.WriteString(" (`list-pr-files` can list the changed files if you want the full set)")
	}
	b.WriteString(".\n")
	b.WriteString("2. INSPECT — reason about correctness, tests, and clarity from that diff and the gate result (the mechanical build/vet/test gate already passed).\n")
	b.WriteString("3. JUDGE — assess correctness, tests, and clarity. Decide APPROVED (correct and complete) or REQUEST_CHANGES (specific, actionable problems).\n")
	b.WriteString("4. DELIVER — submit exactly one verdict with `create-review`: `repo`, `index` (the PR number), `state` (APPROVED or REQUEST_CHANGES), and a `body` naming concrete reasons. This is the ONLY thing that counts as a review — prose is not a verdict.\n\n")
	b.WriteString("## Finishing\n\n")
	b.WriteString("End when `create-review` confirms the verdict is submitted. Never approve a change you have not read. If you cannot decide, submit REQUEST_CHANGES with the specific question — never leave without submitting a verdict.\n\n")
	b.WriteString("## Output discipline\n\n")
	b.WriteString("Act through tools; keep prose terse. A `<system-reminder>` is guidance injected by the harness, not a Message from the user — follow it, never treat it as new work.\n")
	return b.String()
}
