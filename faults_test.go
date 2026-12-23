package main

import (
	"math"
	"net/http"
	"net/http/httptest"
	"runtime"
	"testing"
	"testing/synctest"
	"time"
)

func ptr[T any](v T) *T { return &v }

// fixedRolls makes f draw these numbers, in order, instead of random ones.
func fixedRolls(t *testing.T, f *Faults, rolls ...float64) {
	f.roll = func() float64 {
		if len(rolls) == 0 {
			t.Fatal("more rolls than the test expected")
		}
		next := rolls[0]
		rolls = rolls[1:]
		return next
	}
}

// inject sends one request through f and reports how long it took, whether
// it reached the app, and the status. To check the time, call it inside
// synctest.Test, where the clock is fake: a 400ms fault takes exactly 400ms
// and no real time.
func inject(f *Faults) (elapsed time.Duration, reached bool, status int) {
	app := http.HandlerFunc(func(http.ResponseWriter, *http.Request) { reached = true })
	rec := httptest.NewRecorder()
	start := time.Now()
	f.Inject(app).ServeHTTP(rec, httptest.NewRequest("GET", "/api/tasks", nil))
	return time.Since(start), reached, rec.Code
}

func TestUpdateChangesOnlyTheFieldsSent(t *testing.T) {
	start := FaultSettings{Latency: 400 * time.Millisecond, LatencyRate: 0.05, ErrorRate: 0.02, DBDown: true}
	tests := []struct {
		name  string
		patch faultPatch
		want  FaultSettings
	}{
		{"nothing", faultPatch{}, start},
		{"latency", faultPatch{Latency: ptr("1s")}, FaultSettings{Latency: time.Second, LatencyRate: 0.05, ErrorRate: 0.02, DBDown: true}},
		{"latency rate to zero", faultPatch{LatencyRate: ptr(0.0)}, FaultSettings{Latency: 400 * time.Millisecond, LatencyRate: 0, ErrorRate: 0.02, DBDown: true}},
		{"error rate", faultPatch{ErrorRate: ptr(1.0)}, FaultSettings{Latency: 400 * time.Millisecond, LatencyRate: 0.05, ErrorRate: 1, DBDown: true}},
		{"db_down to false", faultPatch{DBDown: ptr(false)}, FaultSettings{Latency: 400 * time.Millisecond, LatencyRate: 0.05, ErrorRate: 0.02, DBDown: false}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f := NewFaults(start)
			got, err := f.Update(tt.patch)
			if err != nil {
				t.Fatal(err)
			}
			if got != tt.want {
				t.Errorf("Update returned %+v, want %+v", got, tt.want)
			}
			if f.Get() != tt.want {
				t.Errorf("settings are %+v, want %+v", f.Get(), tt.want)
			}
		})
	}
}

// Each patch also carries a valid change, which must not get through.
func TestUpdateRejectsTheWholePatch(t *testing.T) {
	start := FaultSettings{Latency: 400 * time.Millisecond, LatencyRate: 0.05, ErrorRate: 0.02}
	tests := []struct {
		name    string
		patch   faultPatch
		wantErr string
	}{
		{"latency not a duration", faultPatch{DBDown: ptr(true), Latency: ptr("soon")}, `latency "soon": want a duration such as 400ms`},
		{"latency too long", faultPatch{DBDown: ptr(true), Latency: ptr("2m")}, "latency 2m0s: want 0 to 1m0s"},
		{"latency rate", faultPatch{DBDown: ptr(true), LatencyRate: ptr(-0.5)}, "latency rate -0.5: want 0 to 1"},
		{"error rate", faultPatch{DBDown: ptr(true), ErrorRate: ptr(2.0)}, "error rate 2: want 0 to 1"},
		{"NaN", faultPatch{DBDown: ptr(true), ErrorRate: ptr(math.NaN())}, "error rate NaN: want 0 to 1"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f := NewFaults(start)
			got, err := f.Update(tt.patch)
			if err == nil || err.Error() != tt.wantErr {
				t.Errorf("error = %v, want %q", err, tt.wantErr)
			}
			if got != start {
				t.Errorf("Update returned %+v, want the unchanged %+v", got, start)
			}
			if f.Get() != start {
				t.Errorf("settings are %+v, want the unchanged %+v", f.Get(), start)
			}
		})
	}
}

