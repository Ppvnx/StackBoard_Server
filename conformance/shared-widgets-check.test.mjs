/**
 * Guards D20's shared-primitive audit: `scripts/check-shared-widgets.sh` really
 * fails when a second status dot, Markdown renderer or highlighter appears in
 * the Flutter client — or when the ONE terminal stops being mounted at one of
 * its seven surfaces.
 *
 * The failure this catches is the check rotting into a no-op. D20's whole claim
 * is that "one shared widget" is checkable by grep, and a grep that has silently
 * stopped matching — a renamed file, a tightened pattern, a `|| true` in the
 * wrong place — passes forever while fifteen screens each grow their own dot.
 * So both directions are asserted here rather than trusted.
 *
 * Nothing mutates the working tree: each case runs against a COPY holding only
 * what the check reads, which doubles as proof it needs no Flutter, no
 * `node_modules` and no board.
 */
import assert from "node:assert/strict";
import { spawnSync } from "node:child_process";
import fs from "node:fs";
import os from "node:os";
import path from "node:path";
import { fileURLToPath } from "node:url";
import { after, describe, it } from "node:test";

const REPO_ROOT = path.resolve(path.dirname(fileURLToPath(import.meta.url)), "..");

/** Everything the check script touches, and nothing else. */
const COPIED = ["flutter_client/lib", "scripts/check-shared-widgets.sh"];

const temps = [];

function sandbox() {
  const dir = fs.mkdtempSync(path.join(os.tmpdir(), "stackboard-widgets-"));
  temps.push(dir);
  for (const rel of COPIED) {
    const target = path.join(dir, rel);
    fs.mkdirSync(path.dirname(target), { recursive: true });
    fs.cpSync(path.join(REPO_ROOT, rel), target, { recursive: true });
  }
  return dir;
}

const check = (dir) =>
  spawnSync("bash", [path.join(dir, "scripts", "check-shared-widgets.sh")], { encoding: "utf8" });

/** A screen file, as a later card would edit its own. */
const screen = (dir, name = "board.dart") =>
  path.join(dir, "flutter_client", "lib", "screens", name);

after(() => {
  for (const dir of temps) fs.rmSync(dir, { recursive: true, force: true });
});

