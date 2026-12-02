// Package nag is the unread-notification nag loop's server half — lib/notifications.ts
// desiredNagState / getNagState / syncNag and GET /api/v2/nag. The loop itself plays in the CLIENT;
// the host only decides whether it should be playing and broadcasts `nag.state` when that may have
// changed. Two windows hold a still-unread hub silent: the pre-nag start delay (the OLDEST unread row
// must have gone unhandled that long) and the post-read quiet window; a max-duration cap stops a loop
// that has played long enough.
package nag

import (
	"context"
	"database/sql"
	"net/http"
	"sync"
	"time"

	"github.com/Ppvnx/StackBoard_Server/internal/api"
	"github.com/Ppvnx/StackBoard_Server/internal/bus"
	"github.com/Ppvnx/StackBoard_Server/internal/settings"
)

// defaultSound is lib/sounds DEFAULT_SOUND.
const defaultSound = "chime"

// view is the slice of settings.json the nag reads.
type view struct {
	Away          bool `json:"away"`
	Notifications struct {
		NagEnabled        bool     `json:"nag_enabled"`
		NagSound          string   `json:"nag_sound"`
		NagBackgroundOnly bool     `json:"nag_background_only"`
		NagDelaySeconds   float64  `json:"nag_delay_seconds"`
		NagQuietSeconds   float64  `json:"nag_quiet_seconds"`
		NagMaxSeconds     *float64 `json:"nag_max_seconds"`
	} `json:"notifications"`
}

// Service holds the loop's process state (TS: the three globalThis timers/markers).
type Service struct {
	DB       *sql.DB
	Bus      *bus.Bus
	Settings func() settings.Settings

	mu        sync.Mutex
	holdTimer *time.Timer
	maxTimer  *time.Timer
	startedAt int64 // unix seconds the loop started playing; 0 = not playing
}

func (s *Service) view() view {
	var v view
	if s.Settings != nil {
		_ = s.Settings().Decode(&v)
	}
	return v
}

func (s *Service) scalar(q string) *int64 {
	var n sql.NullInt64
	if err := s.DB.QueryRowContext(context.Background(), q).Scan(&n); err != nil || !n.Valid {
		return nil
	}
	return &n.Int64
}

func (s *Service) unread() int64 {
	if n := s.scalar(`SELECT COUNT(*) FROM notification WHERE read_at IS NULL`); n != nil {
		return *n
	}
	return 0
}

// desired is desiredNagState: playing exactly when not Away, nag on, something unread, and both
// windows elapsed. hold > 0 is how much longer a still-unread row is held silent (the later of the two).
func (s *Service) desired(v view) (playing bool, sound string, hold time.Duration) {
	n := v.Notifications
	playing = !v.Away && n.NagEnabled && s.unread() > 0
	if playing {
		now := time.Now().Unix()
		holdMs := 0.0
		if n.NagDelaySeconds > 0 {
			if oldest := s.scalar(`SELECT MIN(created_at) FROM notification WHERE read_at IS NULL`); oldest != nil {
				if rem := (n.NagDelaySeconds - float64(now-*oldest)) * 1000; rem > holdMs {
					holdMs = rem
				}
			}
		}
		if n.NagQuietSeconds > 0 {
			if last := s.scalar(`SELECT MAX(read_at) FROM notification`); last != nil {
				if rem := (n.NagQuietSeconds - float64(now-*last)) * 1000; rem > holdMs {
					holdMs = rem
				}
			}
		}
		if holdMs > 0 {
			playing = false
			hold = time.Duration(holdMs) * time.Millisecond
		}
	}
	sound = n.NagSound
	if sound == "" {
		sound = defaultSound
	}
	return playing, sound, hold
}

// State is getNagState — what GET /api/v2/nag answers and the legacy stream seeds every connection
// with (realtime.Config.NagState).
func (s *Service) State() bus.NagStatePayload {
	v := s.view()
	playing, sound, _ := s.desired(v)
	return bus.NagStatePayload{Playing: playing, Sound: sound, BackgroundOnly: v.Notifications.NagBackgroundOnly}
}

// Sync is syncNag: reconcile and broadcast. Called after every create/read, whenever the setting
// changes, and by its own timer when a hold window runs out.
func (s *Service) Sync() {
	if s == nil || s.DB == nil {
		return
	}
	v := s.view()
	playing, sound, hold := s.desired(v)
	bg := v.Notifications.NagBackgroundOnly

	s.mu.Lock()
	if s.holdTimer != nil { // any earlier hold re-sync is superseded by this call
		s.holdTimer.Stop()
		s.holdTimer = nil
	}
	now := time.Now().Unix()
	if playing && s.startedAt == 0 {
		s.startedAt = now
	}
	if !playing {
		s.startedAt = 0
		if s.maxTimer != nil {
			s.maxTimer.Stop()
			s.maxTimer = nil
		}
	}
	if playing {
		if max := v.Notifications.NagMaxSeconds; max != nil && *max > 0 && s.startedAt != 0 {
			if s.maxTimer != nil {
				s.maxTimer.Stop()
			}
			rem := time.Duration((*max-float64(now-s.startedAt))*1000) * time.Millisecond
			if rem < 0 {
				rem = 0
			}
			s.maxTimer = time.AfterFunc(rem, func() {
				s.mu.Lock()
				s.maxTimer, s.startedAt = nil, 0
				s.mu.Unlock()
				s.emit(bus.NagStatePayload{Playing: false, Sound: sound, BackgroundOnly: bg})
			})
		}
	}
	if hold > 0 {
		s.holdTimer = time.AfterFunc(hold, s.Sync)
	}
	s.mu.Unlock()
	s.emit(bus.NagStatePayload{Playing: playing, Sound: sound, BackgroundOnly: bg})
}

func (s *Service) emit(p bus.NagStatePayload) {
	b := s.Bus
	if b == nil {
		b = bus.Default
	}
	b.Emit(bus.NagState, p)
}

// SettingsPatched is the PATCH /api/v2/settings side effect (settings.RouteOptions.OnPatched): a
// body naming `notifications` or `away` re-syncs the loop (toggling Away on stops one playing).
func (s *Service) SettingsPatched(_ settings.Settings, _, body *settings.Obj) {
	if body != nil && (body.Has("notifications") || body.Has("away")) {
		s.Sync()
	}
}

// Register serves GET /api/v2/nag: nag.state is not replayed on connect, so a client that attaches
// mid-nag reads it here.
func Register(mux *http.ServeMux, s *Service) {
	mux.HandleFunc("GET /api/v2/nag", api.Handle(func(*http.Request) (any, error) {
		st := s.State()
		return map[string]any{"playing": st.Playing, "sound": st.Sound, "background_only": st.BackgroundOnly}, nil
	}))
}
