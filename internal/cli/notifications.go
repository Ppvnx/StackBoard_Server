package cli

import (
	"bufio"
	"net/http"
	"strings"
	"time"
)

// ── token — the credential a client on ANOTHER machine needs ──────────────
// The usual way to get one is approving the device's sign-in request from a client already
// connected; this is for a host with no client to approve from.

func (c *cli) cmdToken(sub string, rest []string) {
	switch sub {
	case "", "list", "ls":
		tokens := get(c.api("GET", "/api/v2/auth/tokens", nil), "tokens")
		if c.jsonOut {
			c.printJSON(obj("tokens", tokens))
			return
		}
		if len(items(tokens)) == 0 {
			c.log(c.dim("no tokens — every remote client is locked out"))
			return
		}
		for _, t := range items(tokens) {
			c.log(jsStr(get(t, "id")) + "  " + jsStr(get(t, "name")) + "  " + c.dim(localeString(num(get(t, "created_at")))))
		}
	case "mint", "new":
		name := strings.TrimSpace(strings.Join(rest, " "))
		if name == "" {
			name = "minted by CLI"
		}
		t := c.api("POST", "/api/v2/auth/tokens", obj("name", name))
		if c.jsonOut {
			c.printJSON(t)
			return
		}
		c.log(jsStr(get(t, "token")))
		c.log(c.dim("\n" + jsStr(get(t, "id")) + ` · "` + jsStr(get(t, "name")) + `" — paste it under "Have a token?" on the device. It is not shown again.`))
	case "revoke", "rm":
		if len(rest) == 0 || rest[0] == "" {
			c.fail("usage: stackboard token revoke <id>")
		}
		c.api("DELETE", "/api/v2/auth/tokens/"+encodeURIComponent(rest[0]), nil)
		c.log("revoked " + rest[0])
	default:
		c.fail("unknown token action: " + sub)
	}
}

// ── notifications ─────────────────────────────────────────────────────────

// fromV2Notification: v2 ships epoch ms and snake_case; this file has always printed seconds.
func fromV2Notification(n any) *Obj {
	return obj(
		"id", getU(n, "id"),
		"task_id", getU(n, "task_id"),
		"run_id", getU(n, "run_id"),
		"type", getU(n, "type"),
		"title", getU(n, "title"),
		"created_at", toSecs(getU(n, "created_at")),
		"read_at", toSecs(getU(n, "read_at")),
		"orchestratorProjectId", getU(n, "orchestrator_project_id"),
	)
}

// fetchNotifications is the hub, as {notifications, unread}.
func (c *cli) fetchNotifications() ([]any, any) {
	r := c.api("GET", "/api/v2/notifications", nil)
	var out []any
	for _, n := range items(get(r, "items")) {
		out = append(out, fromV2Notification(n))
	}
	return out, get(r, "unread")
}

// patchNotifications: read-state writes are one PATCH on the collection, one intent per call.
func (c *cli) patchNotifications(intent *Obj) *Obj {
	r := c.api("PATCH", "/api/v2/notifications", intent)
	return obj("ok", true, "unread", get(r, "unread"))
}

func (c *cli) typeColor(t any) func(any) string {
	switch t {
	case "ask_user_question":
		return c.yellow
	case "session_crashed", "ci_failed":
		return c.red
	case "pr_merged":
		return c.green
	case "session_stopped":
		return c.cyan
	case "auto_start":
		return c.magenta
	case "compacted":
		return c.dim
	}
	return jsStr
}

func (c *cli) notificationLine(n any, live bool) string {
	dot := c.dim("○")
	if isNullish(getU(n, "read_at")) {
		dot = c.yellow("●")
	}
	id := c.dim(padEnd("["+jsStr(get(n, "id"))+"]", 6))
	typ := c.typeColor(get(n, "type"))(padEnd(jsStr(getU(n, "type")), 18))
	title := padEnd(truncate(strOr(get(n, "title"), ""), 50), 50)
	task := c.dim("—")
	if truthy(get(n, "task_id")) {
		task = c.dim("task #" + jsStr(get(n, "task_id")))
	}
	when := c.dim(relTime(get(n, "created_at")))
	prefix := ""
	if live {
		prefix = c.green("＋ ")
	}
	return prefix + dot + " " + id + " " + typ + " " + title + " " + task + "  " + when
}

// strOr is String(v ?? def).
func strOr(v any, def string) string {
	if v == nil || v == undefined {
		return def
	}
	return jsStr(v)
}

func (c *cli) cmdNotificationsList() {
	notifications, unread := c.fetchNotifications()
	rows := notifications
	if c.on("unread") {
		rows = filter(rows, func(n any) bool { return isNullish(getU(n, "read_at")) })
	}
	limit := 20.0
	if truthy(c.flag("limit")) {
		limit = jsNumber(c.flag("limit"))
	}
	rows = sliceN(rows, limit)
	if c.jsonOut {
		c.printJSON(obj("notifications", orEmpty(rows), "unread", unread))
		return
	}
	if len(rows) == 0 {
		c.log(c.dim("no notifications"))
		return
	}
	for _, n := range rows {
		c.log(c.notificationLine(n, false))
	}
	c.log(c.dim("\n" + jsStr(unread) + " unread · showing " + itoa(len(rows))))
}

