package toolbox

import "os"

// Windows has no SIGHUP; ending the process is what a hang-up does to the CLI.
func signalHangup(p *os.Process) error { return p.Kill() }
