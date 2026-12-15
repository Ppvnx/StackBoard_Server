package server

import (
	"context"
	"log"
	"math"
	"slices"
	"strconv"
	"strings"

	"github.com/Ppvnx/StackBoard_Server/internal/agents"
	"github.com/Ppvnx/StackBoard_Server/internal/autostart"
	"github.com/Ppvnx/StackBoard_Server/internal/flows"
	"github.com/Ppvnx/StackBoard_Server/internal/jira"
	"github.com/Ppvnx/StackBoard_Server/internal/judge"
	"github.com/Ppvnx/StackBoard_Server/internal/managerctx"
	"github.com/Ppvnx/StackBoard_Server/internal/tasks"
)

// lib/actions.ts: the builtin flow actions whose bodies compose subsystems ported in different
// packages (start_task is the flow engine's own; start_meeting_copilot is internal/meet's). Each is
// a thin adapter: the logic lives in judge, managerctx, autostart and the task model.

type actionDeps struct {
	Tasks       *tasks.Service
	Context     managerctx.Deps
	AutoStart   *autostart.AutoStart
	SurfaceStop func(taskID int64, reason, source string)
}

func registerFlowActions(d actionDeps) {
	flows.RegisterAction("extract_transcript", func(_ context.Context, in flows.Values, _ map[string]any, _ flows.Step) (bool, flows.Values) {
		harness := in["launcher"]
		if harness != "codex" && harness != "agy" && harness != "pi" && harness != "cursor" && harness != "opencode" {
			harness = ""
		}
		ex, err := judge.ResolveExchange(in["cwd"], judge.Options{Harness: harness, TranscriptPath: in["transcript_path"], RemoteHost: in["remote_host"]})
		if err != nil { // "no transcript" is a determinate result, never a failed step
			return true, flows.Values{"transcript_found": "false", "transcript_user": "", "transcript_assistant": "", "transcript_error": err.Error()}
		}
		return true, flows.Values{"transcript_found": "true", "transcript_user": ex.User, "transcript_assistant": ex.Assistant}
	})

	flows.RegisterAction("judge_inputs", func(_ context.Context, in flows.Values, _ map[string]any, _ flows.Step) (bool, flows.Values) {
		addendum, constraint := judge.DerivedInputs(in["manager_enabled"] == "true", in["has_live_background_task"] == "true")
		return true, flows.Values{"manager_addendum": addendum, "testing_constraint": constraint}
	})

	flows.RegisterAction("build_task_context", func(ctx context.Context, in flows.Values, cfg map[string]any, _ flows.Step) (bool, flows.Values) {
		caps := tasks.ContextCaps{TranscriptTailChars: cfgNum(cfg["transcript_tail_chars"], 6000),
			DescriptionMaxChars: cfgNum(cfg["description_max_chars"], 2000), ScratchpadMaxChars: cfgNum(cfg["scratchpad_max_chars"], 1500)}
		n := managerctx.Notification{Type: in["notification_type"], Title: in["notification_title"]}
		n.ID, _ = strconv.ParseInt(in["notification_id"], 10, 64)
		if id, err := strconv.ParseInt(in["task_id"], 10, 64); err == nil {
			n.TaskID = &id
		}
		sections, err := managerctx.Build(ctx, d.Context, n, caps)
		if err != nil { // degrade to empty sections, never drop the run
			log.Printf("[actions] build_task_context failed for task %s: %v", in["task_id"], err)
			sections = managerctx.Context{}
		}
		out := flows.Values{}
		for _, kv := range sections.Pairs() {
			out[kv[0]] = kv[1]
		}
		return true, out
	})

	flows.RegisterAction("resolve_lane", func(ctx context.Context, in flows.Values, _ map[string]any, _ flows.Step) (bool, flows.Values) {
		return resolveLane(ctx, d, in)
	})

	flows.RegisterAction("wake_task", func(ctx context.Context, in flows.Values, cfg map[string]any, _ flows.Step) (bool, flows.Values) {
		taskID, err := strconv.ParseInt(in["task_id"], 10, 64)
		if err != nil || d.AutoStart == nil {
			return false, flows.Values{"ok": "false"}
		}
		if d.AutoStart.IsAutoStartBusy(taskID) { // at most one auto-start per task per cycle
			log.Printf("[actions] wake_task → task %d: busy, skipping", taskID)
			return false, flows.Values{"ok": "false"}
		}
		reason := in["reason"]
		if reason == "" {
			reason = "flow"
		}
		ok := d.AutoStart.Wake(ctx, autostart.WakeOpts{Rule: autostart.RuleTrigger, TaskID: taskID,
			AutoRestartPty: cfgBool(cfg["auto_restart_pty"], false), Prompt: in["prompt"], Reason: reason,
			InjectOnly: cfgBool(cfg["inject_only"], true), Notify: cfgBool(cfg["notification"], true)})
		return ok, flows.Values{"ok": strconv.FormatBool(ok)}
	})
}

