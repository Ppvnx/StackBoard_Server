package usage

import (
	"context"

	"github.com/Ppvnx/StackBoard_Server/internal/settings"
)

// Codex is codexUsageSchema (filled in by codexUsage).
type Codex struct{}

type codexCaches struct{}

func (s *Service) codexUsage(ctx context.Context, st settings.Settings, v view) *Codex { return nil }
