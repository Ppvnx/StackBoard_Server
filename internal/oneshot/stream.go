package oneshot

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os/exec"
	"strings"
	"time"

	"github.com/Ppvnx/StackBoard_Server/internal/agents"
	"github.com/Ppvnx/StackBoard_Server/internal/platform"
	"github.com/Ppvnx/StackBoard_Server/internal/pty"
	"github.com/Ppvnx/StackBoard_Server/internal/settings"
)

// AgentEvent is one progress event of a streaming agent turn: a tool it ran, or text it narrated.
type AgentEvent struct {
	Type   string `json:"type"` // "tool" | "text"
	Name   string `json:"name,omitempty"`
	Detail string `json:"detail,omitempty"`
	Text   string `json:"text,omitempty"`
}

// StreamOpts are streamAgent's options.
type StreamOpts struct {
	AgentID string // REQUIRED, as for Opts
	TaskID  int64
	System  string
	Cwd     string
	AddDirs []string // each a --add-dir
	// Launcher defaults to default_launcher (NOT the Judge's); Timeout to 120s.
	Launcher string
	Timeout  time.Duration
	OnEvent  func(AgentEvent)
}

// StreamAgent is streamAgent: a full headless agent turn (`claude -p --output-format stream-json`,
// tools on), forwarding tool-use and narration as they arrive and returning the final `result` text.
// --bare only with an API key (OAuth/Bedrock cannot auth under it); the launcher's env reset rides
// --settings either way. Cancelling ctx kills the child ("aborted").
func (r *Runner) StreamAgent(ctx context.Context, user string, o StreamOpts) (string, error) {
	if o.AgentID == "" {
		return "", errUnnamed
	}
	s, as := r.settings()
	name := o.Launcher
	if name == "" {
		name = as.DefaultLauncher
	}
	l := as.ResolveLauncher(name)
	if !claudeCliEnabled(as, l) { // whatever the launcher, this spawns the `claude` binary
		return "", errors.New(cliOff)
	}
	started := time.Now()
	text, err := r.streamTurn(ctx, user, o, s, l)
	e := entry{AgentID: o.AgentID, TaskID: o.TaskID, StartedAt: started.Unix(),
		DurationMs: time.Since(started).Milliseconds(), Launcher: l.Name, Model: l.Model, OK: err == nil,
		System: o.System, User: user}
	if err != nil {
		e.Reason = err.Error()
	} else {
		e.Text = &text
	}
	r.record(e)
	return text, err
}

func (r *Runner) streamTurn(ctx context.Context, user string, o StreamOpts, s settings.Settings, l agents.EffectiveLauncher) (string, error) {
	if ctx.Err() != nil {
		return "", errors.New("aborted")
	}
	env := pty.LauncherEnv(l, s)
	timeout := o.Timeout
	if timeout == 0 {
		timeout = 120 * time.Second
	}
	args := []string{"-p", user, "--output-format", "stream-json", "--verbose", "--system-prompt", o.System,
		"--no-session-persistence"}
	if key, _ := env.Get("ANTHROPIC_API_KEY"); jsTrim(key) != "" {
		args = append(args, "--bare")
	}
	args = append(args, "--settings", r.settingsEnvArg(l))
	for _, d := range o.AddDirs {
		args = append(args, "--add-dir", d)
	}
	file, argv := pty.BuildLaunch(l.Cmd, args, env)
	procEnv := pty.SpawnProcessEnv(l)
	for _, kv := range env.Pairs() {
		procEnv[kv[0]] = kv[1]
	}

	tctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	cmd := exec.CommandContext(tctx, file, argv...)
	cmd.Env, cmd.Dir = platform.EnvList(procEnv), o.Cwd
	var stderr tailBuf
	cmd.Stderr = &stderr
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return "", fmt.Errorf("spawn error: %v", err)
	}
	if err := cmd.Start(); err != nil {
		return "", fmt.Errorf("spawn error: %v", err)
	}
	result := ""
	sc := bufio.NewScanner(stdout)
	sc.Buffer(make([]byte, 64*1024), 64*1024*1024)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" {
			continue
		}
		var ev struct {
			Type    string  `json:"type"`
			Result  *string `json:"result"`
			Message *struct {
				Content []struct {
					Type  string         `json:"type"`
					Text  string         `json:"text"`
					Name  string         `json:"name"`
					Input map[string]any `json:"input"`
				} `json:"content"`
			} `json:"message"`
		}
		if json.Unmarshal([]byte(line), &ev) != nil {
			continue
		}
		switch {
		case ev.Type == "assistant" && ev.Message != nil:
			for _, b := range ev.Message.Content {
				if o.OnEvent == nil {
					break
				}
				if b.Type == "text" && strings.TrimSpace(b.Text) != "" {
					o.OnEvent(AgentEvent{Type: "text", Text: b.Text})
				} else if b.Type == "tool_use" && b.Name != "" {
					o.OnEvent(AgentEvent{Type: "tool", Name: b.Name, Detail: toolDetail(b.Input)})
				}
			}
		case ev.Type == "result" && ev.Result != nil:
			result = *ev.Result
		}
	}
	_ = cmd.Wait()
	switch {
	case ctx.Err() != nil:
		return "", errors.New("aborted")
	case errors.Is(tctx.Err(), context.DeadlineExceeded):
		return "", fmt.Errorf("agent timed out after %dms", timeout.Milliseconds())
	}
	if text := jsTrim(result); text != "" {
		return text, nil
	}
	if tail := tail16(collapseWS(jsTrim(stderr.String())), 200); tail != "" {
		return "", fmt.Errorf("agent produced no output (%s)", tail)
	}
	return "", errors.New("agent produced no output")
}

// tailBuf keeps the last 500 bytes written (the stderr tail a failure reports).
type tailBuf struct{ b []byte }

func (t *tailBuf) Write(p []byte) (int, error) {
	t.b = append(t.b, p...)
	if len(t.b) > 500 {
		t.b = t.b[len(t.b)-500:]
	}
	return len(p), nil
}

func (t *tailBuf) String() string { return string(t.b) }

// toolDetail is a short, human-readable argument of a tool_use input for the progress log: the first of
// file_path / path / pattern / command / query that is set (??), shown only when it is a string.
func toolDetail(input map[string]any) string {
	for _, k := range []string{"file_path", "path", "pattern", "command", "query"} {
		if v, ok := input[k]; ok && v != nil {
			s, _ := v.(string)
			return head16(collapseWS(s), 80)
		}
	}
	return ""
}