// resolveLane applies the lane the Judge picked: the failure sink (no usable verdict → the user),
// the open-PR override (pending_done with an open tracked PR → in_review) and the in_testing backstop
// (no live background task → the user), then records the verdict and moves the card.
func resolveLane(ctx context.Context, d actionDeps, in flows.Values) (bool, flows.Values) {
	taskID, err := strconv.ParseInt(in["task_id"], 10, 64)
	if err != nil {
		return false, flows.Values{}
	}
	column := strings.TrimSpace(in["column"])
	reasonIn := in["reason"]
	if reasonIn == "" {
		reasonIn = in["fallback_reason"]
	}
	hasLiveBg := in["has_live_background_task"] == "true"
	managerWantsStop := true
	if v, ok := in["manager_enabled"]; ok && v == "false" {
		managerWantsStop = false
	}
	surface := func(reason string) (bool, flows.Values) {
		if d.SurfaceStop != nil {
			d.SurfaceStop(taskID, reason, "judge")
		}
		return true, flows.Values{"final_column": "awaiting_user_action", "hands_to_manager": "false"}
	}
	if column == "" || !slices.Contains(agents.JudgeOutputColumns, column) {
		r := reasonIn
		if r == "" {
			r = "unknown"
		}
		return surface("judge failed: " + r)
	}
	target, why := column, reasonIn
	if column == "pending_done" {
		if open, _ := d.Tasks.HasOpenTrackedPR(ctx, taskID); open {
			target, why = "in_review", reasonIn+" (overridden: open PR tracked)"
		}
	}
	if target == "in_testing" && !hasLiveBg {
		return surface(reasonIn + " (in_testing rejected: no background task)")
	}
	_ = d.Tasks.RecordVerdict(ctx, taskID, target, why, "judge")
	if _, err := d.Tasks.Move(ctx, taskID, target); err != nil {
		log.Printf("[actions] resolve_lane: move task %d → %s: %v", taskID, target, err)
	}
	go jira.OnColumnChange(taskID, target, "")
	return true, flows.Values{"final_column": target,
		"hands_to_manager": strconv.FormatBool(in["manager_can_resolve"] == "true" && managerWantsStop)}
}

// cfgNum is a positive finite number (or numeric string), floored; else fb.
func cfgNum(v any, fb float64) float64 {
	var n float64
	switch x := v.(type) {
	case float64:
		n = x
	case int:
		n = float64(x)
	case string:
		f, err := strconv.ParseFloat(strings.TrimSpace(x), 64)
		if err != nil {
			return fb
		}
		n = f
	default:
		return fb
	}
	if math.IsNaN(n) || math.IsInf(n, 0) || n <= 0 {
		return fb
	}
	return math.Floor(n)
}

func cfgBool(v any, fb bool) bool {
	switch x := v.(type) {
	case bool:
		return x
	case string:
		if x == "true" {
			return true
		}
		if x == "false" {
			return false
		}
	}
	return fb
}
