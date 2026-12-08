package notify

// FCM delivery — lib/fcm.ts + lib/push_delivery.mjs. The native client's device channel.
//
// INERT WITHOUT CREDENTIALS, deliberately: a missing or unreadable service account is not an error,
// Send answers {configured:false, reason} — an honest "nothing was sent", never a fake success — and
// the warning is logged ONCE per process. The file is re-read on every send, so dropping one in takes
// effect without a restart. A dead token (and only a dead token) prunes THAT device row.
//
// The transport is FCM HTTP v1, one request per token (what firebase-admin's sendEachForMulticast
// does), authorised by a service-account JWT exchanged for an access token (cached to expiry).

import (
	"bytes"
	"context"
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"log"
	"net/http"
	"net/url"
	"os"
	"strings"
	"sync"
	"time"
)

// SendResult is FcmSendResult: what the push did, per token.
type SendResult struct {
	Configured bool         `json:"configured"`
	Reason     *string      `json:"reason"`
	Results    []SendDetail `json:"results"`
}

// SendDetail is one device's answer.
type SendDetail struct {
	DeviceID  int64   `json:"device_id"`
	TokenTail string  `json:"token_tail"`
	OK        bool    `json:"ok"`
	Error     *string `json:"error"`
	Pruned    bool    `json:"pruned"`
}

// Device is one fcm_device row.
type Device struct {
	ID        int64
	Token     string
	Platform  string
	Label     *string
	CreatedAt int64
}

func notDelivered(reason string) SendResult {
	return SendResult{Configured: false, Reason: &reason, Results: []SendDetail{}}
}

// deadTokenCodes are the codes that mean THIS TOKEN is dead (the app was uninstalled, the token
// rotated). Deliberately narrow: any other failure is about the send, not the device.
var deadTokenCodes = map[string]bool{
	"messaging/registration-token-not-registered": true,
	"messaging/invalid-registration-token":        true,
}

// tokenTail is the last 12 characters — the token is a capability to push, so no route returns it.
func tokenTail(t string) string {
	if len(t) > 12 {
		return t[len(t)-12:]
	}
	return t
}

// answer is the transport's per-token verdict, positional.
type answer struct {
	ok   bool
	code string
}

// fanOut is push_delivery.mjs fanOutFcm: send to every device, prune exactly the dead tokens. A
// transport that fails outright fails every token and prunes nothing.
func fanOut(devices []Device, send func(tokens []string) ([]answer, error), prune func(Device)) SendResult {
	if len(devices) == 0 {
		r := "no device is registered"
		return SendResult{Configured: true, Reason: &r, Results: []SendDetail{}}
	}
	tokens := make([]string, len(devices))
	for i, d := range devices {
		tokens[i] = d.Token
	}
	answers, err := send(tokens)
	if err != nil {
		answers = make([]answer, len(devices))
		for i := range answers {
			answers[i] = answer{code: err.Error()}
		}
	}
	out := SendResult{Configured: true, Results: []SendDetail{}}
	for i, d := range devices {
		a := answer{code: "messaging/no-response"}
		if i < len(answers) {
			a = answers[i]
		}
		pruned := !a.ok && deadTokenCodes[a.code]
		if pruned {
			prune(d)
		}
		det := SendDetail{DeviceID: d.ID, TokenTail: tokenTail(d.Token), OK: a.ok, Pruned: pruned}
		if !a.ok {
			code := a.code
			if code == "" {
				code = "unknown"
			}
			det.Error = &code
		}
		out.Results = append(out.Results, det)
	}
	return out
}

// ── device tokens ─────────────────────────────────────────────────────────

// RegisterDevice upserts one install's token (FCM's own identity for an install).
func (s *Service) RegisterDevice(ctx context.Context, token string, platform, label *string) (*Device, error) {
	p := "unknown"
	if platform != nil && *platform != "" {
		p = *platform
	}
	if _, err := s.DB.ExecContext(ctx, `INSERT INTO fcm_device (token, platform, label) VALUES (?, ?, ?)
       ON CONFLICT(token) DO UPDATE SET platform = excluded.platform, label = excluded.label`, token, p, label); err != nil {
		return nil, err
	}
	var d Device
	err := s.DB.QueryRowContext(ctx, `SELECT id, token, platform, label, created_at FROM fcm_device WHERE token = ?`, token).
		Scan(&d.ID, &d.Token, &d.Platform, &d.Label, &d.CreatedAt)
	return &d, err
}

