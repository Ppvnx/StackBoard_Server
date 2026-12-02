// Package pwlogin is lib/playwright_login.mjs: one shared browser login for every agent's Playwright
// MCP. Each `playwright` stdio entry gets three env knobs the MCP honours — an isolated in-memory
// profile, seeded from ONE storage-state file, and our init-page hook that merges each session's
// cookies back into that file — so an Okta login done by hand in one agent's window is already in
// place for every agent launched after it.
//
// Env rather than args, so it composes with the entry's own args and the remote path's --config. A
// user who steers the profile themselves is left alone (`isolated` + `userDataDir` is a hard error in
// the MCP). The state file lives beside the database (test-host isolation), 0600, pre-created — the
// MCP fails to open a context on a missing --storage-state path.
package pwlogin

import (
	"os"
	"path/filepath"
	"regexp"

	playwrightassets "github.com/Ppvnx/StackBoard_Server/assets/playwright"
	"github.com/Ppvnx/StackBoard_Server/internal/paths"
)

// userOwned is an arg or env key that says the user is steering the browser profile themselves.
var userOwned = regexp.MustCompile(`^(--(user-data-dir|cdp-endpoint|endpoint|extension|isolated|storage-state|config|init-page)(=|$)|PLAYWRIGHT_MCP_(USER_DATA_DIR|CDP_ENDPOINT|EXTENSION|ISOLATED|STORAGE_STATE|CONFIG|INIT_PAGE)$)`)

// StateFile is the one storage-state file every agent browser seeds from and writes back to.
func StateFile() string { return paths.PlaywrightState() }

// EnvFor is playwrightSharedLoginEnv: the env to add to a `playwright` stdio entry with these args
// and env, or nil when they already steer the profile. initPage is the hook's path; stateFile is
// created (0600, empty state) when missing.
func EnvFor(args []string, env map[string]string, initPage, stateFile string) map[string]string {
	for _, a := range args {
		if userOwned.MatchString(a) {
			return nil
		}
	}
	for k := range env {
		if userOwned.MatchString(k) {
			return nil
		}
	}
	if _, err := os.Stat(stateFile); err != nil {
		_ = os.MkdirAll(filepath.Dir(stateFile), 0o755)
		_ = os.WriteFile(stateFile, []byte("{\"cookies\":[],\"origins\":[]}\n"), 0o600)
	}
	return map[string]string{
		"PLAYWRIGHT_MCP_ISOLATED":      "1",
		"PLAYWRIGHT_MCP_STORAGE_STATE": stateFile,
		"PLAYWRIGHT_MCP_INIT_PAGE":     initPage,
	}
}

// Env is EnvFor with the host's own hook (laid down beside the database, where every host variant
// can write) and state file. What toResolvedMcpServer merges over a `playwright` row's env.
func Env(args []string, env map[string]string) map[string]string {
	hook, err := playwrightassets.Write(filepath.Dir(paths.DB()))
	if err != nil {
		return nil // no hook on disk: the MCP would fail to load it — run without the shared login
	}
	return EnvFor(args, env, hook, StateFile())
}
