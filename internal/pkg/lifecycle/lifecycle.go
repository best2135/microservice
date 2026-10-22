// Package lifecycle runs a set of long-lived servers and shuts them all down
// gracefully when the context is cancelled or any one of them fails.
package lifecycle

import (
	"context"
	"errors"
	"log/slog"
	"net"
	"net/http"
	"sync"
	"time"

	"google.golang.org/grpc"
)

// Server is anything with a blocking Serve and a graceful Shutdown.
type Server interface {
	Name() string
	// Serve blocks until the server stops. It must return nil after a
	// graceful Shutdown.
	Serve() error
	Shutdown(ctx context.Context) error
}

// Run starts every server and blocks until ctx is done or one server exits.
// It then shuts all servers down, giving them shutdownTimeout to drain.
func Run(ctx context.Context, logger *slog.Logger, shutdownTimeout time.Duration, servers ...Server) error {
	errCh := make(chan error, len(servers))
	for _, s := range servers {
		go func() {
			logger.Info("server starting", slog.String("server", s.Name()))
			if err := s.Serve(); err != nil {
				errCh <- errors.Join(errors.New(s.Name()+" failed"), err)
				return
			}
			errCh <- nil
		}()
	}

	var runErr error
	select {
	case <-ctx.Done():
		logger.Info("shutdown signal received")
	case runErr = <-errCh:
		if runErr != nil {
			logger.Error("server exited", slog.Any("error", runErr))
		}
	}

	shutdownCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), shutdownTimeout)
	defer cancel()

	var (
		wg   sync.WaitGroup
		mu   sync.Mutex
		errs = []error{runErr}
	)
	for _, s := range servers {
		wg.Go(func() {
			if err := s.Shutdown(shutdownCtx); err != nil {
				mu.Lock()
				errs = append(errs, errors.Join(errors.New(s.Name()+" shutdown"), err))
				mu.Unlock()
			}
			logger.Info("server stopped", slog.String("server", s.Name()))
		})
	}
	wg.Wait()
	return errors.Join(errs...)
}

// HTTPServer adapts *http.Server to Server.
type HTTPServer struct {
	Srv *http.Server
}

func (h HTTPServer) Name() string { return "http " + h.Srv.Addr }

func (h HTTPServer) Serve() error {
	if err := h.Srv.ListenAndServe(); !errors.Is(err, http.ErrServerClosed) {
		return err
	}
	return nil
}

func (h HTTPServer) Shutdown(ctx context.Context) error { return h.Srv.Shutdown(ctx) }

// GRPCServer adapts *grpc.Server to Server.
type GRPCServer struct {
	Srv  *grpc.Server
	Addr string
}

func (g GRPCServer) Name() string { return "grpc " + g.Addr }

func (g GRPCServer) Serve() error {
	lis, err := net.Listen("tcp", g.Addr)
	if err != nil {
		return err
	}
	return g.Srv.Serve(lis)
}

// Shutdown drains in-flight RPCs, forcing a stop if ctx expires first.
func (g GRPCServer) Shutdown(ctx context.Context) error {
	done := make(chan struct{})
	go func() {
		g.Srv.GracefulStop()
		close(done)
	}()
	select {
	case <-done:
		return nil
	case <-ctx.Done():
		g.Srv.Stop()
		return ctx.Err()
	}
}
