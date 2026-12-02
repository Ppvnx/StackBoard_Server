// Package orchestrator is the Orchestrator — autonomous end-to-end project delivery (lib/orchestrator.ts,
// orchestrator_dispatch.ts, orchestrator_resume.ts, review.ts and the /api/v2/projects + /api/mcp/* stage
// routes). A project is an epic task carrying a `project` JSON blob on task.orchestrator; its cards are
// child tasks carrying a `child` blob, wired by task_dependency edges, and driven zero-human through
// dispatch → work → review → merge → verify → audit, delivering as ONE merge into the project's own
// feature branch.
package orchestrator

import (
	"encoding/json"
	"math"
	"regexp"
	"slices"
	"strconv"
	"strings"
)

// Caps (lib/orchestrator.ts). Raised 2 → 3 deliberately: a third legitimate review round parked
// cards the user dragged straight back.
const (
	VerifyMaxAttempts   = 3
	PRReviewMaxAttempts = 3
	AuditMaxRounds      = 3
	RespawnMaxAttempts  = 2
	PRDReviewMaxRounds  = 3
)

var projectStatuses = []string{"discovery", "planning", "building", "review", "done"}

// ContractItem is one item of the outcome contract (D1…Dn).
type ContractItem struct {
	ID         string `json:"id"`
	Statement  string `json:"statement"`
	Acceptance string `json:"acceptance"`
	Demo       string `json:"demo"`
}

// Phase is one milestone of a phased mission.
type Phase struct {
	ID        string         `json:"id"`
	Title     string         `json:"title"`
	Outcome   string         `json:"outcome"`
	Status    string         `json:"status"` // queued | active | done
	DependsOn []string       `json:"dependsOn,omitempty"`
	Contract  []ContractItem `json:"contract,omitempty"`
	PRDPath   string         `json:"prdPath,omitempty"`
	StartedAt *int64         `json:"startedAt,omitempty"`
	DoneAt    *int64         `json:"doneAt,omitempty"`
}

// ReviewState is the multi-round PRD peer review's progress.
type ReviewState struct {
	Round        int64  `json:"round"`
	MaxRounds    int64  `json:"maxRounds"`
	Status       string `json:"status"` // running | done
	BaselineHash string `json:"baselineHash"`
	EndReason    string `json:"endReason,omitempty"` // solid | max_rounds
}

// AuditState is the delivery audit's progress.
type AuditState struct {
	Round     int64  `json:"round"`
	MaxRounds int64  `json:"maxRounds"`
	Status    string `json:"status"` // running | idle | exhausted
	Phase     string `json:"phase,omitempty"`
}

// ProjectMeta is the `project` blob on an epic. PRD is NEVER stored (always written ""): the PRD is
// file-canonical at PRDPath; getProject materialises it for rendering only.
type ProjectMeta struct {
	Kind         string         `json:"kind"`
	Status       string         `json:"status"`
	Goal         string         `json:"goal"`
	PRDPath      string         `json:"prdPath"`
	PRD          string         `json:"prd"`
	Spec         string         `json:"spec"`
	DesignPath   string         `json:"designPath"`
	Contract     []ContractItem `json:"contract"`
	Phases       []Phase        `json:"phases,omitempty"`
	MissionPath  string         `json:"missionPath,omitempty"`
	RepoIDs      []int64        `json:"repoIds"`
	Review       *ReviewState   `json:"review,omitempty"`
	Audit        *AuditState    `json:"audit,omitempty"`
	Stopped      bool           `json:"stopped,omitempty"`
	KeeperTaskID *int64         `json:"keeperTaskId,omitempty"`
}

// Blocker is a typed real-world blocker on a card.
type Blocker struct {
	Type        string `json:"type"` // external_pr | external_condition | decision
	Label       string `json:"label"`
	PRURL       string `json:"prUrl,omitempty"`
	Probe       string `json:"probe,omitempty"`
	Question    string `json:"question,omitempty"`
	Answer      string `json:"answer,omitempty"`
	CreatedAt   int64  `json:"createdAt"`
	ClearedAt   *int64 `json:"clearedAt,omitempty"`
	LastChecked *int64 `json:"lastChecked,omitempty"`
}

