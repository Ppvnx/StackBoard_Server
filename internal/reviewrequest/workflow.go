package reviewrequest

import (
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/Ppvnx/StackBoard_Server/internal/api"
	"github.com/Ppvnx/StackBoard_Server/internal/settings"
)

// lib/review_workflow.mjs: which channel's Ask review fires a Slack WORKFLOW (a webhook trigger)
// instead of posting a message, and the payload its trigger takes. A LIST, one entry per channel —
// each form's trigger declares its own variable names, so the body belongs to the entry.

// Workflow is one settings.slack.review_workflows entry.
type Workflow struct {
	URL, Channel, Body string
}

// jsString is String(v ?? "").
func jsString(v any) string {
	switch x := v.(type) {
	case nil:
		return ""
	case string:
		return x
	case float64, bool:
		return string(settings.Stringify(x, ""))
	}
	return fmt.Sprint(v)
}

// bare strips a leading `#` and case, so `#Eng-Reviews` and `eng-reviews` match.
func bare(c string) string { return strings.ToLower(strings.TrimPrefix(api.JSTrim(c), "#")) }

// WorkflowFor is workflowFor: the entry naming this channel, else the one naming no channel (the
// board-wide fallback), else nil (post a message). A url-less entry is parked, not live.
func WorkflowFor(raw json.RawMessage, channel string) *Workflow {
	var list []any
	_ = json.Unmarshal(raw, &list)
	var live []Workflow
	for _, e := range list {
		m, _ := e.(map[string]any)
		w := Workflow{URL: jsString(m["url"]), Channel: jsString(m["channel"]), Body: jsString(m["body"])}
		if api.JSTrim(w.URL) != "" {
			live = append(live, w)
		}
	}
	for i, w := range live {
		if api.JSTrim(w.Channel) != "" && bare(w.Channel) == bare(channel) {
			return &live[i]
		}
	}
	for i, w := range live {
		if api.JSTrim(w.Channel) == "" {
			return &live[i]
		}
	}
	return nil
}

// Values are the placeholders a workflow body may name.
type Values struct{ PRLink, PRTitle, Repo, JiraKey, JiraLink string }

// WorkflowPayload is workflowPayload: the stored JSON body with its string values filled AFTER the
// parse (a title carrying a quote cannot break the template), RAW — escaping is the workflow's own
// business. Key order kept.
func WorkflowPayload(body string, v Values) ([]byte, error) {
	src := api.JSTrim(body)
	if src == "" {
		src = "{}"
	}
	parsed, err := settings.Parse([]byte(src))
	if err != nil {
		return nil, errors.New("workflow fields are not valid JSON")
	}
	obj, ok := parsed.(*settings.Obj)
	if !ok {
		return nil, errors.New("workflow fields must be a JSON object")
	}
	out := settings.NewObj()
	for _, k := range obj.Keys() {
		val := obj.Get(k)
		if s, ok := val.(string); ok {
			val = fill(s, v)
		}
		out.Set(k, val)
	}
	if out.Len() == 0 {
		return nil, errors.New("workflow fields are empty")
	}
	return settings.Stringify(out, ""), nil
}

func fill(t string, v Values) string {
	for _, p := range [][2]string{{"{pr_link}", v.PRLink}, {"{pr_title}", v.PRTitle}, {"{repo}", v.Repo},
		{"{jira_key}", v.JiraKey}, {"{jira_link}", v.JiraLink}} {
		t = strings.ReplaceAll(t, p[0], p[1])
	}
	return t
}
