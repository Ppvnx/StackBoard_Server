package realtime

import (
	"database/sql"
	"encoding/json"
	"os"
	"reflect"
	"strings"
	"testing"

	"github.com/Ppvnx/StackBoard_Server/internal/bus"
	_ "modernc.org/sqlite"
)

// testdata/v2_golden.json was produced by the TS host itself: lib/api_v2/events.ts toV2Events run
// against a temp database seeded with fakeTasks' rows below, one entry per sample payload, with
// the exact SSE bytes both routes write for it (`legacy`: /api/events/stream, `v2`: every frame
// /api/v2/events writes, in order; empty = not on the stream or dropped by the schema check).
type golden struct {
	Event   string          `json:"event"`
	Payload json.RawMessage `json:"payload"`
	Legacy  string          `json:"legacy"`
	V2      []string        `json:"v2"`
}

func loadGolden(t *testing.T) []golden {
	t.Helper()
	raw, err := os.ReadFile("testdata/v2_golden.json")
	if err != nil {
		t.Fatal(err)
	}
	var g []golden
	if err := json.Unmarshal(raw, &g); err != nil {
		t.Fatal(err)
	}
	return g
}

type row struct {
	orch, parent string
	archived     bool
	jiraKey      string
}

// fakeTasks mirrors the golden's seed: a plain task, an epic, a card, an orphan card, a child with
// no parent key, a project-kind row under the epic, a card whose epic is archived, a malformed
// blob, an archived card (still a card: getTask reads archived rows) and an empty parent key.
var fakeRows = map[int64]row{
	1:  {"", "", false, "T-1"},
	2:  {`{"kind":"project"}`, "", false, "EP-1"},
	3:  {`{"kind":"child","feature_id":"F1","verification":"v"}`, "EP-1", false, "C-3"},
	4:  {`{"kind":"child","feature_id":"F1","verification":"v"}`, "EP-404", false, "C-4"},
	5:  {`{"kind":"child","feature_id":"F1","verification":"v"}`, "", false, "C-5"},
	6:  {`{"kind":"project"}`, "EP-1", false, "C-6"},
	7:  {`{"kind":"child","feature_id":"F1","verification":"v"}`, "EP-ARCH", false, "C-7"},
	8:  {`{"kind":"project"}`, "", true, "EP-ARCH"},
	9:  {`{not json`, "EP-1", false, "C-9"},
	10: {`{"kind":"child","feature_id":"F1","verification":"v"}`, "EP-1", true, "C-10"},
	11: {`{"kind":"child","feature_id":"F1","verification":"v"}`, "", false, "C-11"},
}

type fakeTasks map[int64]row

func (f fakeTasks) Task(id int64) (string, string, bool) {
	r, ok := f[id]
	return r.orch, r.parent, ok
}

func (f fakeTasks) EpicID(key string) (int64, bool) {
	best := int64(0)
	for id, r := range f {
		if r.jiraKey == key && !r.archived && (best == 0 || id < best) {
			best = id
		}
	}
	return best, best != 0
}

func silence(t *testing.T) {
	prev := logf
	logf = func(string, ...any) {}
	t.Cleanup(func() { logf = prev })
}

// Every bus event has a row — nil is a decision, a missing key is a bug — and no row names an
// event the bus does not have.
func TestV2MapIsComplete(t *testing.T) {
	seen := map[string]bool{}
	for _, ev := range bus.Events {
		seen[ev.Name] = true
		if _, ok := v2Map[ev.Name]; !ok {
			t.Errorf("bus event %q has no v2 mapping row: decide its stream (nil = not on /api/v2/events)", ev.Name)
		}
	}
	for name := range v2Map {
		if !seen[name] {
			t.Errorf("v2 mapping row %q names no bus event", name)
		}
	}
	for _, name := range []string{bus.PtyData, bus.SizeChallenge} {
		if v2Map[name] != nil {
			t.Errorf("%s must never reach /api/v2/events: PTY output rides the terminal WebSocket", name)
		}
	}
}

