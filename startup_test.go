package main

import (
	"encoding/json"
	"path/filepath"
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
	tasks := app.tasks()
	if len(tasks) != len(demoTasks) {
		t.Fatalf("got %d tasks after clearing the fault, want %d", len(tasks), len(demoTasks))
	}
	for i, task := range tasks {
		if !sameTask(task, demoTasks[i]) {
			t.Errorf("task %d = %+v, want %+v", i, task, demoTasks[i])
		}
	}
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

	after := newTestApp(t, onFile).tasks()
	if len(after) != len(before) {
		t.Fatalf("got %d tasks after the restart, want %d", len(after), len(before))
	}
	for i, task := range after {
		if !sameTask(task, before[i]) {
			t.Errorf("task %d = %+v, want %+v", i, task, before[i])
		}
	}
}
