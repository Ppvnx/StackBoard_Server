package runs

import (
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/Ppvnx/StackBoard_Server/internal/api"
	"github.com/Ppvnx/StackBoard_Server/internal/git"
)

// dropDir is where uploads land under a session's cwd.
const dropDir = ".stackboard-drops"

// uploads hands files to a running agent: written under its cwd (shipped over ssh for a remote
// session) and their ABSOLUTE paths answered, for the client to send as a message.
func (s *Service) uploads(r *http.Request) (any, error) {
	id, err := runIDOf(r.PathValue("id"))
	if err != nil {
		return nil, err
	}
	cwd := s.d.Sessions.Cwd(id)
	if cwd == "" {
		return nil, api.Conflict(fmt.Sprintf("run %d has no live session", id))
	}
	return SaveUploads(r, cwd, s.d.Sessions.RemoteHost(id), s.d.PushDroppedFiles)
}

// SaveUploads is _sessions.ts saveUploads, shared with the other session families: every multipart
// `file` part lands in <cwd>/.stackboard-drops/<name> (a collision gets -1, -2 …; '/' and '\' become
// '_'), and .stackboard-drops/ is added to the repo's info/exclude — never .gitignore, the repo's own
// file — so an agent's `git add -A` cannot sweep a screenshot into a PR.
func SaveUploads(r *http.Request, cwd, remoteHost string, push func(host, cwd string, files []DroppedFile) ([]string, error)) (any, error) {
	mr, err := r.MultipartReader()
	if err != nil {
		return nil, api.Invalid("expected multipart/form-data", nil)
	}
	var files []DroppedFile
	for {
		part, err := mr.NextPart()
		if err == io.EOF {
			break
		}
		if err != nil {
			return nil, api.Invalid("expected multipart/form-data", nil)
		}
		if part.FormName() != "file" || part.FileName() == "" {
			continue
		}
		data, err := io.ReadAll(part)
		if err != nil {
			return nil, api.Invalid("expected multipart/form-data", nil)
		}
		files = append(files, DroppedFile{Name: part.FileName(), Data: data})
	}
	if len(files) == 0 {
		return nil, api.Invalid("no files", nil)
	}
	if remoteHost != "" {
		if push == nil {
			return nil, api.Conflict("uploads to a remote session are unavailable")
		}
		paths, err := push(remoteHost, cwd, files)
		if err != nil {
			return nil, err
		}
		return map[string]any{"paths": paths}, nil
	}
	dir := filepath.Join(cwd, dropDir)
	if err := os.MkdirAll(dir, 0o777); err != nil {
		return nil, api.Conflict(err.Error())
	}
	excludeDrops(cwd)
	paths := []string{}
	for _, f := range files {
		name := strings.NewReplacer("/", "_", `\`, "_").Replace(filepath.Base(f.Name))
		if name == "" || name == "." {
			name = "dropped"
		}
		target := uniquePath(dir, name)
		if err := os.WriteFile(target, f.Data, 0o666); err != nil {
			return nil, err
		}
		paths = append(paths, target)
	}
	return map[string]any{"paths": paths}, nil
}

// excludeDrops appends .stackboard-drops/ to the repo's info/exclude (a worktree shares its main
// checkout's). Best-effort: a cwd that is not a repo has nothing to exclude.
func excludeDrops(cwd string) {
	out, err := git.Run(cwd, "", 0, "rev-parse", "--git-path", "info/exclude")
	rel := strings.TrimSpace(out)
	if err != nil || rel == "" {
		return
	}
	file := rel
	if !filepath.IsAbs(file) {
		file = filepath.Join(cwd, rel)
	}
	current, _ := os.ReadFile(file)
	if slices.Contains(strings.Split(string(current), "\n"), dropDir+"/") {
		return
	}
	if os.MkdirAll(filepath.Dir(file), 0o777) != nil {
		return
	}
	prefix := ""
	if len(current) > 0 && !strings.HasSuffix(string(current), "\n") {
		prefix = "\n"
	}
	fh, err := os.OpenFile(file, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o666)
	if err != nil {
		return
	}
	defer fh.Close()
	_, _ = fh.WriteString(prefix + dropDir + "/\n")
}

func uniquePath(dir, name string) string {
	target := filepath.Join(dir, name)
	if _, err := os.Lstat(target); err != nil {
		return target
	}
	ext := "" // Node's extname: a leading dot is not an extension (".env" stays whole)
	if i := strings.LastIndex(name, "."); i > 0 && name != ".." {
		ext = name[i:]
	}
	stem := strings.TrimSuffix(name, ext)
	for i := 1; i < 1000; i++ {
		c := filepath.Join(dir, fmt.Sprintf("%s-%d%s", stem, i, ext))
		if _, err := os.Lstat(c); err != nil {
			return c
		}
	}
	return filepath.Join(dir, fmt.Sprintf("%s-%d%s", stem, time.Now().UnixMilli(), ext))
}
