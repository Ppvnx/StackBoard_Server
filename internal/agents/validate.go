package agents

import (
	"encoding/json"
	"fmt"
	"io"
	"math"
	"net/http"
	"slices"
	"strings"

	"github.com/Ppvnx/StackBoard_Server/internal/api"
)

// A tiny stand-in for the zod body schemas: each checker validates one value, records issues as
// {path, message} (the v2 kit's details shape) and returns the value as zod's parse would OUTPUT it —
// unknown object keys stripped, `.trim()` applied.

type issue struct {
	Path    string `json:"path"`
	Message string `json:"message"`
}

type checker func(v any, path string, is *[]issue) any

func fail(is *[]issue, path, msg string) any {
	*is = append(*is, issue{strings.TrimPrefix(path, "."), msg})
	return nil
}

func jsType(v any) string {
	switch v.(type) {
	case nil:
		return "null"
	case string:
		return "string"
	case float64:
		return "number"
	case bool:
		return "boolean"
	case []any:
		return "array"
	}
	return "object"
}

func expected(is *[]issue, path, want string, v any) any {
	return fail(is, path, fmt.Sprintf("Invalid input: expected %s, received %s", want, jsType(v)))
}

func tString(v any, path string, is *[]issue) any {
	if _, ok := v.(string); !ok {
		return expected(is, path, "string", v)
	}
	return v
}

// tSlug is primitives.slug: a non-empty string (not trimmed).
func tSlug(v any, path string, is *[]issue) any {
	if s, ok := v.(string); !ok {
		return expected(is, path, "string", v)
	} else if s == "" {
		return fail(is, path, "Too small: expected string to have >=1 characters")
	}
	return v
}

// tTrimmed is z.string().trim().min(1).
func tTrimmed(v any, path string, is *[]issue) any {
	s, ok := v.(string)
	if !ok {
		return expected(is, path, "string", v)
	}
	if s = strings.TrimSpace(s); s == "" {
		return fail(is, path, "Too small: expected string to have >=1 characters")
	}
	return s
}

func tBool(v any, path string, is *[]issue) any {
	if _, ok := v.(bool); !ok {
		return expected(is, path, "boolean", v)
	}
	return v
}

func tInt(v any, path string, is *[]issue) any {
	n, ok := v.(float64)
	if !ok {
		return expected(is, path, "number", v)
	}
	if n != math.Trunc(n) || math.Abs(n) > 1<<53-1 {
		return fail(is, path, "Invalid input: expected int, received number")
	}
	return v
}

func tEnum(vals ...string) checker {
	quoted := make([]string, len(vals))
	for i, v := range vals {
		quoted[i] = `"` + v + `"`
	}
	msg := "Invalid option: expected one of " + strings.Join(quoted, "|")
	return func(v any, path string, is *[]issue) any {
		if s, ok := v.(string); !ok || !slices.Contains(vals, s) {
			return fail(is, path, msg)
		}
		return v
	}
}

func tNullable(c checker) checker {
	return func(v any, path string, is *[]issue) any {
		if v == nil {
			return nil
		}
		return c(v, path, is)
	}
}

func tArray(c checker) checker {
	return func(v any, path string, is *[]issue) any {
		arr, ok := v.([]any)
		if !ok {
			return expected(is, path, "array", v)
		}
		out := make([]any, len(arr))
		for i, x := range arr {
			out[i] = c(x, fmt.Sprintf("%s.%d", path, i), is)
		}
		return out
	}
}

func tRecord(c checker) checker {
	return func(v any, path string, is *[]issue) any {
		m, ok := v.(map[string]any)
		if !ok {
			return expected(is, path, "record", v)
		}
		out := map[string]any{}
		for k, x := range m {
			out[k] = c(x, path+"."+k, is)
		}
		return out
	}
}

// field is one key of an object schema; order is the schema's, which is the order issues come in.
type fieldSpec struct {
	key      string
	check    checker
	required bool // every required field here is a string
}

// tObject strips unknown keys.
func tObject(fields ...fieldSpec) checker {
	return func(v any, path string, is *[]issue) any {
		m, ok := v.(map[string]any)
		if !ok {
			return expected(is, path, "object", v)
		}
		out := map[string]any{}
		for _, f := range fields {
			x, present := m[f.key]
			if !present {
				if f.required {
					fail(is, path+"."+f.key, "Invalid input: expected string, received undefined")
				}
				continue
			}
			out[f.key] = f.check(x, path+"."+f.key, is)
		}
		return out
	}
}

func opt(key string, c checker) fieldSpec  { return fieldSpec{key, c, false} }
func must(key string, c checker) fieldSpec { return fieldSpec{key, c, true} }

func agentFields(head ...fieldSpec) checker {
	boolRec := tRecord(tBool)
	return tObject(append(head,
		opt("enabled", tBool),
		opt("mode", tEnum("oneshot", "session")),
		opt("launcher_name", tString),
		opt("launcher_role", tNullable(tEnum("oneshot_easy", "oneshot_medium", "interactive_medium", "interactive_hard"))),
		opt("system_prompt", tString),
		opt("user_template", tString),
		opt("inputs", tArray(tObject(must("key", tSlug), opt("label", tString), opt("required", tBool)))),
		opt("outputs", tArray(tObject(must("key", tSlug), opt("label", tString), opt("type", tEnum("string", "boolean", "enum")),
			opt("enum", tArray(tString)), opt("maxLen", tInt), opt("optional", tBool), opt("default", tString)))),
		opt("max_concurrent", tInt),
		opt("mcp", boolRec),
		opt("tools", tArray(tString)),
		opt("disallowed_tools", tArray(tString)),
		opt("extras", tObject(opt("skills", boolRec), opt("plugins", boolRec))),
		opt("max_tokens", tInt),
		opt("timeout_sec", tInt),
		opt("kickoff_template", tString),
		opt("check_template", tString),
	)...)
}

func launcherFields(name fieldSpec) checker {
	return tObject(name, opt("provider", tTrimmed), opt("cmd", tString), opt("model", tString),
		opt("judge_only", tBool), opt("waterfall", tArray(tString)))
}

var (
	// createAgentBody = agentSchema.omit({builtin}).partial().extend({id: slug, name: trim().min(1)}).
	createAgentBody = agentFields(must("id", tSlug), must("name", tTrimmed))
	// updateAgentBody = agentSchema.omit({id, builtin}).partial().
	updateAgentBody    = agentFields(opt("name", tString))
	createLauncherBody = launcherFields(must("name", tTrimmed))
	updateLauncherBody = launcherFields(opt("name", tTrimmed))
)

// decodeBody reads and validates a JSON body (absent = {}), returning zod's parse output or a 400.
func decodeBody(r *http.Request, c checker) (map[string]any, error) {
	b, err := io.ReadAll(r.Body)
	if err != nil {
		return nil, api.Invalid("request body could not be read", nil)
	}
	if strings.TrimSpace(string(b)) == "" {
		b = []byte("{}")
	}
	var v any
	if err := json.Unmarshal(b, &v); err != nil {
		return nil, api.Invalid("request body is not valid JSON", nil)
	}
	var is []issue
	out := c(v, "", &is)
	if len(is) > 0 {
		return nil, api.Invalid("request body failed validation", is)
	}
	return out.(map[string]any), nil
}
