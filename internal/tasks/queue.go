package tasks

import (
	"context"
	"database/sql"
	"errors"
	"slices"

	"github.com/Ppvnx/StackBoard_Server/internal/bus"
	"github.com/Ppvnx/StackBoard_Server/internal/db"
	"github.com/Ppvnx/StackBoard_Server/internal/settings"
)

// ── queued messages ───────────────────────────────────────────────────────
// Messages staged for the agent's next idle, a JSON string array on the task row (NULL when empty) so
// the queue survives restarts. Every write emits task.queue_changed. Each read-modify-write runs in
// one BEGIN IMMEDIATE transaction: two writers can no longer both read the old queue and lose one
// message (TS was safe by its single thread).

// ParseQueuedMessages is parseQueuedMessages: the string entries of a JSON array, else [].
func ParseQueuedMessages(raw *string) []string {
	out := []string{}
	if raw == nil || *raw == "" {
		return out
	}
	v, err := settings.Parse([]byte(*raw))
	if err != nil {
		return out
	}
	arr, _ := v.([]any)
	for _, m := range arr {
		if str, ok := m.(string); ok {
			out = append(out, str)
		}
	}
	return out
}

func readQueue(ctx context.Context, q db.Querier, taskID int64) ([]string, error) {
	var raw *string
	err := q.QueryRowContext(ctx, `SELECT queued_messages FROM task WHERE id = ?`, taskID).Scan(&raw)
	if errors.Is(err, sql.ErrNoRows) {
		return []string{}, nil
	}
	if err != nil {
		return nil, err
	}
	return ParseQueuedMessages(raw), nil
}

// QueuedMessages is getQueuedMessages.
func (s *Service) QueuedMessages(ctx context.Context, taskID int64) ([]string, error) {
	return readQueue(ctx, s.DB, taskID)
}

// editQueue applies fn to the stored queue and writes it back when fn says so, emitting after commit.
func (s *Service) editQueue(ctx context.Context, taskID int64, fn func(cur []string) ([]string, bool)) ([]string, error) {
	var next []string
	write := false
	err := db.WithTx(ctx, s.DB, func(q db.Querier) error {
		cur, err := readQueue(ctx, q, taskID)
		if err != nil {
			return err
		}
		next, write = fn(cur)
		if !write {
			return nil
		}
		var v *string
		if len(next) > 0 {
			str := string(settings.Stringify(strs(next), ""))
			v = &str
		}
		_, err = q.ExecContext(ctx, `UPDATE task SET queued_messages = ? WHERE id = ?`, v, taskID)
		return err
	})
	if err != nil {
		return nil, err
	}
	if write {
		s.invalidate()
		s.emit(bus.TaskQueueChanged, bus.TaskQueueChangedPayload{TaskID: taskID, Messages: next})
	}
	return next, nil
}

// Enqueue is enqueueMessage. The queue is a SET: re-queueing staged text moves it to the end.
func (s *Service) Enqueue(ctx context.Context, taskID int64, message string) ([]string, error) {
	text := jsTrim(message)
	return s.editQueue(ctx, taskID, func(cur []string) ([]string, bool) {
		if text == "" {
			return cur, false
		}
		return append(slices.DeleteFunc(cur, func(m string) bool { return m == text }), text), true
	})
}

// RemoveQueued is removeQueuedMessage: an out-of-range index changes nothing.
func (s *Service) RemoveQueued(ctx context.Context, taskID int64, index int) ([]string, error) {
	return s.editQueue(ctx, taskID, func(cur []string) ([]string, bool) {
		if index < 0 || index >= len(cur) {
			return cur, false
		}
		return slices.Delete(cur, index, index+1), true
	})
}

// ClearQueued is clearQueuedMessages (always writes and emits).
func (s *Service) ClearQueued(ctx context.Context, taskID int64) ([]string, error) {
	return s.editQueue(ctx, taskID, func([]string) ([]string, bool) { return []string{}, true })
}

// PrependQueued is prependQueuedMessages: a failed flush's batch goes back FIRST and wins over
// duplicates enqueued meanwhile.
func (s *Service) PrependQueued(ctx context.Context, taskID int64, messages []string) ([]string, error) {
	return s.editQueue(ctx, taskID, func(cur []string) ([]string, bool) {
		if len(messages) == 0 {
			return cur, false
		}
		rest := slices.DeleteFunc(cur, func(m string) bool { return slices.Contains(messages, m) })
		return append(slices.Clone(messages), rest...), true
	})
}

// ── pastebin ──────────────────────────────────────────────────────────────

// PastebinMaxChars caps the scratchpad (JS string length: UTF-16 units).
const PastebinMaxChars = 100_000

// Pastebin is getPastebin ("" when empty).
func (s *Service) Pastebin(ctx context.Context, taskID int64) (string, error) {
	var raw *string
	err := s.DB.QueryRowContext(ctx, `SELECT pastebin FROM task WHERE id = ?`, taskID).Scan(&raw)
	if errors.Is(err, sql.ErrNoRows) || raw == nil {
		return "", nil
	}
	return *raw, err
}

// SetPastebin is setPastebin: stores at most PastebinMaxChars (NULL when empty), emits
// task.pastebin_changed, and answers what was kept.
func (s *Service) SetPastebin(ctx context.Context, taskID int64, content string) (string, error) {
	stored := sliceUTF16(content, PastebinMaxChars)
	var v *string
	if stored != "" {
		v = &stored
	}
	if _, err := s.exec(ctx, `UPDATE task SET pastebin = ? WHERE id = ?`, v, taskID); err != nil {
		return "", err
	}
	s.invalidate()
	s.emit(bus.TaskPastebinChanged, bus.TaskPastebinChangedPayload{TaskID: taskID, Content: stored})
	return stored, nil
}
