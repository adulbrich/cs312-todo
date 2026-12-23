package main

import (
	"context"
	"database/sql"
	"errors"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
)

// callEveryQuery calls each exported Store method that takes a context and
// returns the errors by method name. It finds the methods by reflection, so a
// new query is covered without anyone adding it to a list.
func callEveryQuery(t *testing.T, s *Store, ctx context.Context) map[string]error {
	t.Helper()
	errs := map[string]error{}
	store := reflect.ValueOf(s)
	for i := range store.NumMethod() {
		name, method := store.Type().Method(i).Name, store.Method(i)
		typ := method.Type()
		if typ.NumIn() == 0 || typ.In(0) != reflect.TypeFor[context.Context]() {
			continue
		}
		args := []reflect.Value{reflect.ValueOf(ctx)}
		for j := 1; j < typ.NumIn(); j++ {
			arg := reflect.New(typ.In(j)).Elem()
			if arg.Kind() == reflect.String {
				arg.SetString("demo") // a valid title
			}
			if typ.In(j) == reflect.TypeFor[[]Task]() {
				arg.Set(reflect.ValueOf(demoTasks)) // an empty seed never reaches the database
			}
			args = append(args, arg)
		}
		results := method.Call(args)
		err, _ := results[len(results)-1].Interface().(error)
		errs[name] = err
	}
	if _, ok := errs["ListAndCounts"]; !ok {
		t.Fatalf("reflection missed ListAndCounts; it found %v", errs)
	}
	return errs
}

func TestGateCoversEveryQuery(t *testing.T) {
	s := openMemory(t)
	s.SetGate(func() bool { return true })
	for name, err := range callEveryQuery(t, s, t.Context()) {
		if !errors.Is(err, ErrUnavailable) {
			t.Errorf("%s with the gate down = %v, want ErrUnavailable", name, err)
		}
	}
}

func TestCancelledCallerIsNotAnOutage(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	for _, down := range []bool{false, true} {
		s := openMemory(t)
		s.SetGate(func() bool { return down })
		for name, err := range callEveryQuery(t, s, ctx) {
			if !errors.Is(err, context.Canceled) || errors.Is(err, ErrUnavailable) {
				t.Errorf("%s with a cancelled context, gate down %v = %v, want only context.Canceled", name, down, err)
			}
		}
	}
}

// A limit the server sets on its own query means the database was too slow.
func TestServerTimeoutIsAnOutage(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 0)
	defer cancel()
	for name, err := range callEveryQuery(t, openMemory(t), ctx) {
		if !errors.Is(err, ErrUnavailable) {
			t.Errorf("%s after a timeout = %v, want ErrUnavailable", name, err)
			continue
		}
		if !strings.Contains(err.Error(), context.DeadlineExceeded.Error()) {
			t.Errorf("%s after a timeout = %q, which does not name the cause", name, err)
		}
	}
}

func TestReadyzFailsWhenTheDatabaseIsSlow(t *testing.T) {
	s := openMemory(t)
	conn, err := s.db.Conn(t.Context()) // the only connection, so Ping has to wait
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	rec := httptest.NewRecorder()
	(&Server{store: s}).handleReadyz(rec, httptest.NewRequest("GET", "/readyz", nil))
	wantStatus(t, rec, http.StatusServiceUnavailable)
}

// When a context ends during a transaction, database/sql rolls back by itself
// and the next call can fail with sql.ErrTxDone, which does not mention the
// cancellation. fn returns that error here in place of a real transaction.
func TestCancelHiddenByTheErrorIsNotAnOutage(t *testing.T) {
	s := openMemory(t)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	err := s.query(ctx, func() error {
		cancel()
		return sql.ErrTxDone
	})
	if !errors.Is(err, context.Canceled) || errors.Is(err, ErrUnavailable) {
		t.Fatalf("got %v, want only context.Canceled", err)
	}
}

func TestCancelledRequestsLogAs499(t *testing.T) {
	for _, dbDown := range []bool{false, true} {
		for _, path := range []string{"/readyz", "/", "/api/tasks"} {
			app := newTestApp(t, func(c *Config) { c.Faults.DBDown = dbDown })
			ctx, cancel := context.WithCancel(t.Context())
			cancel()
			req := httptest.NewRequest("GET", path, nil).WithContext(ctx)
			app.handler.ServeHTTP(httptest.NewRecorder(), req)
			lines := app.logs.lines(t)
			if len(lines) != 1 || lines[0]["message"] != "request" || lines[0]["http_status"] != float64(499) {
				t.Errorf("cancelled GET %s, db_down %v logged %v, want one request line with 499", path, dbDown, lines)
			}
		}
	}
}

// These fail before any query runs, so the Store cannot report the
// cancellation. fail has to notice it.
func TestCancelledBadRequestsLogAs499(t *testing.T) {
	for _, tc := range []struct{ method, path, body string }{
		{"GET", "/api/tasks/abc", ""},
		{"POST", "/api/tasks", `{"title":""}`},
	} {
		app := newTestApp(t, nil)
		ctx, cancel := context.WithCancel(t.Context())
		cancel()
		req := httptest.NewRequest(tc.method, tc.path, strings.NewReader(tc.body)).WithContext(ctx)
		app.handler.ServeHTTP(httptest.NewRecorder(), req)
		lines := app.logs.lines(t)
		if len(lines) != 1 || lines[0]["http_status"] != float64(499) {
			t.Errorf("cancelled %s %s logged %v, want one request line with 499", tc.method, tc.path, lines)
		}
	}
}
