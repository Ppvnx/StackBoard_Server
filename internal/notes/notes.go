// Package notes is the Toolbox notes page (lib/notes.ts) and /api/v2/notes: a title, a body and a
// drawing. The note table stamps epoch MILLISECONDS (Date.now()), unlike every other table.
package notes

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"time"

	"github.com/Ppvnx/StackBoard_Server/internal/api"
	"github.com/Ppvnx/StackBoard_Server/internal/settings"
	"github.com/Ppvnx/StackBoard_Server/internal/tasks"
)

// Stroke is one pen stroke: a palette token, a width (fraction of the canvas) and flat [x0,y0,…] points.
type Stroke struct {
	Color  string    `json:"color"`
	Width  float64   `json:"width"`
	Points []float64 `json:"points"`
}

// Note is noteSchema.
type Note struct {
	ID        int64    `json:"id"`
	Title     string   `json:"title"`
	Body      string   `json:"body"`
	Strokes   []Stroke `json:"strokes"`
	CreatedAt int64    `json:"created_at"`
	UpdatedAt int64    `json:"updated_at"`
}

// Fields is createNoteBody / updateNoteBody: every field optional.
type Fields struct {
	Title   *string   `json:"title"`
	Body    *string   `json:"body"`
	Strokes *[]Stroke `json:"strokes"`
}

// Store is the note table.
type Store struct{ DB *sql.DB }

// strokesJSON is JSON.stringify(strokes) over the parsed (stripped, key-ordered) strokes.
func strokesJSON(ss []Stroke) string {
	arr := make([]any, len(ss))
	for i, s := range ss {
		pts := make([]any, len(s.Points))
		for j, p := range s.Points {
			pts[j] = p
		}
		arr[i] = settings.NewObj("color", s.Color, "width", s.Width, "points", pts)
	}
	return string(settings.Stringify(arr, ""))
}

const cols = `id, title, body, strokes, created_at, updated_at`

func scan(sc interface{ Scan(...any) error }) (*Note, error) {
	var n Note
	var strokes string
	if err := sc.Scan(&n.ID, &n.Title, &n.Body, &strokes, &n.CreatedAt, &n.UpdatedAt); err != nil {
		return nil, err
	}
	if err := json.Unmarshal([]byte(strokes), &n.Strokes); err != nil {
		return nil, fmt.Errorf("note %d: strokes: %w", n.ID, err)
	}
	if n.Strokes == nil {
		n.Strokes = []Stroke{}
	}
	for i := range n.Strokes {
		if n.Strokes[i].Points == nil {
			n.Strokes[i].Points = []float64{}
		}
	}
	return &n, nil
}

// List is listNotes: updated_at DESC, id DESC.
func (s *Store) List(ctx context.Context) ([]Note, error) {
	rows, err := s.DB.QueryContext(ctx, `SELECT `+cols+` FROM note ORDER BY updated_at DESC, id DESC`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []Note{}
	for rows.Next() {
		n, err := scan(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *n)
	}
	return out, rows.Err()
}

// Get answers the note, or nil.
func (s *Store) Get(ctx context.Context, id int64) (*Note, error) {
	n, err := scan(s.DB.QueryRowContext(ctx, `SELECT `+cols+` FROM note WHERE id = ?`, id))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	return n, err
}

// Create is createNote.
func (s *Store) Create(ctx context.Context, f Fields) (*Note, error) {
	n := Note{Strokes: []Stroke{}}
	apply(&n, f)
	now := time.Now().UnixMilli()
	res, err := s.DB.ExecContext(ctx, `INSERT INTO note (title, body, strokes, created_at, updated_at) VALUES (?, ?, ?, ?, ?)`,
		n.Title, n.Body, strokesJSON(n.Strokes), now, now)
	if err != nil {
		return nil, err
	}
	id, err := res.LastInsertId()
	if err != nil {
		return nil, err
	}
	return s.Get(ctx, id)
}

// Update is updateNote: a merge of the present fields; nil when the note does not exist.
func (s *Store) Update(ctx context.Context, id int64, f Fields) (*Note, error) {
	n, err := s.Get(ctx, id)
	if err != nil || n == nil {
		return nil, err
	}
	apply(n, f)
	if _, err := s.DB.ExecContext(ctx, `UPDATE note SET title = ?, body = ?, strokes = ?, updated_at = ? WHERE id = ?`,
		n.Title, n.Body, strokesJSON(n.Strokes), time.Now().UnixMilli(), id); err != nil {
		return nil, err
	}
	return s.Get(ctx, id)
}

func apply(n *Note, f Fields) {
	if f.Title != nil {
		n.Title = *f.Title
	}
	if f.Body != nil {
		n.Body = *f.Body
	}
	if f.Strokes != nil {
		n.Strokes = *f.Strokes
	}
}

// Delete is deleteNote.
func (s *Store) Delete(ctx context.Context, id int64) (bool, error) {
	res, err := s.DB.ExecContext(ctx, `DELETE FROM note WHERE id = ?`, id)
	if err != nil {
		return false, err
	}
	n, _ := res.RowsAffected()
	return n > 0, nil
}

// Register mounts /api/v2/notes.
func Register(mux *http.ServeMux, s *Store) {
	mux.HandleFunc("GET /api/v2/notes", api.Handle(func(r *http.Request) (any, error) {
		ns, err := s.List(r.Context())
		return map[string]any{"items": ns}, err
	}))
	mux.HandleFunc("POST /api/v2/notes", api.Handle(func(r *http.Request) (any, error) {
		var f Fields
		if err := api.ReadJSON(r, &f); err != nil {
			return nil, err
		}
		return s.Create(r.Context(), f)
	}))
	mux.HandleFunc("PATCH /api/v2/notes/{id}", api.Handle(func(r *http.Request) (any, error) {
		id, err := noteID(r)
		if err != nil {
			return nil, err
		}
		var f Fields
		if err := api.ReadJSON(r, &f); err != nil {
			return nil, err
		}
		n, err := s.Update(r.Context(), id, f)
		if err != nil {
			return nil, err
		}
		if n == nil {
			return nil, api.NotFound(fmt.Sprintf("note %d", id))
		}
		return n, nil
	}))
	mux.HandleFunc("DELETE /api/v2/notes/{id}", api.Handle(func(r *http.Request) (any, error) {
		id, err := noteID(r)
		if err != nil {
			return nil, err
		}
		ok, err := s.Delete(r.Context(), id)
		if err != nil {
			return nil, err
		}
		if !ok {
			return nil, api.NotFound(fmt.Sprintf("note %d", id))
		}
		return map[string]bool{"deleted": true}, nil
	}))
}

func noteID(r *http.Request) (int64, error) {
	raw := r.PathValue("id")
	id, ok := tasks.PathID(raw)
	if !ok {
		return 0, api.Invalid(fmt.Sprintf("invalid note id: %q", raw), nil)
	}
	return id, nil
}
