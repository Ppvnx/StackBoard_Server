// Package meet is the Google Meet copilot (lib/meet.ts and /api/v2/meet): a live transcript fed by
// the caption script (assets/meet — as bookmarklet or Chrome extension), and a MEETING AGENT — a real
// `claude` session on its own board task — that listens to it and suggests what to ask.
//
// ONE in-memory meeting (the current call, an INSTANCE `<code>-<local start>`). A caption block id
// REPLACES its line (Meet refines a caption in place); a second script's twin copy folds onto the
// first; no heartbeat for 30 s ends the call, a `left` ends it at once and never starts one. The
// transcript (.md) and the record (.json) are rewritten whole on every change.
//
// The copilot task is the ROOM's, for good — found by its description on every join and resumed, so
// next week remembers this week. ONE message in flight, ever: a caption batch waits for the
// copilot's Stop (or 120 s) and grows rather than queueing. Its ONLY output is the
// suggest_meet_questions tool, accepted from the current call's own agent alone. Off, or no repo
// chosen ⇒ transcript only, no agent.
package meet

import (
	"context"
	"encoding/json"
	"fmt"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"
	"unicode/utf16"

	meetassets "github.com/Ppvnx/StackBoard_Server/assets/meet"
	"github.com/Ppvnx/StackBoard_Server/internal/agents"
	"github.com/Ppvnx/StackBoard_Server/internal/api"
	"github.com/Ppvnx/StackBoard_Server/internal/bus"
	"github.com/Ppvnx/StackBoard_Server/internal/flows"
	"github.com/Ppvnx/StackBoard_Server/internal/git"
	"github.com/Ppvnx/StackBoard_Server/internal/orchestrator"
	"github.com/Ppvnx/StackBoard_Server/internal/paths"
	"github.com/Ppvnx/StackBoard_Server/internal/pty"
	"github.com/Ppvnx/StackBoard_Server/internal/repos"
	"github.com/Ppvnx/StackBoard_Server/internal/runs"
	"github.com/Ppvnx/StackBoard_Server/internal/settings"
	"github.com/Ppvnx/StackBoard_Server/internal/tasks"
)

const (
	inCallTTL    = 30 * time.Second  // no heartbeat for this long ⇒ the call ended
	notifyEvery  = 2 * time.Second   // new captions are announced at most this often
	busyMax      = 120 * time.Second // a copilot not stopped for this long is stuck, not thinking
	settle       = 4 * time.Second   // a caption unrefined this long is a finished utterance
	twinWindow   = 5 * time.Second   // same speaker + same words this fresh = a second script's copy
	compactWrap  = 300 * time.Second // the way-out /compact's fallback before the session is stopped
	sweepDelay   = 45 * time.Second  // after boot: a beat after a live call re-adopts
	copilotDesc  = "Meeting copilot for https://meet.google.com/"
	hourMs       = 3_600_000
	maxTitleLen  = 120
	maxSuggested = 3
)

// stem is what a meeting id looks like — checked before an id from the wire names a file.
var stem = regexp.MustCompile(`^[a-z0-9]{1,24}(?:-[a-z0-9]{1,24}){0,5}-\d{4}-\d{2}-\d{2}T\d{2}-\d{2}-\d{2}$`)

// Line is one caption line; Sent = the copilot has been handed it (out of the dirty set).
type Line struct {
	ID      string `json:"id"`
	Speaker string `json:"speaker"`
	Text    string `json:"text"`
	At      int64  `json:"at"`
	Sent    *bool  `json:"sent,omitempty"`
}

// Suggestion is one idea: the addressed question (or `Raise: …`) and why it is worth asking now.
type Suggestion struct {
	Text string `json:"text"`
	Why  string `json:"why"`
}

// Set is one non-empty set of ideas, as handed over at At (ms).
type Set struct {
	At    int64        `json:"at"`
	Items []Suggestion `json:"items"`
}

// AutoStart is the app's verdict on BBot's Chrome auto-start.
type AutoStart struct {
	At   int64   `json:"at"`
	OK   bool    `json:"ok"`
	Hint *string `json:"hint"`
}

type meeting struct {
	id, code    string
	title       *string
	since       int64
	endedAt     *int64
	lastSeen    int64
	lines       map[string]*Line
	order       []string // insertion order (the sort by `at` is stable over it)
	aliases     map[string]string
	suggestions []Suggestion
	suggestedAt *int64
	history     []Set
	agentTaskID int64 // 0 = none
	busySince   int64 // 0 = not busy
	dirty       []string
	touched     map[string]int64
	injectedAt  int64
	forceInject bool
	endTimer    *time.Timer
	injectTimer *time.Timer
	notifyTimer *time.Timer
}

type winding struct {
	timer        *time.Timer
	meetingID    string
	meetingLabel string
}

// Deps are the other subsystems' halves.
type Deps struct {
	Settings func() settings.Settings
	Bus      *bus.Bus
	Tasks    *tasks.Service
	Runs     *runs.Store
	Repos    *repos.Store
	// The PTY host: the live run of a task (0 = none), a session start, a silent stop, the queue's
	// kickoff-style delivery and its flush-on-idle reconcile.
	LiveRunIDForTask    func(taskID int64) int64
	Start               func(taskID int64, o pty.StartOpts) (int64, error)
	StopSilent          func(runID int64)
	DeliverKickoffNow   func(taskID, runID int64, markKickoff bool)
	ReconcileQueueFlush func(taskID int64)
	// RunFlow is runBuiltinFlow: the meeting_copilot flow a joined call starts. nil: no copilot.
	RunFlow func(ctx context.Context, builtin string, values flows.Values)
	// GhLogins are the user's GitHub logins, for the kickoff's identity.
	GhLogins func() []string
}

