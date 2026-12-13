package main

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/exec"
	"os/signal"
	"runtime"
	"strings"
	"syscall"
	"testing"
	"time"
)

// A second Ctrl-C during the grace period stops the process at once instead
// of waiting the grace period out. serve runs in a child process, because the
// default handling it restores would kill whichever process gets the signal.
func TestSecondSignalExitsAtOnce(t *testing.T) {
	if os.Getenv("TODO_SERVE_CHILD") == "1" {
		serveChild()
		return
	}
	if runtime.GOOS == "windows" {
		t.Skip("needs Unix signals")
	}
	cmd := exec.Command(os.Args[0], "-test.run=^TestSecondSignalExitsAtOnce$")
	cmd.Env = append(os.Environ(), "TODO_SERVE_CHILD=1")
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	exited := make(chan error, 1)
	lines := make(chan string, 16)
	go func() {
		for sc := bufio.NewScanner(stdout); sc.Scan(); {
			lines <- sc.Text()
		}
		exited <- cmd.Wait()
	}()
	t.Cleanup(func() { cmd.Process.Kill() })
	waitFor := func(want string) string {
		t.Helper()
		timeout := time.After(10 * time.Second)
		for {
			select {
			case line := <-lines:
				if strings.Contains(line, want) {
					return line
				}
			case err := <-exited:
				t.Fatalf("child exited (%v) before printing %q", err, want)
			case <-timeout:
				t.Fatalf("child did not print %q", want)
			}
		}
	}

	addr := strings.TrimPrefix(waitFor("addr "), "addr ")
	go http.Get("http://" + addr + "/") // the child holds this request open
	waitFor("request started")
	cmd.Process.Signal(syscall.SIGINT)
	waitFor(`"shutting down"`) // logged right after serve restores default handling
	cmd.Process.Signal(syscall.SIGINT)

	select {
	case err := <-exited:
		var exit *exec.ExitError
		if !errors.As(err, &exit) || exit.Sys().(syscall.WaitStatus).Signal() != syscall.SIGINT {
			t.Fatalf("child ended with %v, want killed by SIGINT", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("the second SIGINT did not stop the child; it is waiting out the grace period")
	}
}

// serveChild runs serve as run does, with a request that never finishes.
func serveChild() {
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		fmt.Println("listen:", err)
		os.Exit(1)
	}
	httpServer := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Println("request started")
		<-r.Context().Done()
	})}
	fmt.Println("addr " + ln.Addr().String())
	serve(ctx, stop, httpServer, ln, newLogger(os.Stdout, slog.LevelInfo), time.Minute)
	os.Exit(0)
}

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
