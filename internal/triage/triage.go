// Package triage is BBot Triage and /api/v2/triage: BBot works the Focus queue's PENDING section —
// every row the Action Items badge counts, whatever produced it — and for each one says what it would
// do. That is a PROPOSAL: one line, why, and the `stackboard` COMMANDS that do it.
//
// Generic on both ends, on purpose. The unit is a QUEUE ROW (priority.Row), so a card waiting on an
// answer, an LGTM owed, a queued send, a notification and whatever an extension files tomorrow are
// all the same thing here. The act is a COMMAND LINE — `task inject`, `task answer`, or `api <METHOD>
// <path> [json]`, which reaches every route the app itself calls — so nothing in this package knows
// what a kind of row is FOR: `Actions` only spells the usual moves out, with the ids filled in.
//
// WHICH rows is the user's, kind by kind: a KIND is a row's signal — the priority rule that put it on
// the queue — and BBot triages only the kinds handed to it (bbot_triage_kind). None, how it ships, is
// Triage off. Supervised (the default) a proposal WAITS: the user approves or rejects it and only an
// approval runs. Unsupervised it runs as it is made. Either way it is a row in bbot_proposal — the log
// the user judges BBot by. Both are this package's own tables and not settings: nothing a proposal
// or BBot's settings PATCH can reach, so BBot can neither widen its remit nor unsupervise itself. BBot never acts itself: its session carries
// STACKBOARD_TRIAGE, under which the CLI refuses every verb that changes anything except `triage`
// (cli.triageGuard) — a guard against a slip, not against an agent set on getting round it.
//
// A row is triaged ONCE PER EPISODE: a proposal for its (ref, signal) settled at or after the row's
// `since` covers it, so a card that asks a second question is looked at again and one that merely sits
// there is not. And ONE ROW PER CONVERSATION: the host `/clear`s BBot's chat and hands it the next row
// only once it has spoken on the last, so nothing one row said leaks into the next; what must outlast
// a row — the user's rejection notes — is in every `triage show` instead. The streak limit (max_streak, the user's) caps the proposals BBot makes on one row
// with nothing from the user in between — what stops an unsupervised loop.
package triage

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"os"
	"os/exec"
	"strings"
	"sync"
	"time"

	"github.com/Ppvnx/StackBoard_Server/internal/bus"
	"github.com/Ppvnx/StackBoard_Server/internal/priority"
)

// Agent is the builtin agent BBot Triage runs as (agents.BuiltinAgents, chat.Opts.Agent).
const Agent = "bbot_triage"

const (
	tickEvery  = 30 * time.Second
	bootGrace  = 20 * time.Second // a chat younger than this is still drawing its TUI
	rowTimeout = 15 * time.Minute // BBot silent on its row this long: let it go and hand over the next
	renudge    = 30 * time.Minute // a row let go (rowTimeout) is handed over again after this
	restartGap = 5 * time.Minute  // a triage chat that keeps dying is not respawned in a loop
	streakMax  = 10               // the highest limit the user can set (SetMaxStreak)
	runTimeout = 2 * time.Minute
	kept       = 50 // settled proposals GET /api/v2/triage carries
)

// clearSettle: /clear is typed, then the row once its Enter has surely landed — longer than chat's
// submitEchoTimeout, so the row's text can never join /clear in the composer.
const clearSettle = 12 * time.Second

// Proposal is one bbot_proposal row. Timestamps are epoch MS on the wire.
type Proposal struct {
	ID         int64      `json:"id"`
	Ref        string     `json:"ref"`
	Signal     string     `json:"signal"`
	Title      string     `json:"title"`
	Summary    string     `json:"summary"`
	Reason     string     `json:"reason"`
	Commands   [][]string `json:"commands"`
	Status     string     `json:"status"` // proposed | approved | rejected | auto | failed | passed | expired
	Result     *string    `json:"result"` // why it failed, or the note it was rejected with
	CreatedAt  int64      `json:"created_at"`
	ResolvedAt *int64     `json:"resolved_at"`
}

