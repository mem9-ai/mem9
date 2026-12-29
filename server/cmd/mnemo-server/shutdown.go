package main

import (
	"context"
	"log/slog"
	"net/http"
	"sync"
	"time"

	"github.com/qiffang/mnemos/server/internal/background"
	"github.com/qiffang/mnemos/server/internal/metering"
)

const (
	// shutdownCloseReserve is kept for closing metering and the databases.
	shutdownCloseReserve = 5 * time.Second
	// shutdownCancelGrace is how long canceled work may take to give back its
	// usage reservation.
	shutdownCancelGrace = 3 * time.Second
)

// trackRequests counts running requests in group. http.Server.Shutdown waits for
// them too, but cannot say whether a canceled one has finished its cleanup.
func trackRequests(group *background.Group, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		defer group.Track("request")()
		next.ServeHTTP(w, r)
	})
}

// drain stops the HTTP server and waits for requests and background work. Close
// nothing that they use before it returns.
//
// It keeps serving for delay, then refuses new connections and waits. What still
// runs shortly before timeout is canceled and logged by name.
func drain(logger *slog.Logger, server *http.Server, group *background.Group, delay, timeout time.Duration) {
	started := time.Now()
	time.Sleep(delay)

	ctx, cancel := context.WithDeadline(context.Background(), started.Add(timeout-shutdownCloseReserve-shutdownCancelGrace))
	defer cancel()
	// Shutdown fails only when ctx ends, and Wait then names the requests.
	_ = server.Shutdown(ctx)
	unfinished := group.Wait(ctx)
	if unfinished == nil {
		logger.Info("all work finished before the shutdown", "duration_ms", time.Since(started).Milliseconds())
		return
	}

	logger.Error("canceling work that did not finish before the shutdown", "unfinished", unfinished, "duration_ms", time.Since(started).Milliseconds())
	group.Cancel()
	_ = server.Close()
	ctx, cancel = context.WithTimeout(context.Background(), shutdownCancelGrace)
	defer cancel()
	if left := group.Wait(ctx); left != nil {
		logger.Error("work ignored its cancellation", "unfinished", left)
	}
}

// closeMetering flushes all writers at the same time, so together they stay within
// shutdownCloseReserve.
func closeMetering(logger *slog.Logger, writers []metering.Writer) {
	ctx, cancel := context.WithTimeout(context.Background(), shutdownCloseReserve-time.Second)
	defer cancel()
	var wg sync.WaitGroup
	for _, writer := range writers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if err := writer.Close(ctx); err != nil {
				logger.Error("metering close error", "err", err)
			}
		}()
	}
	wg.Wait()
}
