package oneshot

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"github.com/Ppvnx/StackBoard_Server/internal/agents"
	"github.com/Ppvnx/StackBoard_Server/internal/platform"
	"github.com/Ppvnx/StackBoard_Server/internal/pty"
)

// The three backends (lib/llm_backends.ts), unexported on purpose: nothing reaches a model except
// through the runners in this package, so every call is logged and named.
//
//   - anthropic-api → POST <ANTHROPIC_BASE_URL>/v1/messages
//   - openai-api    → POST <OPENAI_BASE_URL>/chat/completions
//   - anything else → `claude -p` (Bedrock SigV4 / OAuth)
//
// Each returns the model's raw text, or an error whose message is the row's `reason`.

// retryDelay: a 429 or a cold 5xx re-asked one millisecond later gets the same answer. Each attempt
// still gets its own full timeout, so this only adds to a call that was already failing.
var retryDelay = 500 * time.Millisecond

// cliOff is CLAUDE_CLI_OFF.
const cliOff = "the Claude Code harness is switched off, and this runs `claude -p`"

// fireworksHeadroom: the Fireworks classifier's first attempt keeps reasoning, with this many extra
// tokens to think in (Bifrost rejects Fireworks' hard cap, so the headroom IS the cap).
const fireworksHeadroom = 1024

var httpClient = &http.Client{}

// anthropicUsage is `usage` on a /v1/messages response and on `claude -p`'s json envelope.
type anthropicUsage struct {
	InputTokens              *float64 `json:"input_tokens"`
	CacheCreationInputTokens *float64 `json:"cache_creation_input_tokens"`
	CacheReadInputTokens     *float64 `json:"cache_read_input_tokens"`
	OutputTokens             *float64 `json:"output_tokens"`
}

func num(p *float64) int64 {
	if p == nil {
		return 0
	}
	return int64(*p)
}

func (u *anthropicUsage) usage() *Usage {
	if u == nil {
		return nil
	}
	return &Usage{Input: num(u.InputTokens), CacheWrite: num(u.CacheCreationInputTokens),
		CacheRead: num(u.CacheReadInputTokens), Output: num(u.OutputTokens)}
}

// post makes one attempt with its own timeout: the body, or an error already worded as the row's
// reason ("request timed out after …" / "fetch error: …").
func post(ctx context.Context, url string, headers map[string]string, body []byte, timeout time.Duration) (int, []byte, error) {
	actx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	req, err := http.NewRequestWithContext(actx, http.MethodPost, url, bytes.NewReader(body))
	if err != nil {
		return 0, nil, fmt.Errorf("fetch error: %v", err)
	}
	req.Header.Set("content-type", "application/json")
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	res, err := httpClient.Do(req)
	if err == nil {
		defer res.Body.Close()
		var b []byte
		if b, err = io.ReadAll(res.Body); err == nil {
			return res.StatusCode, b, nil
		}
	}
	if errors.Is(actx.Err(), context.DeadlineExceeded) && ctx.Err() == nil {
		return 0, nil, fmt.Errorf("request timed out after %dms", timeout.Milliseconds())
	}
	return 0, nil, fmt.Errorf("fetch error: %v", err)
}

// apiError is the non-2xx reason; retry reports whether a second attempt could change it (5xx, 429).
func apiError(status int, body []byte) (err error, retry bool) {
	return fmt.Errorf("api error %d: %s", status, head16(jsTrim(string(body)), 200)), status >= 500 || status == 429
}

func sleep(ctx context.Context, d time.Duration) {
	select {
	case <-ctx.Done():
	case <-time.After(d):
	}
}

