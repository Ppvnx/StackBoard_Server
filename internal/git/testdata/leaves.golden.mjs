// Verbatim copies of the TS one-liners (lib/git.ts slugify, lib/ssh.ts shellQuote, lib/memory.ts
// encodeCwd, lib/repos.ts ownerRepoFromRemote) over tricky inputs.
function slugify(s) { return s.toLowerCase().replace(/[^a-z0-9]+/g, "-").replace(/^-|-$/g, ""); }
function shellQuote(s) { if (s === "") return "''"; if (/^[A-Za-z0-9_\-./:=@,+]+$/.test(s)) return s; return `'${s.replace(/'/g, `'\\''`)}'`; }
function encodeCwd(p) { return p.replace(/[/.]/g, "-"); }
function ownerRepoFromRemote(u) { if (!u) return null; const c = u.replace(/\.git$/, ""); const m = c.match(/github\.com[:/]([^/]+)\/([^/]+)/i); return m ? `${m[1]}/${m[2]}`.toLowerCase() : null; }
const inputs = ["", "SB-12", "  ABC-1549  Fix: it!! ", "--x--", "Ünïcødé tëst", "a/b.c", "it's $HOME", "x\ny", "émoji 🎉 ok", "user@host:/p,q+r=s"];
const remotes = ["git@github.com:Acme/Widgets.git", "https://github.com/Acme/Widgets", "https://GITHUB.com/a/b.git/", "ssh://git@github.com/o/r.git", "https://gitlab.com/a/b", "github.com:x/y.z.git"];
console.log(JSON.stringify({
  slugify: inputs.map((s) => [s, slugify(s)]),
  shellQuote: inputs.map((s) => [s, shellQuote(s)]),
  encodeCwd: inputs.map((s) => [s, encodeCwd(s)]),
  owner: remotes.map((s) => [s, ownerRepoFromRemote(s) ?? ""]),
}));
