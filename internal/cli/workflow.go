package cli

import (
	"math"
	"strings"
)

// ask prints q and reads one line; EOF (Ctrl-D, a closed stdin) reads as "" — a clean skip.
func (c *cli) ask(q string) string {
	c.write(q)
	line, err := c.in.ReadString('\n')
	if err != nil && line == "" {
		return ""
	}
	return strings.TrimRight(line, "\r\n")
}

// cmdWorkflow is the guided loop: notification → task → inject.
func (c *cli) cmdWorkflow() {
	notifications, unread := c.fetchNotifications()
	rows := notifications
	if c.on("unread") {
		rows = filter(rows, func(n any) bool { return isNullish(getU(n, "read_at")) })
	}
	rows = sliceN(rows, 20)
	if len(rows) == 0 {
		c.log(c.dim("no notifications to work through"))
		return
	}

	var chosen any
	if c.on("latest") {
		chosen = rows[0]
		c.log(c.dim("picking the latest:"))
		c.log(c.notificationLine(chosen, false))
	} else {
		c.log(c.bold("Notifications (" + jsStr(unread) + " unread):\n"))
		for i, n := range rows {
			c.write(c.cyan(padStart(itoa(i+1), 2)) + ". ")
			c.log(c.notificationLine(n, false))
		}
		pick := strings.TrimSpace(c.ask(c.bold("\nPick a notification [1-" + itoa(len(rows)) + "] (q to quit): ")))
		if pick == "" || strings.ToLower(pick) == "q" {
			return
		}
		idx := jsNumber(pick) - 1
		if idx != math.Trunc(idx) || math.IsNaN(idx) || idx < 0 || idx >= float64(len(rows)) {
			c.log(c.red("invalid selection"))
			return
		}
		chosen = rows[int(idx)]
	}

	taskID := get(chosen, "task_id")
	if !truthy(taskID) {
		c.log(c.dim("\nthis notification has no associated task — nothing to inject into."))
		if strings.ToLower(strings.TrimSpace(c.ask("mark it read? [y/N]: "))) == "y" {
			c.patchNotifications(obj("read_id", get(chosen, "id")))
			c.log(c.green("marked read"))
		}
		return
	}
	tid := jsStr(taskID)

	c.log()
	payload := c.taskPayload(tid)
	c.printTaskSummary(payload)

	// The PR / CI one-liner. (TS wraps it in try/catch, but its api() exits the process on a failed
	// call — so a CI read that fails ends the workflow there, here too.)
	if ci := c.fetchCiStatus(tid); len(ci.prs) > 0 {
		var p, f, q float64
		for _, pr := range ci.prs {
			ch := get(pr, "checks")
			p, f, q = p+num(get(ch, "passed")), f+num(get(ch, "failed")), q+num(get(ch, "pending"))
		}
		plural := "s"
		if len(ci.prs) == 1 {
			plural = ""
		}
		c.log("  " + c.dim("ci:") + "      " + itoa(len(ci.prs)) + " PR" + plural + " · " +
			c.green("✓"+jsStr(p)) + " " + c.red("✗"+jsStr(f)) + " " + c.yellow("⧖"+jsStr(q)))
	}

	// The conversation's tail.
	if run := payload.Get("latestRun"); run != nil {
		if strings.ToLower(strings.TrimSpace(c.ask(c.dim("\nshow recent conversation? [y/N]: ")))) == "y" {
			buf := c.api("GET", "/api/runs/"+jsStr(get(run, "id"))+"/buffer?format=text", nil)
			if text := get(buf, "text"); truthy(text) {
				lines := strings.Split(jsStr(text), "\n")
				if len(lines) > 30 {
					lines = lines[len(lines)-30:]
				}
				c.log(c.dim("\n── last 30 lines ──"))
				c.log(strings.Join(lines, "\n"))
				c.log(c.dim("───────────────────"))
			} else {
				c.log(c.dim("(no live buffer — session not in memory)"))
			}
		}
	}

	if prompt := strings.TrimSpace(c.ask(c.bold("\nInject a prompt (blank to skip): "))); prompt != "" {
		r := c.api("POST", "/api/v2/tasks/"+tid+"/queue", obj("message", prompt))
		c.log(c.green("queued (" + itoa(len(items(get(r, "messages")))) + " pending) — auto-sends when idle"))
	}
	if strings.ToLower(strings.TrimSpace(c.ask("mark notification read? [y/N]: "))) == "y" {
		c.patchNotifications(obj("read_id", get(chosen, "id")))
		c.log(c.green("marked read"))
	}
}