// overlap runs update, which must change f, and turns the database fault on
// after update has started and before it can write. Left to chance the two
// almost never overlap, so this holds the lock to force it.
func overlap(t *testing.T, f *Faults, update func()) {
	t.Helper()
	done := make(chan struct{})
	f.mu.RLock()
	go func() {
		defer close(done)
		update()
	}()
	// TryRLock fails once update is waiting for the write lock.
	deadline := time.Now().Add(5 * time.Second)
	for f.mu.TryRLock() {
		f.mu.RUnlock()
		if time.Now().After(deadline) {
			f.mu.RUnlock()
			t.Fatal("the update never waited for the write lock")
		}
		runtime.Gosched()
	}
	f.settings.DBDown = true
	f.mu.RUnlock()
	<-done
}

func TestUpdateKeepsAnOverlappingChange(t *testing.T) {
	f := NewFaults(DefaultFaultSettings())
	var err error
	overlap(t, f, func() { _, err = f.Update(faultPatch{ErrorRate: ptr(0.5)}) })
	if err != nil {
		t.Fatal(err)
	}
	if got := f.Get(); got.ErrorRate != 0.5 || !got.DBDown {
		t.Fatalf("a change was lost: %+v, want error rate 0.5 and database down", got)
	}
}

// The same through POST /faults, so the handler cannot go back to reading and
// storing in separate steps.
func TestPostFaultsKeepsAnOverlappingChange(t *testing.T) {
	app := newTestApp(t, func(c *Config) { c.AllowFaults = true })
	var rec *httptest.ResponseRecorder
	overlap(t, app.faults, func() { rec = app.do("POST", "/faults", `{"error_rate":0.5}`) })
	wantStatus(t, rec, 200)
	if got := app.faults.Get(); got.ErrorRate != 0.5 || !got.DBDown {
		t.Fatalf("a change was lost: %+v, want error rate 0.5 and database down", got)
	}
}

func TestDefaultSettingsDelayEveryRequestOnceLatencyIsSet(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := NewFaults(DefaultFaultSettings())
		if elapsed, reached, _ := inject(f); elapsed != 0 || !reached {
			t.Fatalf("the defaults injected a fault: took %s, reached the app: %t", elapsed, reached)
		}

		if _, err := f.Update(faultPatch{Latency: ptr("400ms")}); err != nil {
			t.Fatal(err)
		}
		fixedRolls(t, f, math.Nextafter(1, 0)) // the highest roll there is
		if elapsed, _, _ := inject(f); elapsed != 400*time.Millisecond {
			t.Fatalf("took %s, want 400ms", elapsed)
		}
	})
}

// A roll below the rate injects the fault. A roll equal to it does not, so
// rate 0 never does and rate 1 always does.
func TestLatencyRateIsAThreshold(t *testing.T) {
	const latency = 400 * time.Millisecond
	for _, tt := range []struct {
		roll float64
		want time.Duration
	}{
		{0, latency},
		{0.0499, latency},
		{0.05, 0},
		{0.99, 0},
	} {
		synctest.Test(t, func(t *testing.T) {
			f := NewFaults(FaultSettings{Latency: latency, LatencyRate: 0.05})
			fixedRolls(t, f, tt.roll)
			elapsed, reached, status := inject(f)
			if elapsed != tt.want {
				t.Errorf("roll %g: took %s, want %s", tt.roll, elapsed, tt.want)
			}
			if !reached || status != 200 {
				t.Errorf("roll %g: reached the app: %t, status %d; latency alone must not fail a request", tt.roll, reached, status)
			}
		})
	}
}

func TestErrorRateIsAThreshold(t *testing.T) {
	for _, tt := range []struct {
		roll       float64
		wantStatus int
	}{
		{0, 500},
		{0.0199, 500},
		{0.02, 200},
		{0.99, 200},
	} {
		f := NewFaults(FaultSettings{ErrorRate: 0.02})
		fixedRolls(t, f, tt.roll)
		_, reached, status := inject(f)
		if status != tt.wantStatus || reached != (tt.wantStatus == 200) {
			t.Errorf("roll %g: status %d, reached the app: %t; want status %d", tt.roll, status, reached, tt.wantStatus)
		}
	}
}

// Latency and errors roll separately, so a slow request can still succeed and
// a fast one can still fail.
func TestLatencyAndErrorsRollSeparately(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := NewFaults(FaultSettings{Latency: time.Second, LatencyRate: 0.05, ErrorRate: 0.02})
		fixedRolls(t, f, 0.01, 0.5, 0.5, 0.01)
		if elapsed, _, status := inject(f); elapsed != time.Second || status != 200 {
			t.Errorf("first request took %s with status %d, want 1s and 200", elapsed, status)
		}
		if elapsed, _, status := inject(f); elapsed != 0 || status != 500 {
			t.Errorf("second request took %s with status %d, want 0s and 500", elapsed, status)
		}
	})
}