// Service is BBot Triage. Queue and Run are required; a nil Chat/Start/Submit is a host with no
// triage session to nudge.
type Service struct {
	DB  *sql.DB
	Bus *bus.Bus // nil = bus.Default
	// Queue is priority.Service.List.
	Queue func(ctx context.Context) ([]priority.Row, error)
	// Rules is priority.Service.Rules — the kinds of row there are. nil = none to hand over.
	Rules func() []priority.RuleWire
	// Describe is what BBot reads about a row before deciding (the card's transcript, the item's
	// brief, the queued message); nil = the row alone.
	Describe func(ctx context.Context, r priority.Row) string
	// Prompts is the user's own prompts to a card's agent since `since` (unix s) — what resets BBot's
	// streak there. BBot's own `task inject` arrives in the same log; Capped tells them apart. nil = none.
	Prompts func(ctx context.Context, taskID, since int64) []string
	// Run executes one `stackboard` command line (argv past the program name) and answers its output.
	Run func(ctx context.Context, argv []string) (string, error)
	// Chat is the live triage chat: its id and when it started (ms).
	Chat  func() (id, startedAt int64, ok bool)
	Start func() error
	// Submit types a line into the chat and presses Enter once it has landed (chat.Manager.SubmitTo).
	Submit func(id int64, text string) bool
	// NewConversation is the line that clears the chat's conversation in its harness (chat.Manager's); nil = /clear.
	NewConversation func(id int64) string
	later           func(d time.Duration, f func()) // nil = time.AfterFunc

	table sync.Once

	mu        sync.Mutex
	nudged    map[string]time.Time // ref|signal → when BBot was handed it
	current   string               // ref|signal BBot is on now ("" = none)
	lastStart time.Time
}

func (s *Service) ensure(ctx context.Context) {
	s.table.Do(func() {
		// Go-only, so it lives with its owner and not in db.Open (db.EnsureActionItemAlertKey).
		for _, q := range []string{`CREATE TABLE IF NOT EXISTS bbot_proposal (
      id INTEGER PRIMARY KEY AUTOINCREMENT,
      ref TEXT NOT NULL,
      signal TEXT NOT NULL,
      title TEXT NOT NULL DEFAULT '',
      summary TEXT NOT NULL,
      reason TEXT NOT NULL DEFAULT '',
      commands TEXT NOT NULL DEFAULT '[]',
      status TEXT NOT NULL,
      result TEXT,
      created_at INTEGER NOT NULL DEFAULT (unixepoch()),
      resolved_at INTEGER
    )`, `CREATE INDEX IF NOT EXISTS bbot_proposal_ref ON bbot_proposal(ref, signal)`,
			`CREATE TABLE IF NOT EXISTS bbot_triage_mode (
      id INTEGER PRIMARY KEY CHECK (id = 1),
      supervised INTEGER NOT NULL DEFAULT 1
    )`, `INSERT OR IGNORE INTO bbot_triage_mode (id) VALUES (1)`,
			`CREATE TABLE IF NOT EXISTS bbot_triage_kind (signal TEXT PRIMARY KEY)`} {
			if _, err := s.DB.ExecContext(ctx, q); err != nil {
				log.Printf("[triage] bbot_proposal: %v", err)
			}
		}
		// ponytail: fails "duplicate column" on every boot after the first — that is the check.
		_, _ = s.DB.ExecContext(ctx, `ALTER TABLE bbot_triage_mode ADD COLUMN max_streak INTEGER NOT NULL DEFAULT 3`)
		// v1.0.63 had ONE switch for every kind (bbot_triage_mode.enabled): a host that had it on
		// keeps all of them, and the column goes.
		var on bool
		if s.DB.QueryRowContext(ctx, `SELECT enabled FROM bbot_triage_mode WHERE id = 1`).Scan(&on) == nil {
			for _, k := range s.kinds() {
				if on {
					_, _ = s.DB.ExecContext(ctx, `INSERT OR IGNORE INTO bbot_triage_kind (signal) VALUES (?)`, k.ID)
				}
			}
			if _, err := s.DB.ExecContext(ctx, `ALTER TABLE bbot_triage_mode DROP COLUMN enabled`); err != nil {
				log.Printf("[triage] bbot_triage_mode: %v", err)
			}
		}
	})
}

