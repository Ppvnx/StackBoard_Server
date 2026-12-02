// Package folders is the board's free-form folders (lib/tasks.ts listFolders … deleteFolder) and
// /api/v2/folders. A folder is a cosmetic bucket: parking a task in one never changes its column.
package folders

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/http"
	"strings"

	"github.com/Ppvnx/StackBoard_Server/internal/api"
	"github.com/Ppvnx/StackBoard_Server/internal/bus"
	"github.com/Ppvnx/StackBoard_Server/internal/db"
	"github.com/Ppvnx/StackBoard_Server/internal/tasks"
)

// Folder is folderSchema (created_at already epoch ms on the wire).
type Folder struct {
	ID        int64  `json:"id"`
	Name      string `json:"name"`
	Color     string `json:"color"`
	Position  int64  `json:"position"`
	CreatedAt int64  `json:"created_at"`
}

// Store is the folder table.
type Store struct {
	DB    *sql.DB
	Bus   *bus.Bus
	Tasks *tasks.Service // invalidates the stats cache when a delete releases tasks; nil skips it
}

func scan(sc interface{ Scan(...any) error }) (Folder, error) {
	var f Folder
	err := sc.Scan(&f.ID, &f.Name, &f.Color, &f.Position, &f.CreatedAt)
	f.CreatedAt *= 1000
	return f, err
}

// List is listFolders: position ASC, id ASC.
func (s *Store) List(ctx context.Context) ([]Folder, error) {
	rows, err := s.DB.QueryContext(ctx, `SELECT id, name, color, position, created_at FROM folder ORDER BY position ASC, id ASC`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []Folder{}
	for rows.Next() {
		f, err := scan(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, f)
	}
	return out, rows.Err()
}

// Get answers the folder, or nil.
func (s *Store) Get(ctx context.Context, id int64) (*Folder, error) {
	f, err := scan(s.DB.QueryRowContext(ctx, `SELECT id, name, color, position, created_at FROM folder WHERE id = ?`, id))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &f, nil
}

func (s *Store) changed() {
	if s.Bus != nil {
		s.Bus.Emit(bus.FolderChanged, bus.Empty{})
	}
}

// Create is createFolder: appended at max(position)+1.
func (s *Store) Create(ctx context.Context, name, color string) (*Folder, error) {
	var id int64
	err := db.WithTx(ctx, s.DB, func(q db.Querier) error {
		var max sql.NullInt64
		if err := q.QueryRowContext(ctx, `SELECT MAX(position) FROM folder`).Scan(&max); err != nil {
			return err
		}
		res, err := q.ExecContext(ctx, `INSERT INTO folder (name, color, position) VALUES (?, ?, ?)`, name, color, max.Int64+1)
		if err != nil {
			return err
		}
		id, err = res.LastInsertId()
		return err
	})
	if err != nil {
		return nil, err
	}
	s.changed()
	return s.Get(ctx, id)
}

// Fields is updateFolder's partial edit.
type Fields struct {
	Name     *string `json:"name"`
	Color    *string `json:"color"`
	Position *int64  `json:"position"`
}

// Update is updateFolder: only the sent fields change; emits only when one was sent.
func (s *Store) Update(ctx context.Context, id int64, f Fields) (*Folder, error) {
	var sets []string
	var args []any
	if f.Name != nil {
		sets, args = append(sets, "name = ?"), append(args, *f.Name)
	}
	if f.Color != nil {
		sets, args = append(sets, "color = ?"), append(args, *f.Color)
	}
	if f.Position != nil {
		sets, args = append(sets, "position = ?"), append(args, *f.Position)
	}
	if len(sets) > 0 {
		if _, err := s.DB.ExecContext(ctx, `UPDATE folder SET `+strings.Join(sets, ", ")+` WHERE id = ?`, append(args, id)...); err != nil {
			return nil, err
		}
		s.changed()
	}
	return s.Get(ctx, id)
}

// Delete is deleteFolder: releases its tasks (folder_id NULL — column untouched, so no Jira
// transition) and drops the folder, in one transaction.
func (s *Store) Delete(ctx context.Context, id int64) (bool, error) {
	ok := false
	err := db.WithTx(ctx, s.DB, func(q db.Querier) error {
		if _, err := q.ExecContext(ctx, `UPDATE task SET folder_id = NULL WHERE folder_id = ?`, id); err != nil {
			return err
		}
		res, err := q.ExecContext(ctx, `DELETE FROM folder WHERE id = ?`, id)
		if err != nil {
			return err
		}
		n, _ := res.RowsAffected()
		ok = n > 0
		return nil
	})
	if err != nil || !ok {
		return false, err
	}
	if s.Tasks != nil {
		s.Tasks.InvalidateCache()
	}
	s.changed()
	return true, nil
}

// Register mounts /api/v2/folders.
func Register(mux *http.ServeMux, s *Store) {
	mux.HandleFunc("GET /api/v2/folders", api.Handle(func(r *http.Request) (any, error) {
		fs, err := s.List(r.Context())
		return map[string]any{"items": fs}, err
	}))
	mux.HandleFunc("POST /api/v2/folders", api.Handle(func(r *http.Request) (any, error) {
		var b struct{ Name, Color string }
		if err := api.ReadJSON(r, &b); err != nil {
			return nil, err
		}
		return s.Create(r.Context(), trim(b.Name), trim(b.Color))
	}))
	mux.HandleFunc("GET /api/v2/folders/{id}", api.Handle(func(r *http.Request) (any, error) {
		id, err := folderID(r)
		if err != nil {
			return nil, err
		}
		return found(s.Get(r.Context(), id))
	}))
	mux.HandleFunc("PATCH /api/v2/folders/{id}", api.Handle(func(r *http.Request) (any, error) {
		id, err := folderID(r)
		if err != nil {
			return nil, err
		}
		var f Fields
		if err := api.ReadJSON(r, &f); err != nil {
			return nil, err
		}
		for _, p := range []*string{f.Name, f.Color} {
			if p != nil {
				*p = trim(*p)
			}
		}
		// Update answers the row even when it changed nothing: reject an unknown id BEFORE the write.
		if cur, err := s.Get(r.Context(), id); err != nil || cur == nil {
			return found(cur, err)
		}
		return found(s.Update(r.Context(), id, f))
	}))
	mux.HandleFunc("DELETE /api/v2/folders/{id}", api.Handle(func(r *http.Request) (any, error) {
		id, err := folderID(r)
		if err != nil {
			return nil, err
		}
		ok, err := s.Delete(r.Context(), id)
		if err != nil {
			return nil, err
		}
		if !ok {
			return nil, api.NotFound("folder")
		}
		return map[string]bool{"deleted": true}, nil
	}))
}

func folderID(r *http.Request) (int64, error) {
	raw := r.PathValue("id")
	id, ok := tasks.PathID(raw)
	if !ok {
		return 0, api.Invalid(fmt.Sprintf("invalid folder id: %q", raw), nil)
	}
	return id, nil
}

func found(f *Folder, err error) (any, error) {
	if err != nil {
		return nil, err
	}
	if f == nil {
		return nil, api.NotFound("folder")
	}
	return f, nil
}

func trim(s string) string { return tasks.JSTrim(s) }
