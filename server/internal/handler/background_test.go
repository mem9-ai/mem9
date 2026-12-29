package handler

import (
	"context"
	"go/ast"
	"go/parser"
	"go/token"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/qiffang/mnemos/server/internal/background"
	"github.com/qiffang/mnemos/server/internal/service"
)

// A bare go statement starts work that a stopping process does not wait for, so
// the work is lost on every deploy. Use s.background.Go. Only functions that wait
// for their goroutines before they return may be listed here.
func TestHandlersStartBackgroundWorkThroughTheGroup(t *testing.T) {
	joined := map[string]bool{
		"defaultConfidenceRecallSearch": true,
		"ingestMessages":                true,
		"reconcileRoutedChainFacts":     true,
	}
	entries, err := os.ReadDir(".")
	if err != nil {
		t.Fatal(err)
	}
	found := map[string]bool{}
	for _, entry := range entries {
		name := entry.Name()
		if !strings.HasSuffix(name, ".go") || strings.HasSuffix(name, "_test.go") {
			continue
		}
		files := token.NewFileSet()
		file, err := parser.ParseFile(files, name, nil, 0)
		if err != nil {
			t.Fatal(err)
		}
		for _, decl := range file.Decls {
			owner := ""
			if fn, ok := decl.(*ast.FuncDecl); ok {
				owner = fn.Name.Name
			}
			ast.Inspect(decl, func(node ast.Node) bool {
				if stmt, ok := node.(*ast.GoStmt); ok {
					found[owner] = true
					if !joined[owner] {
						t.Errorf("%s: %s starts a goroutine the process does not wait for; use s.background.Go", files.Position(stmt.Pos()), owner)
					}
				}
				return true
			})
		}
	}
	for owner := range joined {
		if !found[owner] {
			t.Errorf("%s starts no goroutine; remove it from the list", owner)
		}
	}
}

func TestAcceptedWriteIsWaitedForAndReleasedWhenCanceled(t *testing.T) {
	for name, cancelIt := range map[string]bool{"finishes": false, "canceled": true} {
		t.Run(name, func(t *testing.T) {
			started, release := make(chan struct{}), make(chan struct{})
			repo := &testMemoryRepo{createHook: func(ctx context.Context) error {
				close(started)
				select {
				case <-release:
					return nil
				case <-ctx.Done():
					return ctx.Err()
				}
			}}
			usage := &captureRuntimeUsageManager{enabled: true}
			group := background.NewGroup()
			srv := newTestServer(repo, &testSessionRepo{}).WithRuntimeUsage(usage).WithBackground(group)

			rr := httptest.NewRecorder()
			srv.createMemory(rr, makeRequest(t, http.MethodPost, "/memories", map[string]any{"content": "remember this"}))
			if rr.Code != http.StatusAccepted {
				t.Fatalf("status = %d: %s", rr.Code, rr.Body)
			}
			<-started
			ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
			defer cancel()
			if left := group.Wait(ctx); left["accepted content write"] != 1 {
				t.Fatalf("running work = %v, want the accepted write", left)
			}

			if cancelIt {
				group.Cancel()
			} else {
				close(release)
			}
			if left := group.Wait(context.Background()); left != nil {
				t.Fatalf("running work = %v", left)
			}
			usage.mu.Lock()
			defer usage.mu.Unlock()
			commits, releases := 1, 0
			if cancelIt {
				commits, releases = 0, 1
			}
			if usage.afterCreateSuccessCalls != commits || usage.afterCreateFailureCalls != releases {
				t.Fatalf("usage commits = %d, releases = %d, want %d and %d", usage.afterCreateSuccessCalls, usage.afterCreateFailureCalls, commits, releases)
			}
		})
	}
}

func TestInterruptedWriteThatChangedNothingIsAFailure(t *testing.T) {
	ended, cancel := context.WithCancel(context.Background())
	cancel()
	changed := &service.IngestResult{MemoriesChanged: 1, Warnings: 2}
	deleted := &service.IngestResult{Changes: []service.MemoryChange{{Type: service.MemoryChangeDelete, MemoryID: "memory-1"}}, Warnings: 1}
	warned := &service.IngestResult{Warnings: 2}
	for name, tt := range map[string]struct {
		ctx    context.Context
		result *service.IngestResult
		want   error
	}{
		"finished":                {context.Background(), warned, nil},
		"interrupted, no change":  {ended, warned, context.Canceled},
		"interrupted, no result":  {ended, nil, context.Canceled},
		"interrupted, has change": {ended, changed, nil},
		"interrupted, has delete": {ended, deleted, nil},
	} {
		if got := interruptedWriteError(tt.ctx, tt.result, nil); got != tt.want {
			t.Errorf("%s: error = %v, want %v", name, got, tt.want)
		}
	}
}
