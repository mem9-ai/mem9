package background

import (
	"context"
	"reflect"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestWaitReturnsWhenWorkIsDone(t *testing.T) {
	g := NewGroup()
	if left := g.Wait(context.Background()); left != nil {
		t.Fatalf("Wait() on an unused group = %v", left)
	}
	release := make(chan struct{})
	var finished atomic.Bool
	g.Go("write", func(context.Context) {
		<-release
		finished.Store(true)
	})
	time.AfterFunc(20*time.Millisecond, func() { close(release) })
	if left := g.Wait(context.Background()); left != nil || !finished.Load() {
		t.Fatalf("Wait() = %v, finished = %v", left, finished.Load())
	}
}

func TestWaitNamesUnfinishedWorkAndCancelEndsIt(t *testing.T) {
	g := NewGroup()
	for range 2 {
		g.Go("write", func(ctx context.Context) { <-ctx.Done() })
	}
	g.Go("stats", func(ctx context.Context) { <-ctx.Done() })

	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	if left := g.Wait(ctx); !reflect.DeepEqual(left, map[string]int{"write": 2, "stats": 1}) {
		t.Fatalf("Wait() = %v", left)
	}
	g.Cancel()
	if left := g.Wait(context.Background()); left != nil {
		t.Fatalf("Wait() after Cancel() = %v", left)
	}
}

// Run with -race. Work may start more work while the process waits.
func TestGoWhileWaiting(t *testing.T) {
	g := NewGroup()
	var done atomic.Int64
	var starters sync.WaitGroup
	for range 8 {
		starters.Add(1)
		go func() {
			defer starters.Done()
			for range 100 {
				g.Go("outer", func(context.Context) {
					g.Go("inner", func(context.Context) { done.Add(1) })
				})
				g.Wait(context.Background())
			}
		}()
	}
	starters.Wait()
	if left := g.Wait(context.Background()); left != nil || done.Load() != 800 {
		t.Fatalf("Wait() = %v after %d of 800", left, done.Load())
	}
}

func TestNilGroupStillRunsWork(t *testing.T) {
	var g *Group
	done := make(chan struct{})
	g.Go("write", func(ctx context.Context) {
		if ctx.Err() == nil {
			close(done)
		}
	})
	<-done
}
