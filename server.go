package main

import (
	"bytes"
	"context"
	"crypto/rand"
	_ "embed"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"html/template"
	"io"
	"log/slog"
	"net"
	"net/http"
	"strconv"
	"strings"
	"time"
)

//go:embed web/index.html
var indexHTML string

var indexTemplate = template.Must(template.New("index").Parse(indexHTML))

const maxBodyBytes = 8 << 10

// Server serves the page, the JSON API, probes, metrics and the opt-in
// admin routes.
type Server struct {
	cfg      Config
	seed     []Task // what an empty database starts with, and what reset restores
	store    *Store
	faults   *Faults
	metrics  *Metrics
	logger   *slog.Logger
	version  string
	hostname string
}

// NewServer opens the database, seeds it if it is empty, and wires the parts
// together. The Server it returns can take requests at once, even if /readyz
// answers 503; Close releases it. Cancelling ctx stops the seeding.
func NewServer(ctx context.Context, cfg Config, logger *slog.Logger, version, hostname string) (*Server, error) {
	// LoadConfig allows only "demo" or unset.
	var seed []Task
	if cfg.Seed == "demo" {
		seed = demoTasks
	}

	store, err := OpenStore(cfg.DBPath)
	if err != nil {
		return nil, fmt.Errorf("open database %s: %w", cfg.DBPath, err)
	}
	// Seed against the real database before the db_down gate goes in, so a
	// pod started with FAULT_DB_DOWN=true still comes up live but not ready.
	if err := store.Seed(ctx, seed); err != nil {
		store.Close()
		return nil, fmt.Errorf("seed database: %w", err)
	}
	faults := NewFaults(cfg.Faults)
	store.SetGate(faults.DBDown)

	return &Server{
		cfg:      cfg,
		seed:     seed,
		store:    store,
		faults:   faults,
		metrics:  NewMetrics(version, store),
		logger:   logger,
		version:  version,
		hostname: hostname,
	}, nil
}

// Close closes the database.
func (s *Server) Close() error { return s.store.Close() }

// Handler returns the routed, instrumented handler.
func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()
	kinds := map[string]routeKind{} // by pattern, for observe
	handle := func(kind routeKind, pattern string, h http.HandlerFunc) {
		kinds[pattern] = kind
		if kind.faulted {
			mux.Handle(pattern, s.faults.Inject(h))
			return
		}
		mux.Handle(pattern, h)
	}

	// App routes.
	handle(pageRoute, "GET /{$}", s.handleIndex)
	handle(pageRoute, "POST /tasks", s.handleFormCreate)
	handle(pageRoute, "POST /tasks/{id}/done", s.handleFormDone)
	handle(pageRoute, "POST /tasks/{id}/delete", s.handleFormDelete)
	handle(apiRoute, "GET /api/tasks", s.handleAPIList)
	handle(apiRoute, "POST /api/tasks", s.handleAPICreate)
	handle(apiRoute, "GET /api/tasks/{id}", s.handleAPIGet)
	handle(apiRoute, "PATCH /api/tasks/{id}", s.handleAPIPatch)
	handle(apiRoute, "DELETE /api/tasks/{id}", s.handleAPIDelete)

	// Operational routes.
	handle(probeRoute, "GET /healthz", s.handleHealthz)
	handle(probeRoute, "GET /readyz", s.handleReadyz)
	handle(probeRoute, "GET /metrics", s.metrics.Handler().ServeHTTP)

	// Admin routes exist only when enabled; otherwise they are plain 404s.
	if s.cfg.AllowReset {
		handle(resetRoute, "POST /reset", s.handleReset)
	}
	if s.cfg.AllowFaults {
		handle(faultsRoute, "GET /faults", s.handleGetFaults)
		handle(faultsRoute, "POST /faults", s.handlePostFaults)
		// Any other method. The mux would answer the same 405, but as an
		// unmatched request, which logs at info.
		handle(faultsRoute, "/faults", func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Allow", "GET, HEAD, POST")
			http.Error(w, "Method Not Allowed", http.StatusMethodNotAllowed)
		})
	}

	return s.observe(mux, kinds)
}

