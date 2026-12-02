# StackBoard Meet — Chrome extension

Streams Google Meet's **live captions** into your local StackBoard
(`POST /api/v2/meet/transcript`), so the transcript lands in
`~/.stackboard/meet/<code>-<date>.md` and BBot can suggest what to ask.
No audio is captured — Meet does the transcribing.

## Chrome says "blocked by policy"? Use the bookmarklet

A managed Chrome (Browser Cloud Management) often refuses unpacked extensions. The SAME script runs
as a bookmarklet instead — no extension, no policy: the StackBoard app's **Meetings** screen has a
*Copy bookmarklet* button; paste it as a new bookmark's URL, click it once per call. (With Chrome's
*View → Developer → Allow JavaScript from Apple Events* on, BBot starts it for you and no click is
needed at all.) `content.js` here is a byte-identical copy of
`assets/meet/meet-content.js` (that is what the host serves), held equal by a test in `assets/meet`
— edit that one and copy.

## Install (unpacked)

1. `chrome://extensions` → enable **Developer mode** → **Load unpacked** → pick this directory.
2. Join a Meet and turn **captions on** (the CC button). Only what Meet captions is streamed.
3. StackBoard must be running on `localhost:8442` (`stackboard start`). Another port: edit
   `HOST` in `background.js` and `host_permissions` in `manifest.json`.

Participants are not told captions are being read — that is your call.

## If nothing streams

Meet's class names rotate. Open DevTools on the Meet tab: a `[StackBoard Meet]` warning names the
problem (host unreachable / captions off). Silent with captions on ⇒ the caption container is not
matched by `REGION_SELECTORS` in `content.js` — inspect a caption block and add its container's
`aria-label` or `jsname`.