// callAPI is callViaApi: one POST to an Anthropic-compatible /v1/messages, two attempts.
func callAPI(ctx context.Context, base, apiKey, model, system, user string, timeout time.Duration, maxTokens int) (string, *Usage, error) {
	url := strings.TrimRight(base, "/") + "/v1/messages"
	body, _ := marshal(struct {
		Model     string    `json:"model"`
		MaxTokens int       `json:"max_tokens"`
		System    string    `json:"system"`
		Messages  []message `json:"messages"`
	}{model, maxTokens, system, []message{{"user", user}}})
	headers := map[string]string{"x-api-key": apiKey, "anthropic-version": "2023-06-01"}
	lastErr := errors.New("empty messages response")
	for attempt := 0; attempt < 2; attempt++ {
		if attempt > 0 {
			sleep(ctx, retryDelay)
		}
		status, text, err := post(ctx, url, headers, body, timeout)
		if err != nil {
			lastErr = err
			continue
		}
		if status < 200 || status > 299 {
			var retry bool
			lastErr, retry = apiError(status, text)
			if !retry { // a 4xx other than rate-limit won't change on retry
				return "", nil, lastErr
			}
			continue
		}
		var data struct {
			Content []struct {
				Type string  `json:"type"`
				Text *string `json:"text"`
			} `json:"content"`
			Usage *anthropicUsage `json:"usage"`
		}
		if err := json.Unmarshal(text, &data); err != nil {
			lastErr = fmt.Errorf("fetch error: %v", err)
			continue
		}
		var b strings.Builder
		for _, c := range data.Content {
			if c.Type == "text" && c.Text != nil {
				b.WriteString(*c.Text)
			}
		}
		if raw := jsTrim(b.String()); raw != "" {
			return raw, data.Usage.usage(), nil
		}
	}
	return "", nil, lastErr
}

var (
	reOpenRouter = regexp.MustCompile(`(?i)openrouter\.ai`)
	reMiniMax    = regexp.MustCompile(`(?i)minimax`)
	reFireworks  = regexp.MustCompile(`(?i)fireworks`)
	reFwModel    = regexp.MustCompile(`(?i)^fireworks/`)
	reGemini     = regexp.MustCompile(`(?i)generativelanguage\.googleapis\.com`)
)

type message struct {
	Role    string `json:"role"`
	Content string `json:"content"`
}

type openAIRequest struct {
	Model     string    `json:"model"`
	MaxTokens int       `json:"max_tokens"`
	Messages  []message `json:"messages"`
	Reasoning *struct {
		Enabled bool `json:"enabled"`
	} `json:"reasoning,omitempty"`
	Thinking *struct {
		Type string `json:"type"`
	} `json:"thinking,omitempty"`
	ReasoningEffort string `json:"reasoning_effort,omitempty"`
}

// openAIBody is the /chat/completions request. In classifier mode each provider's reasoning switch is
// gated on that provider — a wrong field 400s on another: OpenRouter reasoning off, MiniMax thinking
// disabled, Gemini reasoning_effort "none", Fireworks "none" only on its fallback attempt. Never add
// response_format beside "none" (the pair ran past the closing brace into hallucinated transcript).
func openAIBody(base, model, system, user string, maxTokens int, classifier, reasoningOff bool) []byte {
	isFireworks := reFireworks.MatchString(base) || reFwModel.MatchString(model)
	req := openAIRequest{Model: model, MaxTokens: maxTokens,
		Messages: []message{{"system", system}, {"user", user}}}
	if classifier {
		if isFireworks && !reasoningOff {
			req.MaxTokens += fireworksHeadroom
		}
		if reOpenRouter.MatchString(base) {
			req.Reasoning = &struct {
				Enabled bool `json:"enabled"`
			}{false}
		}
		if reMiniMax.MatchString(base) {
			req.Thinking = &struct {
				Type string `json:"type"`
			}{"disabled"}
		}
		if (isFireworks && reasoningOff) || reGemini.MatchString(base) {
			req.ReasoningEffort = "none"
		}
	}
	b, _ := marshal(req)
	return b
}