// The raw path (a payload that is already JSON — the strangler bridge) must reproduce the TS bytes
// exactly; the typed path (a bus struct) must produce the same frames.
func TestV2FramesMatchTypeScript(t *testing.T) {
	silence(t)
	payloadType := map[string]reflect.Type{}
	for _, ev := range bus.Events {
		payloadType[ev.Name] = reflect.TypeOf(ev.Payload)
	}
	typedChecked := 0
	for i, g := range loadGolden(t) {
		raw := g.Payload
		if got := ls(string(sseFrame(g.Event, mustMarshal(t, raw)))); got != g.Legacy {
			t.Errorf("#%d %s legacy:\n got %q\nwant %q", i, g.Event, got, g.Legacy)
		}
		if got := toStrings(toV2Frames(g.Event, raw, fakeTasks(fakeRows))); !reflect.DeepEqual(got, g.V2) {
			t.Errorf("#%d %s raw v2:\n got %q\nwant %q", i, g.Event, got, g.V2)
		}

		// The same sample as the typed struct an emitter would pass — when the struct can carry it
		// (it cannot carry an extra key, a null in a non-null field, or 1.5 in an id).
		ptr := reflect.New(payloadType[g.Event])
		if json.Unmarshal(raw, ptr.Interface()) != nil {
			continue
		}
		typed := ptr.Elem().Interface()
		if !sameJSON(mustMarshal(t, typed), raw) {
			continue
		}
		typedChecked++
		got := toV2Frames(g.Event, typed, fakeTasks(fakeRows))
		if len(got) != len(g.V2) {
			t.Errorf("#%d %s typed: %d frames, want %d", i, g.Event, len(got), len(g.V2))
			continue
		}
		for j := range got {
			gotEv, gotData, _ := strings.Cut(string(got[j]), "\ndata: ")
			wantEv, wantData, _ := strings.Cut(g.V2[j], "\ndata: ")
			if gotEv != wantEv || !sameJSON([]byte(gotData), []byte(wantData)) {
				t.Errorf("#%d %s typed frame %d:\n got %q\nwant %q", i, g.Event, j, got[j], g.V2[j])
			}
		}
	}
	if typedChecked < 70 {
		t.Fatalf("only %d samples exercised the typed path", typedChecked)
	}
}

// The pairs the spec names as invariants, asserted by name rather than only through the golden.
func TestV2Invariants(t *testing.T) {
	silence(t)
	tasks := fakeTasks(fakeRows)
	frames := func(name string, p any) []frame {
		var out []frame
		for _, b := range toV2Frames(name, p, tasks) {
			_, data, _ := strings.Cut(strings.TrimSuffix(string(b), "\n\n"), "\ndata: ")
			var f frame
			if err := json.Unmarshal([]byte(data), &f); err != nil {
				t.Fatal(err)
			}
			out = append(out, f)
		}
		return out
	}

	card := frames(bus.TaskColumnChanged, bus.TaskColumnChangedPayload{TaskID: 3, Column: "x"})
	if len(card) != 1 || card[0].Resource != "card" || card[0].ProjectID == nil || *card[0].ProjectID != 2 {
		t.Errorf("a card must read as card + project_id: %+v", card)
	}
	orphan := frames(bus.TaskChanged, bus.TaskRef{TaskID: 4})
	if len(orphan) != 1 || orphan[0].Resource != "task" || orphan[0].ProjectID != nil {
		t.Errorf("an orphaned card reads as a task: %+v", orphan)
	}
	gone := frames(bus.TaskDeleted, bus.TaskRef{TaskID: 404})
	if len(gone) != 1 || gone[0].Resource != "task" || gone[0].Change != "deleted" {
		t.Errorf("a deleted task: %+v", gone)
	}
	pr := frames(bus.CISnapshotChanged, bus.CISnapshotChangedPayload{TaskID: 1, Kind: "pr", URL: "u"})
	if len(pr) != 2 || pr[0].Resource != "task" || pr[1].Resource != "pr" || string(pr[1].ID) != `"u"` {
		t.Errorf("ci.snapshot_changed kind=pr must fan out as task AND pr: %+v", pr)
	}
	if f := frames(bus.PtyData, bus.PtyDataPayload{RunID: 1, Data: "x"}); len(f) != 0 {
		t.Errorf("pty.data reached v2: %+v", f)
	}
	if f := frames(bus.SizeChallenge, bus.SizeChallengePayload{RunID: 1}); len(f) != 0 {
		t.Errorf("size.challenge reached v2: %+v", f)
	}
	// No lookup wired: every task frame is a plain task.
	if f := toV2Frames(bus.TaskChanged, bus.TaskRef{TaskID: 3}, nil); len(f) != 1 || !strings.HasPrefix(string(f[0]), "event: task\n") {
		t.Errorf("nil Tasks: %q", f)
	}
	// A nil payload is {} (Empty forgotten), not a dropped frame.
	if f := toV2Frames(bus.StatsDirty, nil, nil); len(f) != 1 || !strings.Contains(string(f[0]), `"data":{}`) {
		t.Errorf("nil payload: %q", f)
	}
	// Bytes are JSON.stringify's: no HTML escaping.
	if f := toV2Frames(bus.TaskPastebinChanged, bus.TaskPastebinChangedPayload{TaskID: 1, Content: "<a&b>"}, nil); !strings.Contains(string(f[0]), `"content":"<a&b>"`) {
		t.Errorf("HTML-escaped payload: %q", f)
	}
}