// Service is the one meeting, the extension marker and the copilots winding down.
type Service struct {
	Deps
	mu           sync.Mutex
	m            *meeting
	markerLoaded bool
	extSeen      *int64
	autostart    *AutoStart
	winding      map[int64]*winding
	extPathOnce  sync.Once
	extPath      string
}

// New builds the service and registers the start_meeting_copilot flow action.
func New(d Deps) *Service {
	s := &Service{Deps: d, winding: map[int64]*winding{}}
	flows.RegisterAction("start_meeting_copilot", func(ctx context.Context, in flows.Values, _ map[string]any, _ flows.Step) (bool, flows.Values) {
		code := strings.TrimSpace(in["code"])
		if code == "" {
			return false, flows.Values{}
		}
		started := s.StartCopilot(ctx, code)
		return started, flows.Values{"started": fmt.Sprint(started)}
	})
	return s
}

// Install subscribes run.compacted (a winding copilot's compaction landed: stop its session) and
// schedules the boot sweep of copilot tasks a restart stranded.
func (s *Service) Install(context.Context) func() {
	off := s.bus().On(bus.RunCompacted, func(p any) {
		ref, ok := p.(bus.RunRef)
		if !ok {
			return
		}
		s.mu.Lock()
		defer s.mu.Unlock()
		if s.winding[ref.TaskID] != nil {
			s.stopCopilotSession(ref.TaskID)
		}
	})
	t := time.AfterFunc(sweepDelay, func() { s.SweepTasks() })
	return func() { off(); t.Stop() }
}

func (s *Service) bus() *bus.Bus {
	if s.Bus != nil {
		return s.Bus
	}
	return bus.Default
}

// changed announces meet.changed. Off the caller's goroutine: it is called with the meeting's lock
// held, and a listener that read the state back synchronously would otherwise deadlock on it.
func (s *Service) changed() { go s.bus().Emit(bus.MeetChanged, bus.Empty{}) }

func nowMs() int64 { return time.Now().UnixMilli() }

// Dir is the meet directory (STACKBOARD_MEET_DIR): read by People and the action items' briefs.
func Dir() string { return paths.MeetDir() }

// TranscriptPath is where a meeting's transcript lives (meetTranscriptPathFor).
func TranscriptPath(id string) string { return filepath.Join(Dir(), id+".md") }

func recordPath(id string) string { return filepath.Join(Dir(), id+".json") }

func markerPath() string { return filepath.Join(Dir(), "extension.json") }

// ExtensionPath is the caption extension's directory on this machine — what to load unpacked:
// laid out from the embedded copy, beside the database.
func (s *Service) ExtensionPath() string {
	s.extPathOnce.Do(func() {
		p, err := meetassets.WriteExtension(filepath.Dir(paths.DB()))
		if err != nil {
			log.Printf("[meet] could not lay out the Chrome extension: %v", err)
		}
		s.extPath = p
	})
	return s.extPath
}

// ── the extension marker ─────────────────────────────────────────────────

func (s *Service) loadMarker() {
	if s.markerLoaded {
		return
	}
	s.markerLoaded = true
	b, err := os.ReadFile(markerPath())
	if err != nil {
		return
	}
	var m struct {
		SeenAt    *float64 `json:"seen_at"`
		AutoStart *struct {
			At   *float64 `json:"at"`
			OK   *bool    `json:"ok"`
			Hint *string  `json:"hint"`
		} `json:"autostart"`
	}
	if json.Unmarshal(b, &m) != nil {
		return
	}
	if m.SeenAt != nil {
		v := int64(*m.SeenAt)
		s.extSeen = &v
	}
	if a := m.AutoStart; a != nil && a.At != nil && a.OK != nil {
		s.autostart = &AutoStart{At: int64(*a.At), OK: *a.OK, Hint: a.Hint}
	}
}

func (s *Service) writeMarker() {
	if err := os.MkdirAll(Dir(), 0o755); err != nil {
		log.Printf("[meet] extension marker write failed: %v", err)
		return
	}
	b, _ := json.Marshal(struct {
		SeenAt    *int64     `json:"seen_at"`
		AutoStart *AutoStart `json:"autostart"`
	}{s.extSeen, s.autostart})
	if err := os.WriteFile(markerPath(), b, 0o644); err != nil {
		log.Printf("[meet] extension marker write failed: %v", err)
	}
}

// markSeen is markExtensionSeen (lock held): the hello is persisted at most hourly, announced only
// the very first time.
func (s *Service) markSeen() {
	s.loadMarker()
	now := nowMs()
	prev := s.extSeen
	s.extSeen = &now
	if prev != nil && now-*prev <= hourMs {
		return
	}
	s.writeMarker()
	if prev == nil {
		s.changed()
	}
}

// MarkExtensionSeen is the extension's (or bookmarklet's) hello.
func (s *Service) MarkExtensionSeen() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.markSeen()
}

// MarkAutoStart is the pet's verdict on driving Chrome: persisted every time, announced on change;
// a hint is kept only when ok is false.
func (s *Service) MarkAutoStart(ok bool, hint *string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.loadMarker()
	prev := s.autostart
	if ok {
		hint = nil
	}
	s.autostart = &AutoStart{At: nowMs(), OK: ok, Hint: hint}
	s.writeMarker()
	if prev == nil || prev.OK != ok || !eqStr(prev.Hint, hint) {
		s.changed()
	}
}

func eqStr(a, b *string) bool { return (a == nil && b == nil) || (a != nil && b != nil && *a == *b) }