describe("the shared-primitive audit", () => {
  it("passes on the committed tree", () => {
    const run = check(sandbox());
    assert.equal(run.status, 0, `expected a clean tree to pass:\n${run.stdout}${run.stderr}`);
    assert.match(run.stdout, /one StatusIndicator, one MarkdownView, one CodeView/);
    assert.match(run.stdout, /one AppDropdown, one AppButton/);
    assert.match(run.stdout, /one AppChip, one EmptyState/);
    assert.match(run.stdout, /one terminal, mounted at all 7 of its surfaces/);
  });

  for (const widget of [
    "StatusIndicator",
    "MarkdownView",
    "CodeView",
    "AppDropdown",
    "AppButton",
    "AppSpinner",
    "AppChip",
    "EmptyState",
  ]) {
    it(`fails when a screen defines a second ${widget}`, () => {
      const dir = sandbox();
      fs.appendFileSync(
        screen(dir),
        `\nclass ${widget} extends StatelessWidget {\n  const ${widget}({super.key});\n}\n`
      );

      const run = check(dir);
      assert.notEqual(run.status, 0, `a duplicate ${widget} must fail the check`);
      assert.match(run.stderr, new RegExp(`${widget} is defined 2 times`));
    });

    it(`fails when ${widget} disappears from its documented file`, () => {
      // Catches the rot directly: a renamed or deleted primitive must break the
      // check rather than leaving it matching nothing forever.
      const dir = sandbox();
      const file = path.join(dir, "flutter_client", "lib", "ui");
      for (const name of fs.readdirSync(file)) {
        const full = path.join(file, name);
        const source = fs.readFileSync(full, "utf8");
        if (!new RegExp(`^class ${widget}\\b`, "m").test(source)) continue;
        // Anchored exactly as the check's own pattern is: a plain string replace
        // renames `class AppDropdownItem` — the first match in that file — and
        // leaves the primitive itself in place, so the case passes for the wrong
        // reason.
        fs.writeFileSync(
          full,
          source.replace(new RegExp(`^class ${widget}\\b`, "m"), `class Renamed${widget}`)
        );
      }

      const run = check(dir);
      assert.notEqual(run.status, 0, `a missing ${widget} must fail the check`);
      assert.match(run.stderr, new RegExp(`${widget} is defined 0 times`));
    });
  }

  it("fails when a screen imports a highlighter or Markdown parser of its own", () => {
    for (const pkg of ["re_highlight/re_highlight.dart", "markdown_widget/markdown_widget.dart"]) {
      const dir = sandbox();
      const file = screen(dir, "orchestrator.dart");
      fs.writeFileSync(file, `import 'package:${pkg}';\n${fs.readFileSync(file, "utf8")}`);

      const run = check(dir);
      assert.notEqual(run.status, 0, `importing ${pkg} from a screen must fail the check`);
      assert.match(run.stderr, /imported outside .*\/ui\//);
      assert.match(run.stderr, /orchestrator\.dart/);
    }
  });

  it("fails when a screen grows its own chip or empty state", () => {
    // The eleven copies all arrived under one of these five names, so the names
    // are what the check bans. `_EmptyLane` (the board's drop target) must NOT
    // trip it — it is a lane, not an empty state.
    for (const name of ["_Chip", "_Tag", "_Pill", "_Badge", "_Empty"]) {
      const dir = sandbox();
      fs.appendFileSync(
        screen(dir, "prs.dart"),
        `\nclass ${name} extends StatelessWidget {\n  const ${name}({super.key});\n}\n`
      );

      const run = check(dir);
      assert.notEqual(run.status, 0, `a hand-rolled ${name} must fail the check`);
      assert.match(run.stderr, /grows its own chip \/ empty state/);
      assert.match(run.stderr, /prs\.dart/);
    }

    const clean = sandbox();
    fs.appendFileSync(
      screen(clean, "prs.dart"),
      "\nclass _EmptyLane extends StatelessWidget {\n  const _EmptyLane({super.key});\n}\n"
    );
    assert.equal(check(clean).status, 0, "_EmptyLane is a lane, not an empty state");
  });

  it("fails when a screen paints its own status dot", () => {
    const dir = sandbox();
    fs.appendFileSync(
      screen(dir, "sessions.dart"),
      "\nconst liveDot = BoxDecoration(shape: BoxShape.circle, color: Colors.green);\n"
    );

    const run = check(dir);
    assert.notEqual(run.status, 0, "a hand-rolled dot must fail the check");
    assert.match(run.stderr, /paints its own status dot/);
    assert.match(run.stderr, /sessions\.dart/);
  });

  it("fails when a screen builds a raw Material dropdown", () => {
    // The way an unfilterable selector comes back is not a second AppDropdown —
    // it is one screen reaching for Material's directly, which compiles, renders
    // and simply cannot be typed in.
    for (const raw of [
      "DropdownButton<String>(value: null, items: const [], onChanged: null)",
      "DropdownButtonFormField<String>(items: const [], onChanged: null)",
      "DropdownMenu<String>(dropdownMenuEntries: const [])",
    ]) {
      const dir = sandbox();
      fs.appendFileSync(screen(dir, "cron.dart"), `\nfinal picker = ${raw};\n`);

      const run = check(dir);
      assert.notEqual(run.status, 0, `${raw} must fail the check`);
      assert.match(run.stderr, /raw Material dropdown/);
      assert.match(run.stderr, /cron\.dart/);
    }
  });

  it("fails when a screen builds a raw Material button", () => {
    // The way a tooltip-less, cursor-inconsistent button comes back is not a
    // second AppButton — it is one screen reaching for Material's directly, which
    // compiles and renders and simply carries no hover help.
    for (const raw of [
      "OutlinedButton(onPressed: null, child: Text('x'))",
      "FilledButton(onPressed: null, child: Text('x'))",
      "TextButton(onPressed: null, child: Text('x'))",
      "IconButton(onPressed: null, icon: Icon(Icons.add))",
      "FilledButton.icon(onPressed: null, icon: Icon(Icons.add), label: Text('x'))",
    ]) {
      const dir = sandbox();
      fs.appendFileSync(screen(dir, "cron.dart"), `\nfinal btn = ${raw};\n`);

      const run = check(dir);
      assert.notEqual(run.status, 0, `${raw} must fail the check`);
      assert.match(run.stderr, /raw Material button/);
      assert.match(run.stderr, /cron\.dart/);
    }
  });

  it("fails when a screen builds a raw loading wheel", () => {
    // The way four sizes of spinner come back is not a second AppSpinner — it is
    // one screen reaching for Material's indicator, which renders a 36px 4px-stroke
    // wheel in the theme's primary and looks nothing like the other thirty.
    const dir = sandbox();
    fs.appendFileSync(
      screen(dir, "stats.dart"),
      "\nfinal busy = Center(child: CircularProgressIndicator(strokeWidth: 2));\n"
    );

    const run = check(dir);
    assert.notEqual(run.status, 0, "a raw CircularProgressIndicator must fail the check");
    assert.match(run.stderr, /raw CircularProgressIndicator/);
    assert.match(run.stderr, /stats\.dart/);
  });

  it("still allows a progress BAR, which is not a loading wheel", () => {
    // `LinearProgressIndicator(value: …)` shows a fraction somebody actually
    // knows — the host-start gate, the Costs budget meter — and is deliberately
    // outside the rule.
    const dir = sandbox();
    fs.appendFileSync(
      screen(dir, "costs.dart"),
      "\nfinal bar = LinearProgressIndicator(value: 0.5, minHeight: 4);\n"
    );
    assert.equal(check(dir).status, 0, `${check(dir).stderr}`);
  });

  it("still allows AppIconButton, .styleFrom and a doc mention of the widgets AppButton replaces", () => {
    // The rule matches a CONSTRUCTOR with a leading non-word guard, so the
    // wrapper's own call sites, the `.styleFrom` style helper and a header that
    // explains what it replaces all read clean.
    const dir = sandbox();
    fs.appendFileSync(
      screen(dir, "cron.dart"),
      "\nfinal a = AppIconButton(tooltip: 'x', icon: Icon(Icons.add), onPressed: null);\n" +
        "final b = OutlinedButton.styleFrom(side: BorderSide.none);\n" +
        "/// A drop-in for `OutlinedButton` / `IconButton` — see AppButton.\n"
    );
    assert.equal(check(dir).status, 0, `${check(dir).stderr}`);
  });

  it("fails when a screen raises a SnackBar", () => {
    // The second transient surface. A bar at the bottom of the window and a
    // card stack at the bottom-left corner are two places the same click can
    // speak from, and the card is drawn on top of the bar — which is what the
    // toast stack became the one of.
    const dir = sandbox();
    fs.appendFileSync(
      screen(dir, "prs.dart"),
      "\nScaffoldMessenger.of(context).showSnackBar(SnackBar(content: Text('x')));\n"
    );

    const run = check(dir);
    assert.notEqual(run.status, 0, "a SnackBar must fail the check");
    assert.match(run.stderr, /a SnackBar is raised/);
    assert.match(run.stderr, /prs\.dart/);
  });

  it("still lets the toast file's header name the surface it replaced", () => {
    // The rule matches a CONSTRUCTOR and `showSnackBar(`, so `hideCurrentSnackBar()`
    // and a prose mention in `lib/shell/toasts.dart` both read clean — the file
    // that explains why SnackBar is gone has to be able to say the word.
    const dir = sandbox();
    fs.appendFileSync(
      screen(dir, "cron.dart"),
      "\n// Not [ScaffoldMessenger]/SnackBar, whose queue is one-at-a-time.\n" +
        "/// What `hideCurrentSnackBar()` did at the two call sites that replace.\n"
    );
    assert.equal(check(dir).status, 0, `${check(dir).stderr}`);
  });

  it("fails when a screen mounts a second SelectionArea", () => {
    // The shell owns selection for the whole client. A nested SelectionArea is
    // two SelectableRegions over one drag — and the only nested
    // SelectionContainer the client would have, which is the Flutter 3.44.9
    // path that asserts out of a microtask when the selectables change under a
    // live selection.
    const dir = sandbox();
    fs.appendFileSync(screen(dir, "orchestrator.dart"), "\nfinal sel = SelectionArea(child: Text('x'));\n");

    const run = check(dir);
    assert.notEqual(run.status, 0, "a second SelectionArea must fail the check");
    assert.match(run.stderr, /a second SelectionArea is mounted/);
    assert.match(run.stderr, /orchestrator\.dart/);
  });

  it("still lets a doc comment name the widget AppDropdown replaces", () => {
    // The rule matches a CONSTRUCTOR, not a mention: `AppDropdown`'s own header
    // explains that it is a drop-in for `DropdownButton<T>`, and a check that
    // forbade saying so would forbid explaining itself.
    const dir = sandbox();
    fs.appendFileSync(
      screen(dir, "cron.dart"),
      "\n/// Not a bare `DropdownButton` / `DropdownButtonFormField<String>` — see AppDropdown.\n"
    );
    assert.equal(check(dir).status, 0);
  });

  // ── the terminal, D20's fourth primitive (M2-F29) ───────────────────────
  //
  // Seven SURFACES across six files, so the failure that matters is not "the
  // widget vanished" — it is a screen quietly losing its pane while the tiles
  // above it still render, which looks like a finished page that never shows
  // any output.

  it("fails when TerminalSurround is defined twice", () => {
    const dir = sandbox();
    fs.appendFileSync(
      screen(dir),
      "\nclass TerminalSurround extends StatelessWidget {\n" +
        "  const TerminalSurround({super.key});\n}\n"
    );

    const run = check(dir);
    assert.notEqual(run.status, 0, "a second terminal widget must fail the check");
    assert.match(run.stderr, /TerminalSurround is defined 2 times/);
  });

  for (const [surface, file] of [
    ["the Agents Runs tab", "agent_runs.dart"],
    ["the sessions grid", "sessions.dart"],
    ["an Orchestrator card", "orchestrator.dart"],
    ["the manager pool", "manager.dart"],
  ]) {
    it(`fails when ${surface} stops mounting the terminal`, () => {
      const dir = sandbox();
      const target = screen(dir, file);
      fs.writeFileSync(
        target,
        fs.readFileSync(target, "utf8").replaceAll("TerminalSurround(", "_NoTerminal(")
      );

      const run = check(dir);
      assert.notEqual(run.status, 0, `${surface} losing its terminal must fail the check`);
      assert.match(run.stderr, /mounts no terminal/);
    });
  }

  it("fails when the shared task terminal goes away", () => {
    // Every task's terminal — /tasks/:id, Focus, Action Items — is ONE
    // component in sessions.dart. The grid there still mounts a surround, so
    // only the component's own name tells the two surfaces apart.
    const dir = sandbox();
    const target = screen(dir, "sessions.dart");
    fs.writeFileSync(
      target,
      fs.readFileSync(target, "utf8").replaceAll("class TaskTerminal", "class _GoneTerminal")
    );

    const run = check(dir);
    assert.notEqual(run.status, 0, "losing the shared task terminal must fail the check");
    assert.match(run.stderr, /a task's terminal .* is not distinguishable/);
  });

  it("fails when one of the Terminal page's two pane kinds loses its family", () => {
    // An agent pane and a login shell are ONE terminal, parameterised by kind,
    // in one file — so "the file mounts a terminal" cannot tell them apart, and
    // only the family names can.
    const dir = sandbox();
    const target = screen(dir, "terminal.dart");
    fs.writeFileSync(
      target,
      fs.readFileSync(target, "utf8").replaceAll("TerminalFamily.shell", "TerminalFamily.chat")
    );

    const run = check(dir);
    assert.notEqual(run.status, 0, "a live page losing its family must fail the check");
    assert.match(run.stderr, /login-shell pane is not distinguishable/);
  });

  it("still allows the primitives themselves to draw circles and import renderers", () => {
    // The rules are scoped to `lib/ui/`'s CALLERS; the primitives are where the
    // circle and the parser are supposed to live, and a check that forbade them
    // there would forbid the widgets it exists to protect.
    const dir = sandbox();
    const ui = path.join(dir, "flutter_client", "lib", "ui");
    const source = fs.readFileSync(path.join(ui, "status_indicator.dart"), "utf8");

    assert.match(source, /BoxShape\.circle/, "the one dot is painted in lib/ui/");
    assert.equal(check(dir).status, 0);
  });
});
