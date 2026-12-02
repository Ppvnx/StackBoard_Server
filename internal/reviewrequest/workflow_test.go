package reviewrequest

import (
	"encoding/json"
	"strings"
	"testing"
)

// test/review-workflow.test.mjs, re-expressed.

const wfBody = `{"pr_link": "{pr_link}", "description": "{pr_title}", "team": "Integrations"}`

func list(entries ...map[string]any) json.RawMessage {
	b, _ := json.Marshal(entries)
	return b
}

func wf(url, channel, body string) map[string]any {
	return map[string]any{"url": url, "channel": channel, "body": body}
}

func TestWorkflowForItsOwnChannel(t *testing.T) {
	w := wf("https://hooks.slack.com/triggers/T1/222/abc", "#infra-integrations-pr-reviews", wfBody)
	for _, ch := range []string{"infra-integrations-pr-reviews", "#Infra-Integrations-PR-Reviews"} {
		if got := WorkflowFor(list(w), ch); got == nil || got.URL != w["url"] {
			t.Fatalf("%s: %v", ch, got)
		}
	}
	if WorkflowFor(list(w), "#eng-reviews") != nil || WorkflowFor(nil, "#eng-reviews") != nil || WorkflowFor(list(), "#x") != nil {
		t.Fatal("no entry claims another channel")
	}
	if got := WorkflowFor(list(wf("https://h/1", "", wfBody)), "#eng-reviews"); got == nil {
		t.Fatal("no channel pinned ⇒ every channel")
	}
	if WorkflowFor(list(wf("  ", "", wfBody)), "#eng-reviews") != nil {
		t.Fatal("no url ⇒ parked")
	}
	ops, any := wf("https://h/ops", "#eng-ops-reviews", `{"link":"{pr_link}"}`), wf("https://h/any", "", `{"pr":"{pr_link}"}`)
	if got := WorkflowFor(list(w, ops, any), "#eng-ops-reviews"); got.URL != "https://h/ops" {
		t.Fatal(got)
	}
	if got := WorkflowFor(list(any, ops), "#eng-ops-reviews"); got.URL != "https://h/ops" {
		t.Fatal("a named entry wins over the fallback whatever the order")
	}
	if got := WorkflowFor(list(w, ops, any), "#something-else"); got.URL != "https://h/any" {
		t.Fatal(got)
	}
	if WorkflowFor(list(w, ops), "#something-else") != nil {
		t.Fatal("no fallback ⇒ post a message")
	}
}

func TestWorkflowPayload(t *testing.T) {
	got, err := WorkflowPayload(wfBody, Values{PRLink: "https://github.com/Acme/infra/pull/7", PRTitle: "fix \"quoting\" in a\nmultiline title", Repo: "infra", JiraKey: "ABC-1"})
	if err != nil || string(got) != `{"pr_link":"https://github.com/Acme/infra/pull/7","description":"fix \"quoting\" in a\nmultiline title","team":"Integrations"}` {
		t.Fatalf("%s %v", got, err)
	}
	if got, _ := WorkflowPayload(`{"reference": "{jira_link}"}`, Values{PRLink: "u"}); string(got) != `{"reference":""}` {
		t.Fatal(string(got))
	}
	for _, body := range []string{"{not json", `["pr_link"]`, "", "{}"} {
		if _, err := WorkflowPayload(body, Values{PRLink: "u"}); err == nil || !strings.Contains(err.Error(), "workflow fields") {
			t.Fatalf("%q: %v", body, err)
		}
	}
}
