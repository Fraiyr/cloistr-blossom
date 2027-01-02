package gin

import (
	"context"
	"net"
	"net/http"
	"time"

	"go.uber.org/zap"
)

// NewHTTPServer returns the API's HTTP server with timeouts, so a slow or
// stalled client cannot hold a connection forever. The read and write limits
// are long because uploads (100 MB) and batch archives (500 MB) can take
// minutes on a slow link; the WebSocket handler clears its deadlines after
// the upgrade, since a notification feed is meant to stay open.
//
// net/http's own complaints name the caller's address, so they go through log.
func NewHTTPServer(addr string, handler http.Handler, log *zap.Logger) *http.Server {
	complaints, _ := zap.NewStdLogAt(log, zap.WarnLevel) // fails only for an unknown level
	return &http.Server{
		ErrorLog:          complaints,
		Addr:              addr,
		Handler:           handler,
		ReadHeaderTimeout: 10 * time.Second,
		ReadTimeout:       maxRequestRead,
		WriteTimeout:      30 * time.Minute,
		IdleTimeout:       2 * time.Minute,
	}
}

// maxRequestRead is how long reading one whole request may take.
const maxRequestRead = 30 * time.Minute

// shutdownGrace is how long running requests get to finish once the process is
// told to stop. The pod's termination grace period must cover it plus the
// preStop pause before it (cloistr-config: 30 s + 25 s, within 75 s).
const shutdownGrace = 25 * time.Second

// ServeUntil serves on ln until ctx ends, then stops accepting connections and
// waits up to grace for running requests. Without it every deploy cuts uploads
// off midway.
func ServeUntil(ctx context.Context, srv *http.Server, ln net.Listener, grace time.Duration) error {
	stopped := make(chan error, 1)
	go func() { stopped <- srv.Serve(ln) }()
	select {
	case err := <-stopped:
		return err
	case <-ctx.Done():
	}
	graceCtx, cancel := context.WithTimeout(context.Background(), grace)
	defer cancel()
	return srv.Shutdown(graceCtx)
}

// ListenAndServeUntil listens on srv.Addr and serves until ctx ends.
func ListenAndServeUntil(ctx context.Context, srv *http.Server) error {
	ln, err := net.Listen("tcp", srv.Addr)
	if err != nil {
		return err
	}
	return ServeUntil(ctx, srv, ln, shutdownGrace)
}
