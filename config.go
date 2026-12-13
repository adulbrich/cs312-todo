package main

import (
	"errors"
	"fmt"
	"log/slog"
	"strconv"
	"strings"
	"time"
)

// Config is everything the app reads from the environment.
type Config struct {
	Port        string
	DBPath      string
	Seed        string
	AllowReset  bool
	AllowFaults bool
	Faults      FaultSettings
	Title       string
	LogLevel    slog.Level
}

// LoadConfig reads the configuration through getenv (os.Getenv in main) and
// reports every invalid variable at once.
func LoadConfig(getenv func(string) string) (Config, error) {
	cfg := Config{
		Port:   "8080",
		DBPath: "todo.db",
		Title:  "cs312-todo",
		Faults: FaultSettings{LatencyRate: 1},
	}
	var errs []error
	fail := func(name, value, want string) {
		errs = append(errs, fmt.Errorf("%s=%q: %s", name, value, want))
	}

	if v := getenv("PORT"); v != "" {
		if n, err := strconv.Atoi(v); err != nil || n < 1 || n > 65535 {
			fail("PORT", v, "want a port number from 1 to 65535")
		} else {
			cfg.Port = v
		}
	}
	if v := getenv("DB_PATH"); v != "" {
		cfg.DBPath = v
	}
	// Trimmed because a ConfigMap value written as a YAML block ends in "\n".
	if v := strings.TrimSpace(getenv("TITLE")); v != "" {
		cfg.Title = v
	}
	switch v := getenv("SEED"); v {
	case "", "demo":
		cfg.Seed = v
	default:
		fail("SEED", v, `want "demo" or unset`)
	}

	boolVar := func(name string, dst *bool) {
		v := getenv(name)
		if v == "" {
			return
		}
		b, err := strconv.ParseBool(v)
		if err != nil {
			fail(name, v, "want true or false")
			return
		}
		*dst = b
	}
	boolVar("ALLOW_RESET", &cfg.AllowReset)
	boolVar("ALLOW_FAULTS", &cfg.AllowFaults)
	boolVar("FAULT_DB_DOWN", &cfg.Faults.DBDown)

	if v := getenv("FAULT_LATENCY"); v != "" {
		d, err := time.ParseDuration(v)
		switch {
		case err != nil:
			fail("FAULT_LATENCY", v, "want a duration such as 400ms")
		case d < 0 || d > maxFaultLatency:
			fail("FAULT_LATENCY", v, "want a duration from 0s to "+maxFaultLatency.String())
		default:
			cfg.Faults.Latency = d
		}
	}
	rateVar := func(name string, dst *float64) {
		v := getenv(name)
		if v == "" {
			return
		}
		f, err := strconv.ParseFloat(v, 64)
		if err != nil || !validRate(f) {
			fail(name, v, "want a number from 0 to 1")
			return
		}
		*dst = f
	}
	rateVar("FAULT_LATENCY_RATE", &cfg.Faults.LatencyRate)
	rateVar("FAULT_ERROR_RATE", &cfg.Faults.ErrorRate)

	if v := getenv("LOG_LEVEL"); v != "" {
		var level slog.Level
		if err := level.UnmarshalText([]byte(strings.ToUpper(v))); err != nil {
			fail("LOG_LEVEL", v, "want debug, info, warn or error")
		} else {
			cfg.LogLevel = level
		}
	}

	return cfg, errors.Join(errs...)
}