// ---- Page and form handlers ----

type pageData struct {
	Title    string
	Version  string
	Badge    string
	Hostname string
	Accent   template.CSS
	Tasks    []Task
	Open     int
	Done     int
}

func (s *Server) handleIndex(w http.ResponseWriter, r *http.Request) {
	// The counts cover every task, not only the newest ones the list shows.
	tasks, open, done, err := s.store.ListAndCounts(r.Context())
	if err != nil {
		s.fail(w, r, err)
		return
	}
	data := pageData{
		Title:    s.cfg.Title,
		Version:  s.version,
		Badge:    badgeFor(s.version),
		Hostname: s.hostname,
		Accent:   template.CSS(accentFor(s.version)), // from a fixed palette
		Tasks:    tasks,
		Open:     open,
		Done:     done,
	}
	var buf bytes.Buffer
	if err := indexTemplate.Execute(&buf, data); err != nil {
		s.fail(w, r, err)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Write(buf.Bytes())
}

func (s *Server) handleFormCreate(w http.ResponseWriter, r *http.Request) {
	r.Body = http.MaxBytesReader(w, r.Body, maxBodyBytes)
	if err := r.ParseForm(); err != nil {
		writeError(w, r, http.StatusBadRequest, "invalid form")
		return
	}
	if _, err := s.store.Create(r.Context(), r.PostFormValue("title")); err != nil {
		s.fail(w, r, err)
		return
	}
	http.Redirect(w, r, "/", http.StatusSeeOther)
}

func (s *Server) handleFormDone(w http.ResponseWriter, r *http.Request) {
	id, ok := taskID(r)
	if !ok {
		s.fail(w, r, ErrNotFound)
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, maxBodyBytes)
	if err := r.ParseForm(); err != nil {
		writeError(w, r, http.StatusBadRequest, "invalid form")
		return
	}
	// The page sends done=true or done=false. A bare POST to .../done, as a
	// script might send, marks the task done, as the path says.
	if _, err := s.store.SetDone(r.Context(), id, r.PostFormValue("done") != "false"); err != nil {
		s.fail(w, r, err)
		return
	}
	http.Redirect(w, r, "/", http.StatusSeeOther)
}

func (s *Server) handleFormDelete(w http.ResponseWriter, r *http.Request) {
	id, ok := taskID(r)
	if !ok {
		s.fail(w, r, ErrNotFound)
		return
	}
	if err := s.store.Delete(r.Context(), id); err != nil {
		s.fail(w, r, err)
		return
	}
	http.Redirect(w, r, "/", http.StatusSeeOther)
}

// ---- JSON API ----

func (s *Server) handleAPIList(w http.ResponseWriter, r *http.Request) {
	tasks, err := s.store.List(r.Context())
	if err != nil {
		s.fail(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, tasks)
}

func (s *Server) handleAPICreate(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Title *string `json:"title"`
	}
	if err := decodeJSON(w, r, &body, false); err != nil {
		writeError(w, r, http.StatusBadRequest, err.Error())
		return
	}
	if body.Title == nil {
		writeError(w, r, http.StatusBadRequest, "title is required")
		return
	}
	t, err := s.store.Create(r.Context(), *body.Title)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	w.Header().Set("Location", "/api/tasks/"+strconv.FormatInt(t.ID, 10))
	writeJSON(w, http.StatusCreated, t)
}

func (s *Server) handleAPIGet(w http.ResponseWriter, r *http.Request) {
	id, ok := taskID(r)
	if !ok {
		s.fail(w, r, ErrNotFound)
		return
	}
	t, err := s.store.Get(r.Context(), id)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, t)
}

