// Package auth is who may talk to this host: the token gate (middleware around EVERYTHING the host
// serves), the token file, the in-memory sign-in requests a device uses to get a token, and the
// /api/v2/auth routes. It mirrors lib/host_auth.mjs, scripts/host-gate.mjs and lib/sign_in_requests.ts.
//
// A request from THIS machine — loopback, or one of its own interface addresses — is the owner and
// needs nothing. Anything else must carry `Authorization: Bearer <token>` naming a token minted here.
package auth

import (
	"bytes"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"sync"
	"time"
	"unicode/utf16"
)

// Token is one stored row of auth-tokens.json. Field order is the file's key order.
type Token struct {
	ID        string `json:"id"`
	Name      string `json:"name"`
	Hash      string `json:"hash"` // sha256 hex of the plaintext; the plaintext is never stored
	CreatedAt int64  `json:"created_at"`
}

// PublicToken is a token as listed: never the value or the hash.
type PublicToken struct {
	ID        string `json:"id"`
	Name      string `json:"name"`
	CreatedAt int64  `json:"created_at"`
}

// MintedToken is the one answer that carries the plaintext.
type MintedToken struct {
	ID        string `json:"id"`
	Name      string `json:"name"`
	CreatedAt int64  `json:"created_at"`
	Token     string `json:"token"`
}

// Tokens is auth-tokens.json (paths.AuthTokens()), byte-compatible with lib/host_auth.mjs. The file
// is re-read whenever its (inode, mtime) changes — the writer may be another process (during the
// strangler the TypeScript host mints too), so nothing is trusted from memory. A missing file is no
// tokens; an unreadable or unparseable one is ALSO no tokens: fail closed, never open.
type Tokens struct {
	path string

	mu     sync.Mutex
	key    string
	tokens []Token
}

func NewTokens(path string) *Tokens { return &Tokens{path: path} }

// read returns the stored rows. Callers hold mu.
func (s *Tokens) read() []Token {
	st, err := os.Stat(s.path)
	if err != nil {
		return nil
	}
	// The inode too: every write is a rename, so a new inode even inside one mtime tick.
	key := fileKey(st)
	if key != s.key {
		var f struct {
			Tokens []Token `json:"tokens"`
		}
		b, err := os.ReadFile(s.path)
		if err != nil || json.Unmarshal(b, &f) != nil {
			f.Tokens = nil // fail closed
		}
		s.key, s.tokens = key, f.Tokens
	}
	return s.tokens
}

// write is JSON.stringify({tokens}, null, 2) + "\n", mode 0600, via <file>.<pid>.tmp + rename.
func (s *Tokens) write(tokens []Token) error {
	if tokens == nil {
		tokens = []Token{}
	}
	var b bytes.Buffer
	enc := json.NewEncoder(&b)
	enc.SetEscapeHTML(false)
	enc.SetIndent("", "  ")
	if err := enc.Encode(map[string]any{"tokens": tokens}); err != nil {
		return err
	}
	tmp := fmt.Sprintf("%s.%d.tmp", s.path, os.Getpid())
	if err := os.WriteFile(tmp, b.Bytes(), 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, s.path)
}

func hashHex(token string) string {
	sum := sha256.Sum256([]byte(token))
	return hex.EncodeToString(sum[:])
}

func randomBytes(n int) []byte {
	b := make([]byte, n)
	_, _ = rand.Read(b) // never fails (crypto/rand panics rather than return short)
	return b
}

// truncate16 is JS String.slice(0, n): n UTF-16 code units.
func truncate16(s string, n int) string {
	if len(s) <= n {
		return s
	}
	u := utf16.Encode([]rune(s))
	if len(u) <= n {
		return s
	}
	return string(utf16.Decode(u[:n]))
}

// len16 is JS String.length.
func len16(s string) int { return len(utf16.Encode([]rune(s))) }

// Mint creates a token. The plaintext is returned ONCE and only its hash is kept.
func (s *Tokens) Mint(name string) (MintedToken, error) {
	if name == "" {
		name = "unnamed"
	}
	token := "sbt_" + base64.RawURLEncoding.EncodeToString(randomBytes(32))
	row := Token{
		ID:        hex.EncodeToString(randomBytes(4)),
		Name:      truncate16(name, 120),
		Hash:      hashHex(token),
		CreatedAt: time.Now().UnixMilli(),
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	all := append(append([]Token{}, s.read()...), row)
	if err := s.write(all); err != nil {
		return MintedToken{}, err
	}
	return MintedToken{row.ID, row.Name, row.CreatedAt, token}, nil
}

// List is every token, never its value.
func (s *Tokens) List() []PublicToken {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := []PublicToken{}
	for _, t := range s.read() {
		out = append(out, PublicToken{t.ID, t.Name, t.CreatedAt})
	}
	return out
}

// Revoke deletes a token; false when no token has that id. The holder is locked out on its next request.
func (s *Tokens) Revoke(id string) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	all := s.read()
	var kept []Token
	for _, t := range all {
		if t.ID != id {
			kept = append(kept, t)
		}
	}
	if len(kept) == len(all) {
		return false, nil
	}
	return true, s.write(kept)
}

// Verify reports whether token is one minted here, comparing sha256 digests in constant time.
func (s *Tokens) Verify(token string) bool {
	if token == "" {
		return false
	}
	want := sha256.Sum256([]byte(token))
	s.mu.Lock()
	defer s.mu.Unlock()
	ok := false
	for _, t := range s.read() {
		if have, err := hex.DecodeString(t.Hash); err == nil && subtle.ConstantTimeCompare(have, want[:]) == 1 {
			ok = true
		}
	}
	return ok
}
