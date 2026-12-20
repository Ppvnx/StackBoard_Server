package handoff

import (
	"encoding/json"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/Ppvnx/StackBoard_Server/internal/harness"
	"github.com/Ppvnx/StackBoard_Server/internal/harness/agy"
	"github.com/Ppvnx/StackBoard_Server/internal/harness/codex"
	"github.com/Ppvnx/StackBoard_Server/internal/harness/cursor"
	"github.com/Ppvnx/StackBoard_Server/internal/harness/opencode"
	"github.com/Ppvnx/StackBoard_Server/internal/harness/pi"
	"github.com/Ppvnx/StackBoard_Server/internal/paths"
	"github.com/Ppvnx/StackBoard_Server/internal/pty"
)

// tailBytes: raw transcripts run ~20× their flattened size, so read far more than the budget — but
// never a whole file (a Claude transcript reaches 100 MB+, and this runs inside start()).
const tailBytes = 4 << 20

var newRandomUUID = pty.NewUUID

// Session names a session to read: its harness, its id there (a Claude transcript uuid, a codex
// rollout id, an agy conversation id, a pi session id, a cursor chat id, an opencode session id), how
// to name it to the next agent, and — agy, cursor and opencode — the run ids of THIS conversation,
// which find its sidecar.
type Session struct {
	Kind, ID, Label string
	RunIDs          []int64
}

// carryDir is beside the DATABASE (the process ledger's rule), so a test host's temp STACKBOARD_DB
// keeps its sidecars out of ~/.stackboard.
// ponytail: one small file per agy handoff, never pruned — sweep with the task's runs if they add up.
func carryDir() string { return filepath.Join(filepath.Dir(paths.DB()), "handoffs") }

// SaveCarry persists what was carried into the agy, cursor or opencode run that received it, so that harness as a
// later source can give it back (its transcript cannot). Best-effort: a lost sidecar costs only the earlier legs.
func SaveCarry(runID int64, msgs []Message) {
	err := os.MkdirAll(carryDir(), 0o755)
	if err == nil {
		if msgs == nil {
			msgs = []Message{}
		}
		err = os.WriteFile(filepath.Join(carryDir(), strconv.FormatInt(runID, 10)+".json"), []byte(harness.JSON(msgs)), 0o644)
	}
	if err != nil {
		log.Printf("[handoff] carry for run %d not saved: %v", runID, err)
	}
}

// loadCarry is the sidecar of the earliest of runIDs that has one.
func loadCarry(runIDs []int64) []Message {
	ids := slices.Clone(runIDs)
	slices.Sort(ids)
	for _, id := range ids {
		b, err := os.ReadFile(filepath.Join(carryDir(), strconv.FormatInt(id, 10)+".json"))
		if err != nil {
			continue
		}
		var v []Message
		if len(b) > 0 && b[0] == '[' && json.Unmarshal(b, &v) == nil {
			return v
		}
	}
	return nil
}

func tail(path string) []string {
	if path == "" {
		return nil
	}
	return harness.TailLines(path, tailBytes)
}

// Read is a session's whole conversation as flat turns — every earlier hop included, once — or none
// when it cannot be read. claudePool is the Claude transcript pool for cwd.
func Read(from Session, cwd, claudePool string) []Message {
	var msgs []Message
	switch from.Kind {
	case "claude":
		msgs = ClaudeMessages(ClaudeEntries(tail(filepath.Join(claudePool, from.ID+".jsonl"))))
	case "codex":
		msgs = CodexMessages(tail(codex.RolloutPath(from.ID)))
	case "agy":
		msgs = append(loadCarry(from.RunIDs), AgyMessages(tail(agy.TranscriptPath(from.ID)))...)
	case "cursor":
		path, read := cursor.TranscriptPath(from.ID), CursorMessages
		if filepath.Base(path) == "updates.jsonl" { // a Grok Build session
			read = GrokMessages
		}
		msgs = append(loadCarry(from.RunIDs), read(tail(path))...)
	case "opencode":
		msgs = append(loadCarry(from.RunIDs), OpencodeMessages(opencode.Messages(from.ID))...)
	default:
		msgs = PiMessages(tail(pi.SessionFile(cwd, from.ID)))
	}
	return UnwrapHandoffs(msgs)
}

// Result is what a crossing produced: the new CLI's resume key, or (agy, cursor, opencode) the system prompt;
// Carried is what their sidecar must hold.
type Result struct {
	ResumeKey, SystemPrompt string
	Carried                 []Message
}

// TransferOpts is one crossing.
type TransferOpts struct {
	From       Session
	To         string
	Cwd        string
	ClaudePool string // pty.PoolDirForCwd(cwd)
	Title      string // the custom-title of a NEW Claude session
	// ClaudeContinueID (→claude) is the task's last non-transient Claude session.
	ClaudeContinueID string
	Now              time.Time // zero = now
}

func jsonl(rows []harness.Obj) []byte {
	var b strings.Builder
	for _, r := range rows {
		b.WriteString(harness.JSON(r))
		b.WriteByte('\n')
	}
	return []byte(b.String())
}

