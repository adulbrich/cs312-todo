package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"
)

// syncBuffer collects log output from concurrent handlers.
type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncBuffer) lines(t *testing.T) []map[string]any {
	t.Helper()
	b.mu.Lock()
	defer b.mu.Unlock()
	var out []map[string]any
	sc := bufio.NewScanner(bytes.NewReader(b.buf.Bytes()))
	for sc.Scan() {
		var m map[string]any
		if err := json.Unmarshal(sc.Bytes(), &m); err != nil {
			t.Fatalf("log line is not JSON: %q", sc.Text())
		}
		out = append(out, m)
	}
	return out
}

type testApp struct {
	t       *testing.T
	handler http.Handler
	faults  *Faults
	logs    *syncBuffer
}

func newTestApp(t *testing.T, mutate func(*Config)) *testApp {
	t.Helper()
	cfg, err := LoadConfig(func(string) string { return "" })
	if err != nil {
		t.Fatal(err)
	}
	cfg.DBPath = ":memory:"
	if mutate != nil {
		mutate(&cfg)
	}
	store, err := OpenStore(cfg.DBPath)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { store.Close() })
	if err := store.Seed(t.Context(), cfg.Seed); err != nil {
		t.Fatal(err)
	}
	faults := NewFaults(cfg.Faults)
	store.SetGate(faults.DBDown)
	logs := &syncBuffer{}
	logger := newLogger(logs, cfg.LogLevel)
	srv := NewServer(cfg, store, faults, NewMetrics("v2.1.0", store), logger, "v2.1.0", "pod-a")
	return &testApp{t: t, handler: srv.Handler(), faults: faults, logs: logs}
}

func (a *testApp) do(method, target, body string, header ...string) *httptest.ResponseRecorder {
	a.t.Helper()
	req := httptest.NewRequest(method, target, strings.NewReader(body))
	for i := 0; i+1 < len(header); i += 2 {
		req.Header.Set(header[i], header[i+1])
	}
	rec := httptest.NewRecorder()
	a.handler.ServeHTTP(rec, req)
	return rec
}

func (a *testApp) form(target string, values url.Values) *httptest.ResponseRecorder {
	a.t.Helper()
	return a.do(http.MethodPost, target, values.Encode(), "Content-Type", "application/x-www-form-urlencoded")
}

func wantStatus(t *testing.T, rec *httptest.ResponseRecorder, want int) {
	t.Helper()
	if rec.Code != want {
		t.Fatalf("status = %d, want %d; body: %s", rec.Code, want, rec.Body.String())
	}
}

func TestProbes(t *testing.T) {
	app := newTestApp(t, nil)
	wantStatus(t, app.do("GET", "/healthz", ""), 200)
	wantStatus(t, app.do("GET", "/readyz", ""), 200)

	app.faults.Set(FaultSettings{DBDown: true, LatencyRate: 1})
	wantStatus(t, app.do("GET", "/readyz", ""), 503)
	wantStatus(t, app.do("GET", "/healthz", ""), 200) // liveness ignores the database
	wantStatus(t, app.do("GET", "/", ""), 503)
	rec := app.do("GET", "/api/tasks", "")
	wantStatus(t, rec, 503)
	if !strings.Contains(rec.Body.String(), `"error":"database unavailable"`) {
		t.Fatalf("API error body = %s", rec.Body.String())
	}

	app.faults.Set(FaultSettings{LatencyRate: 1})
	wantStatus(t, app.do("GET", "/readyz", ""), 200)
}

func TestIdentityHeaders(t *testing.T) {
	app := newTestApp(t, nil)
	rec := app.do("GET", "/healthz", "")
	if got := rec.Header().Get("X-App-Version"); got != "v2.1.0" {
		t.Errorf("X-App-Version = %q", got)
	}
	if got := rec.Header().Get("X-Hostname"); got != "pod-a" {
		t.Errorf("X-Hostname = %q", got)
	}
	if got := rec.Header().Get("X-Request-ID"); len(got) != 32 {
		t.Errorf("generated X-Request-ID = %q, want 32 hex chars", got)
	}
	rec = app.do("GET", "/healthz", "", "X-Request-ID", "abc-123")
	if got := rec.Header().Get("X-Request-ID"); got != "abc-123" {
		t.Errorf("incoming X-Request-ID not kept: %q", got)
	}
	rec = app.do("GET", "/healthz", "", "X-Request-ID", "bad id\nwith newline")
	if got := rec.Header().Get("X-Request-ID"); got == "bad id\nwith newline" || len(got) != 32 {
		t.Errorf("malformed X-Request-ID was kept: %q", got)
	}
}

