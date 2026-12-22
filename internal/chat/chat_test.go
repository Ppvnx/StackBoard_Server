package chat

import (
	"encoding/json"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Ppvnx/StackBoard_Server/internal/bus"
	"github.com/Ppvnx/StackBoard_Server/internal/db"
	"github.com/Ppvnx/StackBoard_Server/internal/harness/launch"
	"github.com/Ppvnx/StackBoard_Server/internal/pty"
	"github.com/Ppvnx/StackBoard_Server/internal/settings"
)

// test/chat-resume-argv.test.mjs and test/chat-stop-escalation.test.mjs (source pins in TS),
// re-expressed against a real PTY whose launcher prints what it was handed.

func rig(t *testing.T, cmd string) (*Manager, *bus.Bus, int64) {
	t.Helper()
	return rigOn(t, "claude-sub", cmd)
}

// rigOn is rig with the launcher on provider (its harness).
func rigOn(t *testing.T, provider, cmd string) (*Manager, *bus.Bus, int64) {
	t.Helper()
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("STACKBOARD_DB", filepath.Join(home, "db.sqlite"))
	d, err := db.Open(filepath.Join(home, "db.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { d.Close() })
	repo := t.TempDir()
	if _, err := d.Exec(`INSERT INTO repo (id, name, path) VALUES (1, 'r', ?)`, repo); err != nil {
		t.Fatal(err)
	}
	store, err := settings.Open(filepath.Join(home, "settings.json"), settings.Options{})
	if err != nil {
		t.Fatal(err)
	}
	var raw map[string]any
	_ = json.Unmarshal(settings.Stringify(store.Get().Doc(), ""), &raw)
	patch, _ := json.Marshal(map[string]any{"default_launcher": "echo", "launchers": append(raw["launchers"].([]any),
		map[string]any{"name": "echo", "provider": provider, "cmd": cmd})})
	if _, err := store.Patch(patch); err != nil {
		t.Fatal(err)
	}
	b := bus.New()
	return New(Deps{DB: d, Bus: b, Settings: store.Get}), b, 1
}

func waitFor(t *testing.T, what string, fn func() bool) {
	t.Helper()
	for deadline := time.Now().Add(10 * time.Second); !fn(); time.Sleep(20 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
	}
}

func TestChatArgvAndExit(t *testing.T) {
	m, b, repo := rig(t, `sh -c 'echo "ARGV $*"; echo "CHAT=$STACKBOARD_CHAT_ID"; exec cat' argv`)
	var mu sync.Mutex
	var changed []int
	b.On(bus.ChatChanged, func(p any) {
		mu.Lock()
		changed = append(changed, len(m.List()))
		mu.Unlock()
	})
	out := func(id int64) string { d, _ := m.get(id).local.State(); return d }

	s, err := m.Start(&repo, Opts{Resume: "not-on-disk"})
	if err != nil {
		t.Fatal(err)
	}
	waitFor(t, "argv", func() bool { return strings.Contains(out(s.id), "CHAT=") })
	minted := regexp.MustCompile(`--session-id ([0-9a-f-]{36})`).FindStringSubmatch(out(s.id))
	if minted == nil || s.claudeSessionID == nil || *s.claudeSessionID != minted[1] || !strings.Contains(out(s.id), "CHAT=1") {
		t.Fatalf("an unknown resume id mints and pins a uuid, reported back, with the chat id in env:\n%s", out(s.id))
	}
	if strings.Contains(out(s.id), "--resume") {
		t.Fatal("--resume on an id not in the pool pops a picker")
	}

	// A transcript still in the pool resumes by uuid.
	pool := pty.PoolDirForCwd(s.cwd)
	_ = os.MkdirAll(pool, 0o755)
	_ = os.WriteFile(filepath.Join(pool, minted[1]+".jsonl"), []byte("{}\n"), 0o600)
	s2, err := m.Start(&repo, Opts{Resume: minted[1]})
	if err != nil {
		t.Fatal(err)
	}
	waitFor(t, "resume argv", func() bool { return strings.Contains(out(s2.id), "CHAT=2") })
	if !strings.Contains(out(s2.id), "--resume "+minted[1]) || strings.Contains(out(s2.id), "--session-id") {
		t.Fatalf("resume:\n%s", out(s2.id))
	}

	// Exit: removed first, then chat.changed — the refetch it causes no longer lists it.
	m.WriteTo(s2.id, "\x04")
	waitFor(t, "the exit", func() bool { return len(m.List()) == 1 })
	waitFor(t, "chat.changed", func() bool { mu.Lock(); defer mu.Unlock(); return len(changed) == 1 })
	if changed[0] != 1 {
		t.Fatalf("chat.changed fired while the chat was still listed: %v", changed)
	}
}

func TestChatStopEscalates(t *testing.T) {
	m, _, repo := rig(t, `sh -c 'trap "" TERM; echo UP; while :; do sleep 1; done' x`)
	s, err := m.Start(&repo, Opts{})
	if err != nil {
		t.Fatal(err)
	}
	waitFor(t, "UP", func() bool { d, _ := s.local.State(); return strings.Contains(d, "UP") })
	start := time.Now()
	if !m.Stop(s.id) || m.Stop(999) {
		t.Fatal("stop answers live chats only")
	}
	waitFor(t, "the SIGKILL", func() bool { return m.get(s.id) == nil })
	if el := time.Since(start); el < SigkillAfter-200*time.Millisecond {
		t.Fatalf("a SIGTERM-trapping chat went in %v — before the grace", el)
	}
}

// BBot Triage's nudge sat in the composer, unsent: the text and its Enter arrived in one read, and
// Claude Code took the Enter as a newline. SubmitTo holds Enter until the pane has echoed the text.
func TestSubmitToWaitsForTheEcho(t *testing.T) {
	m, _, repo := rig(t, `sh -c 'stty -echo; echo ARMED; read -r a; echo "GOT $a"; stty echo; echo READY; exec cat'`)
	s, err := m.Start(&repo, Opts{})
	if err != nil {
		t.Fatal(err)
	}
	out := func() string { d, _ := m.get(s.id).local.State(); return d }
	waitFor(t, "echo off", func() bool { return strings.Contains(out(), "ARMED") })

	defer func(d time.Duration) { submitEchoTimeout = d }(submitEchoTimeout)
	submitEchoTimeout = 600 * time.Millisecond
	m.SubmitTo(s.id, "first line here")
	time.Sleep(300 * time.Millisecond)
	if strings.Contains(out(), "GOT") {
		t.Fatal("no echo yet, so no Enter yet")
	}
	waitFor(t, "the blind Enter", func() bool { return strings.Contains(out(), "GOT first line here") })
	waitFor(t, "echo on", func() bool { return strings.Contains(out(), "READY") })

	submitEchoTimeout = time.Minute
	start := time.Now()
	m.SubmitTo(s.id, "second line here")
	waitFor(t, "echo, then the line", func() bool { return strings.Count(out(), "second line here") == 2 })
	if time.Since(start) > 5*time.Second {
		t.Fatal("Enter waited for the timeout, not the echo")
	}
}

// BBot Chat's claimed Action Items were typed in mid-turn. Send waits for the pane to go quiet, and
// for the user's unsent text to go.
func TestSendWaitsForIdle(t *testing.T) {
	m, _, repo := rig(t, `sh -c 'for i in 1 2 3 4 5 6 7 8; do echo tick$i; sleep 0.2; done; exec cat'`)
	s, err := m.Start(&repo, Opts{})
	if err != nil {
		t.Fatal(err)
	}
	out := func() string { d, _ := m.get(s.id).local.State(); return d }
	defer func(q, p time.Duration) { quietFor, pumpEvery = q, p }(quietFor, pumpEvery)
	quietFor, pumpEvery = 700*time.Millisecond, 50*time.Millisecond

	m.Send(s.id, "first")
	waitFor(t, "the busy pane to finish", func() bool { return strings.Contains(out(), "tick8") })
	if strings.Contains(out(), "first") {
		t.Fatal("sent while the pane was still printing")
	}
	waitFor(t, "the line once quiet", func() bool { return strings.Count(out(), "first") == 2 }) // cat's echo + its copy

	m.WriteTo(s.id, "dra")
	m.Send(s.id, "second")
	time.Sleep(3 * quietFor)
	if strings.Contains(out(), "second") {
		t.Fatal("sent over the user's unsent text")
	}
	m.WriteTo(s.id, "\x15") // ^U: the draft is gone
	waitFor(t, "the line once the draft is gone", func() bool { return strings.Contains(out(), "second") })
}

// Two BBot Triage chats resumed one conversation, and the second took the first's Remote Control.
func TestAnAgentHasOneLiveChat(t *testing.T) {
	m, _, _ := rig(t, `sh -c 'echo UP; exec cat' x`)
	a, err := m.Start(nil, Opts{Agent: "bbot_triage"})
	if err != nil {
		t.Fatal(err)
	}
	b, err := m.Start(nil, Opts{Agent: "bbot_triage"})
	if err != nil {
		t.Fatal(err)
	}
	if a != b || len(m.List()) != 1 {
		t.Fatalf("a second start of a live agent spawned another chat: %d live", len(m.List()))
	}
}

// BBot Chat has tabs: `new` opens another chat beside the live one, and a resume of a live
// conversation is answered by the chat already on it. Triage stays one.
func TestBBotChatOpensAnotherOnNew(t *testing.T) {
	m, _, _ := rig(t, `sh -c 'echo UP; exec cat' x`)
	a, err := m.Start(nil, Opts{Agent: "bbot"})
	if err != nil {
		t.Fatal(err)
	}
	b, err := m.Start(nil, Opts{Agent: "bbot", New: true})
	if err != nil {
		t.Fatal(err)
	}
	if a == b || len(m.List()) != 2 {
		t.Fatalf("new did not open a second BBot chat: %d live", len(m.List()))
	}
	if again, _ := m.Start(nil, Opts{Agent: "bbot", Resume: *b.claudeSessionID}); again != b {
		t.Fatal("a resume of a live conversation spawned another chat")
	}
	if again, _ := m.Start(nil, Opts{Agent: "bbot"}); again != a && again != b {
		t.Fatal("a plain start beside live chats spawned another")
	}
	tr1, _ := m.Start(nil, Opts{Agent: "bbot_triage"})
	if tr2, _ := m.Start(nil, Opts{Agent: "bbot_triage", New: true}); tr1 != tr2 {
		t.Fatal("triage opened a second chat on new")
	}
}

// BBot runs on any harness, with its prompt and its computer use; so does BBot Triage, with its CLI guard.
func TestBBotOnAnotherHarness(t *testing.T) {
	m, _, _ := rigOn(t, "codex", `sh -c 'echo "ARGV $* TRIAGE=$STACKBOARD_TRIAGE."; exec cat' x`)
	m.d.Harness = launch.Unmanaged(nil)
	c, err := m.Start(nil, Opts{Agent: "bbot", LauncherName: "echo"})
	if err != nil {
		t.Fatal(err)
	}
	out := func() string { d, _ := c.local.State(); return d }
	waitFor(t, "argv", func() bool { return strings.Contains(out(), "ARGV") })
	if !strings.Contains(out(), "developer_instructions=") || !strings.Contains(out(), "open-computer-use@") {
		t.Fatalf("BBot on Codex without its prompt or computer use:\n%s", out())
	}
	// BBot Triage too: its CLI guard (STACKBOARD_TRIAGE) rides the env, not a Claude flag.
	tr, err := m.Start(nil, Opts{Agent: "bbot_triage", LauncherName: "echo"})
	if err != nil {
		t.Fatal(err)
	}
	trOut := func() string { d, _ := tr.local.State(); return d }
	waitFor(t, "argv", func() bool { return strings.Contains(trOut(), "ARGV") })
	if !strings.Contains(trOut(), "developer_instructions=") || !strings.Contains(trOut(), "TRIAGE=1.") {
		t.Fatalf("BBot Triage on Codex without its prompt or its CLI guard:\n%s", trOut())
	}
	if got := m.NewConversation(tr.id); got != "/clear" {
		t.Fatalf("Codex new conversation = %q", got)
	}
}

// pi's /clear only clears the screen: BBot Triage's per-row reset there is /new.
func TestNewConversationOnPi(t *testing.T) {
	m, _, _ := rigOn(t, "pi", `sh -c 'echo "ARGV $*"; exec cat' x`)
	m.d.Harness = launch.Unmanaged(nil)
	c, err := m.Start(nil, Opts{Agent: "bbot_triage", LauncherName: "echo"})
	if err != nil {
		t.Fatal(err)
	}
	if got := m.NewConversation(c.id); got != "/new" {
		t.Fatalf("pi new conversation = %q", got)
	}
}

// On Claude, BBot's computer use is the same server, beside the stackboard one.
func TestBBotOnClaudeHasComputerUse(t *testing.T) {
	m, _, _ := rig(t, `sh -c 'echo "ARGV $*"; exec cat' x`)
	c, err := m.Start(nil, Opts{Agent: "bbot", LauncherName: "echo"})
	if err != nil {
		t.Fatal(err)
	}
	out := func() string { d, _ := c.local.State(); return d }
	waitFor(t, "argv", func() bool { return strings.Contains(out(), "ARGV") })
	if !strings.Contains(out(), "open-computer-use") || !strings.Contains(out(), "--append-system-prompt") {
		t.Fatalf("argv:\n%s", out())
	}
}
