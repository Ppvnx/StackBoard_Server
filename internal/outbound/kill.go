package outbound

import "regexp"

// The kill guard: an agent session stops only what it started, by the pid it recorded. Never a pid
// list a search produced, never processes picked by name, never every process. On 2026-12-09
// `for p in $(lsof -t -d cwd +D <dir>); do kill $p; done` was meant to stop one test harness. lsof
// ORs its filters unless given -a, so the list was nearly every process on the user's Mac, and the
// loop SIGTERMed them (terminals, the dev server, Chrome, StackBoard) until it killed its own session.

// cmdWord is a command's position: the start, after a separator, or after do/then/exec/xargs/sudo
// (with their flags), with or without a path (/bin/kill). `docker kill` and `tmux kill-session` are
// not it.
const cmdWord = `(?:^|[;&|(\x60\n]|\b(?:do|then|exec)\s|\b(?:xargs|sudo)(?:\s+-\S+)*\s)\s*(?:\S*/)?`

var (
	reKill       = regexp.MustCompile(cmdWord + `kill(?:\s|$)`)
	reKillByName = regexp.MustCompile(cmdWord + `(?:pkill|killall)(?:\s|$)`)
	// -1 as a target, after at least one other word (a leading -1 is SIGHUP): every process you own.
	reKillEvery  = regexp.MustCompile(cmdWord + `kill\s+\S[^;&|\n]*\s-1(?:[\s;&|)]|$)`)
	reProcSearch = regexp.MustCompile(`\b(?:lsof|pgrep|pidof|fuser|ps)\b`)
)

const KillDenyReason = "StackBoard blocks killing processes picked by a search or a name from an agent session: " +
	"`kill` in the same command as lsof/pgrep/ps/pidof/fuser (a loop or `$(…)` over its output, `| xargs kill`), " +
	"`pkill`, `killall`, and `kill -1`. One such loop (lsof ORs its filters without -a) once sent SIGTERM to nearly " +
	"every process on the user's Mac. Stop only what you started: record its pid at launch " +
	"(`cmd & echo $! > pidfile`), then `kill $(cat pidfile)`. If you must find a process, list the candidates in " +
	"one command, read the list, and kill the pids you mean by number in the next. Never the user's own " +
	"dev server or app."

// KillDenyReasonFor is KillDenyReason when cmd kills by search, by name or everything; "" otherwise.
// ponytail: regexes over the raw command, like the rest of this package — a commit message that names
// both `kill` and `ps` at a command position is denied too; split it.
func KillDenyReasonFor(cmd string) string {
	if reKillByName.MatchString(cmd) || reKillEvery.MatchString(cmd) ||
		(reKill.MatchString(cmd) && reProcSearch.MatchString(cmd)) {
		return KillDenyReason
	}
	return ""
}