func TestAPI(t *testing.T) {
	app := newTestApp(t, nil)

	rec := app.do("POST", "/api/tasks", `{"title":"Renew the domain"}`)
	wantStatus(t, rec, 201)
	if loc := rec.Header().Get("Location"); loc != "/api/tasks/1" {
		t.Fatalf("Location = %q", loc)
	}
	var task Task
	if err := json.Unmarshal(rec.Body.Bytes(), &task); err != nil || task.Title != "Renew the domain" {
		t.Fatalf("created %+v, %v", task, err)
	}

	rec = app.do("PATCH", "/api/tasks/1", `{"done":true}`)
	wantStatus(t, rec, 200)
	if !strings.Contains(rec.Body.String(), `"done":true`) {
		t.Fatalf("PATCH body = %s", rec.Body.String())
	}

	rec = app.do("GET", "/api/tasks", "")
	wantStatus(t, rec, 200)
	var tasks []Task
	if err := json.Unmarshal(rec.Body.Bytes(), &tasks); err != nil || len(tasks) != 1 || !tasks[0].Done {
		t.Fatalf("list = %s", rec.Body.String())
	}

	wantStatus(t, app.do("GET", "/api/tasks/1", ""), 200)
	wantStatus(t, app.do("DELETE", "/api/tasks/1", ""), 204)
	wantStatus(t, app.do("GET", "/api/tasks/1", ""), 404)
	wantStatus(t, app.do("DELETE", "/api/tasks/1", ""), 404)
	wantStatus(t, app.do("GET", "/api/tasks/abc", ""), 404)

	wantStatus(t, app.do("POST", "/api/tasks", `{"title":""}`), 400)
	wantStatus(t, app.do("POST", "/api/tasks", `{}`), 400)
	wantStatus(t, app.do("POST", "/api/tasks", `not json`), 400)
	app.do("POST", "/api/tasks", `{"title":"x"}`)
	wantStatus(t, app.do("PATCH", "/api/tasks/2", `{"completed":true}`), 400)

	rec = app.do("GET", "/api/tasks", "")
	if body := rec.Body.String(); body == "null\n" {
		t.Fatal("empty list must encode as [], not null")
	}
}

func TestEmptyListIsArray(t *testing.T) {
	app := newTestApp(t, nil)
	rec := app.do("GET", "/api/tasks", "")
	if rec.Body.String() != "[]\n" {
		t.Fatalf("empty list body = %q, want []", rec.Body.String())
	}
}

func TestPageAndForms(t *testing.T) {
	app := newTestApp(t, func(c *Config) { c.Title = "abc123's tasks" })

	rec := app.do("GET", "/", "")
	wantStatus(t, rec, 200)
	page := rec.Body.String()
	for _, want := range []string{"<h1>abc123&#39;s tasks</h1>", `<span class="badge">v2</span>`, "--accent: #16a34a", "cs312-todo v2.1.0 on pod-a", "No tasks yet."} {
		if !strings.Contains(page, want) {
			t.Errorf("page is missing %q", want)
		}
	}

	rec = app.form("/tasks", url.Values{"title": {"<script>alert(1)</script>"}})
	wantStatus(t, rec, 303)
	if rec.Header().Get("Location") != "/" {
		t.Fatalf("redirect to %q", rec.Header().Get("Location"))
	}
	page = app.do("GET", "/", "").Body.String()
	if strings.Contains(page, "<script>alert(1)</script>") || !strings.Contains(page, "&lt;script&gt;") {
		t.Fatal("task title is not HTML-escaped")
	}

	wantStatus(t, app.form("/tasks/1/done", url.Values{"done": {"true"}}), 303)
	page = app.do("GET", "/", "").Body.String()
	if !strings.Contains(page, `<li class="done">`) || !strings.Contains(page, "0 open, 1 done") {
		t.Fatal("task not shown as done")
	}
	wantStatus(t, app.form("/tasks/1/delete", nil), 303)
	wantStatus(t, app.form("/tasks/1/delete", nil), 404)
	wantStatus(t, app.form("/tasks", url.Values{"title": {""}}), 400)
	wantStatus(t, app.do("HEAD", "/", ""), 200)
	wantStatus(t, app.do("GET", "/nope", ""), 404)
}