// ── ingest ───────────────────────────────────────────────────────────────

func (s *Service) live(m *meeting) bool {
	return m != nil && m.endedAt == nil && nowMs()-m.lastSeen < inCallTTL.Milliseconds()
}

// InCall says a call is live right now (Forced Break holds a due break for one).
func (s *Service) InCall() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.live(s.m)
}

func u16len(s string) int { return len(utf16.Encode([]rune(s))) }

func sliceUTF16(s string, n int) string {
	u := utf16.Encode([]rune(s))
	if len(u) <= n {
		return s
	}
	return string(utf16.Decode(u[:n]))
}

// UndoubleTitle collapses a title that is exactly two copies of a half (Meet's level-1 heading holds
// a measuring clone of the name beside the name).
func UndoubleTitle(t string) string {
	u := utf16.Encode([]rune(t))
	half := len(u) / 2
	if len(u)%2 == 0 && slices.Equal(u[:half], u[half:]) {
		return string(utf16.Decode(u[:half]))
	}
	return t
}

// stemFor is the instance's file stem: the code plus a filename-safe LOCAL start time.
func stemFor(code string, since int64) string {
	return code + "-" + time.UnixMilli(since).Format("2006-01-02T15-04-05")
}

// Incoming is one caption the script posts.
type Incoming struct {
	ID      string `json:"id"`
	Speaker string `json:"speaker"`
	Text    string `json:"text"`
}

// IngestOpts are the transcript post's flags; Title nil = not sent.
type IngestOpts struct {
	Left, Analyze bool
	Title         *string
}

// Ingest is ingestMeetLines; answers the caption ids the copilot has not taken in yet (the script
// tints the rest).
func (s *Service) Ingest(code string, lines []Incoming, o IngestOpts) []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.markSeen()
	now := nowMs()
	var title0 *string
	if o.Title != nil {
		named := sliceUTF16(UndoubleTitle(api.JSTrim(*o.Title)), maxTitleLen)
		if named == code {
			named = ""
		}
		title0 = &named
	}
	m := s.m
	wasInCall := s.live(m)
	if o.Left { // end THIS call now if it is the live one; never start one
		if m != nil && m.code == code && wasInCall {
			stop(m.endTimer)
			m.endTimer = nil
			s.callEnded(m)
		}
		return []string{}
	}
	if m == nil || m.code != code || !wasInCall {
		if m != nil {
			stop(m.endTimer)
			stop(m.injectTimer)
			stop(m.notifyTimer)
			if wasInCall { // a different call began while this one was live: close it out first
				m.endedAt = &now
				s.persist(m)
				s.endAgent(m)
			}
		}
		// ponytail: two instances of a room in ONE second would share a stem (and overwrite each other's
		// files); the later one takes the next second's.
		id := stemFor(code, now)
		if m != nil && id == m.id {
			id = stemFor(code, m.since+1000)
		}
		m = &meeting{id: id, code: code, since: now, lastSeen: now, lines: map[string]*Line{},
			aliases: map[string]string{}, suggestions: []Suggestion{}, history: []Set{}, touched: map[string]int64{}}
		if title0 != nil && *title0 != "" {
			t := *title0
			m.title = &t
		}
		s.m = m
	}
	meeting := m
	meeting.lastSeen = now
	stop(meeting.endTimer)
	meeting.endTimer = time.AfterFunc(inCallTTL+500*time.Millisecond, func() {
		s.mu.Lock()
		defer s.mu.Unlock()
		s.callEnded(meeting)
	})
	if !wasInCall {
		s.changed()
		if s.RunFlow != nil { // off-bus, through the meeting_copilot flow; its action lands on StartCopilot
			go s.RunFlow(context.Background(), "meeting_copilot", flows.Values{"code": code})
		}
	}
	if title0 != nil && *title0 != "" && (meeting.title == nil || *meeting.title != *title0) {
		t := *title0
		meeting.title = &t
		s.changed()
	}
	grew := false
	for _, l := range lines {
		text := api.JSTrim(l.Text)
		if text == "" {
			continue
		}
		id := l.ID
		if a, ok := meeting.aliases[l.ID]; ok {
			id = a
		}
		prev := meeting.lines[id]
		if prev == nil {
			if twin := meeting.twin(l.Speaker, text, now); twin != "" {
				meeting.aliases[l.ID] = twin
				continue // the same caption, already here
			}
		}
		if prev != nil && prev.Text == text {
			continue
		}
		at := now
		if prev != nil {
			at = prev.At
		} else {
			meeting.order = append(meeting.order, id)
		}
		meeting.lines[id] = &Line{ID: id, Speaker: l.Speaker, Text: text, At: at}
		meeting.markDirty(id)
		meeting.touched[id] = now
		grew = true
	}
	if grew {
		s.persist(meeting)
		s.scheduleInject(meeting)
		if meeting.notifyTimer == nil {
			meeting.notifyTimer = time.AfterFunc(notifyEvery, func() {
				s.mu.Lock()
				meeting.notifyTimer = nil
				s.mu.Unlock()
				s.changed()
			})
		}
	}
	if o.Analyze {
		meeting.forceInject = true
		stop(meeting.injectTimer)
		meeting.injectTimer = nil
		s.inject(meeting)
	}
	return append([]string{}, meeting.dirty...)
}

func stop(t *time.Timer) {
	if t != nil {
		t.Stop()
	}
}

// twin is a line from the same speaker with the same words, seen less than twinWindow ago.
func (m *meeting) twin(speaker, text string, now int64) string {
	for _, id := range m.order {
		if x := m.lines[id]; x.Speaker == speaker && x.Text == text && now-x.At < twinWindow.Milliseconds() {
			return id
		}
	}
	return ""
}

