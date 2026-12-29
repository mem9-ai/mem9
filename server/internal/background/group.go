// Package background tracks work that outlives the request that started it, so
// that a stopping process can wait for it.
package background

import (
	"context"
	"maps"
	"sync"
)

// Group runs and counts background work. A nil Group runs work without tracking
// it. Unlike with a sync.WaitGroup, Go and Wait may run at the same time, because
// requests can still start work while the process waits.
type Group struct {
	ctx    context.Context
	cancel context.CancelFunc

	mu      sync.Mutex
	running map[string]int
	idle    chan struct{} // closed while nothing runs
}

func NewGroup() *Group {
	ctx, cancel := context.WithCancel(context.Background())
	idle := make(chan struct{})
	close(idle)
	return &Group{ctx: ctx, cancel: cancel, running: map[string]int{}, idle: idle}
}

// Go runs fn in a goroutine. name says what kind of work it is and shows up in
// the log when it does not finish in time. fn gets a context that ends when the
// process can no longer wait.
func (g *Group) Go(name string, fn func(ctx context.Context)) {
	if g == nil {
		go fn(context.Background())
		return
	}
	done := g.Track(name)
	go func() {
		defer done()
		fn(g.ctx)
	}()
}

// Track counts work that runs in the caller's own goroutine. The caller must call
// the returned function once, when the work ends.
func (g *Group) Track(name string) (done func()) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if len(g.running) == 0 {
		g.idle = make(chan struct{})
	}
	g.running[name]++
	return func() { g.done(name) }
}

func (g *Group) done(name string) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.running[name]--; g.running[name] == 0 {
		delete(g.running, name)
	}
	if len(g.running) == 0 {
		close(g.idle)
	}
}

// Wait blocks until nothing runs or ctx ends. It returns how much work of each
// name is still running, or nil when there is none.
func (g *Group) Wait(ctx context.Context) map[string]int {
	for {
		g.mu.Lock()
		if len(g.running) == 0 {
			g.mu.Unlock()
			return nil
		}
		idle := g.idle
		g.mu.Unlock()

		select {
		case <-idle:
		case <-ctx.Done():
			g.mu.Lock()
			defer g.mu.Unlock()
			if len(g.running) == 0 {
				return nil
			}
			return maps.Clone(g.running)
		}
	}
}

// Cancel ends the context of all work, running and future.
func (g *Group) Cancel() { g.cancel() }