// Kind is one kind of queue row — a priority rule, by its id — and whether BBot triages it.
type Kind struct {
	ID     string `json:"id"`
	Reason string `json:"reason"`
	BBot   bool   `json:"bbot"`
}

// notRows are the rules no PENDING row carries as its signal: the three Pending leaves out, and the
// two that only ever raise another rule's score (urgent is a tag on the item's own row).
var notRows = map[string]bool{"idle": true, "session_idle": true, "backlog": true, "unread_bonus": true, "urgent": true}

func (s *Service) kinds() []Kind {
	out := []Kind{}
	if s.Rules != nil {
		for _, r := range s.Rules() {
			if !notRows[r.ID] {
				out = append(out, Kind{ID: r.ID, Reason: r.Reason})
			}
		}
	}
	return out
}

// Handed is the kinds the user handed to BBot, by signal.
func (s *Service) Handed(ctx context.Context) map[string]bool {
	s.ensure(ctx)
	out := map[string]bool{}
	rows, err := s.DB.QueryContext(ctx, `SELECT signal FROM bbot_triage_kind`)
	if err != nil {
		return out
	}
	defer rows.Close()
	for rows.Next() {
		var signal string
		if rows.Scan(&signal) == nil {
			out[signal] = true
		}
	}
	return out
}

// Kinds is every kind of row the queue can hold, in the rule table's order, and who has each.
func (s *Service) Kinds(ctx context.Context) []Kind {
	handed := s.Handed(ctx)
	out := s.kinds()
	for i := range out {
		out[i].BBot = handed[out[i].ID]
	}
	return out
}

// SetKinds hands kinds to BBot (true) or back to the user (false); a kind it does not name stays
// with whoever has it.
func (s *Service) SetKinds(ctx context.Context, kinds map[string]bool) error {
	if len(kinds) == 0 {
		return nil
	}
	s.ensure(ctx)
	known := map[string]bool{}
	for _, k := range s.kinds() {
		known[k.ID] = true
	}
	for id := range kinds {
		if !known[id] {
			return fmt.Errorf("no kind of row is called %q", id)
		}
	}
	for id, on := range kinds {
		q := `DELETE FROM bbot_triage_kind WHERE signal = ?`
		if on {
			q = `INSERT OR IGNORE INTO bbot_triage_kind (signal) VALUES (?)`
		}
		if _, err := s.DB.ExecContext(ctx, q, id); err != nil {
			return err
		}
	}
	s.changed()
	return nil
}

