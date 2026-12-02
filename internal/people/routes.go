package people

import (
	"context"
	"net/http"

	"github.com/Ppvnx/StackBoard_Server/internal/api"
	"github.com/Ppvnx/StackBoard_Server/internal/cron"
)

// Register mounts GET /api/v2/people. `?refresh=1` is the page's refresh button: it rebuilds the
// view and STARTS a summary pass without waiting for it — a click, so the agent is called directly
// (a run the user started is not a flow). Withdrawn while the Jira extension is off (the extension
// system's route gate).
func Register(mux *http.ServeMux, s *Service) {
	mux.HandleFunc("GET /api/v2/people", api.Handle(func(r *http.Request) (any, error) {
		refresh := r.URL.Query().Get("refresh") == "1"
		v := s.View(r.Context(), refresh)
		if refresh {
			s.Start(false, nil)
			v.Summarizing = true
		}
		return v, nil
	}))
}

// RegisterJobs registers builtin:people-summary: every three hours, through the people_summary flow.
func RegisterJobs(s *Service) {
	cron.Register("builtin:people-summary", "0 */3 * * *", func(_ context.Context, logf func(string)) error {
		<-s.Start(true, logf)
		return nil
	})
}