// Transfer carries From's conversation into a session of harness To. nil when there is nothing to
// carry or the write failed — the caller then starts fresh. Local sessions only: a remote session's
// transcript is on its ssh host.
func Transfer(o TransferOpts) *Result {
	now := o.Now
	if now.IsZero() {
		now = time.Now()
	}
	chain := Read(o.From, o.Cwd, o.ClaudePool)
	carried := TailMessages(chain, MaxChars)
	r, err := transfer(o, chain, carried, now)
	if err != nil {
		log.Printf("[handoff] %s→%s write failed: %v", o.From.Kind, o.To, err)
		return nil
	}
	return r
}

func transfer(o TransferOpts, chain, carried []Message, now time.Time) (*Result, error) {
	switch o.To {
	case "agy", "cursor", "opencode":
		text := HandoffText(chain, o.From.Label, MaxChars)
		if text == "" {
			return nil, nil
		}
		return &Result{SystemPrompt: text, Carried: carried}, nil
	case "claude":
		if prev := o.ClaudeContinueID; prev != "" {
			prevPath := filepath.Join(o.ClaudePool, prev+".jsonl")
			if lines := tail(prevPath); lines != nil {
				if parent := ClaudeLeafUUID(lines); parent != "" {
					// Only what the session does not already end with. No overlap (an earlier leg
					// started fresh) appends the whole chain: a duplicate costs context, a new session
					// would drop the original's native history.
					mine := UnwrapHandoffs(ClaudeMessages(ClaudeEntries(lines)))
					add, ok := NewSince(mine, chain)
					if !ok {
						add = chain
					}
					if text := HandoffText(add, o.From.Label, MaxChars); text != "" {
						rows := ClaudeHandoffRows(text, ClaudeRowsOpts{SessionID: prev, Cwd: o.Cwd, ParentUUID: parent, Now: now})
						if err := appendFile(prevPath, jsonl(rows)); err != nil {
							return nil, err
						}
					}
					return &Result{ResumeKey: prev, Carried: carried}, nil
				}
			}
		}
		text := HandoffText(chain, o.From.Label, MaxChars)
		if text == "" {
			return nil, nil
		}
		id := newRandomUUID()
		if err := os.MkdirAll(o.ClaudePool, 0o755); err != nil {
			return nil, err
		}
		rows := ClaudeHandoffRows(text, ClaudeRowsOpts{SessionID: id, Cwd: o.Cwd, Title: o.Title, Now: now})
		if err := os.WriteFile(filepath.Join(o.ClaudePool, id+".jsonl"), jsonl(rows), 0o644); err != nil {
			return nil, err
		}
		return &Result{ResumeKey: id, Carried: carried}, nil
	case "codex":
		id := newRandomUUID()
		rows := MessagesToRollout(carried, RolloutOpts{Cwd: o.Cwd, SessionID: id, SourceName: HarnessNames[o.From.Kind], SourceLabel: o.From.ID, Now: now})
		if rows == nil {
			return nil, nil
		}
		// sessions/YYYY/MM/DD/rollout-<local time>-<id>.jsonl — the filename IS the resume key
		// (codex.SessionExists matches it).
		dir := filepath.Join(codex.Home(), "sessions", now.Format("2006"), now.Format("01"), now.Format("02"))
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return nil, err
		}
		name := fmt.Sprintf("rollout-%s-%s.jsonl", now.Format("2006-01-02T15-04-05"), id)
		if err := os.WriteFile(filepath.Join(dir, name), jsonl(rows), 0o644); err != nil {
			return nil, err
		}
		return &Result{ResumeKey: id, Carried: carried}, nil
	case "pi":
		text := HandoffText(chain, o.From.Label, MaxChars)
		if text == "" {
			return nil, nil
		}
		// pi's header cwd is process.cwd() — the REAL path, as pi.SessionDir says.
		real, err := filepath.EvalSymlinks(o.Cwd)
		if err != nil {
			return nil, err
		}
		if real, err = filepath.Abs(real); err != nil {
			return nil, err
		}
		id := newRandomUUID()
		dir := pi.SessionDir(o.Cwd)
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return nil, err
		}
		// pi's own name for a new session: `<header timestamp, : and . → ->_<id>.jsonl`.
		stamp := strings.NewReplacer(":", "-", ".", "-").Replace(iso(now))
		if err := os.WriteFile(filepath.Join(dir, stamp+"_"+id+".jsonl"), jsonl(PiHandoffEntries(text, id, real, now)), 0o644); err != nil {
			return nil, err
		}
		return &Result{ResumeKey: id, Carried: carried}, nil
	}
	return nil, nil
}

func appendFile(path string, b []byte) error {
	f, err := os.OpenFile(path, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644)
	if err != nil {
		return err
	}
	_, err = f.Write(b)
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	return err
}

// Handoff is Transfer as pty.StartDeps.Handoff.
func Handoff(in pty.HandoffIn) *pty.HandoffOut {
	r := Transfer(TransferOpts{From: Session{Kind: in.FromKind, ID: in.SessionID, Label: in.Label, RunIDs: in.RunIDs},
		To: in.ToKind, Cwd: in.Cwd, ClaudePool: in.PoolDir, Title: in.Title, ClaudeContinueID: in.ClaudeContinueID})
	if r == nil {
		return nil
	}
	return &pty.HandoffOut{ResumeKey: r.ResumeKey, SystemPrompt: r.SystemPrompt, Carried: r.Carried}
}