// Devices is every registered device, newest first.
func (s *Service) Devices(ctx context.Context) ([]Device, error) {
	rows, err := s.DB.QueryContext(ctx, `SELECT id, token, platform, label, created_at FROM fcm_device ORDER BY created_at DESC, id DESC`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Device
	for rows.Next() {
		var d Device
		if err := rows.Scan(&d.ID, &d.Token, &d.Platform, &d.Label, &d.CreatedAt); err != nil {
			return nil, err
		}
		out = append(out, d)
	}
	return out, rows.Err()
}

// RemoveDevice forgets a device by row id (id != 0) or by its own token; true when a row went.
func (s *Service) RemoveDevice(ctx context.Context, id int64, token string) bool {
	if id != 0 {
		return s.exec(ctx, `DELETE FROM fcm_device WHERE id = ?`, id) > 0
	}
	return s.exec(ctx, `DELETE FROM fcm_device WHERE token = ?`, token) > 0
}

// ── delivery ──────────────────────────────────────────────────────────────

// schedulePush holds the push for push_delay_seconds and sends it only if the owner is Away and the
// row is STILL unread — at the desk the phone never buzzes. Away is read when the window ends, so
// coming back inside it cancels the buzz. Best-effort: a restart inside the window drops it.
func (s *Service) schedulePush(row *Notification, delaySec float64) {
	if delaySec <= 0 {
		if s.view().Away {
			go s.DeliverPush(context.Background(), row)
		}
		return
	}
	time.AfterFunc(time.Duration(delaySec*float64(time.Second)), func() {
		if !s.view().Away {
			return
		}
		var readAt sql.NullInt64
		err := s.DB.QueryRow(`SELECT read_at FROM notification WHERE id = ?`, row.ID).Scan(&readAt)
		if err != nil || readAt.Valid { // gone, or picked up: no buzz
			return
		}
		s.DeliverPush(context.Background(), row)
	})
}

// DeliverPush sends one hub row to every registered device and reports per token.
func (s *Service) DeliverPush(ctx context.Context, n *Notification) SendResult {
	path := s.view().Notifications.FcmServiceAccount
	sa, why := s.push.account(path)
	if sa == nil {
		return notDelivered(why)
	}
	devices, err := s.Devices(ctx)
	if err != nil {
		return notDelivered("the FCM send failed: " + err.Error())
	}
	data := map[string]string{
		"id": fmt.Sprint(n.ID), "title": n.Title, "type": n.Type,
		"taskId": strPtr(n.TaskID), "orchestratorProjectId": strPtr(n.OrchestratorProjectID),
		"actionItemId": strPtr(n.ActionItemID),
	}
	return fanOut(devices, func(tokens []string) ([]answer, error) {
		access, err := s.push.accessToken(ctx, sa)
		if err != nil {
			return nil, err
		}
		out := make([]answer, len(tokens))
		for i, t := range tokens {
			out[i] = sendOne(ctx, sa.ProjectID, access, t, n.Title, data)
		}
		return out, nil
	}, func(d Device) { s.RemoveDevice(ctx, d.ID, "") })
}

func strPtr(p *int64) string {
	if p == nil {
		return ""
	}
	return fmt.Sprint(*p)
}

type serviceAccount struct {
	ProjectID   string `json:"project_id"`
	ClientEmail string `json:"client_email"`
	PrivateKey  string `json:"private_key"`
	TokenURI    string `json:"token_uri"`
	key         *rsa.PrivateKey
}

type fcm struct {
	mu     sync.Mutex
	warned bool
	token  string
	expiry time.Time
	email  string
}

func (f *fcm) warnOnce(msg string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if !f.warned {
		f.warned = true
		log.Print(msg)
	}
}

// account reads the service account fresh; nil + the caller-facing reason when unusable.
func (f *fcm) account(path string) (*serviceAccount, string) {
	b, err := os.ReadFile(path)
	if path == "" || errors.Is(err, os.ErrNotExist) {
		f.warnOnce(fmt.Sprintf("[fcm] not configured — no service account at %s", orUnset(path)))
		return nil, "no Firebase service account at " + path
	}
	var sa serviceAccount
	if err == nil {
		err = json.Unmarshal(b, &sa)
	}
	if err == nil {
		sa.key, err = parseKey(sa.PrivateKey)
	}
	if err == nil && (sa.ProjectID == "" || sa.ClientEmail == "") {
		err = errors.New("project_id or client_email missing")
	}
	if err != nil {
		f.warnOnce(fmt.Sprintf("[fcm] service account at %s is unusable: %v", path, err))
		return nil, fmt.Sprintf("the Firebase service account at %s could not be loaded", path)
	}
	if sa.TokenURI == "" {
		sa.TokenURI = "https://oauth2.googleapis.com/token"
	}
	return &sa, ""
}

func orUnset(p string) string {
	if p == "" {
		return "(unset)"
	}
	return p
}

func parseKey(p string) (*rsa.PrivateKey, error) {
	block, _ := pem.Decode([]byte(p))
	if block == nil {
		return nil, errors.New("private_key is not PEM")
	}
	k, err := x509.ParsePKCS8PrivateKey(block.Bytes)
	if err != nil {
		return x509.ParsePKCS1PrivateKey(block.Bytes)
	}
	rk, ok := k.(*rsa.PrivateKey)
	if !ok {
		return nil, errors.New("private_key is not RSA")
	}
	return rk, nil
}

var httpClient = &http.Client{Timeout: 20 * time.Second}

// accessToken is the OAuth2 JWT-bearer exchange, cached until a minute before expiry.
func (f *fcm) accessToken(ctx context.Context, sa *serviceAccount) (string, error) {
	f.mu.Lock()
	if f.token != "" && f.email == sa.ClientEmail && time.Now().Before(f.expiry) {
		t := f.token
		f.mu.Unlock()
		return t, nil
	}
	f.mu.Unlock()
	now := time.Now().Unix()
	enc := base64.RawURLEncoding
	head := enc.EncodeToString([]byte(`{"alg":"RS256","typ":"JWT"}`))
	claims, _ := json.Marshal(map[string]any{"iss": sa.ClientEmail, "aud": sa.TokenURI, "iat": now, "exp": now + 3600,
		"scope": "https://www.googleapis.com/auth/firebase.messaging"})
	unsigned := head + "." + enc.EncodeToString(claims)
	sum := sha256.Sum256([]byte(unsigned))
	sig, err := rsa.SignPKCS1v15(rand.Reader, sa.key, crypto.SHA256, sum[:])
	if err != nil {
		return "", err
	}
	form := url.Values{"grant_type": {"urn:ietf:params:oauth:grant-type:jwt-bearer"}, "assertion": {unsigned + "." + enc.EncodeToString(sig)}}
	req, _ := http.NewRequestWithContext(ctx, http.MethodPost, sa.TokenURI, strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	res, err := httpClient.Do(req)
	if err != nil {
		return "", err
	}
	defer res.Body.Close()
	var body struct {
		AccessToken string `json:"access_token"`
		ExpiresIn   int64  `json:"expires_in"`
		Error       string `json:"error"`
	}
	if err := json.NewDecoder(res.Body).Decode(&body); err != nil || body.AccessToken == "" {
		return "", fmt.Errorf("app/invalid-credential: token exchange answered %d %s", res.StatusCode, body.Error)
	}
	f.mu.Lock()
	f.token, f.email = body.AccessToken, sa.ClientEmail
	f.expiry = time.Now().Add(time.Duration(body.ExpiresIn-60) * time.Second)
	f.mu.Unlock()
	return body.AccessToken, nil
}

// sendOne posts one v1 message. The alert rides `notification` (data-only would not display on a
// terminated iOS app); the routable fields ride `data`.
func sendOne(ctx context.Context, project, access, token, title string, data map[string]string) answer {
	msg, _ := json.Marshal(map[string]any{"message": map[string]any{
		"token": token, "data": data, "notification": map[string]string{"title": title},
		"android": map[string]string{"priority": "high"},
		"apns":    map[string]any{"payload": map[string]any{"aps": map[string]string{"sound": "default"}}},
	}})
	req, _ := http.NewRequestWithContext(ctx, http.MethodPost,
		"https://fcm.googleapis.com/v1/projects/"+url.PathEscape(project)+"/messages:send", bytes.NewReader(msg))
	req.Header.Set("Authorization", "Bearer "+access)
	req.Header.Set("Content-Type", "application/json")
	res, err := httpClient.Do(req)
	if err != nil {
		return answer{code: "messaging/internal-error"}
	}
	defer res.Body.Close()
	if res.StatusCode/100 == 2 {
		return answer{ok: true}
	}
	var body struct {
		Error struct {
			Status  string `json:"status"`
			Details []struct {
				ErrorCode string `json:"errorCode"`
			} `json:"details"`
		} `json:"error"`
	}
	_ = json.NewDecoder(res.Body).Decode(&body)
	code := body.Error.Status
	for _, d := range body.Error.Details {
		if d.ErrorCode != "" {
			code = d.ErrorCode
		}
	}
	return answer{code: fcmCode(code)}
}

// fcmCode maps a v1 error status to firebase-admin's `messaging/…` code.
func fcmCode(status string) string {
	switch status {
	case "UNREGISTERED", "NOT_FOUND":
		return "messaging/registration-token-not-registered"
	case "INVALID_ARGUMENT":
		return "messaging/invalid-argument"
	case "SENDER_ID_MISMATCH":
		return "messaging/mismatched-credential"
	case "QUOTA_EXCEEDED", "RESOURCE_EXHAUSTED":
		return "messaging/message-rate-exceeded"
	case "UNAVAILABLE":
		return "messaging/server-unavailable"
	case "":
		return "unknown"
	}
	return "messaging/" + strings.ToLower(strings.ReplaceAll(status, "_", "-"))
}