func TestSeedAndReset(t *testing.T) {
	app := newTestApp(t, func(c *Config) { c.Seed = "demo"; c.AllowReset = true })
	initial := app.do("GET", "/api/tasks", "").Body.String()
	if !strings.Contains(initial, "Patch the web servers") {
		t.Fatalf("seed missing: %s", initial)
	}

	app.do("POST", "/api/tasks", `{"title":"temporary"}`)
	app.do("DELETE", "/api/tasks/2", "")
	app.do("PATCH", "/api/tasks/3", `{"done":true}`)

	rec := app.do("POST", "/reset", "")
	wantStatus(t, rec, 200)
	if rec.Body.String() != initial {
		t.Fatalf("reset body differs from initial state:\n%s\nvs\n%s", rec.Body.String(), initial)
	}
	if after := app.do("GET", "/api/tasks", "").Body.String(); after != initial {
		t.Fatalf("state after reset differs from initial state")
	}
	rec = app.do("POST", "/api/tasks", `{"title":"next"}`)
	if !strings.Contains(rec.Body.String(), `"id":6`) {
		t.Fatalf("ID after reset: %s", rec.Body.String())
	}
}

func TestAdminRoutesOffByDefault(t *testing.T) {
	app := newTestApp(t, nil)
	wantStatus(t, app.do("POST", "/reset", ""), 404)
	wantStatus(t, app.do("GET", "/faults", ""), 404)
	wantStatus(t, app.do("POST", "/faults", `{"error_rate":1}`), 404)
}

func TestFaultsAPI(t *testing.T) {
	app := newTestApp(t, func(c *Config) { c.AllowFaults = true })

	rec := app.do("GET", "/faults", "")
	wantStatus(t, rec, 200)
	if got := strings.TrimSpace(rec.Body.String()); got != `{"latency":"0s","latency_rate":1,"error_rate":0,"db_down":false}` {
		t.Fatalf("default faults = %s", got)
	}

	wantStatus(t, app.do("POST", "/faults", `{"error_rate":1}`), 200)
	wantStatus(t, app.do("GET", "/", ""), 500)
	wantStatus(t, app.do("GET", "/api/tasks", ""), 500)
	wantStatus(t, app.do("POST", "/api/tasks", `{"title":"x"}`), 500)
	// Never faulted: probes, metrics, and the faults API itself.
	wantStatus(t, app.do("GET", "/healthz", ""), 200)
	wantStatus(t, app.do("GET", "/readyz", ""), 200)
	wantStatus(t, app.do("GET", "/metrics", ""), 200)
	wantStatus(t, app.do("GET", "/faults", ""), 200)

	for _, bad := range []string{`{"error_rate":2}`, `{"latency":"soon"}`, `{"latency":"2m"}`, `{"errorRate":0.5}`, `nope`} {
		wantStatus(t, app.do("POST", "/faults", bad), 400)
	}

	rec = app.do("POST", "/faults", `{"error_rate":0,"db_down":true}`)
	wantStatus(t, rec, 200)
	if !strings.Contains(rec.Body.String(), `"db_down":true`) {
		t.Fatalf("faults = %s", rec.Body.String())
	}
	wantStatus(t, app.do("GET", "/readyz", ""), 503)
	wantStatus(t, app.do("POST", "/faults", `{"db_down":false}`), 200)
	wantStatus(t, app.do("GET", "/readyz", ""), 200)
}

func TestLatencyFault(t *testing.T) {
	const delay = 120 * time.Millisecond
	app := newTestApp(t, func(c *Config) { c.Faults.Latency = delay })

	start := time.Now()
	wantStatus(t, app.do("GET", "/api/tasks", ""), 200)
	if elapsed := time.Since(start); elapsed < delay {
		t.Fatalf("app route took %s, want at least %s", elapsed, delay)
	}
	start = time.Now()
	wantStatus(t, app.do("GET", "/healthz", ""), 200)
	if elapsed := time.Since(start); elapsed >= delay {
		t.Fatalf("probe was delayed: %s", elapsed)
	}

	// The delay happens inside the instrumentation, so the histogram sees it.
	metrics := app.do("GET", "/metrics", "").Body.String()
	// 120ms lands above the 0.1 bucket and, with ample room for a slow CI
	// runner under -race, below 0.25.
	if !strings.Contains(metrics, `http_request_duration_seconds_bucket{method="GET",path="/api/tasks",status="200",le="0.1"} 0`) ||
		!strings.Contains(metrics, `http_request_duration_seconds_bucket{method="GET",path="/api/tasks",status="200",le="0.25"} 1`) {
		t.Fatalf("histogram does not reflect the injected latency:\n%s", grepLines(metrics, "/api/tasks"))
	}
}

