// Package assets materialises the scripts sessions run from disk — the statusline, agy's hook, pi's
// extension, the PR-action table they import, and the committed hook settings families — out of the
// binary (go:embed) into the hooks dir, byte-identical to what is embedded. The same list is what a
// remote host is shipped (internal/remote) and what a host bundle stages (internal/bundle).
package assets

import (
	"bytes"
	"fmt"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strings"

	runtimeassets "github.com/Ppvnx/StackBoard_Server/assets"
	"github.com/Ppvnx/StackBoard_Server/internal/hooks"
)

// File is one runtime file, at its path under the runtime root in the TypeScript layout (hooks/…,
// lib/pr_actions.mjs, mcp-servers/agent-state/server.standalone.mjs).
type File struct {
	Rel  string
	Data []byte
	Mode fs.FileMode
}

// RemoteOnly is under the runtime root only on a remote host: locally the binary is the MCP server.
const RemoteOnly = "mcp-servers/"

// executable are the files the TypeScript tree carries with +x. Every one is run through an
// interpreter (bash, node), so this is fidelity, not function.
var executable = map[string]bool{"hooks/statusline-command.sh": true, "hooks/agy-hook.mjs": true, "hooks/langfuse/langfuse_hook.py": true}

// families are the committed --settings files (internal/hooks embeds them): hooks.Writer falls back
// to <hooks dir>/<family>.json when a generated file cannot be written.
var families = []string{"settings", "aux-settings", "chat-settings", "manager-settings"}

// Files is every runtime file, sorted by Rel.
func Files() []File {
	var out []File
	_ = fs.WalkDir(runtimeassets.Runtime, ".", func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		data, err := runtimeassets.Runtime.ReadFile(p)
		if err != nil {
			return err
		}
		out = append(out, File{Rel: p, Data: data, Mode: mode(p)})
		return nil
	})
	for _, f := range families {
		out = append(out, File{Rel: "hooks/" + f + ".json", Data: hooks.Base(f), Mode: 0o644})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Rel < out[j].Rel })
	return out
}

func mode(rel string) fs.FileMode {
	if executable[rel] {
		return 0o755
	}
	return 0o644
}

// Target is where rel lands for a host whose hooks dir is hooksDir: hooks/x in hooksDir itself, any
// other top-level dir beside it — the scripts import ../lib/pr_actions.mjs relative to themselves.
func Target(hooksDir, rel string) string {
	if r, ok := strings.CutPrefix(rel, "hooks/"); ok {
		return filepath.Join(hooksDir, filepath.FromSlash(r))
	}
	return filepath.Join(filepath.Dir(hooksDir), filepath.FromSlash(rel))
}

// Materialize writes the local runtime files (all but RemoteOnly) for hooksDir and returns the paths
// it wrote. A file already holding the same bytes is not touched, so a host bundle — staged from the
// same binary, code-signed, never written into — costs only reads. Each write is tmp + rename: a live
// session may be running the statusline that very moment.
func Materialize(hooksDir string) ([]string, error) {
	var wrote []string
	for _, f := range Files() {
		if strings.HasPrefix(f.Rel, RemoteOnly) {
			continue
		}
		dst := Target(hooksDir, f.Rel)
		if cur, err := os.ReadFile(dst); err == nil && bytes.Equal(cur, f.Data) {
			continue
		}
		if err := writeAtomic(dst, f.Data, f.Mode); err != nil {
			return wrote, fmt.Errorf("materialise %s: %w", path.Base(f.Rel), err)
		}
		wrote = append(wrote, dst)
	}
	return wrote, nil
}

func writeAtomic(dst string, data []byte, mode fs.FileMode) error {
	if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(dst), "."+filepath.Base(dst)+".*.tmp")
	if err != nil {
		return err
	}
	_, werr := tmp.Write(data)
	if cerr := tmp.Close(); werr == nil {
		werr = cerr
	}
	if werr == nil {
		werr = os.Chmod(tmp.Name(), mode)
	}
	if werr == nil {
		werr = os.Rename(tmp.Name(), dst)
	}
	if werr != nil {
		_ = os.Remove(tmp.Name())
	}
	return werr
}