// markDirty adds id to the dirty set, keeping its first position (a JS Set's add).
func (m *meeting) markDirty(id string) {
	if !slices.Contains(m.dirty, id) {
		m.dirty = append(m.dirty, id)
	}
}

func (m *meeting) isDirty(id string) bool { return slices.Contains(m.dirty, id) }

// ordered is orderedLines: oldest first, each stamped with whether the copilot has it.
func (m *meeting) ordered() []Line {
	out := make([]Line, 0, len(m.order))
	for _, id := range m.order {
		l := *m.lines[id]
		sent := !m.isDirty(id)
		l.Sent = &sent
		out = append(out, l)
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].At < out[j].At })
	return out
}

func (m *meeting) label() string {
	if m.title != nil {
		return *m.title
	}
	return "Meet " + m.code
}

// ── state ────────────────────────────────────────────────────────────────

// State is meetStateSchema.
type State struct {
	InCall            bool         `json:"in_call"`
	ID                *string      `json:"id"`
	Code              *string      `json:"code"`
	Title             *string      `json:"title"`
	Since             *int64       `json:"since"`
	Lines             []Line       `json:"lines"`
	Suggestions       []Suggestion `json:"suggestions"`
	SuggestedAt       *int64       `json:"suggested_at"`
	SuggestionHistory []Set        `json:"suggestion_history"`
	AgentTaskID       *int64       `json:"agent_task_id"`
	ExtensionSeenAt   *int64       `json:"extension_seen_at"`
	ExtensionPath     string       `json:"extension_path"`
	AutoStart         *AutoStart   `json:"autostart"`
}

// State is getMeetState: the current call — or the last one, in_call false.
func (s *Service) State() State {
	extPath := s.ExtensionPath()
	s.mu.Lock()
	defer s.mu.Unlock()
	s.loadMarker()
	st := State{Lines: []Line{}, Suggestions: []Suggestion{}, SuggestionHistory: []Set{}, ExtensionSeenAt: s.extSeen,
		ExtensionPath: extPath, AutoStart: s.autostart}
	if m := s.m; m != nil {
		st.InCall = s.live(m)
		st.ID, st.Code, st.Title, st.Since = &m.id, &m.code, m.title, &m.since
		st.Lines, st.Suggestions, st.SuggestedAt, st.SuggestionHistory = m.ordered(), m.suggestions, m.suggestedAt, m.history
		if m.agentTaskID != 0 {
			id := m.agentTaskID
			st.AgentTaskID = &id
		}
	}
	return st
}

// ── suggestions ──────────────────────────────────────────────────────────

var (
	wsRun     = regexp.MustCompile(`\s+`)
	trailPunc = regexp.MustCompile(`[\s.?!…]+$`)
)

// sameIdea is a suggestion's identity: case, spacing and trailing punctuation make no new question.
func sameIdea(s string) string {
	return strings.TrimSpace(trailPunc.ReplaceAllString(wsRun.ReplaceAllString(strings.ToLower(s), " "), ""))
}

func clip(s string, max int) string {
	if u16len(s) <= max {
		return s
	}
	return strings.TrimRightFunc(sliceUTF16(s, max-1), api.JSSpace) + "…"
}

func (s *Service) maxChars() int {
	if n, ok := s.Settings().Lookup("meet", "max_suggestion_chars").(float64); ok {
		return int(n)
	}
	return 80
}

// SetSuggestions is setMeetSuggestions: only the CURRENT call's own agent may speak. The first three
// non-empty items; one already shown this call is dropped; a batch of nothing but repeats changes
// nothing (and answers true); an empty list clears the bubble.
func (s *Service) SetSuggestions(taskID int64, qs []Suggestion) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	m := s.m
	if m == nil || m.agentTaskID == 0 || m.agentTaskID != taskID {
		return false
	}
	max := s.maxChars()
	seen := map[string]bool{}
	for _, h := range m.history {
		for _, i := range h.Items {
			seen[sameIdea(i.Text)] = true
		}
	}
	var items, fresh []Suggestion
	for _, q := range qs {
		q = Suggestion{api.JSTrim(q.Text), api.JSTrim(q.Why)}
		if q.Text != "" && len(items) < maxSuggested {
			items = append(items, q)
		}
	}
	for _, q := range items {
		if !seen[sameIdea(q.Text)] {
			fresh = append(fresh, Suggestion{clip(q.Text, max), clip(q.Why, max*2)})
		}
	}
	if len(items) > 0 && len(fresh) == 0 {
		return true // all repeats — keep what is showing
	}
	if fresh == nil {
		fresh = []Suggestion{}
	}
	at := nowMs()
	m.suggestions, m.suggestedAt = fresh, &at
	if len(fresh) > 0 {
		m.history = append(m.history, Set{at, fresh})
		s.persist(m)
	}
	s.changed()
	return true
}

// ── persistence ──────────────────────────────────────────────────────────

// Record is a meeting as its JSON record (and the detail route).
type Record struct {
	ID                string  `json:"id"`
	Code              string  `json:"code"`
	Title             *string `json:"title"`
	Since             int64   `json:"since"`
	EndedAt           *int64  `json:"ended_at"`
	Lines             []Line  `json:"lines"`
	SuggestionHistory []Set   `json:"suggestion_history"`
}

func (m *meeting) record() Record {
	return Record{m.id, m.code, m.title, m.since, m.endedAt, m.ordered(), m.history}
}

