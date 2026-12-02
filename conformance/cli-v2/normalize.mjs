/**
 * Canonicalise CLI output so a golden file can be compared byte-for-byte.
 *
 * Only what genuinely varies between runs is replaced — row ids, relative
 * times, unread counts, the fixture repo's temp path. Everything else, the
 * COLUMN ALIGNMENT above all, is what the goldens exist to pin: the whole
 * claim of M1-F20 is that moving `cli/stackboard.mjs` onto `/api/v2` changed
 * nothing a user or a Manager agent can see.
 *
 * The id and notification-id substitutions replace the padded FIELD, not just
 * the number, so a two-digit id and a three-digit one normalise to the same
 * width and the columns still line up. That holds for ids up to four digits;
 * beyond that a golden fails loudly rather than drifting silently, which is the
 * right way round.
 */

/** `printTaskRow`'s id field: two spaces + `#<id>`.padEnd(5). */
const TASK_ROW_ID = /^ {2}#\d+ */gm;
/** `printNotificationLine`'s id field: `[<id>]`.padEnd(6) + one separator. */
const NOTIFICATION_ID = /\[\d+\] */g;

export function normalize(text) {
  return (
    String(text)
      .replace(TASK_ROW_ID, "  #ID  ")
      .replace(NOTIFICATION_ID, "[#]    ")
      // Every other id mention — `task #12`, `run #5`, `PR #1234` — is inline,
      // so its width does not carry a column.
      .replace(/#\d+/g, "#ID")
      // relTime(): "12s ago", "3m ago", "5h ago", "2d ago", and the em-dash.
      .replace(/\b\d+[smhd] ago\b/g, "<ago>")
      .replace(/\b\d+ unread\b/g, "<n> unread")
      .replace(/\bshowing \d+\b/g, "showing <n>")
      .replace(/^(\w[\w ]*) \((\d+)\)$/gm, "$1 (<n>)")
      .replace(/\b\d+ tasks?\b/g, "<n> tasks")
      .replace(/\b\d+ messages? pending\b/g, "<n> messages pending")
      .replace(/\b\d+k ctx\b/g, "<n>k ctx")
      // The fixture repo and its worktree live in temp dirs named per process.
      .replace(/\S*sb-fixture-repo-[\w.-]+/g, "<repo-dir>")
      .replace(/\S*[/\\]worktrees[/\\]\S*/g, "<worktree>")
      // The fixture task's key, and the branch cut from it — whose prefix is
      // `settings.branch_prefix`, i.e. the machine's own default.
      .replace(/\S*\/sbfix[a-z0-9]+\b/gi, "<branch>")
      .replace(/\bSBFIX[A-Z0-9]+\b/gi, "<fixture-key>")
      // Ids inside the commands the CLI suggests next ("set with: …").
      .replace(/\b(task (?:status|show|conversation|pr|ci|inject|answer|decision)) \d+/g, "$1 <id>")
      // Absolute dates (`notifications show` prints toLocaleString()).
      .replace(/\b\d{1,2}\/\d{1,2}\/\d{4}, \d{1,2}:\d{2}:\d{2}\s?[AP]M\b/g, "<date>")
      .trimEnd() + "\n"
  );
}

/**
 * The subset of a list rendering this suite can assert deterministically: the
 * structural lines, plus the one row belonging to the fixture this test seeded.
 *
 * `npm test` runs its files in parallel against ONE shared host, so sibling
 * files' tasks and notifications land in the same list. Their COUNTS are
 * tokenised by `normalize`; their ROWS are dropped here. What remains is the
 * layout — every column header in lane order, the summary line, and one real
 * row rendered in full.
 */
export function keepStructureAnd(text, marker) {
  return text
    .split("\n")
    .filter((line) => !line.startsWith("  #") || line.includes(marker))
    .filter((line) => !/^[●○] /.test(line.trim()) || line.includes(marker))
    .join("\n");
}