func TestSQLTasks(t *testing.T) {
	db, err := sql.Open("sqlite", ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	db.SetMaxOpenConns(1)
	// The columns the lookup reads, as lib/db.ts declares them (archived via its migration).
	if _, err := db.Exec(`CREATE TABLE task (id INTEGER PRIMARY KEY AUTOINCREMENT, title TEXT NOT NULL,
		jira_key TEXT NOT NULL UNIQUE, orchestrator TEXT, jira_parent_key TEXT,
		archived INTEGER NOT NULL DEFAULT 0)`); err != nil {
		t.Fatal(err)
	}
	for id, r := range fakeRows {
		var orch, parent any
		if r.orch != "" {
			orch = r.orch
		}
		if r.parent != "" || id == 11 {
			parent = r.parent
		}
		if _, err := db.Exec(`INSERT INTO task (id, title, jira_key, orchestrator, jira_parent_key, archived) VALUES (?,?,?,?,?,?)`,
			id, "t", r.jiraKey, orch, parent, r.archived); err != nil {
			t.Fatal(err)
		}
	}
	silence(t)
	tasks := SQLTasks(db)
	for i, g := range loadGolden(t) {
		if got := toStrings(toV2Frames(g.Event, g.Payload, tasks)); !reflect.DeepEqual(got, g.V2) {
			t.Errorf("#%d %s over SQLite:\n got %q\nwant %q", i, g.Event, got, g.V2)
		}
	}
}

func mustMarshal(t *testing.T, v any) []byte {
	t.Helper()
	b, err := marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func toStrings(bs [][]byte) []string {
	out := []string{}
	for _, b := range bs {
		out = append(out, ls(string(b)))
	}
	return out
}

// ls undoes the one byte difference from JSON.stringify: encoding/json always writes U+2028 and
// U+2029 as escapes. Same JSON, same decoded string — so the comparison folds it (the samples
// carry no escaped backslash for this to misread).
func ls(s string) string {
	return strings.NewReplacer(`\u2028`, "\u2028", `\u2029`, "\u2029").Replace(s)
}

// repo.changed postdates the TS host (no golden row): a repo registered by the CLI or a scan must
// reach every client's picker, so it rides as a whole-collection `repo` frame.
func TestV2RepoChanged(t *testing.T) {
	frames := toV2Frames(bus.RepoChanged, bus.Empty{}, fakeTasks(fakeRows))
	if len(frames) != 1 || !strings.Contains(string(frames[0]), `"resource":"repo","id":null,"change":"updated"`) {
		t.Fatalf("repo.changed frames = %q", frames)
	}
}
