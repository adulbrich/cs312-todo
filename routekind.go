package main

import (
	"context"
	"log/slog"
)

// routeKind is everything the app decides per kind of route rather than per
// handler. Handler gives each route its kind, and nothing else decides by path.
type routeKind struct {
	faulted    bool                        // latency and error faults apply
	jsonErrors bool                        // errors are JSON, not plain text
	measured   bool                        // counted in the request histogram
	logLevel   func(status int) slog.Level // level of the request's log line
}

var (
	pageRoute = routeKind{faulted: true, measured: true, logLevel: infoOrError}
	apiRoute  = routeKind{faulted: true, jsonErrors: true, measured: true, logLevel: infoOrError}
	// Probes and scrapes arrive every few seconds; show them only when they
	// fail or when LOG_LEVEL=debug.
	probeRoute = routeKind{measured: true, logLevel: debugOrWarn}
	resetRoute = routeKind{jsonErrors: true, measured: true, logLevel: infoOrError}
	// Requests to /faults would give away the cause of an incident, so they
	// stay out of the metrics and the default logs.
	faultsRoute = routeKind{jsonErrors: true, logLevel: alwaysDebug}
	// unmatchedRoute is for requests that match no route: a 404, a 405, or a
	// redirect to a cleaned path that has no route either.
	unmatchedRoute = routeKind{measured: true, logLevel: infoOrError}
)

func infoOrError(status int) slog.Level {
	if status >= 500 {
		return slog.LevelError
	}
	return slog.LevelInfo
}

func debugOrWarn(status int) slog.Level {
	if status >= 400 {
		return slog.LevelWarn
	}
	return slog.LevelDebug
}

func alwaysDebug(int) slog.Level { return slog.LevelDebug }

type routeKindKey struct{}

// routeKindFrom returns the kind that observe stored for this request.
func routeKindFrom(ctx context.Context) routeKind {
	kind, _ := ctx.Value(routeKindKey{}).(routeKind)
	return kind
}
