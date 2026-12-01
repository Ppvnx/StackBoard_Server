/**
 * Where the desktop client lives, and how `stackboard show` opens it.
 *
 * Both branches asserted on one machine — the resolver takes the platform as an
 * argument, which is the only reason the Windows half is testable here at all.
 * Pure static resolution: no host, no spawns, nothing touched on disk.
 */
import assert from "node:assert/strict";
import fs from "node:fs";
import path from "node:path";
import { fileURLToPath } from "node:url";
import { describe, it } from "node:test";
import {
  browserOpenArgv,
  clientAppCandidates,
  clientLaunchArgv,
  clientBuildHint,
  flutterRunSignal,
} from "../../lib/platform/client_app.mjs";

const REPO_ROOT = path.resolve(path.dirname(fileURLToPath(import.meta.url)), "..", "..");
const PATHS = { repoRoot: "/repo", home: "/Users/x", localAppData: "C:\\Users\\x\\AppData\\Local" };

describe("desktop client location", () => {
  it("prefers an install over a build output on macOS", () => {
    const found = clientAppCandidates("darwin", PATHS);
    assert.deepEqual(found, [
      "/Applications/StackBoard.app",
      "/Users/x/Applications/StackBoard.app",
      "/repo/dist/StackBoard.app",
      "/repo/flutter_client/build/macos/Build/Products/Release/StackBoard.app",
    ]);
  });

  it("uses the per-user LocalAppData install on Windows, with backslashes", () => {
    const found = clientAppCandidates("win32", PATHS);
    assert.deepEqual(found, [
      "C:\\Users\\x\\AppData\\Local\\StackBoard\\StackBoard.exe",
      "/repo\\flutter_client\\build\\windows\\x64\\runner\\Release\\StackBoard.exe",
    ]);
  });

  it("offers nothing on a platform the port does not ship", () => {
    assert.deepEqual(clientAppCandidates("linux", PATHS), []);
    assert.equal(clientBuildHint("linux"), null);
    // Not an oversight — there is no Linux runner to find.
    assert.ok(!fs.existsSync(path.join(REPO_ROOT, "flutter_client", "linux")));
  });

  it("drops candidates whose base path is unknown rather than joining undefined", () => {
    assert.deepEqual(clientAppCandidates("darwin", {}), ["/Applications/StackBoard.app"]);
    assert.deepEqual(clientAppCandidates("win32", {}), []);
  });

  it("activates an existing macOS instance instead of spawning a second", () => {
    // `open -a` hands the bundle to the launcher service, which focuses a
    // running copy — the same adopt-don't-race rule the host follows.
    assert.deepEqual(clientLaunchArgv("darwin", "/Applications/StackBoard.app"), [
      "open",
      "-a",
      "/Applications/StackBoard.app",
    ]);
  });

  it("spawns the Windows runner directly, with no shell", () => {
    const exe = "C:\\Users\\x\\AppData\\Local\\StackBoard\\StackBoard.exe";
    assert.deepEqual(clientLaunchArgv("win32", exe), [exe]);
  });

  it("names the build command per platform", () => {
    assert.equal(clientBuildHint("darwin"), "npm run macos");
    assert.match(clientBuildHint("win32"), /flutter build windows/);
  });

  it("signals a running `flutter run` per verb, and never on Windows", () => {
    assert.equal(flutterRunSignal("darwin", "reload"), "SIGUSR1");
    assert.equal(flutterRunSignal("linux", "restart"), "SIGUSR2");
    assert.equal(flutterRunSignal("win32", "restart"), null);
  });
});

describe("the paths match what the packaging actually writes", () => {
  it("macOS: the staged and built app paths are the packager's own", () => {
    const src = fs.readFileSync(path.join(REPO_ROOT, "scripts", "package-macos.mjs"), "utf8");
    assert.match(src, /APP_NAME = "StackBoard\.app"/);
    assert.match(src, /"build", "macos", "Build", "Products", "Release"/);
    assert.match(src, /DIST = join\(REPO, "dist"\)/);
  });

  it("Windows: the installer really is per-user LocalAppData\\StackBoard", () => {
    const wxs = fs.readFileSync(
      path.join(REPO_ROOT, "packaging", "windows", "StackBoard.wxs"),
      "utf8"
    );
    assert.match(wxs, /StandardDirectory Id="LocalAppDataFolder"/);
    assert.match(wxs, /Directory Id="INSTALLFOLDER" Name="StackBoard"/);
    const cmake = fs.readFileSync(
      path.join(REPO_ROOT, "flutter_client", "windows", "CMakeLists.txt"),
      "utf8"
    );
    assert.match(cmake, /set\(BINARY_NAME "StackBoard"\)/);
  });
});

describe("browserOpenArgv", () => {
  it("opens a URL with the platform's own opener", () => {
    const u = "https://example.invalid/?a=1&b=2";
    assert.deepEqual(browserOpenArgv("darwin", u), ["open", u]);
    assert.deepEqual(browserOpenArgv("win32", u), ["cmd", "/c", "start", "", u]);
  });
});