// callOpenAI is callViaOpenAi: one POST to an OpenAI-compatible /chat/completions, two attempts. Usage
// is normalised: OpenAI counts cached tokens INSIDE prompt_tokens, so input = prompt − cached. A
// Fireworks classifier whose reasoning exhausted the budget (finish_reason=length, no content) is
// retried ONCE with reasoning off at the caller's own budget; any other provider's exhausted budget is
// reported as such.
func callOpenAI(ctx context.Context, base, apiKey, model, system, user string, timeout time.Duration, maxTokens int, classifier bool) (string, *Usage, error) {
	url := strings.TrimRight(base, "/") + "/chat/completions"
	isFireworks := reFireworks.MatchString(base) || reFwModel.MatchString(model)
	headers := map[string]string{"authorization": "Bearer " + apiKey}
	reasoningOff := false
	lastErr := errors.New("empty completions response")
	for attempt := 0; attempt < 2; attempt++ {
		if attempt > 0 {
			sleep(ctx, retryDelay)
		}
		status, text, err := post(ctx, url, headers, openAIBody(base, model, system, user, maxTokens, classifier, reasoningOff), timeout)
		if err != nil {
			lastErr = err
			continue
		}
		if status < 200 || status > 299 {
			var retry bool
			lastErr, retry = apiError(status, text)
			if !retry {
				return "", nil, lastErr
			}
			continue
		}
		var data struct {
			Choices []struct {
				Message *struct {
					Content *string `json:"content"`
				} `json:"message"`
				FinishReason string `json:"finish_reason"`
			} `json:"choices"`
			Usage *struct {
				PromptTokens            *float64 `json:"prompt_tokens"`
				CompletionTokens        *float64 `json:"completion_tokens"`
				CompletionTokensDetails *struct {
					ReasoningTokens *float64 `json:"reasoning_tokens"`
				} `json:"completion_tokens_details"`
				PromptTokensDetails *struct {
					CachedTokens *float64 `json:"cached_tokens"`
				} `json:"prompt_tokens_details"`
			} `json:"usage"`
		}
		if err := json.Unmarshal(text, &data); err != nil {
			lastErr = fmt.Errorf("fetch error: %v", err)
			continue
		}
		var content, finish string
		if len(data.Choices) > 0 {
			finish = data.Choices[0].FinishReason
			if m := data.Choices[0].Message; m != nil && m.Content != nil {
				content = *m.Content
			}
		}
		if raw := jsTrim(content); raw != "" {
			var u *Usage
			if du := data.Usage; du != nil {
				var cached int64
				if du.PromptTokensDetails != nil {
					cached = num(du.PromptTokensDetails.CachedTokens)
				}
				u = &Usage{Input: max(0, num(du.PromptTokens)-cached), CacheRead: cached, Output: num(du.CompletionTokens)}
			}
			return raw, u, nil
		}
		if finish == "length" {
			var reasoning int64
			if du := data.Usage; du != nil && du.CompletionTokensDetails != nil {
				reasoning = num(du.CompletionTokensDetails.ReasoningTokens)
			}
			if reasoning != 0 {
				lastErr = fmt.Errorf("no answer within max_tokens=%d (finish_reason=length, %d reasoning tokens)", maxTokens, reasoning)
			} else {
				lastErr = fmt.Errorf("no answer within max_tokens=%d (finish_reason=length)", maxTokens)
			}
			if classifier && isFireworks && !reasoningOff { // thinking again is the same answer; answer without
				reasoningOff = true
				continue
			}
			return "", nil, lastErr
		}
	}
	return "", nil, lastErr
}

// resetEnv is buildResetEnv (lib/hooks.ts): nil unless the launcher opted into reset_local_env;
// otherwise every key of ~/.claude/settings.json's env block, mapped to the launcher's value or "".
// Without it a user-scope env block (a Bedrock flag) hijacks the launcher's auth in `claude -p` too.
// ponytail: a private copy of the hooks package's builder; point at that one once it lands.
func resetEnv(l agents.EffectiveLauncher) [][2]string {
	if !l.ResetLocalEnv {
		return nil
	}
	home, _ := os.UserHomeDir()
	raw, err := os.ReadFile(filepath.Join(home, ".claude", "settings.json"))
	if err != nil {
		return nil
	}
	var parsed struct {
		Env json.RawMessage `json:"env"`
	}
	if json.Unmarshal(raw, &parsed) != nil {
		return nil
	}
	keys := objectKeys(parsed.Env)
	out := make([][2]string, 0, len(keys))
	for _, k := range keys {
		out = append(out, [2]string{k, l.Env[k]})
	}
	return out
}

