package main

import (
	"log/slog"
	"strings"
	"testing"
	"time"
)

func env(m map[string]string) func(string) string {
	return func(k string) string { return m[k] }
}

func TestConfigDefaults(t *testing.T) {
	cfg, err := LoadConfig(env(nil))
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Port != "8080" || cfg.DBPath != "todo.db" || cfg.Title != "cs312-todo" || cfg.Seed != "" {
		t.Fatalf("defaults = %+v", cfg)
	}
	if cfg.AllowReset || cfg.AllowFaults || cfg.LogLevel != slog.LevelInfo {
		t.Fatalf("defaults = %+v", cfg)
	}
	if cfg.Faults != (FaultSettings{LatencyRate: 1}) {
		t.Fatalf("default faults = %+v", cfg.Faults)
	}
}

// A ConfigMap value written as a YAML block (message: |) ends in a newline,
// which would split the page's <h1> across two lines.
func TestConfigTrimsTitle(t *testing.T) {
	for in, want := range map[string]string{
		"abc123's tasks\n": "abc123's tasks",
		"  ops tasks  ":    "ops tasks",
		" \n":              "cs312-todo",
	} {
		cfg, err := LoadConfig(env(map[string]string{"TITLE": in}))
		if err != nil {
			t.Fatal(err)
		}
		if cfg.Title != want {
			t.Errorf("TITLE=%q gives title %q, want %q", in, cfg.Title, want)
		}
	}
}

func TestConfigParsesEverything(t *testing.T) {
	cfg, err := LoadConfig(env(map[string]string{
		"PORT": "9090", "DB_PATH": ":memory:", "SEED": "demo", "TITLE": "ops tasks",
		"ALLOW_RESET": "true", "ALLOW_FAULTS": "1", "LOG_LEVEL": "debug",
		"FAULT_LATENCY": "400ms", "FAULT_LATENCY_RATE": "0.05", "FAULT_ERROR_RATE": "0.02", "FAULT_DB_DOWN": "true",
	}))
	if err != nil {
		t.Fatal(err)
	}
	want := FaultSettings{Latency: 400 * time.Millisecond, LatencyRate: 0.05, ErrorRate: 0.02, DBDown: true}
	if cfg.Faults != want {
		t.Errorf("faults = %+v, want %+v", cfg.Faults, want)
	}
	if cfg.Port != "9090" || cfg.DBPath != ":memory:" || cfg.Seed != "demo" || cfg.Title != "ops tasks" ||
		!cfg.AllowReset || !cfg.AllowFaults || cfg.LogLevel != slog.LevelDebug {
		t.Errorf("config = %+v", cfg)
	}
}

func TestConfigReportsEveryBadVariable(t *testing.T) {
	_, err := LoadConfig(env(map[string]string{
		"PORT": "eighty", "SEED": "prod", "ALLOW_RESET": "yes please", "FAULT_LATENCY": "fast",
		"FAULT_ERROR_RATE": "1.5", "LOG_LEVEL": "loud",
	}))
	if err == nil {
		t.Fatal("expected an error")
	}
	for _, name := range []string{"PORT", "SEED", "ALLOW_RESET", "FAULT_LATENCY", "FAULT_ERROR_RATE", "LOG_LEVEL"} {
		if !strings.Contains(err.Error(), name) {
			t.Errorf("error does not mention %s: %v", name, err)
		}
	}
}

func TestAccentByMajorVersion(t *testing.T) {
	cases := map[string]struct{ accent, badge string }{
		"v1.0.0":       {"#2563eb", "v1"},
		"v1.4.2":       {"#2563eb", "v1"},
		"v2.0.0":       {"#16a34a", "v2"},
		"v6.0.0":       {"#2563eb", "v6"},
		"dev":          {devAccent, "dev"},
		"main-1a2b3c4": {devAccent, "main-1a2b3c4"},
		"v0.9.0":       {devAccent, "v0.9.0"},
	}
	for v, want := range cases {
		if got := accentFor(v); got != want.accent {
			t.Errorf("accentFor(%q) = %s, want %s", v, got, want.accent)
		}
		if got := badgeFor(v); got != want.badge {
			t.Errorf("badgeFor(%q) = %s, want %s", v, got, want.badge)
		}
	}
}

// Out-of-range and non-numeric fault values must name the variable.
func TestConfigRejectsBadFaultValues(t *testing.T) {
	cases := []struct{ name, value string }{
		{"FAULT_LATENCY", "2m"},
		{"FAULT_LATENCY", "-1s"},
		{"FAULT_LATENCY_RATE", "-1"},
		{"FAULT_LATENCY_RATE", "NaN"},
		{"FAULT_ERROR_RATE", "1.5"},
		{"FAULT_ERROR_RATE", "NaN"},
		{"FAULT_ERROR_RATE", "Inf"},
	}
	for _, c := range cases {
		_, err := LoadConfig(env(map[string]string{c.name: c.value}))
		if err == nil || !strings.Contains(err.Error(), c.name) {
			t.Errorf("%s=%s: error = %v, want one naming %s", c.name, c.value, err, c.name)
		}
	}
}