// ChildMeta is the `child` blob on a card. feature_id is snake_case, everything else camelCase.
type ChildMeta struct {
	Kind           string    `json:"kind"`
	FeatureID      string    `json:"feature_id"`
	Verification   string    `json:"verification"`
	CardType       string    `json:"cardType,omitempty"` // asset | action | human ("" = code)
	Delivers       []string  `json:"delivers,omitempty"`
	TasteGate      bool      `json:"tasteGate,omitempty"`
	Phase          string    `json:"phase,omitempty"`
	Blockers       []Blocker `json:"blockers,omitempty"`
	VerifyAttempts int64     `json:"verifyAttempts,omitempty"`
	ReviewAttempts int64     `json:"reviewAttempts,omitempty"`
	PRApproved     bool      `json:"prApproved,omitempty"`
	PRApprovedAt   int64     `json:"prApprovedAt,omitempty"`
	SkipVerify     bool      `json:"skipVerify,omitempty"`
	Respawns       int64     `json:"respawns,omitempty"`
	Escalated      bool      `json:"escalated,omitempty"`
	ParkReason     *string   `json:"parkReason,omitempty"`
}

// CardTypeOr is the card type, "code" for a legacy blob.
func (c *ChildMeta) CardTypeOr() string {
	if c.CardType == "" {
		return "code"
	}
	return c.CardType
}

// Uncleared is unclearedBlockers: the blockers still holding the card.
func (c *ChildMeta) Uncleared() []Blocker {
	if c == nil {
		return nil
	}
	var out []Blocker
	for _, b := range c.Blockers {
		if b.ClearedAt == nil {
			out = append(out, b)
		}
	}
	return out
}

// IsBuildPhase: the zero-human cascade owns building through the all-cards-done audit (review).
func IsBuildPhase(status string) bool { return status == "building" || status == "review" }

// CascadeActive is isCascadeActive — every cascade entry point gates on it, so `stopped` halts the
// whole fleet in one place.
func (m *ProjectMeta) CascadeActive() bool { return IsBuildPhase(m.Status) && !m.Stopped }

// ── parse ─────────────────────────────────────────────────────────────────

// Parse is parseOrchestrator: nil, nil when absent or malformed. Defensive about missing fields so an
// older/partial blob still resolves; kind omitted ⇒ project. Unknown keys are dropped, as TS does.
func Parse(raw *string) (*ProjectMeta, *ChildMeta) {
	if raw == nil || *raw == "" {
		return nil, nil
	}
	var o map[string]any
	if json.Unmarshal([]byte(*raw), &o) != nil || o == nil {
		return nil, nil
	}
	if o["kind"] == "child" {
		c := &ChildMeta{Kind: "child", FeatureID: str(o["feature_id"]), Verification: str(o["verification"])}
		if ct := str(o["cardType"]); ct == "asset" || ct == "action" || ct == "human" {
			c.CardType = ct
		}
		if arr, ok := o["delivers"].([]any); ok {
			c.Delivers = []string{}
			for _, d := range arr {
				if s, ok := d.(string); ok && s != "" {
					c.Delivers = append(c.Delivers, s)
				}
			}
		}
		c.TasteGate = o["tasteGate"] == true
		c.Phase = str(o["phase"])
		c.Blockers = parseBlockers(o["blockers"])
		c.VerifyAttempts, _ = num(o["verifyAttempts"])
		c.ReviewAttempts, _ = num(o["reviewAttempts"])
		c.PRApproved = o["prApproved"] == true
		c.PRApprovedAt, _ = num(o["prApprovedAt"])
		c.SkipVerify = o["skipVerify"] == true
		c.Respawns, _ = num(o["respawns"])
		c.Escalated = o["escalated"] == true
		if s, ok := o["parkReason"].(string); ok {
			c.ParkReason = &s
		}
		return nil, c
	}
	p := &ProjectMeta{Kind: "project", Status: "discovery", Goal: str(o["goal"]), PRDPath: str(o["prdPath"]),
		PRD: str(o["prd"]), Spec: str(o["spec"]), DesignPath: str(o["designPath"]),
		Contract: parseContract(o["contract"]), Phases: parsePhases(o["phases"]),
		MissionPath: str(o["missionPath"]), RepoIDs: []int64{}}
	if s := str(o["status"]); slices.Contains(projectStatuses, s) {
		p.Status = s
	}
	if arr, ok := o["repoIds"].([]any); ok {
		for _, v := range arr {
			if n, ok := num(v); ok {
				p.RepoIDs = append(p.RepoIDs, n)
			}
		}
	}
	p.Review = parseReview(o["review"])
	p.Audit = parseAudit(o["audit"])
	p.Stopped = o["stopped"] == true
	if n, ok := num(o["keeperTaskId"]); ok {
		p.KeeperTaskID = &n
	}
	return p, nil
}

