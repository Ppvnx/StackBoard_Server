/**
 * Every way an agent may touch a pull request, and what each one means.
 *
 * A pure leaf — `.mjs` + a hand-written `.d.mts` on the `push_delivery.mjs`
 * precedent — because three callers need these decisions and only one of them
 * has a host:
 *
 *   1. `lib/outbound_guard` builds the Bash deny list FROM this table, so the
 *      tool's action set and the deny list cannot drift apart (they had: `merge`
 *      was queueable through `queue_pr_comment` while `gh pr merge` ran free in
 *      Bash, and `create`/`ready` were in neither — which is how
 *      one infra PR was opened, merged into nothing, and attached to
 *      no task at all).
 *   2. the `pr` MCP tool dispatches on `prActionPolicy` — queue it, run it now,
 *      or refuse it for this role.
 *   3. `hooks/post-hook.mjs` runs `prBashAction` with NO NETWORK, so a PR write
 *      attempted while the host is down is denied locally instead of running
 *      unattached. That is the whole reason this is a dependency-free `.mjs`
 *      and not a `.ts` module in the server bundle.
 *
 * ## The two tables, and why a PR is in exactly one
 *
 * `prActionAttach` is the user's rule: an action that WRITES to the PR makes
 * this task OWN it (`task_pr` — the poller drives the task's column off it); an
 * action that only says something about it makes the task TRACK it
 * (`task_tracking_pr` — the poller never drives a task off it). Owned wins when
 * both happen, which `attachPr` (lib/tasks) enforces; see the role note below
 * for why that promotion can't run away with a reviewer's column.
 */

/** Every action the `pr` MCP tool accepts. The Bash deny list is derived from
 *  this, so adding a row here closes that door in the same commit. */
export const PR_ACTIONS = /** @type {const} */ ([
  "create",
  "edit",
  "ready",
  "draft",
  "reopen",
  "merge",
  "close",
  "comment",
  "reply",
  "approve",
  "request_changes",
  "track",
  "threads",
  "resolve",
]);

/** The actions that WRITE to the PR ⇒ `task_pr`. Everything else is a comment
 *  or a verdict ⇒ `task_tracking_pr`. `track` is the explicit "watch this, I
 *  did not make it" and is tracked by definition, and `threads` is a READ that
 *  attaches nothing at all (lib/pr_act skips it, for the reason `prBashAction`
 *  leaves reads null: a listing is not a claim on the PR). */
const OWNING_ACTIONS = new Set([
  "create",
  "edit",
  "ready",
  "draft",
  "reopen",
  "merge",
  "close",
]);

/** Which table this action attaches the PR to. */
export function prActionAttach(action) {
  return OWNING_ACTIONS.has(action) ? "owned" : "tracked";
}

/**
 * What happens when `role` asks for `action`:
 *
 *   "queue"  → a `pr_comment_queue` row the user approves (lib/pr_comment_queue).
 *   "direct" → the host runs `gh` now and answers with the result.
 *   "deny"   → refused, with `prPolicyDenyReason` saying why.
 *
 * Two roles are not the default, and the names are confusingly close because
 * they predate this file:
 *
 *   `pr_review`   — the PRs page's READ-ONLY reviewer (lib/pr_review_task). It
 *                   reviews somebody else's PR and a human decides it, so it may
 *                   comment and approve and nothing else. It therefore never
 *                   reaches an owning action, which is what keeps
 *                   `finishReviewTasksForPr` working: that closes a reviewer
 *                   task off the PR it TRACKS, and a reviewer that owned its
 *                   subject would start being driven by the poller off a PR it
 *                   does not control.
 *   `pr_reviewer` — the Orchestrator's CARD reviewer (orchestrator_dispatch
 *                   `launchStageAgent`). It is a writer: it rebases, force-pushes
 *                   and merges the card's PR, and Building is zero-human by
 *                   construction, so its merge must NOT wait for an approval it
 *                   will never get. It may not `create` — a card's PR is the
 *                   worker's.
 */
