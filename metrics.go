package main

import (
	"context"
	"net/http"
	"runtime"
	"strconv"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/collectors"
	"github.com/prometheus/client_golang/prometheus/promhttp"
)

// Metrics owns the Prometheus registry. Names follow podinfo's where they
// overlap, so queries written for podinfo work here too.
type Metrics struct {
	registry *prometheus.Registry
	duration *prometheus.HistogramVec
}

// NewMetrics registers the HTTP histogram, build info, task counts, and the
// standard Go, process and database pool collectors.
func NewMetrics(version string, store *Store) *Metrics {
	reg := prometheus.NewRegistry()
	duration := prometheus.NewHistogramVec(prometheus.HistogramOpts{
		Name: "http_request_duration_seconds",
		Help: "Duration of HTTP requests in seconds, by method, route and status.",
		// The default buckets plus 0.3, the course SLO's latency threshold.
		Buckets: []float64{.005, .01, .025, .05, .1, .25, .3, .5, 1, 2.5, 5, 10},
	}, []string{"method", "path", "status"})
	build := prometheus.NewGaugeVec(prometheus.GaugeOpts{
		Name: "todo_build_info",
		Help: "Always 1; the labels carry the running version.",
	}, []string{"version", "goversion"})
	build.WithLabelValues(version, runtime.Version()).Set(1)

	reg.MustRegister(
		duration,
		build,
		&tasksCollector{store: store, desc: prometheus.NewDesc(
			"todo_tasks", "Tasks in the database, by state.", []string{"state"}, nil)},
		collectors.NewGoCollector(),
		collectors.NewProcessCollector(collectors.ProcessCollectorOpts{}),
		collectors.NewDBStatsCollector(store.DB(), "todo"),
	)
	return &Metrics{registry: reg, duration: duration}
}

// Observe records one finished request.
func (m *Metrics) Observe(method, path string, status int, elapsed time.Duration) {
	m.duration.WithLabelValues(methodLabel(method), path, strconv.Itoa(status)).Observe(elapsed.Seconds())
}

// methodLabel keeps the label set fixed: HTTP accepts any token as a method,
// and recording each one would let clients create unbounded time series.
func methodLabel(method string) string {
	switch method {
	case http.MethodGet, http.MethodHead, http.MethodPost, http.MethodPut,
		http.MethodPatch, http.MethodDelete, http.MethodOptions:
		return method
	}
	return "OTHER"
}

// Handler serves /metrics.
func (m *Metrics) Handler() http.Handler {
	return promhttp.HandlerFor(m.registry, promhttp.HandlerOpts{})
}

// tasksCollector queries the database at scrape time, so every pod sharing a
// database reports the same counts. When the database is unavailable the
// metric is left out of the scrape.
type tasksCollector struct {
	store *Store
	desc  *prometheus.Desc
}

func (c *tasksCollector) Describe(ch chan<- *prometheus.Desc) { ch <- c.desc }

func (c *tasksCollector) Collect(ch chan<- prometheus.Metric) {
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	open, done, err := c.store.Counts(ctx)
	if err != nil {
		return
	}
	ch <- prometheus.MustNewConstMetric(c.desc, prometheus.GaugeValue, float64(open), "open")
	ch <- prometheus.MustNewConstMetric(c.desc, prometheus.GaugeValue, float64(done), "done")
}
