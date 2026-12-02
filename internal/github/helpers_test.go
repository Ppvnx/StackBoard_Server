package github

import (
	"testing"

	"github.com/Ppvnx/StackBoard_Server/internal/github/ghtest"
)

// fakeGH points Bin at a ghtest fake for the test and returns its call log.
func fakeGH(t *testing.T, script string) string {
	t.Helper()
	bin, log := ghtest.Fake(t, script)
	old := Bin
	Bin = bin
	t.Cleanup(func() { Bin = old })
	return log
}

func calls(t *testing.T, log string) [][]string { return ghtest.Calls(t, log) }