// Mode: is BBot triaging at all (some kind is handed to it — none until the user says so), and does
// a proposal wait for the user (yes until they say otherwise).
func (s *Service) Mode(ctx context.Context) (enabled, supervised bool) {
	s.ensure(ctx)
	supervised = true
	_ = s.DB.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM bbot_triage_kind), supervised
       FROM bbot_triage_mode WHERE id = 1`).Scan(&enabled, &supervised)
	return enabled, supervised
}

// SetSupervised flips whether a proposal waits for the user.
func (s *Service) SetSupervised(ctx context.Context, supervised bool) error {
	s.ensure(ctx)
	_, err := s.DB.ExecContext(ctx, `UPDATE bbot_triage_mode SET supervised = ? WHERE id = 1`, supervised)
	s.changed()
	return err
}

// MaxStreak is how many proposals in a row BBot makes on one row before it leaves it to the user.
func (s *Service) MaxStreak(ctx context.Context) int {
	s.ensure(ctx)
	n := 3
	_ = s.DB.QueryRowContext(ctx, `SELECT max_streak FROM bbot_triage_mode WHERE id = 1`).Scan(&n)
	return n
}

// SetMaxStreak sets it: 1 to streakMax.
func (s *Service) SetMaxStreak(ctx context.Context, n int) error {
	if n < 1 || n > streakMax {
		return fmt.Errorf("max_streak is 1 to %d, not %d", streakMax, n)
	}
	s.ensure(ctx)
	_, err := s.DB.ExecContext(ctx, `UPDATE bbot_triage_mode SET max_streak = ? WHERE id = 1`, n)
	s.changed()
	return err
}

// Capped: BBot has made MaxStreak proposals in a row on ref with nothing from the user in between, so
// the row is the user's. The user steps in by Approving or Rejecting one of them, or — on a card — by
// sending its agent a prompt of their own (one BBot's proposals did not inject). No clock: it stays
// the user's until they do.
func (s *Service) Capped(ctx context.Context, r priority.Row) bool {
	limit := s.MaxStreak(ctx)
	last := s.query(ctx, `SELECT `+cols+` FROM bbot_proposal WHERE ref = ? ORDER BY id DESC LIMIT ?`, RefOf(r), limit)
	if len(last) < limit {
		return false
	}
	sent := map[string]bool{}
	for _, p := range last {
		if p.Status == "approved" || p.Status == "rejected" {
			return false
		}
		for _, argv := range p.Commands {
			if text := injected(argv); text != "" {
				sent[text] = true
			}
		}
	}
	if r.Kind == "task" && s.Prompts != nil {
		// ponytail: an exact match — a prompt over 2000 chars is stored clipped and would read as the user's.
		for _, text := range s.Prompts(ctx, r.RefID, last[len(last)-1].CreatedAt/1000) {
			if !sent[strings.TrimSpace(text)] {
				return false
			}
		}
	}
	return true
}

// injected is the prompt a command queues for a card's agent — `task inject <id> <words…>`, or the
// queue route `api POST /api/v2/tasks/<id>/queue {"message": …}` — else "".
func injected(argv []string) string {
	switch {
	case len(argv) > 3 && (argv[0] == "task" || argv[0] == "t") && argv[1] == "inject":
		words := []string{}
		for _, a := range argv[3:] {
			if !strings.HasPrefix(a, "--") {
				words = append(words, a)
			}
		}
		return strings.TrimSpace(strings.Join(words, " ")) // cmdTaskInject's own join
	case len(argv) > 3 && argv[0] == "api" && strings.HasSuffix(argv[2], "/queue"):
		var body struct {
			Message string `json:"message"`
		}
		_ = json.Unmarshal([]byte(argv[3]), &body)
		return strings.TrimSpace(body.Message)
	}
	return ""
}

func (s *Service) changed() {
	b := s.Bus
	if b == nil {
		b = bus.Default
	}
	// The queue's own frame: a proposal changes what a row SHOWS, and the client reads both together.
	b.Emit(bus.PriorityChanged, bus.PriorityChangedPayload{})
}

// Pending is what Triage works: a row waiting on the user (priority.Waiting, the badge's count) whose
// card no BBot Chat has claimed — that chat is told it instead.
func Pending(r priority.Row) bool { return priority.Waiting(r) && !r.Claimed }

// RefOf is the row's queue ref: `task:42`, `action_item:17`, `extension:<ext>:5`.
func RefOf(r priority.Row) string { return priority.RefOf(r.Kind, r.Extension, r.RefID) }

func key(ref, signal string) string { return ref + "|" + signal }

const cols = `id, ref, signal, title, summary, reason, commands, status, result, created_at, resolved_at`

func (s *Service) query(ctx context.Context, q string, args ...any) []Proposal {
	s.ensure(ctx)
	out := []Proposal{}
	rows, err := s.DB.QueryContext(ctx, q, args...)
	if err != nil {
		log.Printf("[triage] %v", err)
		return out
	}
	defer rows.Close()
	for rows.Next() {
		var p Proposal
		var commands string
		if rows.Scan(&p.ID, &p.Ref, &p.Signal, &p.Title, &p.Summary, &p.Reason, &commands, &p.Status, &p.Result,
			&p.CreatedAt, &p.ResolvedAt) != nil {
			continue
		}
		_ = json.Unmarshal([]byte(commands), &p.Commands)
		if p.Commands == nil {
			p.Commands = [][]string{}
		}
		p.CreatedAt *= 1000
		if p.ResolvedAt != nil {
			*p.ResolvedAt *= 1000
		}
		out = append(out, p)
	}
	return out
}

// Get is one proposal, or nil.
func (s *Service) Get(ctx context.Context, id int64) *Proposal {
	if ps := s.query(ctx, `SELECT `+cols+` FROM bbot_proposal WHERE id = ?`, id); len(ps) == 1 {
		return &ps[0]
	}
	return nil
}

// List is every proposal still waiting on the user, then the newest settled ones.
func (s *Service) List(ctx context.Context) []Proposal {
	return s.query(ctx, `SELECT `+cols+` FROM (
       SELECT * FROM bbot_proposal WHERE status = 'proposed'
       UNION ALL
       SELECT * FROM (SELECT * FROM bbot_proposal WHERE status != 'proposed' ORDER BY id DESC LIMIT ?)
     ) ORDER BY status != 'proposed', id DESC`, kept)
}

// On is the last few proposals made over one row, newest first — what BBot is shown of its own
// history there (a rejection's note is the user's guidance).
func (s *Service) On(ctx context.Context, ref string) []Proposal {
	return s.query(ctx, `SELECT `+cols+` FROM bbot_proposal WHERE ref = ? ORDER BY id DESC LIMIT 3`, ref)
}

// Notes is the user's rejection notes on any row, newest first — the standing rules a fresh
// conversation would otherwise not know (`triage show` prints them with every row).
func (s *Service) Notes(ctx context.Context) []Proposal {
	return s.query(ctx, `SELECT `+cols+` FROM bbot_proposal WHERE status = 'rejected' AND COALESCE(result, '') != ''
       ORDER BY id DESC LIMIT 20`)
}

// Stats is how many proposals ended each way — BBot's record.
func (s *Service) Stats(ctx context.Context) map[string]int64 {
	s.ensure(ctx)
	out := map[string]int64{"proposed": 0, "approved": 0, "rejected": 0, "auto": 0, "failed": 0, "passed": 0}
	rows, err := s.DB.QueryContext(ctx, `SELECT status, COUNT(*) FROM bbot_proposal GROUP BY status`)
	if err != nil {
		return out
	}
	defer rows.Close()
	for rows.Next() {
		var status string
		var n int64
		if rows.Scan(&status, &n) == nil {
			if _, ok := out[status]; ok {
				out[status] = n
			}
		}
	}
	return out
}

// covered is, per (ref, signal), when its newest proposal settled (unix seconds).
func (s *Service) covered(ctx context.Context) map[string]int64 {
	s.ensure(ctx)
	out := map[string]int64{}
	rows, err := s.DB.QueryContext(ctx, `SELECT ref, signal, MAX(COALESCE(resolved_at, created_at))
         FROM bbot_proposal GROUP BY ref, signal`)
	if err != nil {
		return out
	}
	defer rows.Close()
	for rows.Next() {
		var ref, signal string
		var at int64
		if rows.Scan(&ref, &signal, &at) == nil {
			out[key(ref, signal)] = at
		}
	}
	return out
}

// Untriaged is the PENDING rows of a kind handed to BBot that it has not spoken on this episode.
func (s *Service) Untriaged(ctx context.Context) ([]priority.Row, error) {
	rows, err := s.Queue(ctx)
	if err != nil {
		return nil, err
	}
	return s.untriaged(ctx, rows), nil
}

func (s *Service) untriaged(ctx context.Context, rows []priority.Row) []priority.Row {
	seen, handed := s.covered(ctx), s.Handed(ctx)
	out := []priority.Row{}
	for _, r := range rows {
		if !Pending(r) || !handed[r.Signal] {
			continue
		}
		// Settled at or after the row's `since` ⇒ this episode is spoken for. resolved_at and not
		// created_at, so the bump an approved command gives its own card does not reopen it.
		if at, ok := seen[key(RefOf(r), r.Signal)]; (ok && at >= r.Since) || s.Capped(ctx, r) {
			continue
		}
		out = append(out, r)
	}
	return out
}

// Row is the queue row a ref names, or nil when it is not on the queue.
func (s *Service) Row(ctx context.Context, ref string) *priority.Row {
	rows, err := s.Queue(ctx)
	if err != nil {
		return nil
	}
	for i := range rows {
		if RefOf(rows[i]) == ref {
			return &rows[i]
		}
	}
	return nil
}

// verbs are the `stackboard` commands a proposal may carry: the board's, never the host's lifecycle.
var verbs = map[string]bool{"task": true, "t": true, "api": true, "notifications": true, "notif": true, "n": true}

// Command is one proposed command line as BBot sends it: strings, or — for `api`'s body — any JSON
// value, which is carried as its text.
func Command(raw []any) ([]string, error) {
	argv := make([]string, 0, len(raw))
	for _, a := range raw {
		if s, ok := a.(string); ok {
			argv = append(argv, s)
			continue
		}
		b, err := json.Marshal(a)
		if err != nil {
			return nil, err
		}
		argv = append(argv, string(b))
	}
	if len(argv) == 0 || !verbs[argv[0]] {
		return nil, errors.New("a command is a `stackboard` command line without the program name, and starts with `task`, `api` or `notifications`")
	}
	if argv[0] == "api" {
		if len(argv) < 3 || !strings.HasPrefix(argv[2], "/api/") {
			return nil, errors.New("`api` is `api <METHOD> /api/… [json body]`")
		}
		// BBot does not approve its own proposals.
		if strings.HasPrefix(argv[2], "/api/v2/triage") {
			return nil, errors.New("a proposal cannot call /api/v2/triage")
		}
	}
	return argv, nil
}

// ProposeInput is what BBot says about one row. No commands = it leaves the row to the user.
type ProposeInput struct {
	Ref      string
	Summary  string
	Reason   string
	Commands [][]string
}

// Propose records BBot's word on a row, and — unsupervised — carries it out.
func (s *Service) Propose(ctx context.Context, in ProposeInput) (*Proposal, error) {
	s.ensure(ctx)
	row := s.Row(ctx, in.Ref)
	if row == nil {
		return nil, fmt.Errorf("%s is not on the queue — `stackboard triage list` shows what is", in.Ref)
	}
	if !s.Handed(ctx)[row.Signal] {
		return nil, fmt.Errorf("%s is a kind of row the user keeps for themselves (%s) — `stackboard triage list` shows what is yours", in.Ref, row.Signal)
	}
	summary := strings.TrimSpace(in.Summary)
	if summary == "" {
		return nil, errors.New("say in one line what you would do (`summary`)")
	}
	if s.Capped(ctx, *row) {
		return nil, fmt.Errorf("%s has had %d proposals in a row with nothing from the user — it is the user's now",
			in.Ref, s.MaxStreak(ctx))
	}
	commands, _ := json.Marshal(in.Commands)
	if in.Commands == nil {
		commands = []byte("[]")
	}
	status := "proposed"
	if len(in.Commands) == 0 {
		status = "passed"
	}
	// One live proposal per row: a second word replaces the first.
	if _, err := s.DB.ExecContext(ctx, `UPDATE bbot_proposal SET status = 'expired', resolved_at = unixepoch()
       WHERE ref = ? AND status = 'proposed'`, in.Ref); err != nil {
		return nil, err
	}
	var id int64
	if err := s.DB.QueryRowContext(ctx, `INSERT INTO bbot_proposal (ref, signal, title, summary, reason, commands, status, resolved_at)
       VALUES (?, ?, ?, ?, ?, ?, ?, CASE WHEN ? = 'passed' THEN unixepoch() END) RETURNING id`,
		in.Ref, row.Signal, row.Title, summary, strings.TrimSpace(in.Reason), string(commands), status, status).Scan(&id); err != nil {
		return nil, err
	}
	if _, supervised := s.Mode(ctx); status == "proposed" && !supervised {
		s.carryOut(ctx, id, in.Commands, "auto")
	}
	s.changed()
	return s.Get(ctx, id), nil
}

// carryOut CLAIMS a waiting proposal and then runs its commands in order, stopping at the first that
// fails. The claim is one UPDATE, so of two Approves landing together (the Triage log and the queue
// row both carry the button) only one runs anything; false = it was not this caller's to run. A
// failure is told to BBot, whose command it was.
func (s *Service) carryOut(ctx context.Context, id int64, commands [][]string, done string) bool {
	ctx = context.WithoutCancel(ctx) // a caller that hangs up must not kill a command half-run
	res, err := s.DB.ExecContext(ctx, `UPDATE bbot_proposal SET status = ?, resolved_at = unixepoch()
       WHERE id = ? AND status = 'proposed'`, done, id)
	if err != nil {
		log.Printf("[triage] proposal %d: %v", id, err)
		return false
	}
	if n, _ := res.RowsAffected(); n != 1 {
		return false
	}
	var failure *string
	for _, argv := range commands {
		runCtx, cancel := context.WithTimeout(ctx, runTimeout)
		out, err := s.Run(runCtx, argv)
		cancel()
		if err != nil {
			msg := strings.TrimSpace(out)
			if msg == "" {
				msg = err.Error()
			}
			msg = clip("stackboard "+strings.Join(argv, " ")+": "+msg, 600)
			failure, done = &msg, "failed"
			break
		}
	}
	// Stamped again now the commands are done: resolved_at is what `untriaged` reads the episode by.
	if _, err := s.DB.ExecContext(ctx, `UPDATE bbot_proposal SET status = ?, result = ?, resolved_at = unixepoch() WHERE id = ?`,
		done, failure, id); err != nil {
		log.Printf("[triage] proposal %d: %v", id, err)
	}
	return true
}

func clip(s string, max int) string {
	if r := []rune(s); len(r) > max {
		return string(r[:max]) + "…"
	}
	return s
}

func (s *Service) waiting(ctx context.Context, id int64) (*Proposal, error) {
	p := s.Get(ctx, id)
	if p == nil {
		return nil, errNotFound
	}
	if p.Status != "proposed" {
		return nil, fmt.Errorf("proposal %d is %s, not waiting on you", id, p.Status)
	}
	return p, nil
}

var errNotFound = errors.New("proposal not found")

// Approve is the user's yes: the commands run now.
func (s *Service) Approve(ctx context.Context, id int64) (*Proposal, error) {
	p, err := s.waiting(ctx, id)
	if err != nil {
		return nil, err
	}
	if !s.carryOut(ctx, id, p.Commands, "approved") {
		return nil, fmt.Errorf("proposal %d is no longer waiting on you", id)
	}
	s.changed()
	return s.Get(ctx, id), nil
}

// Reject is the user's no. Nothing runs, and BBot is told — the note is how it learns.
func (s *Service) Reject(ctx context.Context, id int64, note string) (*Proposal, error) {
	if _, err := s.waiting(ctx, id); err != nil {
		return nil, err
	}
	note = strings.TrimSpace(note)
	var result *string
	if note != "" {
		result = &note
	}
	res, err := s.DB.ExecContext(ctx, `UPDATE bbot_proposal SET status = 'rejected', result = ?, resolved_at = unixepoch()
       WHERE id = ? AND status = 'proposed'`, result, id)
	if err != nil {
		return nil, err
	}
	if n, _ := res.RowsAffected(); n != 1 {
		return nil, fmt.Errorf("proposal %d is no longer waiting on you", id)
	}
	// BBot is not told here — it is on another row by now, in another conversation. The note reaches
	// it in every `triage show` (Notes), which is what makes it guidance for rows like this one.
	s.changed()
	return s.Get(ctx, id), nil
}

// Install starts the loop that hands new rows to BBot (internal/boot's install signature).
func (s *Service) Install(ctx context.Context) (stop func()) {
	ctx, cancel := context.WithCancel(ctx)
	go func() {
		// ponytail: a poll, not a bus subscription — half the queue's signals are clocks (a stale
		// review, a forgotten session) and raise no event. Subscribe as well if 30s ever matters.
		t := time.NewTicker(tickEvery)
		defer t.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-t.C:
				s.Tick(ctx, time.Now())
			}
		}
	}()
	return cancel
}

// Tick is one pass: drop the proposals whose row has moved on, and — once BBot has spoken on the row
// it is on (or the row left, or rowTimeout passed) — clear its conversation and hand it the next one,
// starting its session when there is none.
func (s *Service) Tick(ctx context.Context, now time.Time) {
	enabled, _ := s.Mode(ctx)
	if !enabled {
		return
	}
	rows, err := s.Queue(ctx)
	if err != nil {
		return
	}
	s.expire(ctx, rows)

	s.mu.Lock()
	defer s.mu.Unlock()
	if s.nudged == nil {
		s.nudged = map[string]time.Time{}
	}
	todo := s.untriaged(ctx, rows)
	if s.current != "" {
		for _, r := range todo {
			if key(RefOf(r), r.Signal) == s.current && now.Sub(s.nudged[s.current]) < rowTimeout {
				return // still on it
			}
		}
		s.current = "" // spoken on, gone from the queue, or let go
	}
	var next *priority.Row
	for i, r := range todo {
		if at, ok := s.nudged[key(RefOf(r), r.Signal)]; !ok || now.Sub(at) > renudge {
			next = &todo[i]
			break
		}
	}
	if next == nil || s.Chat == nil || s.Submit == nil {
		return
	}
	id, startedAt, ok := s.Chat()
	if !ok {
		if s.Start != nil && now.Sub(s.lastStart) > restartGap {
			s.lastStart = now
			if err := s.Start(); err != nil {
				log.Printf("[triage] could not start BBot Triage: %v", err)
			}
		}
		return // told on the next pass, once it is up
	}
	if now.Sub(time.UnixMilli(startedAt)) < bootGrace {
		return
	}
	ref := RefOf(*next)
	s.current = key(ref, next.Signal)
	s.nudged[s.current] = now
	line := "Triage " + ref + " (" + strings.Join(strings.Fields(next.Title), " ") + "): run `stackboard triage show " + ref +
		"`, then propose or pass on it — this row only."
	submit := s.Submit
	clear := "/clear"
	if s.NewConversation != nil {
		clear = s.NewConversation(id)
	}
	submit(id, clear)
	// ponytail: a timer, not "the pane went quiet" — chat has no idle signal for a Claude pane yet.
	s.after(clearSettle, func() { submit(id, line) })
}