func (s *Server) handleAPIPatch(w http.ResponseWriter, r *http.Request) {
	id, ok := taskID(r)
	if !ok {
		s.fail(w, r, ErrNotFound)
		return
	}
	var body struct {
		Done *bool `json:"done"`
	}
	if err := decodeJSON(w, r, &body, false); err != nil {
		writeError(w, r, http.StatusBadRequest, err.Error())
		return
	}
	if body.Done == nil {
		writeError(w, r, http.StatusBadRequest, "done is required")
		return
	}
	t, err := s.store.SetDone(r.Context(), id, *body.Done)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, t)
}

func (s *Server) handleAPIDelete(w http.ResponseWriter, r *http.Request) {
	id, ok := taskID(r)
	if !ok {
		s.fail(w, r, ErrNotFound)
		return
	}
	if err := s.store.Delete(r.Context(), id); err != nil {
		s.fail(w, r, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// ---- Probes ----

// handleHealthz is liveness: the process is up and serving HTTP. It never
// touches the database, so a database outage cannot get the pod restarted.
func (s *Server) handleHealthz(w http.ResponseWriter, r *http.Request) {
	io.WriteString(w, "ok\n")
}

// handleReadyz is readiness: it runs a real query, so it fails when the
// database is unusable, whether broken for real or by the db_down fault.
func (s *Server) handleReadyz(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), time.Second)
	defer cancel()
	err := s.store.Ping(ctx)
	if errors.Is(err, context.Canceled) {
		return // the client gave up; observe logs the request as 499
	}
	if err != nil {
		writeError(w, r, http.StatusServiceUnavailable, "database unavailable")
		return
	}
	io.WriteString(w, "ok\n")
}

// ---- Admin routes ----

func (s *Server) handleReset(w http.ResponseWriter, r *http.Request) {
	tasks, err := s.store.Reset(r.Context(), s.seed)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	s.logger.Info("database reset", "request_id", requestIDFrom(r.Context()), "tasks", len(tasks))
	writeJSON(w, http.StatusOK, tasks)
}

func (s *Server) handleGetFaults(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, s.faults.Get())
}

func (s *Server) handlePostFaults(w http.ResponseWriter, r *http.Request) {
	var patch faultPatch
	if err := decodeJSON(w, r, &patch, true); err != nil {
		writeError(w, r, http.StatusBadRequest, err.Error())
		return
	}
	next, err := s.faults.Update(patch)
	if err != nil {
		writeError(w, r, http.StatusBadRequest, err.Error())
		return
	}
	// Debug only: at the default level, faults show up as symptoms, not as
	// a log line that names the cause.
	s.logger.Debug("faults updated", "request_id", requestIDFrom(r.Context()), "faults", next)
	writeJSON(w, http.StatusOK, next)
}

// ---- Helpers ----

// fail maps store errors to status codes.
func (s *Server) fail(w http.ResponseWriter, r *http.Request, err error) {
	if r.Context().Err() != nil {
		// The client went away mid-query. That is not a database outage and
		// nobody is left to answer; observe logs the request as 499.
		return
	}
	switch {
	case errors.Is(err, ErrNotFound):
		writeError(w, r, http.StatusNotFound, "task not found")
	case errors.Is(err, ErrInvalidTitle):
		writeError(w, r, http.StatusBadRequest, err.Error())
	case errors.Is(err, ErrUnavailable):
		s.logger.Error("database error", "request_id", requestIDFrom(r.Context()), "error", err.Error())
		writeError(w, r, http.StatusServiceUnavailable, "database unavailable")
	default:
		s.logger.Error("internal error", "request_id", requestIDFrom(r.Context()), "error", err.Error())
		writeError(w, r, http.StatusInternalServerError, "internal server error")
	}
}

func taskID(r *http.Request) (int64, bool) {
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	return id, err == nil && id > 0
}

func decodeJSON(w http.ResponseWriter, r *http.Request, dst any, strict bool) error {
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxBodyBytes))
	if strict {
		dec.DisallowUnknownFields()
	}
	if err := dec.Decode(dst); err != nil {
		return errors.New("invalid JSON body: " + err.Error())
	}
	return nil
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	json.NewEncoder(w).Encode(v)
}

