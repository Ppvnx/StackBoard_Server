/**
 * The Confluence short link decode (lib/confluence_url.mjs).
 *
 * `/wiki/x/<id>` is the page id's bytes LITTLE-ENDIAN in base64url — the form
 * stored whenever a REST write's response was truncated away — and it carries
 * no page title, which is why the host has to turn it back into an id and ask.
 * The pairs below are Confluence's own `_links.tinyui` for those page ids, so a
 * flipped byte order fails here rather than 404ing silently at request time.
 */
import assert from "node:assert/strict";
import { describe, it } from "node:test";
import { confluenceContentId } from "../lib/confluence_url.mjs";

const SITE = "https://acme.atlassian.net/wiki";

describe("confluenceContentId", () => {
  it("decodes a short link back to the page id", () => {
    assert.equal(confluenceContentId(`${SITE}/x/AQAlUAE`), "5639569409");
    assert.equal(confluenceContentId(`${SITE}/x/AgAlUAE`), "5639569410");
    assert.equal(confluenceContentId(`${SITE}/x/RABT7w`), "4015194180");
  });

  it("takes the id straight out of a titled page url", () => {
    assert.equal(
      confluenceContentId(`${SITE}/spaces/BAC/pages/4015194180/Experiment+Deployment`),
      "4015194180"
    );
    assert.equal(confluenceContentId(`${SITE}/pages/4015194180`), "4015194180");
    // The editor's own url, which is what a `/wiki/spaces/…/pages/edit-v2/<id>`
    // tool call records.
    assert.equal(confluenceContentId(`${SITE}/spaces/BAC/pages/edit-v2/5639569409`), "5639569409");
  });

  it("takes the id out of the other things a space holds", () => {
    // A database, a whiteboard and a folder are all recorded (the hook watches
    // `/wiki/spaces/`, not `/wiki/spaces/…/pages/`) and all have a title.
    assert.equal(confluenceContentId(`${SITE}/spaces/ENG/database/4032922095`), "4032922095");
    assert.equal(confluenceContentId(`${SITE}/spaces/ENG/whiteboard/4032922095`), "4032922095");
    assert.equal(confluenceContentId(`${SITE}/spaces/ENG/folder/4032922095`), "4032922095");
  });

  it("names no page on a host we hold no credentials for", () => {
    assert.equal(confluenceContentId("https://docs.google.com/document/d/1OpXbxbQ"), null);
    assert.equal(confluenceContentId("https://www.notion.so/Design-Notes-abc123"), null);
    assert.equal(confluenceContentId(`${SITE}/spaces/BAC/overview`), null);
    // An endpoint an agent curled, not a page — and the one carrying an
    // unexpanded shell variable has no id to find at all.
    assert.equal(confluenceContentId(`${SITE}/api/v2/pages/$id`), null);
    assert.equal(confluenceContentId(""), null);
  });
});
