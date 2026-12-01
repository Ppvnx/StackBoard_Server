package supervisor

import (
	"context"
	"net"
	"net/http"
	"os"
	"os/signal"
	"time"
)

// Serve is the worker: it serves h on addr until SIGTERM or Ctrl-C, then shuts down gracefully —
// bounded, because an open SSE stream never goes idle and would otherwise hold the restart until the
// supervisor's SIGKILL.
func Serve(addr string, h http.Handler) error {
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		return err
	}
	srv := &http.Server{Handler: h, ReadHeaderTimeout: 30 * time.Second}
	errc := make(chan error, 1)
	go func() { errc <- srv.Serve(ln) }()
	sig := make(chan os.Signal, 1)
	signal.Notify(sig, quitSignals...)
	defer signal.Stop(sig)
	select {
	case err := <-errc:
		return err
	case <-sig:
	}
	ctx, cancel := context.WithTimeout(context.Background(), shutdownGrace)
	defer cancel()
	if srv.Shutdown(ctx) != nil {
		_ = srv.Close()
	}
	return nil
}