// objectKeys are a JSON object's keys in document order (nil for anything else).
func objectKeys(raw json.RawMessage) []string {
	dec := json.NewDecoder(bytes.NewReader(raw))
	if t, err := dec.Token(); err != nil || t != json.Delim('{') {
		return nil
	}
	var keys []string
	for dec.More() {
		t, err := dec.Token()
		if err != nil {
			return keys
		}
		k, _ := t.(string)
		keys = append(keys, k)
		var skip json.RawMessage
		if dec.Decode(&skip) != nil {
			return keys
		}
	}
	return keys
}

// settingsEnvArg is `--settings '{"env":{…}}'` — sessionEnvOverrides: the reset env, then Langfuse's,
// then CLAUDE_CODE_EXPERIMENTAL_AGENT_TEAMS="0" LAST (a teammate session escapes the board's PTY).
func (r *Runner) settingsEnvArg(l agents.EffectiveLauncher) string {
	pairs := resetEnv(l)
	if r.LangfuseEnv != nil {
		lf := r.LangfuseEnv()
		for _, k := range sortedKeys(lf) {
			pairs = append(pairs, [2]string{k, lf[k]})
		}
	}
	pairs = append(pairs, [2]string{"CLAUDE_CODE_EXPERIMENTAL_AGENT_TEAMS", "0"})
	var b strings.Builder
	b.WriteString(`{"env":{`)
	seen := map[string]int{}
	var ordered [][2]string
	for _, kv := range pairs { // a later key overrides in place, as an object spread does
		if i, ok := seen[kv[0]]; ok {
			ordered[i][1] = kv[1]
			continue
		}
		seen[kv[0]] = len(ordered)
		ordered = append(ordered, kv)
	}
	for i, kv := range ordered {
		if i > 0 {
			b.WriteByte(',')
		}
		k, _ := marshal(kv[0])
		v, _ := marshal(kv[1])
		b.Write(k)
		b.WriteByte(':')
		b.Write(v)
	}
	b.WriteString(`}}`)
	return b.String()
}

// claudeCliEnabled: the Claude Code harness is on, and so is the launcher's own extension. Every path
// that spawns `claude` asks first.
func claudeCliEnabled(s *agents.Settings, l agents.EffectiveLauncher) bool {
	return s.HarnessEnabled("claude") && s.LauncherEnabled(agents.Launcher{Provider: l.Provider})
}

// cliEnvelope is `claude -p --output-format json`'s envelope.
type cliEnvelope struct {
	Result  *string         `json:"result"`
	IsError bool            `json:"is_error"`
	Usage   *anthropicUsage `json:"usage"`
}

// runCLI runs one `claude -p` with stdin CLOSED at once (otherwise claude waits 3s for piped data — the
// top timeout cause), folding the stderr tail into a failure.
func runCLI(ctx context.Context, file string, args []string, env map[string]string, cwd string, timeout time.Duration) (string, error) {
	cctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	cmd := exec.CommandContext(cctx, file, args...)
	cmd.Env = platform.EnvList(env)
	cmd.Dir = cwd
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr // Stdin nil: /dev/null, EOF immediately
	err := cmd.Run()
	if err != nil && stdout.Len() == 0 {
		base := fmt.Sprintf("subprocess error: %v", err)
		var ee *exec.Error
		if errors.As(err, &ee) {
			return "", fmt.Errorf("spawn error: %v", ee.Err)
		}
		if errors.Is(cctx.Err(), context.DeadlineExceeded) {
			base = fmt.Sprintf("subprocess timed out after %dms", timeout.Milliseconds())
		}
		if tail := tail16(collapseWS(jsTrim(stderr.String())), 200); tail != "" {
			return "", fmt.Errorf("%s (stderr: %s)", base, tail)
		}
		return "", errors.New(base)
	}
	return stdout.String(), nil
}