export function prActionPolicy(action, role) {
  if (!(/** @type {readonly string[]} */ (PR_ACTIONS).includes(action))) return "deny";
  // `track` names a PR, `threads` reads one. Neither reaches GitHub with
  // anything to approve, so no role is refused either and neither is queueable.
  if (action === "track" || action === "threads") return "direct";

  // The USER, clicking it themselves (POST /api/v2/tasks/{id}/pr-act — the
  // Focus page's Post LGTM and Merge). Never a run's stamped role: no session
  // is `user`, and the route that passes it takes no run. Everything runs now,
  // because the review buffer exists to put a human in front of what an agent
  // wants to send and this IS the human — queueing their own click for their
  // own approval is the one shape that cannot be right.
  if (role === "user") return "direct";

  if (role === "pr_review") {
    // `reply` rides with `comment` — answering the thread a point was made in
    // IS the reviewer's job, and it is the same act in the right place.
    // Not `resolve`: marking a thread resolved says the point was dealt with,
    // and on somebody else's PR that is the author's call, not the reviewer's.
    // Everyone else QUEUES it — see the note on `resolve` below.
    return action === "comment" || action === "reply" || action === "approve"
      ? "queue"
      : "deny";
  }
  if (role === "pr_reviewer") {
    if (action === "create") return "deny";
    // Its merge is the gate that advances the card; a queued one would park a
    // project that has no human in it.
    return OWNING_ACTIONS.has(action) && action !== "close" ? "direct" : "queue";
  }
  // Every other session — a worker, a user-driven task, the Manager. NOTHING it
  // does to a pull request reaches GitHub unreviewed: `create` is the single
  // direct action, and every later touch — the description and title (`edit`),
  // taking it out of draft, reopening, merging, closing, the comments, the
  // verdicts and `resolve` — parks in the review buffer.
  //
  // `create` stays direct because a PR that does not exist yet has nothing to
  // approve: the url comes back in the same call, and it is the url that
  // attaches the work to the board (In Review, the poller, the epic label).
  //
  // `resolve` sits with the comments and verdicts for its own reason: a
  // resolved thread is what a reviewer READS as "dealt with", and an agent that
  // resolves a point it did not actually fix erases the review. It posts no
  // words, so it is the one buffered row whose `body` is an id rather than
  // prose — see lib/pr_comment_queue. An `edit` is the other shape: its body is
  // the JSON of what it changes, because one edit can set the description, the
  // title and the base at once.
  return action === "create" ? "direct" : "queue";
}

/** Why this role may not do this, for the tool's refusal. */
export function prPolicyDenyReason(action, role) {
  if (!(/** @type {readonly string[]} */ (PR_ACTIONS).includes(action))) {
    return `unknown action "${action}" — one of: ${PR_ACTIONS.join(", ")}`;
  }
  if (role === "pr_review") {
    return (
      `a read-only PR reviewer may only "comment", "reply" and "approve" — "${action}" is refused. ` +
      `Decisions about someone's PR belong to its author and the user.`
    );
  }
  if (role === "pr_reviewer" && action === "create") {
    return `the card's pull request belongs to its worker — a reviewer does not open one.`;
  }
  return `"${action}" is not available to this session.`;
}

/**
 * The action a Bash command performs on a PR, or null when it performs none.
 *
 * READS STAY NULL, deliberately. `gh pr view`, `gh pr list`, `gh pr diff`,
 * `gh search prs` and `git log` routinely surface PR urls from other repos, and
 * attaching those mis-attributes them to whichever session happened to print
 * one. A write is marked by the subcommand, or — for an agent whose `gh` can't
 * resolve github.com and falls back to curl (one ticket opened three PRs that
 * way) — by an HTTP method against a pulls endpoint.
 *
 * ONE GraphQL mutation is classified: resolving a review thread, which has no
 * REST spelling at all, so GraphQL is not a workaround there but the only way.
 * Every other mutation stays unclassified and meets `isDirectGithubPublishCommand`'s
 * final deny (lib/outbound_guard) — GraphQL can merge and comment too, and a
 * deny that names the `pr` tool is only honest for a verb the tool actually has.
 */
