package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"math/rand/v2"
	"net/http"
	"sync"
	"time"
)

const maxFaultLatency = 60 * time.Second

// FaultSettings are the opt-in failure knobs. Environment variables set the
// starting values; POST /faults changes them on one running pod.
type FaultSettings struct {
	// Latency is added to a LatencyRate fraction of app requests.
	Latency     time.Duration
	LatencyRate float64
	// ErrorRate is the fraction of app requests answered with 500.
	ErrorRate float64
	// DBDown makes every database call fail, so /readyz returns 503.
	DBDown bool
}

// DefaultFaultSettings injects nothing, and delays every app request once
// Latency is set. Start from it: a zero FaultSettings has LatencyRate 0,
// which means "delay no requests" however long the latency is.
func DefaultFaultSettings() FaultSettings { return FaultSettings{LatencyRate: 1} }

// validRate reports whether f is a fraction from 0 to 1. Written this way
// round so NaN, which fails every comparison, is rejected too.
func validRate(f float64) bool { return f >= 0 && f <= 1 }

// validLatency reports whether d is from 0 to maxFaultLatency.
func validLatency(d time.Duration) bool { return d >= 0 && d <= maxFaultLatency }

// Validate checks the ranges.
func (s FaultSettings) Validate() error {
	var errs []error
	if !validLatency(s.Latency) {
		errs = append(errs, fmt.Errorf("latency %s: want 0 to %s", s.Latency, maxFaultLatency))
	}
	if !validRate(s.LatencyRate) {
		errs = append(errs, fmt.Errorf("latency rate %g: want 0 to 1", s.LatencyRate))
	}
	if !validRate(s.ErrorRate) {
		errs = append(errs, fmt.Errorf("error rate %g: want 0 to 1", s.ErrorRate))
	}
	return errors.Join(errs...)
}

// faultsJSON is the wire form used by GET and POST /faults.
type faultsJSON struct {
	Latency     string  `json:"latency"`
	LatencyRate float64 `json:"latency_rate"`
	ErrorRate   float64 `json:"error_rate"`
	DBDown      bool    `json:"db_down"`
}

func (s FaultSettings) MarshalJSON() ([]byte, error) {
	return json.Marshal(faultsJSON{
		Latency:     s.Latency.String(),
		LatencyRate: s.LatencyRate,
		ErrorRate:   s.ErrorRate,
		DBDown:      s.DBDown,
	})
}

// faultPatch is a partial update: fields left out keep their value.
type faultPatch struct {
	Latency     *string  `json:"latency"`
	LatencyRate *float64 `json:"latency_rate"`
	ErrorRate   *float64 `json:"error_rate"`
	DBDown      *bool    `json:"db_down"`
}

// apply returns s with the patch merged in, or an error if the result is not
// valid.
func (p faultPatch) apply(s FaultSettings) (FaultSettings, error) {
	if p.Latency != nil {
		d, err := time.ParseDuration(*p.Latency)
		if err != nil {
			return s, fmt.Errorf("latency %q: want a duration such as 400ms", *p.Latency)
		}
		s.Latency = d
	}
	if p.LatencyRate != nil {
		s.LatencyRate = *p.LatencyRate
	}
	if p.ErrorRate != nil {
		s.ErrorRate = *p.ErrorRate
	}
	if p.DBDown != nil {
		s.DBDown = *p.DBDown
	}
	return s, s.Validate()
}

// Faults holds the live settings and injects them into app routes.
type Faults struct {
	mu       sync.RWMutex
	settings FaultSettings
	roll     func() float64 // uniform in [0, 1)
}

// NewFaults starts with the given settings.
func NewFaults(initial FaultSettings) *Faults {
	return &Faults{settings: initial, roll: rand.Float64}
}

// Get returns the current settings.
func (f *Faults) Get() FaultSettings {
	f.mu.RLock()
	defer f.mu.RUnlock()
	return f.settings
}

// Update merges a partial change into the settings and returns the settings
// now in force. An invalid change is rejected whole. The lock is held from
// read to write, so overlapping updates cannot undo each other.
func (f *Faults) Update(p faultPatch) (FaultSettings, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	next, err := p.apply(f.settings)
	if err != nil {
		return f.settings, err
	}
	f.settings = next
	return next, nil
}

// Set replaces all the settings, unchecked. Tests use it to start from a
// known state; to change live settings, use Update.
func (f *Faults) Set(s FaultSettings) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.settings = s
}

// DBDown is the gate the store checks before every query.
func (f *Faults) DBDown() bool { return f.Get().DBDown }

// Inject wraps an app route with the latency and error faults. Probes,
// metrics and admin routes are never wrapped.
func (f *Faults) Inject(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		s := f.Get()
		if s.Latency > 0 && f.roll() < s.LatencyRate {
			timer := time.NewTimer(s.Latency)
			select {
			case <-timer.C:
			case <-r.Context().Done():
				timer.Stop()
				return
			}
		}
		if s.ErrorRate > 0 && f.roll() < s.ErrorRate {
			writeError(w, r, http.StatusInternalServerError, "internal server error")
			return
		}
		next.ServeHTTP(w, r)
	})
}
