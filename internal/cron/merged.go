package cron

import (
	"context"
	"fmt"

	"github.com/Ppvnx/StackBoard_Server/internal/tasks"
	"github.com/Ppvnx/StackBoard_Server/internal/worktrees"
)

// RegisterMerged registers the builtins whose bodies live in packages merged before this one: the
// worktree GC, the prompt-log GC, the stats sampler and the scheduled-message sweep. (Missing-repo
// pruning is a boot step in TS too, never a job — server.New already runs it.)
func RegisterMerged(ts *tasks.Service, wt *worktrees.Service) {
	Register("builtin:worktree-gc", "17 * * * *", func(_ context.Context, log func(string)) error {
		wt.RunGC(log)
		return nil
	})
	Register("builtin:prompt-log-gc", "23 4 * * *", func(ctx context.Context, log func(string)) error {
		return ts.PromptLogGC(ctx, log)
	})
	Register("builtin:concurrency-sample", "* * * * *", func(ctx context.Context, log func(string)) error {
		open, working, err := ts.RecordSample(ctx)
		if err == nil {
			log(fmt.Sprintf("open=%d working=%d", open, working))
		}
		return err
	})
	Register("builtin:scheduled-sweep", "* * * * *", func(ctx context.Context, log func(string)) error {
		return ts.SweepScheduled(ctx, log)
	})
}
