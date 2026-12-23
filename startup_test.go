package main

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func (a *testApp) tasks() []Task {
	a.t.Helper()
	rec := a.do("GET", "/api/tasks", "")
	wantStatus(a.t, rec, 200)
	var tasks []Task
	if err := json.Unmarshal(rec.Body.Bytes(), &tasks); err != nil {
		a.t.Fatal(err)
	}
	return tasks
}

func wantTasks(t *testing.T, got, want []Task) {
	t.Helper()
	if len(got) != len(want) {
		t.Fatalf("got %d tasks, want %d", len(got), len(want))
	}
	for i := range got {
		if !sameTask(got[i], want[i]) {
			t.Errorf("task %d = %+v, want %+v", i, got[i], want[i])
		}
	}
}

// A pod started with FAULT_DB_DOWN=true and SEED=demo comes up live but not
// ready, and its database is already seeded when the fault is cleared.
func TestStartWithDatabaseFaultStillSeeds(t *testing.T) {
	app := newTestApp(t, func(c *Config) {
		c.Seed = "demo"
		c.Faults.DBDown = true
		c.AllowFaults = true
	})
	wantStatus(t, app.do("GET", "/healthz", ""), 200)
	wantStatus(t, app.do("GET", "/readyz", ""), 503)

	wantStatus(t, app.do("POST", "/faults", `{"db_down":false}`), 200)
	wantStatus(t, app.do("GET", "/readyz", ""), 200)
	wantTasks(t, app.tasks(), demoTasks)
}

// On a database file, tasks outlive the process, and a restart with
// SEED=demo leaves a database that already has tasks alone.
func TestRestartOnDatabaseFileKeepsTasks(t *testing.T) {
	path := filepath.Join(t.TempDir(), "todo.db")
	onFile := func(c *Config) { c.DBPath = path; c.Seed = "demo" }

	app := newTestApp(t, onFile)
	wantStatus(t, app.do("POST", "/api/tasks", `{"title":"survives a restart"}`), 201)
	wantStatus(t, app.do("DELETE", "/api/tasks/1", ""), 204)
	before := app.tasks()
	if err := app.srv.Close(); err != nil {
		t.Fatal(err)
	}
	wantStatus(t, app.do("GET", "/readyz", ""), 503) // Close closed the database

	wantTasks(t, newTestApp(t, onFile).tasks(), before)
}

// SIGTERM during startup cancels the context. NewServer must report that
// instead of serving, and must not leave the database open.
func TestCancelledStartupClosesDatabase(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	path := filepath.Join(t.TempDir(), "todo.db")
	cfg := Config{DBPath: path, Seed: "demo"}

	_, err := NewServer(ctx, cfg, newLogger(io.Discard, slog.LevelInfo), "v2.1.0", "pod-a")
	if err == nil || !strings.Contains(err.Error(), "seed database") {
		t.Fatalf("NewServer with a cancelled context = %v, want a seed database error", err)
	}
	// SQLite removes the -wal file when the last connection closes.
	if _, err := os.Stat(path + "-wal"); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("stat %s-wal = %v, want it gone: the database is still open", path, err)
	}
}
