/**
 * M3-F12 (D5) — the iOS build must keep CLAIMING push, and no build in either
 * gate can tell you when it stops.
 *
 * `scripts/ios-release.sh` refuses to ship an archive whose binary lacks
 * `aps-environment`, but that runs on a release, not on a card. The only iOS
 * build in `scripts/flutter-gate.sh` is `flutter build ios --simulator --debug`,
 * and a simulator build does not code-sign at all: `CODE_SIGN_ENTITLEMENTS`
 * could be deleted from all three Runner configurations and every gate on this
 * project would stay green.
 *
 * The failure that hides behind that is silent by construction — an app that
 * requests no `aps-environment` signs, uploads, installs and runs perfectly,
 * and `lib/push/push_client.dart`'s `getToken()` resolves to null forever with
 * no error on either side. So the committed configuration is asserted here
 * instead, statically.
 *
 * Same shape and same reason as `test/windows-msi.test.mjs`: packaging
 * configuration that no build on this machine can verify. Pure file reads — no
 * Xcode, no Flutter, no network, no board.
 */
import assert from "node:assert/strict";
import fs from "node:fs";
import path from "node:path";
import { fileURLToPath } from "node:url";
import { describe, it } from "node:test";

const REPO = path.resolve(path.dirname(fileURLToPath(import.meta.url)), "..");
const IOS = path.join(REPO, "flutter_client", "ios");
const ENTITLEMENTS_REL = "Runner/Runner.entitlements";

const read = (p) => fs.readFileSync(p, "utf8");

describe("iOS push entitlement (M3-F12, D5)", () => {
  it("Runner.entitlements requests aps-environment=production", () => {
    const xml = read(path.join(IOS, ENTITLEMENTS_REL));
    const value = xml.match(/<key>aps-environment<\/key>\s*<string>([^<]*)<\/string>/)?.[1];
    assert.equal(
      value,
      "production",
      "aps-environment must be 'production': the App Store archive is the only signed iOS build " +
        "this project makes, and 'development' would be rejected against the App Store profile",
    );
  });

  it("every Runner build configuration points at it", () => {
    const pbx = read(path.join(IOS, "Runner.xcodeproj", "project.pbxproj"));
    // The Runner target's three configurations are Debug, Release and Profile.
    // They are the only ones carrying CURRENT_PROJECT_VERSION = $(FLUTTER_BUILD_NUMBER),
    // which is what makes that a reliable count of them without parsing the pbxproj.
    const configs = pbx.match(/CURRENT_PROJECT_VERSION = "\$\(FLUTTER_BUILD_NUMBER\)";/g) ?? [];
    assert.equal(configs.length, 3, "expected the Runner target's Debug, Release and Profile configurations");

    const wired = pbx.match(/CODE_SIGN_ENTITLEMENTS = Runner\/Runner\.entitlements;/g) ?? [];
    assert.equal(
      wired.length,
      configs.length,
      "each Runner configuration must set CODE_SIGN_ENTITLEMENTS — a configuration that misses it " +
        "builds and signs happily and receives no notification",
    );
  });

  it("the release script never leaves signing settings in the committed project", () => {
    // It mutates the pbxproj to scope manual signing to Runner and restores it
    // from a trap. If the committed project ever carries a profile specifier,
    // either the trap failed or someone committed a machine-local run: that name
    // exists only after asc-provision.mjs has run on THIS Mac.
    const pbx = read(path.join(IOS, "Runner.xcodeproj", "project.pbxproj"));
    assert.doesNotMatch(pbx, /PROVISIONING_PROFILE_SPECIFIER/);
    assert.doesNotMatch(pbx, /CODE_SIGN_STYLE = Manual/);
  });

  it("export compliance is declared, so a build is not held back from testers", () => {
    // Unset, App Store Connect asks the "Missing Compliance" question on every
    // upload and the build sits unavailable until a human answers it.
    const plist = read(path.join(IOS, "Runner", "Info.plist"));
    assert.match(plist, /<key>ITSAppUsesNonExemptEncryption<\/key>\s*<false\/>/);
  });
});