export function prBashAction(cmd) {
  if (typeof cmd !== "string" || !cmd) return null;

  const gh = cmd.match(
    /\bgh\s+pr\s+(create|edit|ready|draft|reopen|merge|close|comment|review|lock|unlock)\b/
  );
  if (gh) {
    const verb = gh[1];
    // `lock`/`unlock` change the PR's own state like an edit does; they have no
    // tool action of their own because nothing has asked for one.
    if (verb === "lock" || verb === "unlock") return "edit";
    if (verb === "review") {
      if (/--approve\b/.test(cmd)) return "approve";
      if (/--request-changes\b/.test(cmd)) return "request_changes";
      return "comment";
    }
    return verb;
  }
  if (/\bgh\s+issue\s+comment\b/.test(cmd)) return "comment";

  // `gh api graphql` with the review-thread mutations: the tool's `resolve` and
  // `reply` are the doors, and the deny points at the right one. Both are
  // classified for the same reason — each is a verb the tool actually has.
  if (/\bgh\s+api\s+graphql\b/.test(cmd)) {
    if (/\b(un)?resolveReviewThread\b/.test(cmd)) return "resolve";
    if (/\baddPullRequestReviewThreadReply\b/.test(cmd)) return "reply";
  }

  // The REST spellings, by whichever client reaches them. The method gate is
  // what keeps this honest — a GET of the same path LISTS pull requests.
  const isApi = /\bgh\s+api\b|api\.github\.com\//.test(cmd);
  const method = cmd.match(/(?:-X|--request|--method)[\s=]*["']?(POST|PATCH|PUT|DELETE)\b/i);
  const ghApiWrite = isApi && /(^|\s)-(f|F|d)([\s=@"']|$)|--(field|raw-field|input|data)\b/.test(cmd);
  if (!method && !ghApiWrite) return null;
  const verb = (method?.[1] ?? "POST").toUpperCase();

  // Both shapes: `/pulls/<n>/comments` posts a new one, `/pulls/comments/<id>`
  // edits or deletes an existing one. The `<n>/` segment is optional for
  // exactly that reason — dropping it was how an edit of a posted review
  // comment slipped the guard.
  // The REST reply — `/pulls/<n>/comments/<id>/replies` — before the general
  // comment match, so the deny names the verb that would have done it.
  if (/\/pulls\/(\d+\/)?comments\/\d+\/replies\b/.test(cmd)) return "reply";
  if (/\/(pulls|issues)\/(\d+\/)?(comments|reviews)\b/.test(cmd)) return "comment";
  if (/\/pulls\/\d+\/merge\b/.test(cmd)) return "merge";
  // The COLLECTION endpoint opens one; `/pulls/<n>` edits an existing PR.
  if (/\/pulls(?![/\w])/.test(cmd) && verb === "POST") return "create";
  if (/\/pulls\/\d+(?![/\w])/.test(cmd) && (verb === "PATCH" || verb === "PUT")) return "edit";
  return null;
}

/** The deny shown when a PR action is attempted from Bash. Role-independent on
 *  purpose: Bash is never the door, and which actions this particular session
 *  may then take is the TOOL's decision (`prActionPolicy`), reported with the
 *  session's own role attached. */
export function prBashDenyReason(action) {
  return (
    `StackBoard blocks acting on a pull request from a shell command — this one would "${action}" it. ` +
    `Use the \`pr\` MCP tool instead: \`pr(action: "${action}", …)\`. ` +
    `It is the only door, and it is what attaches the PR to this task — a PR touched past it is invisible to the board. ` +
    `Actions: create, edit, ready, draft, reopen, merge, close, comment, reply, approve, request_changes, track, threads, resolve. ` +
    `Some are queued for the user to approve (the tool says which when you call it); the rest run immediately and answer with the result.`
  );
}

/** The deny for a PR write attempted while the host is unreachable
 *  (hooks/post-hook.mjs decides this with no network). Fail CLOSED here and
 *  open everywhere else: a PR opened during a restart is a PR attached to
 *  nothing, and a retry costs the agent one turn. */
export function prHostDownDenyReason(action) {
  return (
    `StackBoard is restarting, so this "${action}" cannot be recorded against the task right now. ` +
    `Wait a few seconds and call the \`pr\` MCP tool — \`pr(action: "${action}", …)\`. ` +
    `Do NOT work around this with a shell command: a pull request opened while the board is down is attached to nothing.`
  );
}
