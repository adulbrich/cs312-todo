package main

import (
	"context"
	"log/slog"
	"net"
	"net/http"
	"strings"
	"testing"
	"time"
)

// A request that outlives the grace period is cut off and the process still
// stops cleanly, instead of exiting 1 with "context deadline exceeded".
func TestServeStopsCleanlyAfterGrace(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	started := make(chan struct{})
	httpServer := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		close(started)
		<-r.Context().Done() // a slow request: waits until the connection is closed
	})}
	ctx, cancel := context.WithCancel(context.Background())
	logs := &syncBuffer{}
	done := make(chan error, 1)
	go func() {
		done <- serve(ctx, cancel, httpServer, ln, newLogger(logs, slog.LevelInfo), 200*time.Millisecond)
	}()
	go http.Get("http://" + ln.Addr().String() + "/")
	<-started

	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("serve = %v, want nil", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("serve did not return after the grace period")
	}
	var warned bool
	for _, line := range logs.lines(t) {
		if line["level"] == "warn" && strings.Contains(line["message"].(string), "grace period") {
			warned = true
		}
	}
	if !warned {
		t.Error("no warning about requests cut off at the grace period")
	}
}