func marshal(v any) []byte {
	var b strings.Builder
	enc := json.NewEncoder(&b)
	enc.SetEscapeHTML(false)
	_ = enc.Encode(v)
	return []byte(strings.TrimSuffix(b.String(), "\n"))
}

// persist rewrites both files whole; a write failure is logged, never thrown.
func (s *Service) persist(m *meeting) {
	if err := os.MkdirAll(Dir(), 0o755); err != nil {
		log.Printf("[meet] transcript write failed: %v", err)
		return
	}
	header := m.code
	if m.title != nil {
		header = *m.title + " (" + m.code + ")"
	}
	var b strings.Builder
	b.WriteString("# Meet " + header + " — " + localDateTime(m.since) + "\n\n")
	lines := m.ordered()
	for i, l := range lines {
		if i > 0 {
			b.WriteString("\n")
		}
		b.WriteString(lineText(l))
	}
	b.WriteString("\n")
	if len(m.history) > 0 {
		var tips []string
		for _, h := range m.history {
			for _, q := range h.Items {
				t := "- " + localClock(h.At) + " — " + q.Text
				if q.Why != "" {
					t += " _(" + q.Why + ")_"
				}
				tips = append(tips, t)
			}
		}
		b.WriteString("\n## Tips\n\n" + strings.Join(tips, "\n") + "\n")
	}
	if err := os.WriteFile(TranscriptPath(m.id), []byte(b.String()), 0o644); err != nil {
		log.Printf("[meet] transcript write failed: %v", err)
	}
	if err := os.WriteFile(recordPath(m.id), marshal(m.record()), 0o644); err != nil {
		log.Printf("[meet] record write failed: %v", err)
	}
}

func lineText(l Line) string { return "**" + l.Speaker + "**: " + l.Text }

// localDateTime / localClock / localHM are toLocaleString's en-US shapes (human strings, unpinned).
func localDateTime(ms int64) string { return time.UnixMilli(ms).Format("1/2/2006, 3:04:05 PM") }
func localClock(ms int64) string    { return time.UnixMilli(ms).Format("03:04:05 PM") }
func localHM(ms int64) string       { return time.UnixMilli(ms).Format("03:04 PM") }

func readRecord(id string) *Record {
	if !stem.MatchString(id) {
		return nil
	}
	b, err := os.ReadFile(recordPath(id))
	if err != nil {
		return nil
	}
	var r Record
	if json.Unmarshal(b, &r) != nil {
		return nil
	}
	for i := range r.Lines { // records written before `sent` existed: sent
		if r.Lines[i].Sent == nil {
			t := true
			r.Lines[i].Sent = &t
		}
	}
	if r.Lines == nil {
		r.Lines = []Line{}
	}
	if r.SuggestionHistory == nil {
		r.SuggestionHistory = []Set{}
	}
	return &r
}

// Summary is one meeting in the list.
type Summary struct {
	ID        string  `json:"id"`
	Code      string  `json:"code"`
	Title     *string `json:"title"`
	Since     int64   `json:"since"`
	EndedAt   *int64  `json:"ended_at"`
	LineCount int     `json:"line_count"`
	IdeaCount int     `json:"idea_count"`
	Live      bool    `json:"live"`
}

// Meetings is listMeetings: every meeting on record plus the live one (from memory), newest first.
func (s *Service) Meetings() []Summary {
	s.mu.Lock()
	defer s.mu.Unlock()
	var ids []string
	if entries, err := os.ReadDir(Dir()); err == nil {
		for _, e := range entries {
			if n := e.Name(); strings.HasSuffix(n, ".json") && stem.MatchString(strings.TrimSuffix(n, ".json")) {
				ids = append(ids, strings.TrimSuffix(n, ".json"))
			}
		}
	}
	live := s.m
	if live != nil && !slices.Contains(ids, live.id) {
		ids = append(ids, live.id)
	}
	out := []Summary{}
	for _, id := range ids {
		var r *Record
		if live != nil && live.id == id {
			rec := live.record()
			r = &rec
		} else {
			r = readRecord(id)
		}
		if r == nil {
			continue
		}
		ideas := 0
		for _, h := range r.SuggestionHistory {
			ideas += len(h.Items)
		}
		out = append(out, Summary{r.ID, r.Code, r.Title, r.Since, r.EndedAt, len(r.Lines), ideas, live != nil && live.id == id && s.live(live)})
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].Since > out[j].Since })
	return out
}

// Detail is meetMeetingSchema: one meeting, whole.
type Detail struct {
	ID                string  `json:"id"`
	Code              string  `json:"code"`
	Title             *string `json:"title"`
	Since             int64   `json:"since"`
	EndedAt           *int64  `json:"ended_at"`
	Live              bool    `json:"live"`
	Lines             []Line  `json:"lines"`
	SuggestionHistory []Set   `json:"suggestion_history"`
}

// Meeting is getMeeting: the live one from memory, a past one from its record; nil when neither.
func (s *Service) Meeting(id string) *Detail {
	s.mu.Lock()
	defer s.mu.Unlock()
	var r *Record
	live := s.m != nil && s.m.id == id
	if live {
		rec := s.m.record()
		r = &rec
	} else {
		r = readRecord(id)
	}
	if r == nil {
		return nil
	}
	return &Detail{r.ID, r.Code, r.Title, r.Since, r.EndedAt, live && s.live(s.m), r.Lines, r.SuggestionHistory}
}

// ── the copilot ──────────────────────────────────────────────────────────

