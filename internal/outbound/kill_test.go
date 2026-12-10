package outbound

import "testing"

func TestKillDenyReasonFor(t *testing.T) {
	for cmd, deny := range map[string]bool{
		// The 2026-12-09 loop, verbatim but for the dir.
		`for p in $(lsof -t -d cwd +D $S 2>/dev/null | sort -u); do [ "$p" != 58845 ] && kill $p; done`: true,
		`kill $(pgrep -f "next dev")`:                        true,
		`pgrep -f electron | xargs kill`:                     true,
		`pgrep -f electron | xargs -n1 kill -9`:              true,
		`ps aux | grep node | awk '{print $2}' | xargs kill`: true,
		"kill `lsof -ti :3000`":                              true,
		`sudo kill -9 $(pidof Electron)`:                     true,
		`pkill -f "OmniMedia"`:                               true,
		`/usr/bin/killall Electron`:                          true,
		`cd x && killall node`:                               true,
		`kill -9 -1`:                                         true,
		`kill -- -1`:                                         true,
		`kill -s KILL -1`:                                    true,

		// Stopping what you started, by its recorded pid.
		`kill $(cat /tmp/harness.pid)`: false,
		`kill 68754`:                   false,
		`kill -TERM 68754 68756`:       false,
		`kill $!`:                      false,
		`kill -1 68754`:                false, // SIGHUP to one pid
		`kill 68754; ls -1`:            false,
		// Searching alone, and kill as some other tool's verb.
		`pgrep -fl electron`:                           false,
		`lsof -nP -iTCP:3000 -sTCP:LISTEN`:             false,
		`docker ps -q | xargs docker kill`:             false,
		`tmux kill-session -t x; ps aux`:               false,
		`git commit -m "Kill guard: never kill by ps"`: false,
	} {
		if got := KillDenyReasonFor(cmd) != ""; got != deny {
			t.Errorf("KillDenyReasonFor(%q) denied=%v, want %v", cmd, got, deny)
		}
	}
}