func str(v any) string {
	s, _ := v.(string)
	return s
}

// num is Number.isFinite(v) ? v : undefined, as an integer.
func num(v any) (int64, bool) {
	f, ok := v.(float64)
	if !ok || math.IsInf(f, 0) || math.IsNaN(f) {
		return 0, false
	}
	return int64(f), true
}

func numPtr(v any) *int64 {
	if n, ok := num(v); ok {
		return &n
	}
	return nil
}

func parseContract(raw any) []ContractItem {
	out := []ContractItem{}
	arr, _ := raw.([]any)
	for _, it := range arr {
		o, ok := it.(map[string]any)
		if !ok {
			continue
		}
		id, ok := o["id"].(string)
		if !ok || strings.TrimSpace(id) == "" {
			continue
		}
		out = append(out, ContractItem{ID: jsTrim(id), Statement: str(o["statement"]),
			Acceptance: str(o["acceptance"]), Demo: str(o["demo"])})
	}
	return out
}

func parsePhases(raw any) []Phase {
	arr, ok := raw.([]any)
	if !ok {
		return nil
	}
	var out []Phase
	for _, it := range arr {
		o, ok := it.(map[string]any)
		if !ok {
			continue
		}
		id, ok := o["id"].(string)
		if !ok || strings.TrimSpace(id) == "" {
			continue
		}
		p := Phase{ID: jsTrim(id), Title: str(o["title"]), Outcome: str(o["outcome"]), Status: "queued",
			PRDPath: str(o["prdPath"]), StartedAt: numPtr(o["startedAt"]), DoneAt: numPtr(o["doneAt"])}
		if s := str(o["status"]); s == "active" || s == "done" {
			p.Status = s
		}
		if deps, ok := o["dependsOn"].([]any); ok {
			for _, d := range deps {
				if s, ok := d.(string); ok && s != "" {
					p.DependsOn = append(p.DependsOn, s)
				}
			}
		}
		if c := parseContract(o["contract"]); len(c) > 0 {
			p.Contract = c
		}
		out = append(out, p)
	}
	return out
}

func parseBlockers(raw any) []Blocker {
	arr, ok := raw.([]any)
	if !ok {
		return nil
	}
	var out []Blocker
	for _, it := range arr {
		o, ok := it.(map[string]any)
		if !ok {
			continue
		}
		t := str(o["type"])
		if t != "external_pr" && t != "external_condition" && t != "decision" {
			continue
		}
		label, ok := o["label"].(string)
		if !ok {
			continue
		}
		created, _ := num(o["createdAt"])
		out = append(out, Blocker{Type: t, Label: label, PRURL: str(o["prUrl"]), Probe: str(o["probe"]),
			Question: str(o["question"]), Answer: str(o["answer"]), CreatedAt: created,
			ClearedAt: numPtr(o["clearedAt"]), LastChecked: numPtr(o["lastChecked"])})
	}
	return out
}