// MeetingForCopilot is meetingForCopilot (actionitems.Deps.MeetingForCopilot): the meeting whose
// copilot this task is — the live call's, or the one it is winding down from.
func (s *Service) MeetingForCopilot(taskID int64) (id, label string, ok bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if m := s.m; m != nil && m.agentTaskID == taskID && taskID != 0 {
		return m.id, m.label(), true
	}
	if w := s.winding[taskID]; w != nil {
		return w.meetingID, w.meetingLabel, true
	}
	return "", "", false
}

// IsCopilotTask is isMeetingCopilotTask (hooks.Seams.IsMeetingCopilot): the live call's copilot, or
// one compacting on its way out. The hooks sink treats it as goal-driven — no judge, no parking.
func (s *Service) IsCopilotTask(taskID int64) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.isCopilot(taskID)
}

func (s *Service) isCopilot(taskID int64) bool {
	m := s.m
	return (m != nil && m.agentTaskID != 0 && m.agentTaskID == taskID && s.live(m)) || s.winding[taskID] != nil
}

// OnCopilotStop is onMeetingCopilotStop (hooks.Seams.OnMeetingCopilotStop): the turn is over, so the
// next batch may go — and anything still queued goes now (a goal-driven run gets no run.idle).
func (s *Service) OnCopilotStop(taskID int64) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if m := s.m; m != nil && m.agentTaskID == taskID && taskID != 0 {
		m.busySince = 0
		if len(m.dirty) > 0 {
			s.scheduleInject(m)
		}
	}
	if runID := s.liveRun(taskID); runID != 0 && len(s.queued(taskID)) > 0 && s.DeliverKickoffNow != nil {
		s.DeliverKickoffNow(taskID, runID, false)
	}
}

func (s *Service) liveRun(taskID int64) int64 {
	if s.LiveRunIDForTask == nil {
		return 0
	}
	return s.LiveRunIDForTask(taskID)
}

func (s *Service) queued(taskID int64) []string {
	q, _ := s.Tasks.QueuedMessages(context.Background(), taskID)
	return q
}

// StartCopilot is startMeetingCopilot (the start_meeting_copilot action): spawn or resume the copilot
// for code, which must be the live call — a flow firing for a room that already ended is a no-op.
func (s *Service) StartCopilot(ctx context.Context, code string) bool {
	s.mu.Lock()
	m := s.m
	ok := m != nil && m.code == code && s.live(m)
	s.mu.Unlock()
	if !ok {
		return false
	}
	who := s.identity() // git + gh, outside the lock
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.m != m || !s.live(m) {
		return true
	}
	if err := s.startAgent(ctx, m, who); err != nil {
		log.Printf("[meet] could not spawn the meeting copilot: %v", err)
	}
	return true
}

type identity struct{ name, email, logins string }

// identity is who the agent works for: git's name, the Jira email (else git's), the gh logins.
func (s *Service) identity() identity {
	gitCfg := func(key string) string {
		out, err := exec.Command("git", "config", "--global", key).Output()
		if err != nil {
			return ""
		}
		return strings.TrimSpace(string(out))
	}
	who := identity{name: gitCfg("user.name")}
	if who.name == "" {
		who.name = "the user"
	}
	who.email, _ = s.Settings().Lookup("jira", "email").(string)
	if who.email = strings.TrimSpace(who.email); who.email == "" {
		who.email = gitCfg("user.email")
	}
	if s.GhLogins != nil {
		who.logins = strings.Join(s.GhLogins(), ", ")
	}
	return who
}

func (s *Service) copilotTaskFor(ctx context.Context, code string) *tasks.Task {
	list, _ := s.Tasks.List(ctx)
	for _, t := range list {
		if t.Description == copilotDesc+code && t.ColumnID != "obsolete" {
			return t
		}
	}
	return nil
}

// startAgent (lock held): the ROOM's task, found or created worktree-less in the chosen repo's root,
// moved to In Progress, kicked off — its previous (compacted) session resumed.
func (s *Service) startAgent(ctx context.Context, m *meeting, who identity) error {
	st := s.Settings()
	if enabled, ok := st.Lookup("meet", "enabled").(bool); ok && !enabled {
		return nil
	}
	list, err := s.Repos.List()
	if err != nil {
		return err
	}
	var chosen []repos.Repo
	ids, _ := st.Lookup("meet", "repo_ids").([]any)
	for _, raw := range ids {
		n, _ := raw.(float64)
		for _, r := range list {
			if float64(r.ID) == n {
				chosen = append(chosen, r)
				break
			}
		}
	}
	if len(chosen) == 0 {
		log.Printf("[meet] no repo chosen (Meetings screen) — recording the call with no copilot")
		return nil
	}
	primary := chosen[0]
	var agent *agents.Agent
	if as, err := agents.ParseSettings(settings.Stringify(st.Doc(), "")); err == nil {
		for _, a := range agents.ResolveAgents(as) {
			if a.Builtin == "meeting" {
				agent = &a
				break
			}
		}
	}
	if agent != nil && !agent.Enabled {
		return nil
	}
	existing := s.copilotTaskFor(ctx, m.code)
	task := existing
	if task == nil {
		if task, err = s.Tasks.Create(ctx, tasks.CreateInput{Title: "Meet " + m.code, Description: copilotDesc + m.code,
			RepoIDs: []int64{primary.ID}, NoWorktreeRepoIDs: []int64{primary.ID}}); err != nil {
			return err
		}
		if s.Tasks.Worktrees != nil {
			if err := s.Tasks.Worktrees.Provision(ctx, task.ID); err != nil {
				return err
			}
		}
	}
	s.stopWinding(task.ID) // rejoined while last time's compaction was winding down: keep that session
	if _, err := s.Tasks.Move(ctx, task.ID, "in_progress"); err != nil {
		return err
	}
	var memDirs []string
	for _, r := range chosen[1:] {
		memDirs = append(memDirs, filepath.Join(git.CanonicalProjectDir(r.Path), "memory"))
	}
	tmpl := agents.Prompt("meeting_kickoff_template")
	if agent != nil && strings.TrimSpace(agent.KickoffTemplate) != "" {
		tmpl = agent.KickoffTemplate
	}
	kickoff := orchestrator.RenderKickoff(tmpl, map[string]any{
		"user_name": who.name, "user_email": who.email, "github_logins": who.logins, "repo_name": primary.Name,
		"extra_memory_dirs": strings.Join(memDirs, ", "), "code": m.code, "transcript_path": TranscriptPath(m.id),
		"max_chars": s.maxChars(), "rejoin": existing != nil,
	})
	if _, err := s.Tasks.ClearQueued(ctx, task.ID); err != nil {
		return err
	}
	if _, err := s.Tasks.Enqueue(ctx, task.ID, kickoff); err != nil {
		return err
	}
	runID := s.liveRun(task.ID)
	if runID == 0 {
		if s.Start == nil {
			return nil
		}
		o := pty.StartOpts{AutoTitle: tasks.SessionTitleFor(task), Role: "meeting"}
		if task.ClaudeSessionID != nil {
			o.ResumeTitle = *task.ClaudeSessionID
		}
		if agent != nil {
			o.AppendSystemPrompt, o.LauncherName, o.ExtraMcpIDs = agent.SystemPrompt, agent.LauncherName, agents.AgentMcpIDs(agent)
		}
		if runID, err = s.Start(task.ID, o); err != nil {
			return err
		}
	}
	if s.DeliverKickoffNow != nil {
		s.DeliverKickoffNow(task.ID, runID, existing == nil)
	}
	m.agentTaskID = task.ID
	m.busySince = nowMs() // reading its memory — captions wait for its first Stop
	if len(m.dirty) > 0 {
		s.scheduleInject(m)
	}
	return nil
}

