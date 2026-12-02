//go:build conformance

// Package conformance_test is the host's black-box tests that sat at the top of conformance/ in JS
// (action-items.test.mjs → action_items_test.go, TestActionItems), against one isolated host.
package conformance_test

import (
	"testing"

	"github.com/Ppvnx/StackBoard_Server/conformance"
)

func TestMain(m *testing.M) { conformance.Main(m) }