func parseReview(raw any) *ReviewState {
	o, ok := raw.(map[string]any)
	if !ok {
		return nil
	}
	h, ok := o["baselineHash"].(string)
	if !ok {
		return nil
	}
	r := &ReviewState{Round: 1, MaxRounds: PRDReviewMaxRounds, Status: "running", BaselineHash: h}
	if n, ok := num(o["round"]); ok {
		r.Round = n
	}
	if n, ok := num(o["maxRounds"]); ok {
		r.MaxRounds = n
	}
	if o["status"] == "done" {
		r.Status = "done"
	}
	if e := str(o["endReason"]); e == "solid" || e == "max_rounds" {
		r.EndReason = e
	}
	return r
}

func parseAudit(raw any) *AuditState {
	o, ok := raw.(map[string]any)
	if !ok {
		return nil
	}
	round, ok := num(o["round"])
	if !ok {
		return nil
	}
	a := &AuditState{Round: round, MaxRounds: 2, Status: "idle", Phase: str(o["phase"])}
	if n, ok := num(o["maxRounds"]); ok {
		a.MaxRounds = n
	}
	if s := str(o["status"]); s == "running" || s == "exhausted" {
		a.Status = s
	}
	return a
}

// blob serialises a meta for storage (writeOrchestrator): a project's PRD is always stored "".
func (m ProjectMeta) blob() string {
	m.Kind, m.PRD = "project", ""
	if m.Contract == nil {
		m.Contract = []ContractItem{}
	}
	if m.RepoIDs == nil {
		m.RepoIDs = []int64{}
	}
	return marshal(m)
}

func (c ChildMeta) blob() string {
	c.Kind = "child"
	return marshal(c)
}

func marshal(v any) string {
	var b strings.Builder
	enc := json.NewEncoder(&b)
	enc.SetEscapeHTML(false)
	_ = enc.Encode(v)
	return strings.TrimSuffix(b.String(), "\n")
}

// ── phases ────────────────────────────────────────────────────────────────

// PhaseReady: still queued and every declared dependency delivered.
func PhaseReady(p Phase, phases []Phase) bool {
	if p.Status != "queued" {
		return false
	}
	for _, id := range p.DependsOn {
		i := slices.IndexFunc(phases, func(x Phase) bool { return x.ID == id })
		if i < 0 || phases[i].Status != "done" {
			return false
		}
	}
	return true
}

// ActivePhase is the active phase that owns the epic-level surfaces (the one being drafted/planned).
func ActivePhase(m *ProjectMeta) *Phase {
	var first *Phase
	for i := range m.Phases {
		p := &m.Phases[i]
		if p.Status != "active" {
			continue
		}
		if p.PRDPath == m.PRDPath {
			return p
		}
		if first == nil {
			first = p
		}
	}
	return first
}

