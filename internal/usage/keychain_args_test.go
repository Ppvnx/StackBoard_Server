package usage

import (
	"os/user"
	"testing"
)

// An SSO login gives GUI apps USER=<email alias>; the keychain item is under the short name.
func TestKeychainLoginArgsIgnoresUSER(t *testing.T) {
	t.Setenv("USER", "someone@example.com")
	cu, err := user.Current()
	if err != nil {
		t.Skip(err)
	}
	if got := KeychainLoginArgs()[2]; got != cu.Username {
		t.Fatalf("account = %q, want %q", got, cu.Username)
	}
}