func (c *cli) cmdNotificationsShow(id string) {
	if id == "" {
		c.fail("usage: stackboard notifications show <id>")
	}
	notifications, _ := c.fetchNotifications()
	var n any
	for _, x := range notifications {
		if num(get(x, "id")) == jsNumber(id) {
			n = x
			break
		}
	}
	if n == nil {
		c.fail("notification #" + id + " not found in the recent feed")
	}
	taskID := get(n, "task_id")
	if c.jsonOut {
		var task any
		if truthy(taskID) {
			task = c.taskPayload(jsStr(taskID))
		}
		c.printJSON(obj("notification", n, "task", task))
		return
	}
	c.log(c.notificationLine(n, false))
	c.log(c.dim("  created " + localeString(num(get(n, "created_at"))*1000)))
	if truthy(get(n, "run_id")) {
		c.log(c.dim("  run #" + jsStr(get(n, "run_id"))))
	}
	if truthy(taskID) {
		c.log()
		c.printTaskSummary(c.taskPayload(jsStr(taskID)))
		t := jsStr(taskID)
		c.log(c.dim("\nnext: stackboard task conversation " + t + " · task pr " + t + " · task inject " + t + ` "…"`))
	} else {
		c.log(c.dim("\n(no associated task)"))
	}
}

func (c *cli) cmdNotificationsRead(id string) {
	if c.on("all") {
		r := c.patchNotifications(obj("read_all", true))
		if c.jsonOut {
			c.log(stringify(r, false))
		} else {
			c.log("marked all read (" + jsStr(r.Get("unread")) + " unread)")
		}
		return
	}
	if id == "" {
		c.fail("usage: stackboard notifications read (<id> | --all)")
	}
	r := c.patchNotifications(obj("read_id", jsNumber(id)))
	if c.jsonOut {
		c.log(stringify(r, false))
	} else {
		c.log("marked #" + id + " read (" + jsStr(r.Get("unread")) + " unread)")
	}
}

// cmdNotificationsResurface re-opens a notification taken over (read) but not confidently handled —
// hands it back to the user (unread again, the nag resumes). Use this instead of guessing, then stop.
func (c *cli) cmdNotificationsResurface(id string) {
	if id == "" {
		c.fail("usage: stackboard notifications resurface <id>")
	}
	r := c.patchNotifications(obj("unread_id", jsNumber(id)))
	if c.jsonOut {
		c.log(stringify(r, false))
		return
	}
	c.log(c.yellow("resurfaced") + " #" + id + " — handed back to the user (" + jsStr(r.Get("unread")) + " unread)")
}

// cmdNotificationsWatch follows the legacy event stream (every bus event verbatim) for
// notification.created, reconnecting every 2 s for as long as it runs.
func (c *cli) cmdNotificationsWatch() {
	if c.jsonOut {
		c.log(c.dim("(watch streams newline-delimited JSON)"))
	} else {
		c.log(c.dim("watching " + c.base + " for new notifications — ctrl-c to stop\n"))
	}
	for {
		if err := c.watchOnce(); err != nil {
			c.logErr(c.dim("stream error (" + err.Error() + "); reconnecting in 2s…"))
		} else {
			c.logErr(c.dim("stream closed; reconnecting in 2s…"))
		}
		sleep(2 * time.Second)
	}
}

func (c *cli) watchOnce() error {
	req, err := http.NewRequest("GET", c.base+"/api/events/stream", nil)
	if err != nil {
		return err
	}
	req.Header.Set("accept", "text/event-stream")
	res, err := c.http.Do(req)
	if err != nil {
		return errString("fetch failed")
	}
	defer res.Body.Close()
	if res.StatusCode < 200 || res.StatusCode > 299 {
		return errString("stream " + itoa(res.StatusCode))
	}
	sc := bufio.NewScanner(res.Body)
	sc.Buffer(make([]byte, 64<<10), 16<<20)
	eventType := ""
	for sc.Scan() {
		line := strings.TrimSuffix(sc.Text(), "\r")
		switch {
		case strings.HasPrefix(line, ":"): // heartbeat comment
		case strings.HasPrefix(line, "event:"):
			eventType = strings.TrimSpace(line[6:])
		case strings.HasPrefix(line, "data:"):
			if eventType == "notification.created" {
				n, err := decodeJSON([]byte(strings.TrimSpace(line[5:])))
				if err != nil {
					continue // a malformed frame
				}
				if c.jsonOut {
					c.log(stringify(n, false))
				} else {
					c.log(c.notificationLine(n, true))
				}
			}
		case line == "":
			eventType = ""
		}
	}
	return sc.Err()
}

type errString string

func (e errString) Error() string { return string(e) }

func filter(rows []any, keep func(any) bool) []any {
	var out []any
	for _, r := range rows {
		if keep(r) {
			out = append(out, r)
		}
	}
	return out
}

// orEmpty is a nil slice as [] (JSON.stringify of an empty array).
func orEmpty(a []any) []any {
	if a == nil {
		return []any{}
	}
	return a
}