// MergeRoadmap merges an incoming roadmap over the existing one: status/timestamps/prdPath/contract
// preserved by id, new phases queued, dangling deps dropped, and when everything is queued the first
// phase becomes active.
func MergeRoadmap(existing []Phase, incoming []map[string]any) []Phase {
	prev := map[string]Phase{}
	for _, p := range existing {
		prev[p.ID] = p
	}
	out := []Phase{}
	for _, in := range incoming {
		rawID, ok := in["id"].(string)
		if !ok || strings.TrimSpace(rawID) == "" {
			continue
		}
		id := jsTrim(rawID)
		old, had := prev[id]
		var deps []string
		if arr, ok := in["depends_on"].([]any); ok {
			for _, d := range arr {
				if s, ok := d.(string); ok && s != "" {
					deps = append(deps, s)
				}
			}
		} else if had {
			deps = old.DependsOn
		}
		p := Phase{ID: id, Status: "queued"}
		if had {
			p = Phase{ID: id, Title: old.Title, Outcome: old.Outcome, Status: old.Status, Contract: old.Contract,
				PRDPath: old.PRDPath, StartedAt: old.StartedAt, DoneAt: old.DoneAt}
		}
		if t, ok := in["title"].(string); ok {
			p.Title = t
		}
		if t, ok := in["outcome"].(string); ok {
			p.Outcome = t
		}
		if len(deps) > 0 {
			p.DependsOn = deps
		}
		out = append(out, p)
	}
	ids := map[string]bool{}
	for _, p := range out {
		ids[p.ID] = true
	}
	for i := range out {
		if out[i].DependsOn != nil {
			var kept []string
			for _, d := range out[i].DependsOn {
				if ids[d] {
					kept = append(kept, d)
				}
			}
			out[i].DependsOn = kept
		}
	}
	allQueued := len(out) > 0
	for _, p := range out {
		if p.Status != "queued" {
			allQueued = false
		}
	}
	if allQueued {
		out[0].Status = "active"
	}
	return out
}

// NormalizeDeliverables turns a `deliverables` tool payload into contract items (malformed dropped).
func NormalizeDeliverables(raw any) []ContractItem { return parseContract(raw) }

// ── paths ─────────────────────────────────────────────────────────────────

const prdDir = "docs/prds"

var (
	slugRun  = regexp.MustCompile(`[^a-z0-9]+`)
	slugEdge = regexp.MustCompile(`^-+|-+$`)
	mdSuffix = regexp.MustCompile(`(?i)\.md$`)
)

// slugify is lib/orchestrator.ts's own (60 chars, "project" when empty) — not tasks.Slugify.
func slugify(s string) string {
	out := slugEdge.ReplaceAllString(slugRun.ReplaceAllString(strings.ToLower(s), "-"), "")
	if len(out) > 60 {
		out = out[:60]
	}
	if out == "" {
		return "project"
	}
	return out
}

// PRDRelPath is the project's PRD file, unique per epic key.
func PRDRelPath(jiraKey, title string) string {
	return prdDir + "/" + slugify(jiraKey) + "-" + slugify(title) + ".md"
}

func DesignRelPath(prdPath string) string {
	return mdSuffix.ReplaceAllString(prdPath, "") + ".design.md"
}
func SpecRelPath(prdPath string) string    { return mdSuffix.ReplaceAllString(prdPath, "") + ".spec.md" }
func MissionRelPath(prdPath string) string { return mdSuffix.ReplaceAllString(prdPath, ".master.md") }

// PhasePRDPath is <base minus .md>.<phase id lowercased>.md.
func PhasePRDPath(basePRD, phaseID string) string {
	return mdSuffix.ReplaceAllString(basePRD, "."+strings.ToLower(phaseID)+".md")
}

var (
	missionMaster = regexp.MustCompile(`(?i)\.master\.md$`)
	missionFolder = regexp.MustCompile(`(?i)/master\.md$`)
	missionLegacy = regexp.MustCompile(`(?i)\.mission\.md$`)
)

// MissionBasePath recovers the base PRD path across every mission-doc naming generation.
func MissionBasePath(missionPath string) string {
	s := missionMaster.ReplaceAllString(missionPath, ".md")
	s = missionFolder.ReplaceAllString(s, ".md")
	return missionLegacy.ReplaceAllString(s, ".md")
}

// ProjectDesignPath: a phased mission's design doc is MISSION-wide, beside the base PRD.
func ProjectDesignPath(m *ProjectMeta) string {
	base := ""
	if m.MissionPath != "" {
		base = MissionBasePath(m.MissionPath)
	}
	if base == "" {
		base = m.PRDPath
	}
	return DesignRelPath(base)
}

