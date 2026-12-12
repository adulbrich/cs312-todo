package main

import (
	"io"
	"log/slog"
	"strings"
	"time"
)

// newLogger writes one JSON object per line, using the field names the
// course's log activities already use: timestamp, level, service, message.
func newLogger(w io.Writer, level slog.Level) *slog.Logger {
	h := slog.NewJSONHandler(w, &slog.HandlerOptions{
		Level: level,
		ReplaceAttr: func(groups []string, a slog.Attr) slog.Attr {
			if len(groups) > 0 {
				return a
			}
			switch a.Key {
			case slog.TimeKey:
				a.Key = "timestamp"
				a.Value = slog.StringValue(a.Value.Time().UTC().Format("2006-01-02T15:04:05.000Z07:00"))
			case slog.LevelKey:
				a.Value = slog.StringValue(strings.ToLower(a.Value.String()))
			case slog.MessageKey:
				a.Key = "message"
			}
			return a
		},
	})
	return slog.New(h).With("service", "cs312-todo")
}

// durationMS rounds to microseconds so fast requests do not log as 0.
func durationMS(d time.Duration) float64 {
	return float64(d.Microseconds()) / 1000
}