// parseEnvelope reads claude -p's json envelope into the answer text.
func parseEnvelope(stdout string) (string, *Usage, error) {
	var env cliEnvelope
	if err := json.Unmarshal([]byte(stdout), &env); err != nil {
		return "", nil, fmt.Errorf("non-JSON subprocess output: %s", head16(jsTrim(stdout), 120))
	}
	if env.IsError { // API failures (overloaded, rate limit, auth) carried through verbatim
		res := "unknown"
		if env.Result != nil {
			res = *env.Result
		}
		return "", nil, fmt.Errorf("api error: %s", head16(res, 200))
	}
	var raw string
	if env.Result != nil {
		raw = jsTrim(*env.Result)
	}
	if raw == "" {
		return "", nil, errors.New("empty result in envelope")
	}
	return raw, env.Usage.usage(), nil
}

// callCLI is callViaCli (the agent runner's fallback): `claude -p … --output-format json`, two
// attempts on empty stdout. `--bare` reads ANTHROPIC_API_KEY only, so a Claude SUBSCRIPTION launcher
// (claude-code, no API key, not Bedrock) runs `--safe-mode --tools ""` instead — same context
// stripping, OAuth still works.
func (r *Runner) callCLI(ctx context.Context, s *agents.Settings, l agents.EffectiveLauncher, env *pty.Env, system, user string, timeout time.Duration, cwd string) (string, *Usage, error) {
	if !claudeCliEnabled(s, l) {
		return "", nil, errors.New(cliOff)
	}
	key, _ := env.Get("ANTHROPIC_API_KEY")
	bedrock, _ := env.Get("CLAUDE_CODE_USE_BEDROCK")
	args := []string{"-p", user, "--output-format", "json"}
	if l.Type == "claude-code" && jsTrim(key) == "" && bedrock != "1" {
		args = append(args, "--safe-mode", "--tools", "")
	} else {
		args = append(args, "--bare")
	}
	args = append(args, "--system-prompt", system, "--no-session-persistence", "--settings", r.settingsEnvArg(l))
	file, argv := pty.BuildLaunch(l.Cmd, args, env)
	procEnv := pty.SpawnProcessEnv(l)
	for _, kv := range env.Pairs() {
		procEnv[kv[0]] = kv[1]
	}
	var stdout string
	var err error
	for attempt := 0; attempt < 2; attempt++ { // a fresh process usually dodges a transient stall
		stdout, err = runCLI(ctx, file, argv, procEnv, cwd, timeout)
		if jsTrim(stdout) != "" {
			break
		}
	}
	if jsTrim(stdout) == "" {
		if err == nil {
			err = errors.New("empty subprocess output")
		}
		return "", nil, err
	}
	return parseEnvelope(stdout)
}

// textCLI is lib/llm.ts viaCli (RunText's fallback): ALWAYS `--bare`, one attempt, no cwd.
func (r *Runner) textCLI(ctx context.Context, s *agents.Settings, l agents.EffectiveLauncher, env *pty.Env, system, user string, timeout time.Duration) (string, *Usage, error) {
	if !claudeCliEnabled(s, l) {
		return "", nil, errors.New(cliOff)
	}
	args := []string{"-p", user, "--output-format", "json", "--bare", "--system-prompt", system,
		"--no-session-persistence", "--settings", r.settingsEnvArg(l)}
	file, argv := pty.BuildLaunch(l.Cmd, args, env)
	procEnv := pty.SpawnProcessEnv(l)
	for _, kv := range env.Pairs() {
		procEnv[kv[0]] = kv[1]
	}
	stdout, err := runCLI(ctx, file, argv, procEnv, "", timeout)
	if jsTrim(stdout) == "" {
		if err == nil {
			err = errors.New("empty subprocess output")
		}
		return "", nil, err
	}
	return parseEnvelope(stdout)
}