// SafeAssetRels filters agent-supplied asset paths before a git write: deduped, relative, no "..",
// and present.
func SafeAssetRels(rels []string, exists func(string) bool) []string {
	out := []string{}
	seen := map[string]bool{}
	for _, a := range rels {
		if seen[a] {
			continue
		}
		seen[a] = true
		if a == "" || strings.HasPrefix(a, "/") || slices.Contains(strings.Split(a, "/"), "..") || !exists(a) {
			continue
		}
		out = append(out, a)
	}
	return out
}

// ── kickoff rendering ─────────────────────────────────────────────────────

var (
	sectionRe = regexp.MustCompile(`\{([#^])([a-z0-9_]+)\}`)
	varRe     = regexp.MustCompile(`\{([a-z0-9_]+)\}`)
	blankRuns = regexp.MustCompile(`\n{3,}`)
)

// RenderKickoff: `{var}` substitutes (an unknown one stays VERBATIM), `{#flag}…{/flag}` keeps its body
// when flag is truthy and `{^flag}…{/flag}` when it is not, resolved in up to 10 passes so nested
// blocks work; 3+ newlines collapse; trimmed. vars values are string, bool or integer.
func RenderKickoff(template string, vars map[string]any) string {
	truthy := func(key string) bool {
		switch v := vars[key].(type) {
		case string:
			return jsTrim(v) != ""
		case bool:
			return v
		case int:
			return v != 0
		case int64:
			return v != 0
		case float64:
			return v != 0 && v == v
		}
		return false
	}
	out := template
	for pass := 0; pass < 10; pass++ {
		next := renderSections(out, truthy)
		if next == out {
			break
		}
		out = next
	}
	out = varRe.ReplaceAllStringFunc(out, func(m string) string {
		key := m[1 : len(m)-1]
		v, ok := vars[key]
		if !ok {
			return m
		}
		return jsString(v)
	})
	return jsTrim(blankRuns.ReplaceAllString(out, "\n\n"))
}

// renderSections is one global pass of /\{([#^])([a-z0-9_]+)\}([\s\S]*?)\{\/\2\}/g (RE2 has no
// backreference): each opening tag pairs with the NEAREST following closing tag of the same key.
func renderSections(s string, truthy func(string) bool) string {
	var b strings.Builder
	i := 0
	for i < len(s) {
		loc := sectionRe.FindStringSubmatchIndex(s[i:])
		if loc == nil {
			break
		}
		start, end := i+loc[0], i+loc[1]
		op, key := s[i+loc[2]:i+loc[3]], s[i+loc[4]:i+loc[5]]
		closing := "{/" + key + "}"
		ci := strings.Index(s[end:], closing)
		if ci < 0 {
			// No close: this opening tag matches nothing; the regex scan resumes one char later.
			b.WriteString(s[i : start+1])
			i = start + 1
			continue
		}
		b.WriteString(s[i:start])
		if (op == "#") == truthy(key) {
			b.WriteString(s[end : end+ci])
		}
		i = end + ci + len(closing)
	}
	b.WriteString(s[i:])
	return b.String()
}

func jsString(v any) string {
	switch x := v.(type) {
	case string:
		return x
	case bool:
		if x {
			return "true"
		}
		return "false"
	default:
		b, _ := json.Marshal(x)
		return string(b)
	}
}

// jsTrim is String.prototype.trim (Unicode whitespace + line terminators + BOM).
func jsTrim(s string) string {
	return strings.TrimFunc(s, func(r rune) bool {
		switch r {
		case '\t', '\n', '\v', '\f', '\r', ' ', 0xA0, 0x1680, 0x2028, 0x2029, 0x202F, 0x205F, 0x3000, 0xFEFF:
			return true
		}
		return r >= 0x2000 && r <= 0x200A
	})
}

// ── pure cascade decisions ────────────────────────────────────────────────

// CardState is one card's input to SelectReadyCards.
type CardState struct {
	ID       int64
	Terminal bool
	Live     bool
	Waiting  bool // in_review / pending_done / parked
	Blocked  bool // an uncleared typed blocker
	Phase    string
	Deps     []int64
}

