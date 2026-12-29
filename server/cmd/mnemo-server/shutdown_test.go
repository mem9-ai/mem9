package main

import (
	"bytes"
	"context"
	"io"
	"log/slog"
	"net"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/qiffang/mnemos/server/internal/background"
)

func startDrainServer(t *testing.T, handler http.HandlerFunc) (*http.Server, *background.Group, string) {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	group := background.NewGroup()
	server := &http.Server{Handler: trackRequests(group, handler)}
	go func() { _ = server.Serve(listener) }()
	t.Cleanup(func() { _ = server.Close() })
	return server, group, "http://" + listener.Addr().String()
}

func TestDrainFinishesRequestsAndTheWorkTheyStart(t *testing.T) {
	entered, release := make(chan struct{}), make(chan struct{})
	var wrote atomic.Bool
	var group *background.Group
	server, group, url := startDrainServer(t, func(w http.ResponseWriter, _ *http.Request) {
		close(entered)
		<-release
		group.Go("accepted write", func(context.Context) {
			time.Sleep(50 * time.Millisecond)
			wrote.Store(true)
		})
		_, _ = io.WriteString(w, "done")
	})

	answer := make(chan string, 1)
	go func() {
		resp, err := http.Get(url)
		if err != nil {
			answer <- err.Error()
			return
		}
		defer resp.Body.Close()
		body, _ := io.ReadAll(resp.Body)
		answer <- string(body)
	}()
	<-entered
	time.AfterFunc(50*time.Millisecond, func() { close(release) })

	started := time.Now()
	drain(slog.New(slog.DiscardHandler), server, group, 0, 20*time.Second)
	if !wrote.Load() {
		t.Fatal("drain returned before the accepted write was done")
	}
	if got := <-answer; got != "done" {
		t.Fatalf("the running request got %q", got)
	}
	if took := time.Since(started); took > 5*time.Second {
		t.Fatalf("drain waited %v although all work was done", took)
	}
	if _, err := http.Get(url); err == nil {
		t.Fatal("the server still accepts requests")
	}
}

func TestDrainKeepsServingDuringTheDelay(t *testing.T) {
	server, group, url := startDrainServer(t, func(w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, "ok") })
	done := make(chan struct{})
	go func() {
		drain(slog.New(slog.DiscardHandler), server, group, 300*time.Millisecond, 20*time.Second)
		close(done)
	}()
	time.Sleep(50 * time.Millisecond)
	resp, err := http.Get(url)
	if err != nil {
		t.Fatalf("a request during the delay failed: %v", err)
	}
	resp.Body.Close()
	<-done
}

func TestDrainCancelsAndNamesWorkThatDoesNotFinish(t *testing.T) {
	entered := make(chan struct{})
	var released, requestEnded atomic.Bool
	server, group, url := startDrainServer(t, func(_ http.ResponseWriter, r *http.Request) {
		close(entered)
		<-r.Context().Done()
		requestEnded.Store(true)
	})
	group.Go("accepted write", func(ctx context.Context) {
		<-ctx.Done()
		time.Sleep(50 * time.Millisecond) // gives back its reservation
		released.Store(true)
	})
	go func() {
		if resp, err := http.Get(url); err == nil {
			resp.Body.Close()
		}
	}()
	<-entered

	var logs bytes.Buffer
	timeout := shutdownCloseReserve + shutdownCancelGrace + 100*time.Millisecond
	started := time.Now()
	drain(slog.New(slog.NewJSONHandler(&logs, nil)), server, group, 0, timeout)
	if took := time.Since(started); took > timeout-shutdownCloseReserve {
		t.Fatalf("drain took %v and left no time to close", took)
	}
	if !released.Load() || !requestEnded.Load() {
		t.Fatalf("work cleaned up = %v, request ended = %v", released.Load(), requestEnded.Load())
	}
	for _, want := range []string{`"accepted write":1`, `"request":1`} {
		if !strings.Contains(logs.String(), want) {
			t.Fatalf("the log does not name %s: %s", want, logs.String())
		}
	}
}
