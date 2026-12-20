package langfuse

import (
	"database/sql"
	"log"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/Ppvnx/StackBoard_Server/internal/harness/agy"
	"github.com/Ppvnx/StackBoard_Server/internal/harness/codex"
	"github.com/Ppvnx/StackBoard_Server/internal/harness/cursor"
	"github.com/Ppvnx/StackBoard_Server/internal/harness/opencode"
	"github.com/Ppvnx/StackBoard_Server/internal/hooks"
	"github.com/Ppvnx/StackBoard_Server/internal/oneshot"
	"github.com/Ppvnx/StackBoard_Server/internal/settings"
)

// Turns is the host-side sender for the harnesses with no Langfuse hook (agy, pi, codex, opencode, cursor): it reads the
// transcript after a turn and sends the turns not sent yet, the last one again (it may have grown;
// stable keys make that a replace). Watermarks are per conversation, in memory.
type Turns struct {
	*Sender
	mu        sync.Mutex
	agySent   map[string]float64
	piSent    map[string]string
	codexSent map[string]int
	ocSent    map[string]string
	grokSent  map[string]int
}

// TraceTurns is hooks.Seams.TraceTurns (lib/langfuse_agy_send, langfuse_pi_send, codex traceCodexTurns).
func (t *Turns) TraceTurns(tr hooks.Trace) {
	if Read(t.Settings()) == nil {
		return
	}
	defer func() {
		if p := recover(); p != nil {
			log.Printf("[langfuse] %s trace skipped: %v", tr.Backend, p)
		}
	}()
	switch tr.Backend {
	case "agy":
		time.Sleep(1500 * time.Millisecond) // agy's Stop can fire before the turn's last step is on disk
		t.agy(tr)
	case "pi":
		t.pi(tr)
	case "codex":
		t.codex(tr)
	case "opencode":
		t.opencode(tr)
	case "cursor":
		t.grok(tr)
	}
}

// opencode reads the session from opencode's database: the plugin sends its id as the transcript path.
func (t *Turns) opencode(tr hooks.Trace) {
	sid := strings.TrimSpace(tr.SessionID)
	msgs := opencode.Messages(sid)
	if msgs == nil {
		return
	}
	t.mu.Lock()
	from := t.ocSent[sid]
	t.mu.Unlock()
	traces := OpenCodeTraces(msgs, sid, tr.TaskID, from)
	for _, x := range traces {
		t.Send(x, tr.TaskID)
	}
	if len(traces) > 0 {
		t.mu.Lock()
		if t.ocSent == nil {
			t.ocSent = map[string]string{}
		}
		t.ocSent[sid] = traces[len(traces)-1].Observations[0].Metadata[2].Value.(string)
		t.mu.Unlock()
	}
}

func readLines(path string) ([]string, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var out []string
	for _, l := range strings.Split(string(b), "\n") {
		if l != "" {
			out = append(out, l)
		}
	}
	return out, nil
}

func (t *Turns) agy(tr hooks.Trace) {
	conv := strings.TrimSpace(tr.SessionID)
	if conv == "" {
		return
	}
	base := tr.TranscriptPath
	if base == "" {
		base = agy.TranscriptPath(conv)
	}
	path := filepath.Join(filepath.Dir(base), "transcript_full.jsonl") // untruncated content, typed tool args
	if _, err := os.Stat(path); err != nil {
		path = base
	}
	lines, err := readLines(path)
	if err != nil {
		log.Printf("[langfuse] agy trace skipped: %v", err)
		return
	}
	t.mu.Lock()
	from := t.agySent[conv]
	t.mu.Unlock()
	traces := AgyTraces(lines, conv, tr.TaskID, tr.Model, from)
	for _, x := range traces {
		t.Send(x, tr.TaskID)
	}
	if len(traces) > 0 {
		if step, ok := traces[len(traces)-1].Observations[0].Metadata[2].Value.(float64); ok {
			t.mu.Lock()
			if t.agySent == nil {
				t.agySent = map[string]float64{}
			}
			t.agySent[conv] = step
			t.mu.Unlock()
		}
	}
}

func (t *Turns) pi(tr hooks.Trace) {
	sid, path := strings.TrimSpace(tr.SessionID), strings.TrimSpace(tr.TranscriptPath)
	if sid == "" || path == "" {
		return
	}
	lines, err := readLines(path)
	if err != nil {
		log.Printf("[langfuse] pi trace skipped: %v", err)
		return
	}
	t.mu.Lock()
	from := t.piSent[sid]
	t.mu.Unlock()
	traces := PiTraces(lines, sid, tr.TaskID, from)
	for _, x := range traces {
		t.Send(x, tr.TaskID)
	}
	if len(traces) > 0 {
		if e, ok := traces[len(traces)-1].Observations[0].Metadata[2].Value.(string); ok {
			t.mu.Lock()
			if t.piSent == nil {
				t.piSent = map[string]string{}
			}
			t.piSent[sid] = e
			t.mu.Unlock()
		}
	}
}

