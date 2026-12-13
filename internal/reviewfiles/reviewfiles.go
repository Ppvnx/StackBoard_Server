// Package reviewfiles is Toolbox › Tools › Files (lib/review_files.ts): what agents linked for the user
// to review. A row is a LINK to a path on this machine, never a copy. Every share files ONE card-less
// `action_items` notification (which the hub turns into a paired `other` action item) unless one is
// already pending for that file; the fix link is the dedup key the session sweep parses back.
package reviewfiles

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/Ppvnx/StackBoard_Server/internal/api"
	"github.com/Ppvnx/StackBoard_Server/internal/notify"
)

// File is reviewFileSchema.
type File struct {
	ID        int64   `json:"id"`
	Path      string  `json:"path"`
	Name      string  `json:"name"`
	Title     string  `json:"title"`
	Note      string  `json:"note"`
	Kind      string  `json:"kind"`
	Size      *int64  `json:"size"` // null once gone from disk
	TaskID    *int64  `json:"task_id"`
	TaskTitle *string `json:"task_title"`
	CreatedAt int64   `json:"created_at"` // ms
}

// Items is the action-item store (resolveActionItem).
type Items interface {
	Resolve(ctx context.Context, id int64, status string) bool
}

// Store is the review_file table.
type Store struct {
	DB    *sql.DB
	Items Items
}

var exts = map[string]string{
	".md": "markdown", ".markdown": "markdown", ".mdx": "markdown",
	".png": "image", ".jpg": "image", ".jpeg": "image", ".gif": "image", ".webp": "image", ".bmp": "image", ".svg": "image",
	".mp3": "audio", ".wav": "audio", ".m4a": "audio", ".aac": "audio", ".flac": "audio", ".ogg": "audio", ".opus": "audio", ".aiff": "audio",
}

// Kind is fileKind: by extension, else a NUL in the first 8 KB means binary; unreadable = other.
func Kind(path string) string {
	if k, ok := exts[strings.ToLower(filepath.Ext(path))]; ok {
		return k
	}
	f, err := os.Open(path)
	if err != nil {
		return "other"
	}
	defer f.Close()
	buf := make([]byte, 8192)
	n, err := io.ReadFull(f, buf)
	if err != nil && err != io.EOF && err != io.ErrUnexpectedEOF {
		return "other" // EISDIR and friends: readSync threw
	}
	if bytes.IndexByte(buf[:n], 0) >= 0 {
		return "other"
	}
	return "text"
}

const sel = `SELECT f.id, f.path, f.title, f.note, f.task_id, t.title, f.created_at FROM review_file f LEFT JOIN task t ON t.id = f.task_id`

func scan(sc interface{ Scan(...any) error }) (*File, error) {
	var f File
	if err := sc.Scan(&f.ID, &f.Path, &f.Title, &f.Note, &f.TaskID, &f.TaskTitle, &f.CreatedAt); err != nil {
		return nil, err
	}
	f.Name = filepath.Base(f.Path)
	f.Kind = Kind(f.Path)
	if st, err := os.Stat(f.Path); err == nil {
		n := st.Size()
		f.Size = &n
	}
	return &f, nil
}

// List is listReviewFiles: newest share first.
func (s *Store) List(ctx context.Context) ([]*File, error) {
	rows, err := s.DB.QueryContext(ctx, sel+` ORDER BY f.created_at DESC, f.id DESC`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []*File{}
	for rows.Next() {
		f, err := scan(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, f)
	}
	return out, rows.Err()
}

// Get is getReviewFile; nil when no row.
func (s *Store) Get(ctx context.Context, id int64) *File {
	f, err := scan(s.DB.QueryRowContext(ctx, sel+` WHERE f.id = ?`, id))
	if err != nil {
		return nil
	}
	return f
}

// ShareInput is shareFileBody plus the sharing run's task.
type ShareInput struct {
	Path, Cwd, Title, Note string
	TaskID                 *int64
}

// Share is shareReviewFile: link Path (absolute, or relative to Cwd), one row per path. The error is
// the 400's message when it is not a file.
func (s *Store) Share(ctx context.Context, in ShareInput) (*File, error) {
	p := in.Path
	if !filepath.IsAbs(p) {
		cwd := in.Cwd
		if cwd == "" {
			cwd, _ = os.Getwd()
		}
		p, _ = filepath.Abs(filepath.Join(cwd, p))
	}
	st, err := os.Stat(p)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return nil, fmt.Errorf("ENOENT: no such file or directory, stat '%s'", p)
	case err != nil:
		return nil, err
	case !st.Mode().IsRegular():
		return nil, fmt.Errorf("%s is not a file", p)
	}
	if _, err := s.DB.ExecContext(ctx, `INSERT INTO review_file (path, title, note, task_id, created_at) VALUES (?, ?, ?, ?, ?)
       ON CONFLICT(path) DO UPDATE SET title = excluded.title, note = excluded.note,
         task_id = COALESCE(excluded.task_id, review_file.task_id), created_at = excluded.created_at`,
		p, api.JSTrim(in.Title), api.JSTrim(in.Note), in.TaskID, time.Now().UnixMilli()); err != nil {
		return nil, err
	}
	var id int64
	if err := s.DB.QueryRowContext(ctx, `SELECT id FROM review_file WHERE path = ?`, p).Scan(&id); err != nil {
		return nil, err
	}
	f := s.Get(ctx, id)
	if f == nil {
		return nil, fmt.Errorf("file %d vanished", id)
	}
	s.askToReview(ctx, f)
	return f, nil
}

// Route is fileRoute: the app route that opens a file in Toolbox › Tools › Files.
func Route(id int64) string { return "/tools?tab=files&file=" + strconv.FormatInt(id, 10) }