// writeError answers in the error format of the route's kind.
func writeError(w http.ResponseWriter, r *http.Request, status int, msg string) {
	if routeKindFrom(r.Context()).jsonErrors {
		writeJSON(w, status, map[string]string{"error": msg})
		return
	}
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.WriteHeader(status)
	io.WriteString(w, msg+"\n")
}

// ---- Request IDs, headers, logs and metrics ----

type requestIDKey struct{}

func requestIDFrom(ctx context.Context) string {
	id, _ := ctx.Value(requestIDKey{}).(string)
	return id
}

// requestID keeps a well-formed incoming X-Request-ID (nginx's $request_id,
// a UUID) so proxy and app logs correlate, and makes one up otherwise.
func requestID(incoming string) string {
	if n := len(incoming); n > 0 && n <= 128 && strings.Trim(incoming,
		"abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789-_.:") == "" {
		return incoming
	}
	b := make([]byte, 16)
	rand.Read(b)
	return hex.EncodeToString(b)
}

// routeLabel turns the matched pattern ("GET /api/tasks/{id}") into the
// metric label ("/api/tasks/{id}"), keeping one series per route rather
// than one per URL.
func routeLabel(pattern string) string {
	if pattern == "" {
		return "unmatched"
	}
	_, path, found := strings.Cut(pattern, " ")
	if !found {
		path = pattern
	}
	if path == "/{$}" {
		return "/"
	}
	return path
}

type recorder struct {
	http.ResponseWriter
	status int
	bytes  int
}

func (rec *recorder) WriteHeader(code int) {
	if rec.status == 0 {
		rec.status = code
	}
	rec.ResponseWriter.WriteHeader(code)
}

func (rec *recorder) Write(b []byte) (int, error) {
	if rec.status == 0 {
		rec.status = http.StatusOK
	}
	n, err := rec.ResponseWriter.Write(b)
	rec.bytes += n
	return n, err
}

func (rec *recorder) Unwrap() http.ResponseWriter { return rec.ResponseWriter }

// observe sets the identifying headers and looks up the route's kind. It logs
// every request, and measures those whose kind says so. Fault latency happens
// inside, so it counts.
func (s *Server) observe(mux *http.ServeMux, kinds map[string]routeKind) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		start := time.Now()
		id := requestID(r.Header.Get("X-Request-ID"))
		h := w.Header()
		h.Set("X-Request-ID", id)
		h.Set("X-App-Version", s.version)
		h.Set("X-Hostname", s.hostname)

		// Ask the mux for the route first: writeError needs the kind while the
		// request is being served.
		_, pattern := mux.Handler(r)
		kind, ok := kinds[pattern]
		if !ok {
			kind = unmatchedRoute
		}

		rec := &recorder{ResponseWriter: w}
		ctx := context.WithValue(r.Context(), requestIDKey{}, id)
		r = r.WithContext(context.WithValue(ctx, routeKindKey{}, kind))
		mux.ServeHTTP(rec, r)

		elapsed := time.Since(start)
		status := rec.status
		if status == 0 {
			status = http.StatusOK
			if r.Context().Err() != nil {
				status = 499 // client closed the request before a response
			}
		}
		if kind.measured {
			s.metrics.Observe(r.Method, routeLabel(pattern), status, elapsed)
		}

		remote := r.RemoteAddr
		if host, _, err := net.SplitHostPort(remote); err == nil {
			remote = host
		}
		attrs := []slog.Attr{
			slog.String("request_id", id),
			slog.String("method", r.Method),
			slog.String("path", r.URL.Path),
			slog.Int("http_status", status),
			slog.Float64("duration_ms", durationMS(elapsed)),
			slog.Int("bytes", rec.bytes),
			slog.String("remote_ip", remote),
		}
		if xff := r.Header.Get("X-Forwarded-For"); xff != "" {
			attrs = append(attrs, slog.String("forwarded_for", xff))
		}
		attrs = append(attrs, slog.String("user_agent", r.UserAgent()))
		s.logger.LogAttrs(context.Background(), kind.logLevel(status), "request", attrs...)
	})
}
