package cron

import (
	"fmt"
	"net/http"
	"strings"

	"github.com/Ppvnx/StackBoard_Server/internal/api"
)

type runWire struct {
	ID        int64   `json:"id"`
	Status    *string `json:"status"`
	StartedAt int64   `json:"started_at"`
	EndedAt   *int64  `json:"ended_at"`
	ExitCode  *int64  `json:"exit_code"`
	Log       *string `json:"log"`
}

type jobWire struct {
	ID            int64     `json:"id"`
	Key           string    `json:"key"`
	Kind          string    `json:"kind"`
	Name          string    `json:"name"`
	Schedule      string    `json:"schedule"`
	Command       *string   `json:"command"`
	Enabled       bool      `json:"enabled"`
	CreatedAt     int64     `json:"created_at"`
	LastStatus    *string   `json:"last_status"`
	LastStartedAt *int64    `json:"last_started_at"`
	LastEndedAt   *int64    `json:"last_ended_at"`
	LastExitCode  *int64    `json:"last_exit_code"`
	Runs          []runWire `json:"runs"`
}

// present is toCronJob: seconds → ms, the recent runs attached.
func (e *Engine) present(r *http.Request, j *Job) (jobWire, error) {
	runs, err := e.Runs(r.Context(), j.ID, e.keepRuns())
	if err != nil {
		return jobWire{}, err
	}
	w := jobWire{ID: j.ID, Key: j.Key, Kind: j.Kind, Name: j.Name, Schedule: j.Schedule, Command: j.Command,
		Enabled: j.Enabled, CreatedAt: api.Ms(j.CreatedAt), LastStatus: j.LastStatus,
		LastStartedAt: api.MsOrNull(j.LastStartedAt), LastEndedAt: api.MsOrNull(j.LastEndedAt),
		LastExitCode: j.LastExitCode, Runs: make([]runWire, len(runs))}
	for i, run := range runs {
		w.Runs[i] = runWire{run.ID, run.Status, api.Ms(run.StartedAt), api.MsOrNull(run.EndedAt), run.ExitCode, run.Log}
	}
	return w, nil
}

func trimmed(p *string) *string {
	if p == nil {
		return nil
	}
	t := strings.TrimSpace(*p)
	return &t
}

// Routes serves /api/v2/cron-jobs.
func Routes(mux *http.ServeMux, e *Engine) {
	one := func(r *http.Request, id int64) (any, error) {
		j, err := e.Get(r.Context(), id)
		if err != nil {
			return nil, err
		}
		if j == nil {
			return nil, api.NotFound(fmt.Sprintf("cron job %d", id))
		}
		return e.present(r, j)
	}
	badSchedule := func(s string) error {
		if why := Validate(s); why != "" {
			return api.Invalid("invalid schedule: "+why, nil)
		}
		return nil
	}

	mux.HandleFunc("GET /api/v2/cron-jobs", api.Handle(func(r *http.Request) (any, error) {
		jobs, err := e.List(r.Context())
		if err != nil {
			return nil, err
		}
		items := make([]jobWire, 0, len(jobs))
		for _, j := range jobs {
			w, err := e.present(r, j)
			if err != nil {
				return nil, err
			}
			items = append(items, w)
		}
		return api.Items(items), nil
	}))

	mux.HandleFunc("POST /api/v2/cron-jobs", api.Handle(func(r *http.Request) (any, error) {
		var b struct{ Name, Schedule, Command string }
		if err := api.ReadJSON(r, &b); err != nil {
			return nil, err
		}
		sched := strings.TrimSpace(b.Schedule)
		if err := badSchedule(sched); err != nil {
			return nil, err
		}
		j, err := e.CreateCommand(r.Context(), strings.TrimSpace(b.Name), sched, strings.TrimSpace(b.Command))
		if err != nil {
			return nil, err
		}
		return e.present(r, j)
	}))

	mux.HandleFunc("GET /api/v2/cron-jobs/{id}", api.Handle(func(r *http.Request) (any, error) {
		id, err := api.PathID(r, "id", "cron job")
		if err != nil {
			return nil, err
		}
		return one(r, id)
	}))

	mux.HandleFunc("PATCH /api/v2/cron-jobs/{id}", api.Handle(func(r *http.Request) (any, error) {
		id, err := api.PathID(r, "id", "cron job")
		if err != nil {
			return nil, err
		}
		var b struct {
			Schedule, Name, Command *string
			Enabled                 *bool
		}
		if err := api.ReadJSON(r, &b); err != nil {
			return nil, err
		}
		p := Patch{Schedule: trimmed(b.Schedule), Name: trimmed(b.Name), Command: trimmed(b.Command), Enabled: b.Enabled}
		if p.Schedule != nil {
			if err := badSchedule(*p.Schedule); err != nil {
				return nil, err
			}
		}
		j, err := e.Update(r.Context(), id, p)
		if err != nil {
			return nil, err
		}
		if j == nil {
			return nil, api.NotFound(fmt.Sprintf("cron job %d", id))
		}
		return one(r, id)
	}))

	mux.HandleFunc("DELETE /api/v2/cron-jobs/{id}", api.Handle(func(r *http.Request) (any, error) {
		id, err := api.PathID(r, "id", "cron job")
		if err != nil {
			return nil, err
		}
		j, err := e.Get(r.Context(), id)
		if err != nil {
			return nil, err
		}
		if j == nil {
			return nil, api.NotFound(fmt.Sprintf("cron job %d", id))
		}
		if j.Kind == "builtin" {
			return nil, api.Conflict("builtin jobs are seeded from code; disable it instead of deleting it")
		}
		if _, err := e.Delete(r.Context(), id); err != nil {
			return nil, err
		}
		return map[string]bool{"deleted": true}, nil
	}))

	mux.HandleFunc("POST /api/v2/cron-jobs/{id}/run", api.Handle(func(r *http.Request) (any, error) {
		id, err := api.PathID(r, "id", "cron job")
		if err != nil {
			return nil, err
		}
		j, err := e.Get(r.Context(), id)
		if err != nil {
			return nil, err
		}
		if j == nil {
			return nil, api.NotFound(fmt.Sprintf("cron job %d", id))
		}
		if !e.RunNow(r.Context(), id) {
			return nil, api.Conflict("job is already running")
		}
		return map[string]bool{"started": true}, nil
	}))
}
