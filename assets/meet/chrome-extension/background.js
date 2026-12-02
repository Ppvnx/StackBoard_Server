// Posts caption batches to the local StackBoard host.
//
// This lives in the service worker, not the content script, because an https
// page cannot fetch http://localhost (mixed content, then a Private Network
// Access preflight the host does not answer) — an extension holding the host
// permission can. The port is `stackboard start`'s default.
const HOST = 'http://localhost:8442';

// Hello on install and on every browser start, so StackBoard knows the
// extension exists and BBot stops offering the install.
const hello = () => fetch(`${HOST}/api/v2/meet/extension`, { method: 'POST' }).catch(() => {});
chrome.runtime.onInstalled.addListener(hello);
chrome.runtime.onStartup.addListener(hello);

chrome.runtime.onMessage.addListener((msg, _sender, reply) => {
  if (msg?.type !== 'meet.lines') return false;
  fetch(`${HOST}/api/v2/meet/transcript`, {
    method: 'POST',
    headers: { 'content-type': 'application/json' },
    body: JSON.stringify({
      code: msg.code,
      lines: msg.lines,
      ...(msg.title ? { title: msg.title } : {}),
      ...(msg.left ? { left: true } : {}),
      ...(msg.analyze ? { analyze: true } : {}),
    }),
  })
    // `pending` rides back so the content script can tint the consumed lines.
    .then(async (r) => reply({ ok: r.ok, status: r.status, pending: r.ok ? (await r.json().catch(() => ({}))).pending : undefined }))
    .catch((e) => reply({ ok: false, error: String(e) }));
  return true; // reply is async
});
