package flows

import (
	"context"
	"database/sql"
	"log"
	"regexp"

	"github.com/Ppvnx/StackBoard_Server/internal/agents"
)

// State is lib/flow_state.ts: the flow_trigger_state cursors — `slack:<channel>` (newest ts offered,
// per CHANNEL), `schedule:<flow>` (last fire, per flow), `flow_task:<flow>:<step>` (the card
// start_task last started). Deliberately not settings.flows: these are written every sweep.
type State struct{ DB *sql.DB }

// Get answers "" when the key has no value.
func (s *State) Get(ctx context.Context, key string) string {
	var v string
	_ = s.DB.QueryRowContext(ctx, `SELECT value FROM flow_trigger_state WHERE key = ?`, key).Scan(&v)
	return v
}

func (s *State) Set(ctx context.Context, key, value string) {
	if _, err := s.DB.ExecContext(ctx, `INSERT INTO flow_trigger_state (key, value) VALUES (?, ?)
       ON CONFLICT(key) DO UPDATE SET value = excluded.value`, key, value); err != nil {
		log.Printf("[flows] state %s: %v", key, err)
	}
}

// MatchesSlackMessage is flow_match.mjs flowMatchesSlackMessage: the channel must equal when set;
// the regex is case-insensitive over the flattened message; an unparseable regex matches NOTHING
// (a typo must not fire an agent on every message). RE2 has no lookaround or backreferences, so a
// pattern JS accepts may not compile here — and then, by the same rule, matches nothing.
func MatchesSlackMessage(c *agents.Conditions, values Values) bool {
	if c == nil {
		return true
	}
	if c.SlackChannel != "" && values["channel"] != c.SlackChannel {
		return false
	}
	if c.TextRegex == "" {
		return true
	}
	re, err := regexp.Compile("(?i)" + c.TextRegex)
	if err != nil {
		return false
	}
	return re.MatchString(values["message"])
}
