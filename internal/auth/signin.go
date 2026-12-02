package auth

import (
	"crypto/subtle"
	"encoding/base64"
	"encoding/hex"
	"sync"
	"time"
)

// Emitter is the event bus as sign-in requests need it (internal/bus's Bus satisfies it).
type Emitter interface {
	Emit(name string, payload any)
}

// EventRequestsChanged is emitted with an empty payload whenever the pending list changes; the v2
// events stream maps it to a refetch of resource sign_in_request.
const EventRequestsChanged = "auth.requests_changed"

const (
	signInTTL  = 5 * time.Minute
	maxPending = 5 // anyone on the LAN can ask, so a flood evicts the oldest rather than burying the dialog
)

type signInRequest struct {
	id, secret, name, address string
	createdAt, expires        int64 // ms
	status                    string
	token                     string
}

// PendingSignIn is a request as every client lists it.
type PendingSignIn struct {
	ID        string `json:"id"`
	Name      string `json:"name"`
	Address   string `json:"address"`
	CreatedAt int64  `json:"created_at"`
}

// CreatedSignIn is the requesting device's receipt: only it holds the secret.
type CreatedSignIn struct {
	ID        string `json:"id"`
	Secret    string `json:"secret"`
	ExpiresAt int64  `json:"expires_at"`
}

// SignInPoll is the device's poll answer; Token is present once, on the first poll after approval.
type SignInPoll struct {
	Status string `json:"status"`
	Token  string `json:"token,omitempty"`
}

// SignIns are the in-memory device sign-in requests. Nothing is persisted: a request is a few
// minutes of state, and a host bounce mid-request just means the device asks again.
type SignIns struct {
	tokens *Tokens
	bus    Emitter
	now    func() time.Time

	mu   sync.Mutex
	reqs []*signInRequest // insertion order
}

// NewSignIns approves through tokens and announces changes on bus (nil: announce nothing).
func NewSignIns(tokens *Tokens, bus Emitter) *SignIns {
	return &SignIns{tokens: tokens, bus: bus, now: time.Now}
}

func (s *SignIns) changed() {
	if s.bus != nil {
		s.bus.Emit(EventRequestsChanged, struct{}{})
	}
}

// sweep drops expired requests; reports whether any went. Callers hold mu and announce after unlocking.
func (s *SignIns) sweep() bool {
	now := s.now().UnixMilli()
	kept := s.reqs[:0]
	for _, r := range s.reqs {
		if r.expires > now {
			kept = append(kept, r)
		}
	}
	dropped := len(kept) != len(s.reqs)
	clear(s.reqs[len(kept):])
	s.reqs = kept
	return dropped
}

func (s *SignIns) remove(id string) {
	for i, r := range s.reqs {
		if r.id == id {
			s.reqs = append(s.reqs[:i], s.reqs[i+1:]...)
			return
		}
	}
}

func (s *SignIns) find(id string) *signInRequest {
	for _, r := range s.reqs {
		if r.id == id {
			return r
		}
	}
	return nil
}

// Create files a request from the device at address. One pending request per address: asking again
// replaces the earlier one.
func (s *SignIns) Create(name, address string) CreatedSignIn {
	s.mu.Lock()
	s.sweep()
	for _, r := range append([]*signInRequest{}, s.reqs...) {
		if r.address == address && r.status == "pending" {
			s.remove(r.id)
		}
	}
	var pending []string
	for _, r := range s.reqs {
		if r.status == "pending" {
			pending = append(pending, r.id)
		}
	}
	for ; len(pending) >= maxPending; pending = pending[1:] {
		s.remove(pending[0])
	}
	now := s.now().UnixMilli()
	r := &signInRequest{
		id:        hex.EncodeToString(randomBytes(8)),
		secret:    base64.RawURLEncoding.EncodeToString(randomBytes(24)),
		name:      truncate16(name, 80),
		address:   address,
		createdAt: now,
		expires:   now + signInTTL.Milliseconds(),
		status:    "pending",
	}
	s.reqs = append(s.reqs, r)
	s.mu.Unlock()
	s.changed()
	return CreatedSignIn{r.id, r.secret, r.expires}
}

// Pending lists the requests awaiting an answer.
func (s *SignIns) Pending() []PendingSignIn {
	s.mu.Lock()
	dropped := s.sweep()
	out := []PendingSignIn{}
	for _, r := range s.reqs {
		if r.status == "pending" {
			out = append(out, PendingSignIn{r.id, r.name, r.address, r.createdAt})
		}
	}
	s.mu.Unlock()
	if dropped {
		s.changed()
	}
	return out
}

// Poll is the requesting device's poll. nil = no such request (unknown, expired, already collected)
// or the wrong secret — indistinguishable on purpose. An answered request hands its result over
// exactly once and is gone.
func (s *SignIns) Poll(id, secret string) *SignInPoll {
	s.mu.Lock()
	dropped := s.sweep()
	r := s.find(id)
	var out *SignInPoll
	if r != nil && subtle.ConstantTimeCompare([]byte(r.secret), []byte(secret)) == 1 {
		out = &SignInPoll{Status: r.status}
		if r.status != "pending" {
			s.remove(id)
			out.Token = r.token
		}
	}
	s.mu.Unlock()
	if dropped {
		s.changed()
	}
	return out
}

// Decide approves (minting the device's token, named "<device> (<address>)") or denies a pending
// request. false = no pending request with that id (expired, or another client answered first).
func (s *SignIns) Decide(id string, approve bool) (bool, error) {
	s.mu.Lock()
	dropped := s.sweep()
	r := s.find(id)
	if r == nil || r.status != "pending" {
		s.mu.Unlock()
		if dropped {
			s.changed()
		}
		return false, nil
	}
	if approve {
		t, err := s.tokens.Mint(r.name + " (" + r.address + ")")
		if err != nil {
			s.mu.Unlock()
			return false, err
		}
		r.status, r.token = "approved", t.Token
	} else {
		r.status = "denied"
	}
	// Left for the device to collect, within the same expiry.
	s.mu.Unlock()
	s.changed()
	return true, nil
}
