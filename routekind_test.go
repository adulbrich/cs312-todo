package main

import (
	"fmt"
	"log/slog"
	"strings"
	"testing"
)

// At the default log level nothing may name /faults, including a request with
// a method it does not accept.
func TestWrongMethodOnFaultsStaysOutOfInfoLogs(t *testing.T) {
	app := newTestApp(t, func(c *Config) { c.AllowFaults = true })
	rec := app.do("PUT", "/faults", "")

	// The answer is the one ServeMux gives for any other wrong method.
	wantStatus(t, rec, 405)
	if got := rec.Header().Get("Allow"); got != "GET, HEAD, POST" {
		t.Errorf("Allow = %q, want %q", got, "GET, HEAD, POST")
	}
	if got := rec.Body.String(); got != "Method Not Allowed\n" {
		t.Errorf("body = %q", got)
	}
	if lines := app.logs.lines(t); len(lines) != 0 {
		t.Errorf("PUT /faults logged above debug: %v", lines)
	}
}

func TestFaultsIsAnOrdinary404WhenOff(t *testing.T) {
	app := newTestApp(t, nil)
	wantStatus(t, app.do("PUT", "/faults", ""), 404)
	lines := app.logs.lines(t)
	if len(lines) != 1 || lines[0]["level"] != "info" || lines[0]["path"] != "/faults" {
		t.Errorf("log lines = %v, want one info line for /faults", lines)
	}
	if series := `path="unmatched",status="404"`; !strings.Contains(app.do("GET", "/metrics", "").Body.String(), series) {
		t.Errorf("metrics missing %s", series)
	}
}

// TestRouteKinds covers what each kind of route decides: the error format, the
// log level, and whether the request is measured.
func TestRouteKinds(t *testing.T) {
	const (
		text = "text/plain; charset=utf-8"
		json = "application/json"
	)
	dbDown := FaultSettings{DBDown: true}
	allErrors := FaultSettings{ErrorRate: 1}

	tests := []struct {
		name      string
		faults    FaultSettings
		request   string // method and target
		body      string
		status    int
		errorType string // Content-Type of the error; empty when not an error
		level     string
		path      string // metric label; empty when not measured
	}{
		{"page", FaultSettings{}, "GET /", "", 200, "", "info", "/"},
		{"page, database down", dbDown, "GET /", "", 503, text, "error", "/"},
		{"page, injected error", allErrors, "GET /", "", 500, text, "error", "/"},
		{"form", FaultSettings{}, "POST /tasks/1/done", "", 303, "", "info", "/tasks/{id}/done"},
		{"form, bad input", FaultSettings{}, "POST /tasks", "", 400, text, "info", "/tasks"},
		{"form, injected error", allErrors, "POST /tasks", "", 500, text, "error", "/tasks"},

		{"tasks", FaultSettings{}, "GET /api/tasks", "", 200, "", "info", "/api/tasks"},
		{"tasks, not found", FaultSettings{}, "GET /api/tasks/99", "", 404, json, "info", "/api/tasks/{id}"},
		{"tasks, database down", dbDown, "GET /api/tasks", "", 503, json, "error", "/api/tasks"},
		{"tasks, injected error", allErrors, "GET /api/tasks", "", 500, json, "error", "/api/tasks"},

		{"liveness, faults active", FaultSettings{ErrorRate: 1, DBDown: true}, "GET /healthz", "", 200, "", "debug", "/healthz"},
		{"readiness, errors injected elsewhere", allErrors, "GET /readyz", "", 200, "", "debug", "/readyz"},
		{"readiness, database down", dbDown, "GET /readyz", "", 503, text, "warn", "/readyz"},
		{"metrics, errors injected elsewhere", allErrors, "GET /metrics", "", 200, "", "debug", "/metrics"},

		{"reset, errors injected elsewhere", allErrors, "POST /reset", "", 200, "", "info", "/reset"},
		{"reset, database down", dbDown, "POST /reset", "", 503, json, "error", "/reset"},

		{"faults, errors injected elsewhere", allErrors, "GET /faults", "", 200, "", "debug", ""},
		{"faults, bad input", FaultSettings{}, "POST /faults", "nope", 400, json, "debug", ""},
		{"faults, wrong method", FaultSettings{}, "PUT /faults", "", 405, text, "debug", ""},
		{"faults, redirected by the mux", FaultSettings{}, "GET //faults", "", 307, "", "debug", ""},

		{"no such path", FaultSettings{}, "GET /nope", "", 404, text, "info", "unmatched"},
		{"wrong method on a probe", FaultSettings{}, "PUT /healthz", "", 405, text, "info", "unmatched"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			app := newTestApp(t, func(c *Config) {
				c.Seed = "demo"
				c.LogLevel = slog.LevelDebug
				c.AllowReset = true
				c.AllowFaults = true
				c.Faults = tt.faults
			})
			method, target, _ := strings.Cut(tt.request, " ")
			rec := app.do(method, target, tt.body)
			wantStatus(t, rec, tt.status)

			if tt.errorType != "" {
				if got := rec.Header().Get("Content-Type"); got != tt.errorType {
					t.Errorf("error Content-Type = %q, want %q", got, tt.errorType)
				}
				if isJSON := strings.HasPrefix(rec.Body.String(), `{"error":`); isJSON != (tt.errorType == json) {
					t.Errorf("error body = %q, want %s", rec.Body.String(), tt.errorType)
				}
			}

			var levels []any
			for _, line := range app.logs.lines(t) {
				if line["message"] == "request" {
					levels = append(levels, line["level"])
				}
			}
			if len(levels) != 1 || levels[0] != tt.level {
				t.Errorf("request log levels = %v, want one %s", levels, tt.level)
			}

			// The scrape itself is measured only after it is answered, so the
			// request under test is the only one that can show up here.
			measured := grepLines(app.do("GET", "/metrics", "").Body.String(), "http_request_duration_seconds_count")
			if tt.path == "" {
				if measured != "" {
					t.Errorf("request was measured: %s", measured)
				}
				return
			}
			if want := fmt.Sprintf(`path="%s",status="%d"} 1`, tt.path, tt.status); !strings.Contains(measured, want) {
				t.Errorf("metrics = %q, want a series with %s", measured, want)
			}
		})
	}
}
