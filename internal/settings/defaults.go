package settings

import (
	"context"
	_ "embed"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"sync"
	"time"
)

// defaults.json began as the TypeScript host's DEFAULT_SETTINGS, with its five machine-derived leaves
// blanked; Defaults fills them from an Env. That host is retired: the file is edited here now.
//
//go:embed defaults.json
var defaultsJSON []byte

// Env is what DEFAULT_SETTINGS derives from the machine it runs on.
type Env struct {
	Home    string        // parent_dir defaults to <Home>/dev
	User    string        // the OS user — the default branch prefix, sanitised
	Root    string        // the host's root (TS: process.cwd()); the asset scripts live under it
	Python3 func() string // the icon-splitter interpreter, resolved on first use
	FCM     string        // STACKBOARD_FCM, else <Home>/.stackboard/fcm-service-account.json
}

// DefaultEnv reads the Env of this process.
func DefaultEnv() Env {
	home, _ := os.UserHomeDir()
	name := ""
	if u, err := user.Current(); err == nil {
		name = u.Username
	}
	root, _ := os.Getwd()
	return Env{Home: home, User: name, Root: root, Python3: ResolvePython3, FCM: os.Getenv("STACKBOARD_FCM")}
}

var nonAlnum = regexp.MustCompile(`[^a-zA-Z0-9]`)

// Defaults is DEFAULT_SETTINGS for env: a fresh copy, safe to mutate.
func Defaults(env Env) *Obj {
	v, err := Parse(defaultsJSON)
	if err != nil {
		panic("settings: embedded defaults.json: " + err.Error())
	}
	d := v.(*Obj)
	d.Set("parent_dir", filepath.Join(env.Home, "dev"))
	prefix := strings.ToLower(nonAlnum.ReplaceAllString(env.User, ""))
	if prefix == "" {
		prefix = "stackboard"
	}
	d.Set("branch_prefix", prefix)
	python := "python3"
	if env.Python3 != nil {
		python = env.Python3()
	}
	ag := d.Get("asset_gen").(*Obj)
	ag.Set("image_command", filepath.Join(env.Root, "scripts", "imagen.sh"))
	ag.Set("split_command", python+" "+filepath.Join(env.Root, "scripts", "split_icons.py"))
	fcm := env.FCM
	if fcm == "" {
		fcm = filepath.Join(env.Home, ".stackboard", "fcm-service-account.json")
	}
	d.Get("notifications").(*Obj).Set("fcm_service_account", fcm)
	return d
}

// python3Candidates: PATH's interpreter first on every platform; the POSIX fallback is only reached
// when PATH's cannot import the splitter's deps (Homebrew's python3 has no scipy).
func python3Candidates(goos string) [][]string {
	if goos == "windows" {
		return [][]string{{"python"}, {"py", "-3"}}
	}
	return [][]string{{"python3"}, {"/usr/bin/python3"}}
}

var (
	python3Once sync.Once
	python3Cmd  string
)

// ResolvePython3 is the first interpreter that can import what scripts/split_icons.py needs (PATH's
// first, then the system one), else the first candidate so the command still fails loudly. Memoised.
// ponytail: lives here, not in a platform package, because the settings default is its only caller.
func ResolvePython3() string {
	python3Once.Do(func() {
		cands := python3Candidates(runtime.GOOS)
		python3Cmd = strings.Join(cands[0], " ")
		for _, c := range cands {
			ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
			err := exec.CommandContext(ctx, c[0], append(c[1:], "-c", "import PIL, numpy, scipy")...).Run()
			cancel()
			if err == nil {
				python3Cmd = strings.Join(c, " ")
				return
			}
		}
	})
	return python3Cmd
}