func (s *Service) everyMs() int64 {
	if n, ok := s.Settings().Lookup("meet", "suggest_every_sec").(float64); ok {
		return int64(n * 1000)
	}
	return 20_000
}

// scheduleInject (lock held) coalesces caption turns: at most one every suggest_every_sec.
func (s *Service) scheduleInject(m *meeting) {
	if m.injectTimer != nil || m.agentTaskID == 0 {
		return
	}
	wait := max(0, m.injectedAt+s.everyMs()-nowMs())
	s.later(m, time.Duration(wait)*time.Millisecond)
}

func (s *Service) later(m *meeting, d time.Duration) {
	m.injectTimer = time.AfterFunc(d, func() {
		s.mu.Lock()
		defer s.mu.Unlock()
		m.injectTimer = nil
		s.inject(m)
	})
}

// inject is injectCaptions (lock held): one user turn carrying the SETTLED lines added or refined
// since the last — or, forced, everything unseen. ONE message in flight: busy or queued ⇒ look again
// in 4 s, the lines accumulating into ONE next message.
func (s *Service) inject(m *meeting) {
	force := m.forceInject
	if m.agentTaskID == 0 || (len(m.dirty) == 0 && !force) {
		return
	}
	now := nowMs()
	busy := m.busySince != 0 && now-m.busySince < busyMax.Milliseconds()
	if busy || len(s.queued(m.agentTaskID)) > 0 {
		s.later(m, settle)
		return
	}
	var fresh []Line
	for _, l := range m.ordered() {
		if m.isDirty(l.ID) && (force || now-m.touched[l.ID] >= settle.Milliseconds()) {
			fresh = append(fresh, l)
		}
	}
	if len(fresh) == 0 && !force {
		s.later(m, settle)
		return
	}
	m.forceInject = false
	for _, l := range fresh {
		m.dirty = slices.DeleteFunc(m.dirty, func(id string) bool { return id == l.ID })
	}
	s.changed() // those lines just turned "processed"
	m.injectedAt, m.busySince = now, now
	var already []string
	for _, h := range m.history {
		for _, i := range h.Items {
			already = append(already, i.Text)
		}
	}
	if len(already) > 8 {
		already = already[len(already)-8:]
	}
	s.send(m.agentTaskID, captionTurn(force, localHM(now), fresh, already, s.maxChars()))
}

// captionTurn is the caption batch's message, verbatim from lib/meet.ts.
func captionTurn(force bool, at string, fresh []Line, already []string, max int) string {
	var b strings.Builder
	if force {
		b.WriteString("Analyze now " + at + " — I pressed the button, so this is a good moment for ideas (a line may still be mid-sentence; one refined later repeats with its final text):\n\n")
	} else {
		b.WriteString("Captions " + at + " (each line settled — its speaker paused; a line refined since last time repeats with its final text):\n\n")
	}
	texts := make([]string, len(fresh))
	for i, l := range fresh {
		texts[i] = lineText(l)
	}
	body := strings.Join(texts, "\n")
	if body == "" {
		body = "(nothing new since the last batch — go on the transcript so far)"
	}
	b.WriteString(body + "\n\n")
	if len(already) > 0 {
		b.WriteString("Already suggested this call — do not repeat:\n")
		for i, t := range already {
			if i > 0 {
				b.WriteString("\n")
			}
			b.WriteString("- " + t)
		}
		b.WriteString("\n\n")
	}
	fmt.Fprintf(&b, "Anything worth asking or raising right now? Answer ONLY with suggest_meet_questions — up to 3 items, each `{text, why}`: text under %d characters, a question addressed to whoever should answer it (`Name: …`, as the captions label them; never me) or `Raise: …`; why = one clause on what just said or which of my notes makes it worth it. An empty list is fine.", max)
	return b.String()
}