// SelectReadyCards picks the cards to launch now: not terminal, not live, not waiting, not blocked,
// every dep terminal — capped PROJECT-wide so live+picked ≤ cap, dealt round-robin, least-busy phase
// first (a plain scan starved sibling phases).
func SelectReadyCards(cards []CardState, cap int) []int64 {
	done := map[int64]bool{}
	live := 0
	liveIn := map[string]int{}
	for _, c := range cards {
		if c.Terminal {
			done[c.ID] = true
		}
		if c.Live {
			live++
			liveIn[c.Phase]++
		}
	}
	queues := map[string][]CardState{}
	var order []string
	for _, c := range cards {
		if c.Terminal || c.Live || c.Waiting || c.Blocked {
			continue
		}
		ok := true
		for _, d := range c.Deps {
			if !done[d] {
				ok = false
				break
			}
		}
		if !ok {
			continue
		}
		if _, seen := queues[c.Phase]; !seen {
			order = append(order, c.Phase)
		}
		queues[c.Phase] = append(queues[c.Phase], c)
	}
	slices.SortStableFunc(order, func(a, b string) int {
		if d := liveIn[a] - liveIn[b]; d != 0 {
			return d
		}
		return strings.Compare(a, b)
	})
	out := []int64{}
	for dealt := true; dealt && live < cap; {
		dealt = false
		for _, key := range order {
			if live >= cap {
				break
			}
			q := queues[key]
			if len(q) == 0 {
				continue
			}
			out = append(out, q[0].ID)
			queues[key] = q[1:]
			live++
			dealt = true
		}
	}
	return out
}

// ChildStateInput is describeChildState's input.
type ChildStateInput struct {
	Column           string
	BlockedBy        []string
	LiveRole         string // "" = none
	ParkReason       *string
	ReviewAttempts   int64
	VerifyAttempts   int64
	PRApproved       bool
	SkipVerify       bool
	SiblingVerifying bool
	CascadeActive    bool
	CardType         string
	Blockers         []Blocker
	PendingQuestion  bool
}

// ChildState is the plain-language "why is this card here" and its tone.
type ChildState struct {
	Label, Tone string // tone: active | waiting | blocked | parked | yours | done
}

