// Package api is the /api/v2 kit: the ONE error shape every route returns, and the handler wrapper
// routes are built from. It mirrors the TypeScript host's lib/api_v2/index.ts, whose wire format the
// client already decodes: {"error":{"code","message","details"?}} with a fixed code → status map.
package api

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"
)

// Code is one of the only error codes v2 returns.
type Code string

const (
	CodeInvalid      Code = "invalid_request"
	CodeUnauthorized Code = "unauthorized"
	CodeNotFound     Code = "not_found"
	CodeConflict     Code = "conflict"
	CodeInternal     Code = "internal"
)

var status = map[Code]int{
	CodeInvalid:      http.StatusBadRequest,
	CodeUnauthorized: http.StatusUnauthorized,
	CodeNotFound:     http.StatusNotFound,
	CodeConflict:     http.StatusConflict,
	CodeInternal:     http.StatusInternalServerError,
}

// Error is returned by a handler to answer with a specific code. Any other error is a bug: internal.
type Error struct {
	Code    Code
	Message string
	Details any
}

func (e *Error) Error() string { return e.Message }

func NotFound(what string) *Error            { return &Error{CodeNotFound, what + " not found", nil} }
func Invalid(msg string, details any) *Error { return &Error{CodeInvalid, msg, details} }
func Conflict(msg string) *Error             { return &Error{CodeConflict, msg, nil} }
func Unauthorized(msg string) *Error         { return &Error{CodeUnauthorized, msg, nil} }

// WriteError renders any error as the v2 error shape.
func WriteError(w http.ResponseWriter, err error) {
	var e *Error
	if !errors.As(err, &e) {
		e = &Error{CodeInternal, err.Error(), nil}
	}
	body := map[string]any{"code": e.Code, "message": e.Message}
	if e.Details != nil {
		body["details"] = e.Details
	}
	WriteJSON(w, status[e.Code], map[string]any{"error": body})
}

func WriteJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	enc := json.NewEncoder(w)
	enc.SetEscapeHTML(false) // as Response.json: "<", ">" and "&" ship as themselves
	_ = enc.Encode(v)
}

// Handle wraps a handler that returns a value (sent as 200 JSON) or an error (sent as the v2 shape).
func Handle(fn func(r *http.Request) (any, error)) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		v, err := fn(r)
		if err != nil {
			WriteError(w, err)
			return
		}
		WriteJSON(w, http.StatusOK, v)
	}
}

// ReadJSON decodes the request body into dst. An absent body reads as {}, so an all-optional body
// still passes, exactly as the TypeScript kit does. Unknown fields are dropped (zod objects strip them).
func ReadJSON(r *http.Request, dst any) error {
	b, err := io.ReadAll(r.Body)
	if err != nil {
		return Invalid("request body could not be read", nil)
	}
	if strings.TrimSpace(string(b)) == "" {
		b = []byte("{}")
	}
	if err := json.Unmarshal(b, dst); err != nil {
		return Invalid("request body is not valid JSON", nil)
	}
	return nil
}
