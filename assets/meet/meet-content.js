// Google Meet live captions → StackBoard (`POST /api/v2/meet/transcript`).
//
// Meet already transcribes the call — captions must be ON (the CC button).
// This reads the caption blocks off the DOM and sends each one keyed by a stable
// id, so a block Meet edits in place (recognition refines a line for a few
// seconds) REPLACES its earlier text on the host instead of duplicating it.
//
// ONE script, two ways in. As the Chrome extension's content script
// (`chrome-extension/content.js`, a byte-identical copy held so by
// `scripts/check-meet-script.sh`) it hands lines to the service worker. As a
// BOOKMARKLET (for a Chrome whose policy blocks unpacked extensions) it runs
// inside meet.google.com and fetches the host directly: Meet's CSP has no
// connect-src, localhost is a trustworthy origin so it is not mixed content,
// and the host answers the CORS + private-network preflight for
// https://meet.google.com. The bookmarklet the app's Meetings screen copies out
// is a LOADER — it fetches `GET /api/v2/meet/script`, which is this file with
// `__HOST__` filled in, and evals it — so a fix here ships with the host and no
// bookmark is ever re-made.
//
// Meet's class names are obfuscated and rotate, so everything anchors on ARIA
// and jsname attributes and on SHAPE (a block = the avatar <img> plus a name and
// a text). If captions are on and nothing streams, REGION_SELECTORS below is
// what to fix — inspect a caption block in DevTools and add its container.
(() => {
  // The code is a path SEGMENT, not necessarily the first one: Meet now serves
  // a call at `/meet/<code>` as well as the bare `/<code>`, and an anchored
  // match made the script return here — no captions, no hello, nothing.
  const CODE = /\/([a-z]{3}-[a-z]{4}-[a-z]{3})(?![a-z-])/.exec(location.pathname)?.[1];
  if (!CODE) return;

  // One instance per page, guarded on the DOM and not on `window`: Chrome runs
  // the auto-start's AppleScript-injected JS in an isolated world with its own
  // `window`, so a bookmarklet click beside it (or the extension) would start a
  // second copy that numbers the same blocks from 1 — every line twice. The
  // document is the one thing every world shares.
  // Claimed AFTER the code, never before: Meet is an SPA, so a run on
  // `/landing` (or on a URL shape we do not know yet) would otherwise poison
  // the page for good — the tab navigates into the call without a reload and
  // every later injection, the pet's 5 s retry included, returns right here.
  const GUARD = 'data-stackboard-meet';
  if (document.documentElement.hasAttribute(GUARD)) return;
  document.documentElement.setAttribute(GUARD, '1');

  const HOST = '__HOST__';
  const viaExtension = typeof chrome !== 'undefined' && !!chrome.runtime?.id;
  // Report in the moment we run — on the "Ready to join?" screen too — so the
  // host knows the script exists and BBot stops offering the setup. (The
  // extension's service worker does this itself, on install and browser start.)
  if (!viaExtension) fetch(`${HOST}/api/v2/meet/extension`, { method: 'POST' }).catch(() => {});

  const REGION_SELECTORS = [
    'div[aria-label="Captions"]',
    'div[jsname="dsyhDe"]',
    '[aria-live="polite"]',
  ];
  // Exists only inside the call — the in-call heartbeat rides on it.
  // The `jsname` (same live sample) first — it does not change with the UI
  // language; the aria-labels are the fallback.
  const LEAVE =
    'button[jsname="CQylAd"], button[aria-label*="Leave call" i], button[aria-label*="Leave meeting" i]';
  // Meet's own captions toggle, from live DOM samples: `jsname="RrG0hf"`,
  // aria-label "Turn on captions" (icon `closed_caption_off`) while OFF and
  // "Turn off live captions" while on. Since 2026-11 it is no longer on the
  // toolbar: a "Captions and translation" button there (no jsname;
  // `aria-haspopup="dialog"`, `aria-pressed` = captions on) opens a dialog
  // holding it — rendered ~10 ms after the click, and NOT closed by the toggle,
  // so the script puts away the dialog it opened. The state is read off those
  // buttons, never off the caption region, because `[aria-live="polite"]`
  // matches other Meet chrome and read as "captions already on".
  const CC_BUTTON = 'button[jsname="RrG0hf"]';
  const CC_MENU = 'button[aria-haspopup="dialog"][aria-label*="captions" i]';
  const HEARTBEAT_MS = 10_000;
  const FLUSH_MS = 800;

  const ids = new WeakMap(); // caption block element → stable id
  let nextId = 1;
  const sent = new Map(); // id → last text sent
  // Ids the copilot has NOT taken in yet, off every ack. A block we have sent
  // and that is not in here is tinted green IN MEET, the same mark the app's
  // Meetings screen puts on a consumed line.
  let pending = new Set();
  const GREEN = 'rgba(63, 185, 80, 0.22)';
  let queued = new Map(); // id → { speaker, text } changed since the last flush
  let flushTimer = null;
  let scanTimer = null;
  let warned = false;
  let inCall = false;
  let captionClicks = 0;

  // *Analyze now*, fixed above Meet's toolbar while in the call. A one-person
  // presentation is one caption block Meet refines for minutes, which never
  // settles on the host, so the copilot's automatic turn never comes — and
  // firing it mid-slide would ask about what the presenter is about to say.
  // The press flushes what is queued with `analyze: true`; the host then hands
  // the copilot everything it has not seen, settled or not.
  const analyzeButton = document.createElement('button');
  analyzeButton.textContent = 'Analyze now';
  analyzeButton.setAttribute('aria-label', 'StackBoard: analyze the transcript now');
  Object.assign(analyzeButton.style, {
    position: 'fixed', right: '16px', bottom: '96px', zIndex: '2147483647', display: 'none',
    padding: '8px 14px', borderRadius: '20px', border: 'none', cursor: 'pointer',
    background: '#3fb950', color: '#fff', font: '500 13px system-ui, sans-serif',
    boxShadow: '0 2px 8px rgba(0,0,0,.4)',
  });
  analyzeButton.addEventListener('click', () => {
    if (flushTimer) clearTimeout(flushTimer);
    flush(true);
    analyzeButton.textContent = 'Sent';
    setTimeout(() => (analyzeButton.textContent = 'Analyze now'), 1500);
  });
  document.body.appendChild(analyzeButton);

  const idOf = (el) => {
    let id = ids.get(el);
    if (!id) ids.set(el, (id = `${Date.now().toString(36)}-${nextId++}`));
    return id;
  };

  // The meeting's NAME, when it has one. In the call it is the footer's level-1
  // heading (`jsname="NeC6gb"` from a live DOM sample — "Caleb's Farewell") and
  // that is read FIRST: the tab title only carries the name for a call opened
  // from its calendar event and reads as the bare code otherwise, which is why
  // named calls went unnamed. The tab title stays the fallback (it is there on
  // the green room too); a chat notification prefixes it with `(2) `. Empty =
  // unnamed; the host then shows the code alone.
  // IN ORDER, like REGION_SELECTORS — not one comma-joined selector: a selector
  // LIST returns the first match in DOCUMENT ORDER, which for these two is
  // always the ANCESTOR, so the inner node never won and every title was read
  // off the whole heading.
  const HEADINGS = [
    '[role="heading"][aria-level="1"] [jsname="NeC6gb"]',
    '[role="heading"][aria-level="1"]',
  ];
  // The whole heading holds Meet's measuring clone of the name beside it, so
  // its textContent is the name TWICE — the host de-doubles what lands
  // (`undoubleTitle`), since the fallback has no single-copy node to read.
  function meetingTitle() {
    let heading = '';
    for (const sel of HEADINGS) {
      const el = document.querySelector(sel);
      if (el) {
        heading = (el.textContent || '').trim();
        break;
      }
    }
    // Generous here and capped on the HOST, after it collapses the doubling —
    // cutting at 120 first is what left one record stuck at
    // "…vs S3 TablesData deletion …vs S", too mangled to recover.
    if (heading && heading !== CODE) return heading.slice(0, 400);
    const t = document.title
      .replace(/^\s*\(\d+\)\s*/, '')
      .replace(/\s*[-–—|]\s*Google Meet\s*$/i, '')
      .replace(/^\s*Meet\s*[-–—|]\s*/i, '')
      .trim();
    return t && t !== CODE ? t.slice(0, 120) : '';
  }

  const region = () => {
    for (const s of REGION_SELECTORS) {
      const el = document.querySelector(s);
      if (el) return el;
    }
    return null;
  };

  // The text-bearing leaves of a block: the first is the speaker, the rest are
  // the caption (Meet may split it into several spans).
  function readBlock(block) {
    const leaves = [...block.querySelectorAll('div,span')].filter(
      (n) => n.children.length === 0 && n.textContent.trim()
    );
    if (leaves.length < 2) return null;
    return {
      speaker: leaves[0].textContent.trim(),
      text: leaves.slice(1).map((n) => n.textContent.trim()).join(' '),
    };
  }

  // Walk up from the avatar to the smallest ancestor that reads as a block.
  function blockOf(img, reg) {
    let el = img.parentElement;
    for (let i = 0; i < 3 && el && el !== reg; i++, el = el.parentElement) {
      if (readBlock(el)) return el;
    }
    return null;
  }

  function captionsOff(btn) {
    const label = btn.getAttribute('aria-label') || '';
    if (/turn on/i.test(label)) return true;
    if (/turn off/i.test(label)) return false;
    return /closed_caption_off/.test(btn.textContent || '');
  }

  // In the call with captions off: press Meet's own button for the user. A few
  // tries at most — captions the user turned off on purpose stay off. The budget
  // is PER CALL, not per page: Meet joins and leaves without a reload, so a tab
  // that has been in and out of the same room all morning used to exhaust five
  // clicks across earlier calls and then never touch the button again.
  let menuOpened = false; // the captions dialog WE opened, still to put away
  function enableCaptions() {
    if (captionClicks >= 5) return;
    const menu = document.querySelector(CC_MENU);
    const btn = document.querySelector(CC_BUTTON);
    if (btn && captionsOff(btn)) {
      captionClicks++;
      btn.click();
      console.info('[StackBoard Meet] turned captions on');
    }
    if (menuOpened) {
      menuOpened = false;
      if (menu?.getAttribute('aria-expanded') === 'true') menu.click();
      return;
    }
    // A dialog the USER has open (`btn` present, or expanded) is left alone.
    if (btn || !menu || menu.getAttribute('aria-pressed') === 'true' || menu.getAttribute('aria-expanded') === 'true') return;
    captionClicks++;
    menuOpened = true;
    menu.click();
    // ponytail: 300 ms is 30× the measured render; a slower Meet reopens on the next pass.
    setTimeout(enableCaptions, 300);
  }

  function scan() {
    scanTimer = null;
    // Joining the call: say so NOW, so BBot flips as you join rather than at
    // the next heartbeat tick — and get captions going.
    const nowInCall = !!document.querySelector(LEAVE);
    if (nowInCall && !inCall) {
      send([]);
      // A bookmark click mid-call finds the toolbar already there; a fresh join
      // renders it a moment later, and on a slow one the CC button can take a
      // few seconds — the 10 s heartbeat alone was long enough to look broken.
      captionClicks = 0;
      for (const ms of [0, 1500, 4000, 8000]) setTimeout(enableCaptions, ms);
    }
    // Leaving: say so NOW, so the host closes the meeting (and its copilot's
    // task) at once instead of at the heartbeat's 30 s lapse.
    if (!nowInCall && inCall) send([], true);
    inCall = nowInCall;
    analyzeButton.style.display = inCall ? '' : 'none';
    const reg = region();
    if (!reg) return;
    const imgs = reg.querySelectorAll('img');
    const blocks = imgs.length ? [...imgs].map((i) => blockOf(i, reg)).filter(Boolean) : [...reg.children];
    for (const block of blocks) {
      const line = readBlock(block);
      if (!line) continue;
      const id = idOf(block);
      // The observer watches childList/characterData only, so painting here
      // cannot feed itself a mutation.
      block.style.backgroundColor = sent.has(id) && !pending.has(id) ? GREEN : '';
      if (sent.get(id) === line.text) continue;
      queued.set(id, line);
    }
    if (queued.size && !flushTimer) flushTimer = setTimeout(flush, FLUSH_MS);
  }

  function flush(analyze = false) {
    flushTimer = null;
    const lines = [...queued].map(([id, l]) => ({ id, ...l }));
    // Optimistically pending: the host marks a line dirty the moment it lands,
    // so a line must not flash green between this flush and its own ack.
    for (const l of lines) (sent.set(l.id, l.text), pending.add(l.id));
    queued = new Map();
    send(lines, false, analyze);
  }

  // The ack's `pending` is the host's dirty set; everything else we have sent is
  // the copilot's, and `scan` paints it.
  function ack(ids) {
    if (!Array.isArray(ids)) return;
    pending = new Set(ids);
    scanTimer ??= setTimeout(scan, 0);
  }

  function report(err) {
    if (err && !warned) {
      warned = true;
      console.warn(`[StackBoard Meet] host unreachable — is StackBoard running? (${err})`);
    }
    if (!err) warned = false;
  }

  function send(lines, left = false, analyze = false) {
    const title = meetingTitle();
    const body = {
      code: CODE,
      lines,
      ...(title ? { title } : {}),
      ...(left ? { left: true } : {}),
      ...(analyze ? { analyze: true } : {}),
    };
    if (viaExtension) {
      chrome.runtime.sendMessage({ type: 'meet.lines', ...body }, (r) => {
        ack(r?.pending);
        report(chrome.runtime.lastError?.message ?? (r?.ok ? null : r?.error ?? `HTTP ${r?.status}`));
      });
      return;
    }
    fetch(`${HOST}/api/v2/meet/transcript`, {
      method: 'POST',
      headers: { 'content-type': 'application/json' },
      body: JSON.stringify(body),
    })
      .then(async (r) => {
        report(r.ok ? null : `HTTP ${r.status}`);
        if (r.ok) ack((await r.json().catch(() => ({}))).pending);
      })
      .catch((e) => report(String(e)));
  }

  // The tab closing mid-call is a leave too. A beacon is the only request that
  // survives unload; text/plain keeps it preflight-free (the route parses the
  // body itself), and the host answers Meet's origin on the way back.
  window.addEventListener('pagehide', () => {
    if (!inCall) return;
    const body = JSON.stringify({ code: CODE, lines: [], left: true });
    if (viaExtension) chrome.runtime.sendMessage({ type: 'meet.lines', code: CODE, lines: [], left: true });
    else navigator.sendBeacon(`${HOST}/api/v2/meet/transcript`, new Blob([body], { type: 'text/plain' }));
  });

  // Meet re-renders constantly; coalesce mutations into one scan per 250ms.
  new MutationObserver(() => {
    scanTimer ??= setTimeout(scan, 250);
  }).observe(document.body, { childList: true, subtree: true, characterData: true });
  scan(); // already in the call when the script attached (a reload mid-call)

  // Heartbeat while in the call (empty lines), and another go at captions if
  // they are still off — the user may have turned them off, which is their call
  // after the fifth click.
  let nudged = false;
  setInterval(() => {
    if (!document.querySelector(LEAVE)) return;
    send([]);
    enableCaptions();
    if (!region() && !nudged) {
      nudged = true;
      console.info('[StackBoard Meet] in the call but no captions — turn them on (the CC button) to stream a transcript.');
    }
  }, HEARTBEAT_MS);
})();
