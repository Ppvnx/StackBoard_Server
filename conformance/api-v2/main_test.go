//go:build conformance

// Package apiv2 is the /api/v2 surface, black-box, against one isolated host (conformance.Main).
package apiv2

import (
	"testing"

	"github.com/Ppvnx/StackBoard_Server/conformance"
)

func TestMain(m *testing.M) { conformance.Main(m) }