// codex reads the LOCAL rollout; a remote (SSH) one is not readable here and is skipped.
func (t *Turns) codex(tr hooks.Trace) {
	path := tr.TranscriptPath
	if path == "" && tr.Cwd != "" {
		path = codex.FindTranscript(tr.Cwd)
	}
	if path == "" {
		return
	}
	lines, err := readLines(path)
	if err != nil {
		log.Printf("[langfuse] codex trace skipped: %v", err)
		return
	}
	traces := CodexTraces(lines, tr.SessionID, tr.TaskID)
	key := path
	if len(traces) > 0 {
		key = jsStr(traces[0].SessionID)
	}
	t.mu.Lock()
	from := max(0, t.codexSent[key]-1)
	if t.codexSent == nil {
		t.codexSent = map[string]int{}
	}
	t.codexSent[key] = len(traces)
	t.mu.Unlock()
	for _, x := range traces[min(from, len(traces)):] {
		t.Send(x, tr.TaskID)
	}
}

// grok reads a Grok Build session's log (what cursor-agent runs now); the old cursor-agent's
// transcript holds no timings or model, and is not traced.
func (t *Turns) grok(tr hooks.Trace) {
	sid := strings.TrimSpace(tr.SessionID)
	path := cursor.GrokUpdates(tr.TranscriptPath, sid)
	if sid == "" || path == "" {
		return
	}
	lines, err := readLines(path)
	if err != nil {
		log.Printf("[langfuse] grok trace skipped: %v", err)
		return
	}
	traces := GrokTraces(lines, sid, tr.TaskID, tr.Model)
	t.mu.Lock()
	from := max(0, t.grokSent[sid]-1) // the last turn again: it may have grown
	if t.grokSent == nil {
		t.grokSent = map[string]int{}
	}
	t.grokSent[sid] = len(traces)
	t.mu.Unlock()
	for _, x := range traces[min(from, len(traces)):] {
		t.Send(x, tr.TaskID)
	}
}

// Oneshot is traceOneshot (lib/oneshot_log.ts): one generation per non-cached call — oneshot.Deps.Trace.
func (s *Sender) Oneshot(e oneshot.TraceEntry) { s.Send(OneshotTrace(e), e.TaskID) }

// OneshotTrace is the trace traceOneshot builds for one call.
func OneshotTrace(e oneshot.TraceEntry) *Trace {
	start := float64(e.StartedAt * 1000)
	var output any = undef
	if e.Output != "" {
		output = e.Output
	}
	var model any = undef
	if e.Model != "" {
		model = e.Model
	}
	var sessionID any = undef
	if e.TaskID != 0 {
		sessionID = "task-" + jsString(float64(e.TaskID))
	}
	var flow, launcher any = undef, undef
	if e.FlowID != "" {
		flow = e.FlowID
	}
	if e.Launcher != "" {
		launcher = e.Launcher
	}
	g := &Obs{Key: "gen", Name: e.AgentID, Type: "generation", Start: start, End: start + float64(e.DurationMs),
		Input:  []any{settings.NewObj("role", "system", "content", e.System), settings.NewObj("role", "user", "content", e.User)},
		Output: output, Model: model,
		Metadata: []KV{{"launcher", launcher}, {"flow_id", flow}, {"task_id", taskOrUndef(e.TaskID)}}}
	if u := e.Usage; u != nil {
		g.Usage = &Usage{Input: float64(u.Input), Output: float64(u.Output), CacheRead: float64(u.CacheRead), CacheWrite: float64(u.CacheWrite)}
	}
	if !e.OK {
		g.Level, g.StatusMessage = "ERROR", e.Reason
	}
	return &Trace{Key: "oneshot:" + e.AgentID + ":" + jsString(start) + ":" + jsString(float64(e.DurationMs)), Name: e.AgentID,
		Service: "stackboard-oneshot", SessionID: sessionID, Tags: []string{"oneshot", e.AgentID}, Input: e.User, Output: output,
		Observations: []*Obs{g}}
}

// TaskTagsDB is langfuseTaskTags' lookup over the board: the task's key, then its repos' names
// (workspacesWithRepo order: primary first). nil for a task that does not exist.
func TaskTagsDB(db *sql.DB) func(taskID int64) []string {
	return func(taskID int64) []string {
		var key string
		if db.QueryRow(`SELECT jira_key FROM task WHERE id = ?`, taskID).Scan(&key) != nil {
			return nil
		}
		tags := []string{key}
		rows, err := db.Query(`SELECT r.name FROM workspace w JOIN repo r ON r.id = w.repo_id
       WHERE w.task_id = ? ORDER BY w.is_primary DESC, w.id ASC`, taskID)
		if err != nil {
			return tags
		}
		defer rows.Close()
		for rows.Next() {
			var n string
			if rows.Scan(&n) == nil {
				tags = append(tags, n)
			}
		}
		return tags
	}
}