func TestLatencyRateZeroDelaysNothing(t *testing.T) {
	app := newTestApp(t, func(c *Config) { c.Faults.Latency = time.Second; c.Faults.LatencyRate = 0 })
	start := time.Now()
	app.do("GET", "/api/tasks", "")
	if time.Since(start) > 500*time.Millisecond {
		t.Fatal("latency_rate 0 still delayed the request")
	}
}

func TestMetrics(t *testing.T) {
	app := newTestApp(t, func(c *Config) { c.Seed = "demo"; c.AllowFaults = true })
	app.do("GET", "/api/tasks", "")
	app.do("GET", "/api/tasks/3", "")
	app.do("GET", "/does-not-exist", "")
	app.do("GET", "/faults", "")
	app.do("FOOBAR1", "/does-not-exist", "")
	app.do("FOOBAR2", "/api/tasks", "")
	rec := app.do("GET", "/metrics", "")
	wantStatus(t, rec, 200)
	body := rec.Body.String()
	for _, want := range []string{
		`http_request_duration_seconds_count{method="GET",path="/api/tasks",status="200"} 1`,
		`http_request_duration_seconds_count{method="GET",path="/api/tasks/{id}",status="200"} 1`,
		`http_request_duration_seconds_count{method="GET",path="unmatched",status="404"} 1`,
		`http_request_duration_seconds_count{method="OTHER",path="unmatched",status="404"} 1`,
		`http_request_duration_seconds_count{method="OTHER",path="unmatched",status="405"} 1`,
		`le="0.3"`,
		`todo_build_info{goversion="go`,
		`version="v2.1.0"} 1`,
		`todo_tasks{state="done"} 2`,
		`todo_tasks{state="open"} 3`,
		`go_goroutines `,
		`go_sql_open_connections{db_name="todo"} `,
	} {
		if !strings.Contains(body, want) {
			t.Errorf("metrics missing %q", want)
		}
	}
	if strings.Contains(body, "FOOBAR") {
		t.Error("arbitrary methods must collapse into OTHER")
	}
	if strings.Contains(body, `path="/faults"`) {
		t.Error("requests to /faults must not appear in metrics")
	}

	app.faults.Set(FaultSettings{DBDown: true, LatencyRate: 1})
	body = app.do("GET", "/metrics", "").Body.String()
	if strings.Contains(body, "todo_tasks{") {
		t.Error("todo_tasks must be absent while the database is unavailable")
	}
}

func TestRequestLogs(t *testing.T) {
	app := newTestApp(t, func(c *Config) { c.AllowFaults = true })
	app.do("GET", "/api/tasks", "", "X-Request-ID", "req-42", "User-Agent", "k6/1.0", "X-Forwarded-For", "203.0.113.9")
	app.do("GET", "/healthz", "")
	app.do("GET", "/metrics", "")
	app.do("POST", "/faults", `{"db_down":true}`)
	app.do("GET", "/readyz", "")
	app.do("GET", "/api/tasks", "")

	lines := app.logs.lines(t)
	if len(lines) != 4 {
		t.Fatalf("got %d log lines at info, want 4 (2 API, failing readyz, database error): %v", len(lines), lines)
	}
	first := lines[0]
	want := map[string]any{
		"level": "info", "service": "cs312-todo", "message": "request", "request_id": "req-42",
		"method": "GET", "path": "/api/tasks", "http_status": float64(200), "user_agent": "k6/1.0",
		"forwarded_for": "203.0.113.9", "remote_ip": "192.0.2.1",
	}
	for k, v := range want {
		if first[k] != v {
			t.Errorf("log field %s = %v, want %v", k, first[k], v)
		}
	}
	if ts, _ := first["timestamp"].(string); !strings.HasSuffix(ts, "Z") || len(ts) != len("2026-01-05T09:00:00.000Z") {
		t.Errorf("timestamp = %q, want UTC with milliseconds", ts)
	}
	if _, ok := first["duration_ms"].(float64); !ok {
		t.Errorf("duration_ms missing or not a number: %v", first["duration_ms"])
	}
	if lines[1]["path"] != "/readyz" || lines[1]["level"] != "warn" {
		t.Errorf("failing readyz should log at warn: %v", lines[1])
	}
	if lines[2]["message"] != "database error" || lines[2]["level"] != "error" {
		t.Errorf("want a database error line, got %v", lines[2])
	}
	if lines[3]["http_status"] != float64(503) || lines[3]["level"] != "error" {
		t.Errorf("503 request should log at error: %v", lines[3])
	}
	for _, l := range lines {
		if l["path"] == "/faults" || l["message"] == "faults updated" {
			t.Errorf("fault changes must stay out of info logs: %v", l)
		}
	}
}