// DescribeChildState is the card-state matrix (one home for "why is this card in this state?").
func DescribeChildState(c ChildStateInput) ChildState {
	if c.Column == "done" || c.Column == "obsolete" {
		return ChildState{"Done", "done"}
	}
	if c.PendingQuestion {
		return ChildState{"Asking you a question — answer it in the card's session", "yours"}
	}
	if c.Column == "awaiting_user_action" || c.Column == "awaiting_feedback" {
		if c.CardType == "human" {
			return ChildState{"Your turn — do what the card describes, then drag it to Done", "yours"}
		}
		if c.ParkReason != nil && strings.HasPrefix(*c.ParkReason, "Taste gate") {
			return ChildState{*c.ParkReason, "yours"}
		}
		if c.ParkReason != nil {
			return ChildState{*c.ParkReason, "parked"}
		}
		return ChildState{"The agent parked this for you — see its session, then drag back to In Progress", "parked"}
	}
	var open []Blocker
	for _, b := range c.Blockers {
		if b.ClearedAt == nil {
			open = append(open, b)
		}
	}
	if len(open) > 0 && c.LiveRole == "" {
		b := open[0]
		kind := "external"
		if b.Type == "external_pr" {
			kind = "external PR"
		} else if b.Type == "decision" {
			kind = "needs your decision"
		}
		more := ""
		if len(open) > 1 {
			more = " (+" + itoa(int64(len(open)-1)) + " more)"
		}
		tone := "blocked"
		if b.Type == "decision" {
			tone = "yours"
		}
		return ChildState{"Blocked (" + kind + "): " + b.Label + more, tone}
	}
	switch c.LiveRole {
	case "":
	case "worker":
		label := "Worker running"
		if c.VerifyAttempts > 0 {
			label = "Worker running — fixing a failed verification"
		} else if c.ReviewAttempts > 0 {
			label = "Worker running — addressing PR review feedback"
		}
		return ChildState{label, "active"}
	case "pr_reviewer":
		return ChildState{"PR review running (attempt " + itoa(c.ReviewAttempts+1) + "/" + itoa(PRReviewMaxAttempts) + ")", "active"}
	case "verifier":
		return ChildState{"Verifying against the merged branch (attempt " + itoa(c.VerifyAttempts+1) + "/" + itoa(VerifyMaxAttempts) + ")", "active"}
	default:
		return ChildState{"Session running", "active"}
	}
	if c.Column == "in_review" {
		if c.PRApproved {
			return ChildState{"PR approved & merged — waiting for GitHub to confirm the merge", "waiting"}
		}
		return ChildState{"PR open — waiting for the AI review to start", "waiting"}
	}
	if c.Column == "pending_done" {
		if c.SkipVerify {
			return ChildState{"Merged — completing (verification waived by the reviewer)", "waiting"}
		}
		if c.SiblingVerifying {
			return ChildState{"Merged — queued for verification behind a sibling card", "waiting"}
		}
		return ChildState{"Merged — waiting for verification to start", "waiting"}
	}
	if len(c.BlockedBy) > 0 {
		return ChildState{"Blocked by " + strings.Join(c.BlockedBy, ", "), "blocked"}
	}
	if !c.CascadeActive {
		return ChildState{"Ready — project paused", "blocked"}
	}
	if c.Column == "in_progress" {
		return ChildState{"No live session — the monitor (or Resume) relaunches it", "waiting"}
	}
	return ChildState{"Ready — waiting for a free worker slot", "waiting"}
}

var (
	gitDiag = regexp.MustCompile(`(?i)(fatal|error):\s*(.+)$`)
	noSpace = regexp.MustCompile(`(?i)no space left on device`)
)

// GitFailureReason is git's own last word on why an operation failed, for a park reason a human can
// act on ("no space left on device" ⇒ the disk-full sentence); else the message head, ≤180 chars.
func GitFailureReason(err error) string {
	msg := "unknown error"
	if err != nil {
		msg = err.Error()
	}
	var lines []string
	for _, l := range strings.Split(msg, "\n") {
		lines = append(lines, jsTrim(l))
	}
	diag := ""
	for _, l := range lines {
		if m := gitDiag.FindStringSubmatch(l); m != nil {
			diag = strings.ToLower(m[1]) + ": " + m[2]
		}
	}
	if diag != "" {
		if noSpace.MatchString(diag) {
			return "the disk is FULL (retrying won't help — free space first, e.g. lower the Worktree GC retention)"
		}
		return clip(diag, 180)
	}
	for _, l := range lines {
		if l != "" {
			return clip(l, 180)
		}
	}
	return "unknown error"
}

// StopFailureMaxNudges bounds the StopFailure auto-retries before escalating.
const StopFailureMaxNudges = 5

var stopFailureUnrecoverable = map[string]bool{
	"authentication_failed": true, "oauth_org_not_allowed": true, "billing_error": true,
}

// StopFailureAction: nudge a retry-fixable error until the budget runs out; an auth/billing error
// escalates on the first hit.
func StopFailureAction(errClass string, count int) string {
	if stopFailureUnrecoverable[errClass] || count > StopFailureMaxNudges {
		return "escalate"
	}
	return "nudge"
}

// clip is s.slice(0, n) in UTF-16 code units (JS string length).
func clip(s string, n int) string {
	units := 0
	for i, r := range s {
		w := 1
		if r > 0xFFFF {
			w = 2
		}
		if units+w > n {
			return s[:i]
		}
		units += w
	}
	return s
}

func itoa(n int64) string { return strconv.FormatInt(n, 10) }