// after runs f once d has passed (time.AfterFunc; a test runs it at once).
func (s *Service) after(d time.Duration, f func()) {
	if s.later != nil {
		s.later(d, f)
		return
	}
	time.AfterFunc(d, f)
}

// expire settles the waiting proposals whose row left the queue or changed its signal: what they
// answered is no longer the question.
func (s *Service) expire(ctx context.Context, rows []priority.Row) {
	live := map[string]bool{}
	for _, r := range rows {
		if Pending(r) {
			live[key(RefOf(r), r.Signal)] = true
		}
	}
	gone := 0
	for _, p := range s.query(ctx, `SELECT `+cols+` FROM bbot_proposal WHERE status = 'proposed'`) {
		if live[key(p.Ref, p.Signal)] {
			continue
		}
		if _, err := s.DB.ExecContext(ctx, `UPDATE bbot_proposal SET status = 'expired', resolved_at = unixepoch() WHERE id = ?`, p.ID); err == nil {
			gone++
		}
	}
	if gone > 0 {
		s.changed()
	}
}

// ExecSelf is the Run a host wires: this binary IS the `stackboard` CLI, so a proposal's command
// goes through the same front door as one typed in a shell — the auth gate, the contract, the verb's
// own checks — and at THIS host: STACKBOARD_HOOK_URL is its own address (server.ApplyHookBase).
func ExecSelf(ctx context.Context, argv []string) (string, error) {
	self, err := os.Executable()
	if err != nil {
		return "", err
	}
	cmd := exec.CommandContext(ctx, self, argv...)
	// STACKBOARD_TRIAGE_ACT: the move is BBot's, so its reason lands on the card as an agent's verdict,
	// not the user's, and Blocked stays the user's lane.
	cmd.Env = append(os.Environ(), "NO_COLOR=1", "STACKBOARD_TRIAGE_ACT=1")
	if base := os.Getenv("STACKBOARD_HOOK_URL"); base != "" {
		cmd.Env = append(cmd.Env, "STACKBOARD_URL="+base)
	}
	out, err := cmd.CombinedOutput()
	return string(out), err
}