func TestDebugLogsShowProbes(t *testing.T) {
	app := newTestApp(t, func(c *Config) { c.LogLevel = slog.LevelDebug })
	app.do("GET", "/healthz", "")
	lines := app.logs.lines(t)
	if len(lines) != 1 || lines[0]["path"] != "/healthz" || lines[0]["level"] != "debug" {
		t.Fatalf("debug probe log = %v", lines)
	}
}

func TestClientCancelDuringLatency(t *testing.T) {
	app := newTestApp(t, func(c *Config) { c.Faults.Latency = 5 * time.Second })
	srv := httptest.NewServer(app.handler)
	defer srv.Close()
	client := &http.Client{Timeout: 100 * time.Millisecond}
	if resp, err := client.Get(srv.URL + "/api/tasks"); err == nil {
		io.Copy(io.Discard, resp.Body)
		resp.Body.Close()
		t.Fatal("expected the client to time out")
	}
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		for _, l := range app.logs.lines(t) {
			if l["http_status"] == float64(499) {
				return
			}
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatal("cancelled request was not logged with status 499")
}

func grepLines(s, sub string) string {
	var out []string
	for _, l := range strings.Split(s, "\n") {
		if strings.Contains(l, sub) {
			out = append(out, l)
		}
	}
	return strings.Join(out, "\n")
}

// A client that gives up is not a database outage: no 503, no database error.
func TestCancelledRequestIsNotADatabaseError(t *testing.T) {
	app := newTestApp(t, nil)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	req := httptest.NewRequest("GET", "/api/tasks", nil).WithContext(ctx)
	app.handler.ServeHTTP(httptest.NewRecorder(), req)
	for _, line := range app.logs.lines(t) {
		if line["message"] == "database error" {
			t.Fatalf("logged a database error: %v", line)
		}
		if line["message"] == "request" && line["http_status"] != float64(499) {
			t.Fatalf("request logged with status %v, want 499", line["http_status"])
		}
	}
}

func TestFormDoneWithoutBodyMarksDone(t *testing.T) {
	app := newTestApp(t, func(c *Config) { c.Seed = "demo" })
	wantStatus(t, app.do("POST", "/tasks/3/done", ""), http.StatusSeeOther)
	if body := app.do("GET", "/api/tasks/3", "").Body.String(); !strings.Contains(body, `"done":true`) {
		t.Fatalf("after a bare POST, task 3 = %s", body)
	}
	wantStatus(t, app.form("/tasks/3/done", url.Values{"done": {"false"}}), http.StatusSeeOther)
	if body := app.do("GET", "/api/tasks/3", "").Body.String(); !strings.Contains(body, `"done":false`) {
		t.Fatalf("after done=false, task 3 = %s", body)
	}
}

func TestPageSummaryCountsEveryTask(t *testing.T) {
	app := newTestApp(t, nil)
	for range listLimit + 5 {
		wantStatus(t, app.do("POST", "/api/tasks", `{"title":"t"}`), http.StatusCreated)
	}
	app.do("PATCH", "/api/tasks/1", `{"done":true}`)
	if body := app.do("GET", "/", "").Body.String(); !strings.Contains(body, "204 open, 1 done") {
		t.Fatalf("summary = %q", grepLines(body, "summary"))
	}
}
