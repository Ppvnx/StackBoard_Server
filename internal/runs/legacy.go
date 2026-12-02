package runs

import (
	"encoding/json"
	"io"
	"math"
	"net/http"
	"regexp"
	"strconv"

	"github.com/Ppvnx/StackBoard_Server/internal/api"
	"github.com/Ppvnx/StackBoard_Server/internal/bus"
)

// The retained legacy machine routes: the statusline hook (context, model), the CLI's raw keystrokes
// and its text replay. Not v2-shaped — their error body is {"error": "<string>"}.
func registerLegacy(mux *http.ServeMux, s *Service) {
	mux.HandleFunc("POST /api/runs/context", s.legacyContext)
	mux.HandleFunc("POST /api/runs/model", s.legacyModel)
	mux.HandleFunc("POST /api/runs/{id}/feedback", s.legacyFeedback)
	mux.HandleFunc("GET /api/runs/{id}/buffer", s.legacyBuffer)
}

var digits = regexp.MustCompile(`^\d+$`)

func legacyError(w http.ResponseWriter, code int, msg string) {
	api.WriteJSON(w, code, map[string]string{"error": msg})
}

func acked(w http.ResponseWriter) { api.WriteJSON(w, http.StatusOK, ok) }

// routeRun resolves a statusline report to a run: the ?run=<id> stamp when that run exists, else the
// task owning cwd → its live run (sessions spawned before the stamp). 0: no match (a no-op).
func (s *Service) routeRun(r *http.Request, cwd *string) int64 {
	if p := r.URL.Query().Get("run"); digits.MatchString(p) {
		if id, err := strconv.ParseInt(p, 10, 64); err == nil {
			if run, err := s.d.Runs.Get(id); err == nil && run != nil {
				return id
			}
		}
	}
	if cwd == nil {
		return 0
	}
	taskID, err := s.d.Worktrees.TaskIDByCwd(*cwd)
	if err != nil || taskID == 0 {
		return 0
	}
	if id, ok := s.d.Sessions.LiveRunIDForTask(taskID); ok {
		return id
	}
	return 0
}

// legacyContext records the statusline's context-token count. Best-effort: any miss answers ok.
func (s *Service) legacyContext(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Cwd    *string `json:"cwd"`
		Tokens any     `json:"tokens"`
	}
	raw, _ := io.ReadAll(r.Body)
	if json.Unmarshal(raw, &body) != nil {
		acked(w)
		return
	}
	tokens, isNum := body.Tokens.(float64)
	if !isNum || math.IsInf(tokens, 0) || math.IsNaN(tokens) {
		acked(w)
		return
	}
	id := s.routeRun(r, body.Cwd)
	if id == 0 {
		acked(w)
		return
	}
	if err := s.d.Runs.SetContextTokens(id, tokens); err != nil {
		acked(w)
		return
	}
	if run, err := s.d.Runs.Get(id); err == nil && run != nil {
		if s.d.NudgeRunMeta != nil {
			s.d.NudgeRunMeta(id, run.TaskID)
		} else {
			bus.Default.Emit(bus.RunMetaChanged, bus.RunRef{RunID: id, TaskID: run.TaskID})
		}
	}
	acked(w)
}

// legacyModel lets a FRESH session adopt the model picked in the TUI's /model as its launcher.
func (s *Service) legacyModel(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Cwd       *string `json:"cwd"`
		ModelID   *string `json:"modelId"`
		ModelName *string `json:"modelName"`
	}
	raw, _ := io.ReadAll(r.Body)
	if json.Unmarshal(raw, &body) != nil {
		acked(w)
		return
	}
	id := s.routeRun(r, body.Cwd)
	if id == 0 || s.d.AdoptModel == nil {
		acked(w)
		return
	}
	str := func(p *string) string {
		if p == nil {
			return ""
		}
		return *p
	}
	s.d.AdoptModel(id, str(body.ModelID), str(body.ModelName))
	acked(w)
}

// jsNumberID is Number(id) for a legacy path: ok false for NaN/±Infinity; a fraction maps to 0, a run
// id no row has (AUTOINCREMENT starts at 1).
func jsNumberID(raw string) (int64, bool) {
	f, err := strconv.ParseFloat(raw, 64)
	if err != nil || math.IsInf(f, 0) || math.IsNaN(f) {
		return 0, false
	}
	if f != math.Trunc(f) {
		return 0, true
	}
	return int64(f), true
}

// legacyFeedback forwards RAW keystrokes. A Manager the user preempted is refused before any write, so
// it cannot drive the selector in the session the user just took over.
func (s *Service) legacyFeedback(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Data any `json:"data"`
	}
	raw, _ := io.ReadAll(r.Body)
	_ = json.Unmarshal(raw, &body)
	data, isStr := body.Data.(string)
	if !isStr {
		legacyError(w, http.StatusBadRequest, "data required")
		return
	}
	if s.d.ManagerVoided != nil && s.d.ManagerVoided(r) {
		legacyError(w, http.StatusConflict, "manager preempted by user")
		return
	}
	id, _ := jsNumberID(r.PathValue("id"))
	if id == 0 || !s.d.Sessions.Write(id, data, true) {
		legacyError(w, http.StatusConflict, "run not active")
		return
	}
	// `task answer` is the only way a Manager reaches this route: mark its turn handled so the
	// notification it just answered does not resurface.
	if m := r.Header.Get("x-stackboard-manager"); digits.MatchString(m) && s.d.ManagerActed != nil {
		if n, err := strconv.ParseInt(m, 10, 64); err == nil {
			s.d.ManagerActed(n)
		}
	}
	acked(w)
}

// legacyBuffer is the raw replay state, or with ?format=text the stream rendered through a headless
// terminal for non-emulator consumers (the CLI, an agent).
func (s *Service) legacyBuffer(w http.ResponseWriter, r *http.Request) {
	id, valid := jsNumberID(r.PathValue("id"))
	if !valid {
		legacyError(w, http.StatusBadRequest, "bad run id")
		return
	}
	b := s.d.Sessions.Buffer(id)
	if r.URL.Query().Get("format") != "text" {
		api.WriteJSON(w, http.StatusOK, b)
		return
	}
	text := ""
	if b.Data != "" {
		text = b.Data
		if s.d.RenderText != nil {
			if t, err := s.d.RenderText(b.Data, b.Cols, b.Rows); err == nil {
				text = t
			}
		}
	}
	api.WriteJSON(w, http.StatusOK, map[string]any{"runId": id, "running": b.Running, "text": text})
}
