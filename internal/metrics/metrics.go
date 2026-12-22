// SPDX-License-Identifier: Apache-2.0
// Copyright The HeimdallOS Authors.

// Package metrics defines the Prometheus metrics of the discovery service.
package metrics

import (
	"context"
	"strings"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/collectors"
	"google.golang.org/grpc"
	"google.golang.org/grpc/status"

	"github.com/HeimdallOS/discovery-service/internal/state"
)

const namespace = "discovery"

// Metrics holds the collectors registered by the service.
type Metrics struct {
	Registry *prometheus.Registry

	requests         *prometheus.CounterVec
	requestDuration  *prometheus.HistogramVec
	hellos           *prometheus.CounterVec
	limitRejections  *prometheus.CounterVec
	gcRemoved        *prometheus.CounterVec
	snapshotErrors   prometheus.Counter
	snapshotDuration prometheus.Histogram
}

// New creates the metrics and registers them, together with gauges that read
// the current size of the state.
func New(st *state.State) *Metrics {
	m := &Metrics{
		Registry: prometheus.NewRegistry(),
		requests: prometheus.NewCounterVec(prometheus.CounterOpts{
			Namespace: namespace,
			Name:      "grpc_requests_total",
			Help:      "Number of finished gRPC calls by method and status code.",
		}, []string{"method", "code"}),
		requestDuration: prometheus.NewHistogramVec(prometheus.HistogramOpts{
			Namespace: namespace,
			Name:      "grpc_request_duration_seconds",
			Help:      "Duration of unary gRPC calls by method.",
			Buckets:   prometheus.ExponentialBuckets(0.0001, 4, 8),
		}, []string{"method"}),
		hellos: prometheus.NewCounterVec(prometheus.CounterOpts{
			Namespace: namespace,
			Name:      "hello_requests_total",
			Help:      "Number of Hello calls by client version.",
		}, []string{"client_version"}),
		limitRejections: prometheus.NewCounterVec(prometheus.CounterOpts{
			Namespace: namespace,
			Name:      "limit_rejections_total",
			Help:      "Number of requests rejected because they would exceed a limit.",
		}, []string{"limit"}),
		gcRemoved: prometheus.NewCounterVec(prometheus.CounterOpts{
			Namespace: namespace,
			Name:      "gc_removed_total",
			Help:      "Number of expired objects removed by garbage collection.",
		}, []string{"kind"}),
		snapshotErrors: prometheus.NewCounter(prometheus.CounterOpts{
			Namespace: namespace,
			Name:      "snapshot_errors_total",
			Help:      "Number of failed attempts to write the state snapshot.",
		}),
		snapshotDuration: prometheus.NewHistogram(prometheus.HistogramOpts{
			Namespace: namespace,
			Name:      "snapshot_duration_seconds",
			Help:      "Time taken to write the state snapshot.",
			Buckets:   prometheus.ExponentialBuckets(0.001, 4, 8),
		}),
	}

	gauge := func(name, help string, value func(state.Stats) int) prometheus.Collector {
		return prometheus.NewGaugeFunc(prometheus.GaugeOpts{
			Namespace: namespace,
			Name:      name,
			Help:      help,
		}, func() float64 { return float64(value(st.Stats())) })
	}

	m.Registry.MustRegister(
		collectors.NewGoCollector(),
		collectors.NewProcessCollector(collectors.ProcessCollectorOpts{}),
		m.requests,
		m.requestDuration,
		m.hellos,
		m.limitRejections,
		m.gcRemoved,
		m.snapshotErrors,
		m.snapshotDuration,
		gauge("clusters", "Number of clusters in memory.", func(s state.Stats) int { return s.Clusters }),
		gauge("affiliates", "Number of affiliates in memory.", func(s state.Stats) int { return s.Affiliates }),
		gauge("endpoints", "Number of affiliate endpoints in memory.", func(s state.Stats) int { return s.Endpoints }),
		gauge("watchers", "Number of open watch streams.", func(s state.Stats) int { return s.Watchers }),
		gauge("state_bytes", "Estimated memory taken by clusters and affiliates, in bytes.", func(s state.Stats) int { return int(s.Bytes) }),
	)

	return m
}

// ObserveHello counts a Hello call. Long or unusual version strings are folded into "other"
// to keep the label cardinality bounded.
func (m *Metrics) ObserveHello(clientVersion string) {
	m.hellos.WithLabelValues(sanitizeVersion(clientVersion)).Inc()
}

// ObserveLimit counts a rejection caused by the named limit.
func (m *Metrics) ObserveLimit(limit string) {
	m.limitRejections.WithLabelValues(limit).Inc()
}

// ObserveGC counts objects removed by a garbage collection pass.
func (m *Metrics) ObserveGC(res state.GCResult) {
	m.gcRemoved.WithLabelValues("cluster").Add(float64(res.Clusters))
	m.gcRemoved.WithLabelValues("affiliate").Add(float64(res.Affiliates))
	m.gcRemoved.WithLabelValues("endpoint").Add(float64(res.Endpoints))
}

// ObserveSnapshot records a snapshot write.
func (m *Metrics) ObserveSnapshot(d time.Duration, err error) {
	m.snapshotDuration.Observe(d.Seconds())

	if err != nil {
		m.snapshotErrors.Inc()
	}
}

// UnaryInterceptor counts unary calls and measures their duration.
func (m *Metrics) UnaryInterceptor() grpc.UnaryServerInterceptor {
	return func(ctx context.Context, req any, info *grpc.UnaryServerInfo, handler grpc.UnaryHandler) (any, error) {
		start := time.Now()
		resp, err := handler(ctx, req)
		method := shortMethod(info.FullMethod)

		m.requestDuration.WithLabelValues(method).Observe(time.Since(start).Seconds())
		m.requests.WithLabelValues(method, status.Code(err).String()).Inc()

		return resp, err
	}
}

// StreamInterceptor counts finished streaming calls.
func (m *Metrics) StreamInterceptor() grpc.StreamServerInterceptor {
	return func(srv any, ss grpc.ServerStream, info *grpc.StreamServerInfo, handler grpc.StreamHandler) error {
		err := handler(srv, ss)

		m.requests.WithLabelValues(shortMethod(info.FullMethod), status.Code(err).String()).Inc()

		return err
	}
}

func shortMethod(fullMethod string) string {
	if idx := strings.LastIndexByte(fullMethod, '/'); idx >= 0 {
		return fullMethod[idx+1:]
	}

	return fullMethod
}

func sanitizeVersion(v string) string {
	if v == "" {
		return "unknown"
	}

	if len(v) > 32 {
		return "other"
	}

	for _, r := range v {
		if !versionRune(r) {
			return "other"
		}
	}

	return v
}

func versionRune(r rune) bool {
	switch {
	case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9':
		return true
	case r == '.', r == '-', r == '+', r == '_':
		return true
	default:
		return false
	}
}
