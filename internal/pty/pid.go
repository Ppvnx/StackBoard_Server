package pty

// Pid is a live run's PTY leader process (the agent itself, or its launcher), 0 when none: the root a
// Codex Stop walks for the background terminals it left running. On a remote run it is the local ssh.
func (m *Manager) Pid(runID int64) int {
	if s := m.get(runID); s != nil && s.pty != nil {
		return s.pty.Pid()
	}
	return 0
}