func (s *Store) pendingItems(ctx context.Context, id int64) []int64 {
	rows, err := s.DB.QueryContext(ctx, `SELECT id FROM action_item WHERE status = 'pending' AND source_link = ?`, Route(id))
	if err != nil {
		return nil
	}
	defer rows.Close()
	var out []int64
	for rows.Next() {
		var n int64
		if rows.Scan(&n) == nil {
			out = append(out, n)
		}
	}
	return out
}

// askToReview files the notification + item; a re-share while one is pending files nothing new.
func (s *Store) askToReview(ctx context.Context, f *File) {
	if len(s.pendingItems(ctx, f.ID)) > 0 {
		return
	}
	label := f.Title
	if label == "" {
		label = f.Name
	}
	// The sharing task LEADS the title, item and notification alike: the item's row has no other
	// place that says which task asked, and a trailing "— from …" is the first thing an ellipsis eats.
	title := "Review " + label
	if f.TaskTitle != nil && *f.TaskTitle != "" {
		title = *f.TaskTitle + ": " + title
	}
	detail := f.Path
	if f.Note != "" {
		detail = f.Note + "\n\n" + f.Path
	}
	notify.Create(ctx, notify.Opts{Category: "action_items", Title: title, Body: detail, Link: Route(f.ID)})
}

// SweepGone is sweepGoneReviewFiles (rides builtin:session-sweep): a pending review item whose file is
// gone from disk closes itself as dismissed. The row stays in Files, marked missing.
func (s *Store) SweepGone(ctx context.Context, logf func(string)) {
	rows, err := s.DB.QueryContext(ctx, `SELECT id, source_link FROM action_item WHERE status = 'pending' AND source_link LIKE '/tools?tab=files&file=%'`)
	if err != nil {
		return
	}
	type row struct {
		id   int64
		link string
	}
	var rs []row
	for rows.Next() {
		var r row
		if rows.Scan(&r.id, &r.link) == nil {
			rs = append(rs, r)
		}
	}
	rows.Close()
	for _, r := range rs {
		_, q, _ := strings.Cut(r.link, "?")
		v, _ := url.ParseQuery(q)
		fileID, _ := strconv.ParseInt(v.Get("file"), 10, 64)
		if f := s.Get(ctx, fileID); f != nil && f.Size != nil {
			continue
		}
		if s.Items != nil && s.Items.Resolve(ctx, r.id, "dismissed") && logf != nil {
			logf(fmt.Sprintf("review-files: closed item %d (file %d is gone)", r.id, fileID))
		}
	}
}

// Delete is deleteReviewFile: forgets the link and dismisses its pending item; the file stays.
func (s *Store) Delete(ctx context.Context, id int64) bool {
	for _, item := range s.pendingItems(ctx, id) {
		if s.Items != nil {
			s.Items.Resolve(ctx, item, "dismissed")
		}
	}
	res, err := s.DB.ExecContext(ctx, `DELETE FROM review_file WHERE id = ?`, id)
	if err != nil {
		return false
	}
	n, _ := res.RowsAffected()
	return n > 0
}

// Register mounts /api/v2/files. ?run= (the MCP server's STACKBOARD_RUN_ID) pins a share to that run's task.
func Register(mux *http.ServeMux, s *Store) {
	mux.HandleFunc("GET /api/v2/files", api.Handle(func(r *http.Request) (any, error) {
		items, err := s.List(r.Context())
		return map[string]any{"items": items}, err
	}))
	mux.HandleFunc("POST /api/v2/files", api.Handle(func(r *http.Request) (any, error) {
		var body struct {
			Path  string  `json:"path"`
			Cwd   *string `json:"cwd"`
			Title string  `json:"title"`
			Note  string  `json:"note"`
		}
		if err := api.ReadJSON(r, &body); err != nil {
			return nil, err
		}
		in := ShareInput{Path: body.Path, Title: body.Title, Note: body.Note}
		if body.Cwd != nil {
			in.Cwd = *body.Cwd
		}
		if run := r.URL.Query().Get("run"); run != "" && allDigits(run) {
			var taskID int64
			if s.DB.QueryRowContext(r.Context(), `SELECT task_id FROM agent_run WHERE id = ?`, run).Scan(&taskID) == nil {
				in.TaskID = &taskID
			}
		}
		f, err := s.Share(r.Context(), in)
		if err != nil {
			return nil, api.Invalid(err.Error(), nil)
		}
		return f, nil
	}))
	mux.HandleFunc("DELETE /api/v2/files/{id}", api.Handle(func(r *http.Request) (any, error) {
		id, err := api.PathID(r, "id", "file")
		if err != nil {
			return nil, err
		}
		if !s.Delete(r.Context(), id) {
			return nil, api.NotFound(fmt.Sprintf("file %d", id))
		}
		return map[string]bool{"deleted": true}, nil
	}))
	mux.HandleFunc("GET /api/v2/files/{id}/content", func(w http.ResponseWriter, r *http.Request) {
		id, err := api.PathID(r, "id", "file")
		if err != nil {
			api.WriteError(w, err)
			return
		}
		f := s.Get(r.Context(), id)
		if f == nil || f.Size == nil {
			api.WriteError(w, api.NotFound(fmt.Sprintf("file %d", id)))
			return
		}
		fh, err := os.Open(f.Path) // streamed: a shared video can be hundreds of MB. ponytail: no Range — the client downloads whole
		if err != nil {
			api.WriteError(w, err)
			return
		}
		defer fh.Close()
		w.Header().Set("Content-Type", "application/octet-stream")
		w.Header().Set("Cache-Control", "no-store")
		_, _ = io.Copy(w, fh)
	})
}

func allDigits(s string) bool {
	for _, c := range s {
		if c < '0' || c > '9' {
			return false
		}
	}
	return s != ""
}