// send queues one message and delivers it now when the session is live, else at its next idle.
func (s *Service) send(taskID int64, msg string) {
	if _, err := s.Tasks.Enqueue(context.Background(), taskID, msg); err != nil {
		log.Printf("[meet] enqueue for task %d: %v", taskID, err)
		return
	}
	if runID := s.liveRun(taskID); runID != 0 {
		if s.DeliverKickoffNow != nil {
			s.DeliverKickoffNow(taskID, runID, false)
		}
	} else if s.ReconcileQueueFlush != nil {
		s.ReconcileQueueFlush(taskID)
	}
}

// callEnded (lock held) is onCallEnded: idempotent on endedAt (a `left` and the lapse both land here).
func (s *Service) callEnded(m *meeting) {
	if m.endedAt != nil {
		return
	}
	now := nowMs()
	m.endedAt = &now
	s.persist(m)
	s.changed()
	s.endAgent(m)
}

// endAgent (lock held) is endMeetingAgent: the task goes to Done NOW, and the copilot gets two turns
// on its way out — the ACTION ITEMS ask, then the /compact whose summary is the room's next memory.
// run.compacted (or the 300 s fallback) then stops the session.
func (s *Service) endAgent(m *meeting) {
	taskID := m.agentTaskID
	if taskID == 0 {
		return
	}
	m.agentTaskID = 0 // no more suggestions are accepted for this call
	stop(m.injectTimer)
	m.injectTimer = nil
	ctx := context.Background()
	if _, err := s.Tasks.Move(ctx, taskID, "done"); err != nil {
		log.Printf("[meet] move copilot task %d: %v", taskID, err)
	}
	s.winding[taskID] = &winding{meetingID: m.id, meetingLabel: m.label(), timer: time.AfterFunc(compactWrap, func() {
		s.mu.Lock()
		defer s.mu.Unlock()
		s.stopCopilotSession(taskID)
	})}
	_, _ = s.Tasks.Enqueue(ctx, taskID, s.actionItemsAsk(m))
	_, _ = s.Tasks.Enqueue(ctx, taskID, "/compact The call "+m.code+" of "+localDateTime(m.since)+" just ended. Keep, for the next meeting of this room: a 5–10 line summary of THIS meeting (decisions, open questions, action items for the user, who owns what), plus every earlier meeting's summary already in context, unchanged. Drop the raw captions and the suggestions you made.")
	if runID := s.liveRun(taskID); runID != 0 {
		// Silent like the sweep's auto-compact: the "Compacted" ping is for a compaction the user typed.
		if s.Runs != nil {
			_ = s.Runs.MarkAutoCompactPending(runID)
		}
		if s.DeliverKickoffNow != nil {
			s.DeliverKickoffNow(taskID, runID, false)
		}
	} else if s.ReconcileQueueFlush != nil {
		s.ReconcileQueueFlush(taskID)
	}
}

// actionItemsAsk is the way-out ask, self-contained (it names the tool and the kinds).
func (s *Service) actionItemsAsk(m *meeting) string {
	names := "none configured"
	if list, err := s.Repos.List(); err == nil && len(list) > 0 {
		ns := make([]string, len(list))
		for i, r := range list {
			ns[i] = r.Name
		}
		names = strings.Join(ns, ", ")
	}
	return "The call " + m.code + " just ended. Before you are compacted: what ACTION ITEMS came out of it for ME — the user, not the other attendees? " +
		`Call propose_action_items ONCE with every one — kind "task" (something to build or change in a repo; set repo to one of: ` + names + "), " +
		`"review_pr" (a PR I was asked to look at; include pr_url), "reply" (a message I owe someone; in detail put what they asked and what the answer has to cover, not the message itself) or ` +
		`"other" (anything only I can do by hand); title = one imperative line; detail = enough for an engineer to start from without the transcript (what, where, why, who asked). ` +
		"Only what is mine to do — not what others took, not what was merely discussed. Nothing for me ⇒ call it with an empty list."
}

// stopCopilotSession (lock held) stops a copilot once its way-out compaction landed (or gave up).
func (s *Service) stopCopilotSession(taskID int64) {
	s.stopWinding(taskID)
	if runID := s.liveRun(taskID); runID != 0 && s.StopSilent != nil {
		s.StopSilent(runID)
	}
}

func (s *Service) stopWinding(taskID int64) {
	if w := s.winding[taskID]; w != nil {
		w.timer.Stop()
		delete(s.winding, taskID)
	}
}

// SweepTasks is sweepMeetingTasks (45 s after boot): a copilot task whose call is not live is closed
// — session stopped silently, task Done — work a restart inside a call (or its wind-down) loses.
func (s *Service) SweepTasks() int {
	ctx := context.Background()
	list, err := s.Tasks.List(ctx)
	if err != nil {
		return 0
	}
	closed := 0
	for _, t := range list {
		if !strings.HasPrefix(t.Description, copilotDesc) || t.ColumnID == "done" || t.ColumnID == "obsolete" || s.IsCopilotTask(t.ID) {
			continue
		}
		if runID := s.liveRun(t.ID); runID != 0 && s.StopSilent != nil {
			s.StopSilent(runID)
		}
		if _, err := s.Tasks.Move(ctx, t.ID, "done"); err != nil {
			log.Printf("[meet] could not close copilot task %d: %v", t.ID, err)
			continue
		}
		closed++
	}
	if closed > 0 {
		log.Printf("[meet] closed %d copilot task(s) whose call is over", closed)
	}
	return closed
}
