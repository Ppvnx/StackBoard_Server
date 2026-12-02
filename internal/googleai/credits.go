package googleai

// The credit balance the Status gauge shows. AI Studio's billing page lists every credit a billing
// account holds (balance, grant, expiry) in its "GCP Credits" dialog, and no API a caller can use
// answers the same: Cloud Billing has no credits endpoint, and the page's own BatchGetCredits is a
// private API no project outside Google can enable. So StackBoard keeps its own Chrome profile
// (ai-studio-browser beside the database), a person signs it into Google once (SignIn), and every
// usage refresh reads the dialog headless on that session (Credits), as the Colab balance does.

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/Ppvnx/StackBoard_Server/internal/paths"
	"github.com/Ppvnx/StackBoard_Server/internal/ssobrowser"
)

const (
	billingPage = "https://aistudio.google.com/billing?billing="
	signInHint  = "press Sign in on Settings → General → Google AI Studio"
)

func browserDir() string { return filepath.Join(filepath.Dir(paths.DB()), "ai-studio-browser") }

// creditsJS answers the GCP Credits dialog's text, or null until it shows: it clicks the button that
// opens it, and after a sign-in that landed elsewhere on AI Studio it goes back to the billing page.
// ponytail: scrapes the dialog's text; the ceiling is Google redesigning the page.
func creditsJS(page string) string {
	b, _ := json.Marshal(page)
	return `(() => {
  if (location.host !== "aistudio.google.com") return null;
  if (!location.pathname.startsWith("/billing")) { location.replace(` + string(b) + `); return null; }
  const d = document.querySelector("mat-dialog-container");
  if (d && /Eligible \(\d+\)/.test(d.innerText)) return d.innerText;
  document.querySelector("button.view-credits-button")?.click();
  return null;
})()`
}

// SignInResult is aiStudioSignInResult.
type SignInResult struct {
	OK     bool   `json:"ok"`
	Detail string `json:"detail"`
}

// SignIn opens the connected billing account's AI Studio page in StackBoard's AI Studio browser for a
// person to sign in; it answers when the credits show, the window closes, or 3 minutes pass. It holds
// no lock: a headless read meanwhile finds the profile busy and answers the last read.
func (s *Service) SignIn(context.Context) (SignInResult, error) {
	if err := s.assertOn(); err != nil {
		return SignInResult{}, err
	}
	billing := s.connection().BillingAccount
	if !billingRe.MatchString(billing) {
		return SignInResult{Detail: "Connect first: the credits are read off the connected billing account"}, nil
	}
	r := ssobrowser.EvaluateAfterSignIn(ssobrowser.Options{URL: billingPage + billing, ProfileDir: browserDir(),
		Expression: creditsJS(billingPage + billing), Timeout: 3 * time.Minute})
	if r.OK && s.RefreshUsage != nil {
		s.RefreshUsage()
	}
	return SignInResult{OK: r.OK, Detail: r.Detail}, nil
}

// Credits is the GCP Credits dialog's text, read headless on the session SignIn left; "" and no error
// while the extension is off or nothing is connected. One read at a time (two Chromes cannot share a
// profile); a read that finds the sign-in window open answers the last one.
func (s *Service) Credits(context.Context) (string, error) {
	billing := s.connection().BillingAccount
	if !s.Store.Get().ExtensionEnabled("google-ai-studio") || !billingRe.MatchString(billing) {
		return "", nil
	}
	if _, err := os.Stat(browserDir()); err != nil {
		return "", errors.New("not signed in: " + signInHint)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	r := ssobrowser.EvaluateAfterSignIn(ssobrowser.Options{URL: billingPage + billing, ProfileDir: browserDir(),
		Expression: creditsJS(billingPage + billing), Headless: true, Timeout: 30 * time.Second})
	text, _ := r.Value.(string)
	switch {
	case r.OK && text != "":
		s.lastCredits = text
		return text, nil
	case strings.HasPrefix(r.Detail, "a sign-in window is already open"):
		return s.lastCredits, nil
	case strings.HasPrefix(r.Detail, "no sign-in within"):
		return "", errors.New("AI Studio's credits did not show within 30 s; the sign-in may have lapsed: " + signInHint)
	}
	return "", errors.New("the credit read failed: " + r.Detail)
}
