// SPDX-License-Identifier: Apache-2.0
// Copyright The HeimdallOS Authors.

// Package service wires the state, the gRPC server, the HTTP endpoint for metrics
// and health checks, garbage collection and snapshots into one runnable service.
package service

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"sync"
	"time"

	"github.com/prometheus/client_golang/prometheus/promhttp"
	serverpb "github.com/siderolabs/discovery-api/api/v1alpha1/server/pb"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/keepalive"

	"github.com/HeimdallOS/discovery-service/internal/certs"
	"github.com/HeimdallOS/discovery-service/internal/metrics"
	"github.com/HeimdallOS/discovery-service/internal/server"
	"github.com/HeimdallOS/discovery-service/internal/state"
)

// Config is the service configuration, usually built from command-line flags.
type Config struct {
	// ListenAddr is the gRPC listen address.
	ListenAddr string
	// HTTPAddr is the listen address for /metrics and /healthz. Empty disables it.
	HTTPAddr string

	// TLSCertFile and TLSKeyFile enable TLS on the gRPC listener when both are set.
	TLSCertFile string
	TLSKeyFile  string

	// ClientIPHeader is the header set by a trusted proxy with the client address.
	ClientIPHeader string

	// ClusterID, when set, restricts the service to this one cluster: requests
	// for other cluster IDs fail with PERMISSION_DENIED. A service that runs on
	// the control plane of a cluster sets it to the ID of that cluster.
	ClusterID string

	// SnapshotPath enables periodic snapshots to this file and restore on start.
	SnapshotPath     string
	SnapshotInterval time.Duration

	GCInterval time.Duration

	// MaxRecvMsgSize limits the size of one gRPC request.
	MaxRecvMsgSize int
	// ShutdownTimeout bounds the graceful stop of the gRPC server.
	ShutdownTimeout time.Duration

	Limits Limits
}

// Limits bound what clients can make the service store.
type Limits = state.Limits

// DefaultLimits returns the limits used by the command-line flags.
// Limits.MaxTotalBytes is zero: Run then derives the memory budget from the
// memory limit of the container.
func DefaultLimits() Limits {
	limits := state.DefaultLimits()
	limits.MaxTotalBytes = 0

	return limits
}

// DefaultConfig returns the defaults used by the command-line flags.
func DefaultConfig() Config {
	return Config{
		ListenAddr:       ":3000",
		HTTPAddr:         ":2122",
		SnapshotInterval: time.Minute,
		GCInterval:       time.Minute,
		MaxRecvMsgSize:   256 * 1024,
		ShutdownTimeout:  10 * time.Second,
		Limits:           DefaultLimits(),
	}
}

// Validate checks the configuration for values the service cannot run with.
func (cfg Config) Validate() error {
	switch {
	case cfg.ListenAddr == "":
		return errors.New("listen address must be set")
	case cfg.GCInterval <= 0:
		return errors.New("garbage collection interval must be positive")
	case cfg.SnapshotPath != "" && cfg.SnapshotInterval <= 0:
		return errors.New("snapshot interval must be positive")
	case cfg.MaxRecvMsgSize <= 0:
		return errors.New("maximum request size must be positive")
	case cfg.Limits.MaxTTL <= 0:
		return errors.New("maximum TTL must be positive")
	}

	return nil
}

// Addrs reports the addresses the service actually listens on.
type Addrs struct {
	GRPC net.Addr
	HTTP net.Addr
}

// Run starts the service and blocks until ctx is canceled. If ready is not nil,
// it is called once both listeners are open.
//
//nolint:gocognit,gocyclo,cyclop
func Run(ctx context.Context, cfg Config, logger *slog.Logger, ready func(Addrs)) error {
	if err := cfg.Validate(); err != nil {
		return err
	}

	var stateOpts []state.Option

	if cfg.ClusterID != "" {
		stateOpts = append(stateOpts, state.WithOnlyCluster(cfg.ClusterID))
	}

	if cfg.Limits.MaxTotalBytes == 0 {
		cfg.Limits.MaxTotalBytes = memoryBudget(cgroupMemoryFiles)
	}

	logger.Info("memory budget for the state", "bytes", cfg.Limits.MaxTotalBytes)

	st := state.New(cfg.Limits, stateOpts...)
	m := metrics.New(st)

	if cfg.SnapshotPath != "" {
		restored, err := st.LoadFile(cfg.SnapshotPath)
		if err != nil {
			// A broken snapshot must not keep the service down: nodes republish
			// their data within the TTL anyway.
			logger.Error("failed to restore snapshot, starting with empty state", "path", cfg.SnapshotPath, "error", err)
		} else {
			logger.Info("restored snapshot", "path", cfg.SnapshotPath, "affiliates", restored)
		}
	}

	grpcOpts := []grpc.ServerOption{
		grpc.ChainUnaryInterceptor(m.UnaryInterceptor()),
		grpc.ChainStreamInterceptor(m.StreamInterceptor()),
		grpc.MaxRecvMsgSize(cfg.MaxRecvMsgSize),
		// Clients send keepalive pings every 10 seconds or more, also without
		// active streams; the gRPC default policy would reject them as too frequent.
		grpc.KeepaliveEnforcementPolicy(keepalive.EnforcementPolicy{
			MinTime:             5 * time.Second,
			PermitWithoutStream: true,
		}),
		grpc.KeepaliveParams(keepalive.ServerParameters{
			Time:    time.Minute,
			Timeout: 20 * time.Second,
		}),
	}

	switch {
	case cfg.TLSCertFile != "" && cfg.TLSKeyFile != "":
		reloader, err := certs.NewReloader(cfg.TLSCertFile, cfg.TLSKeyFile)
		if err != nil {
			return err
		}

		grpcOpts = append(grpcOpts, grpc.Creds(credentials.NewTLS(&tls.Config{
			MinVersion:     tls.VersionTLS12,
			GetCertificate: reloader.GetCertificate,
		})))
	case cfg.TLSCertFile != "" || cfg.TLSKeyFile != "":
		return errors.New("both --tls-cert-file and --tls-key-file must be set to enable TLS")
	}

	shutdown := make(chan struct{})

	grpcServer := grpc.NewServer(grpcOpts...)
	serverpb.RegisterClusterServer(grpcServer, server.New(st, shutdown, server.Options{
		ClientIPHeader: cfg.ClientIPHeader,
		ClusterID:      cfg.ClusterID,
		Metrics:        m,
		Logger:         logger,
	}))

	var lc net.ListenConfig

	grpcListener, err := lc.Listen(ctx, "tcp", cfg.ListenAddr)
	if err != nil {
		return fmt.Errorf("error listening on %q: %w", cfg.ListenAddr, err)
	}

	addrs := Addrs{GRPC: grpcListener.Addr()}

	var httpServer *http.Server

	if cfg.HTTPAddr != "" {
		httpListener, err := lc.Listen(ctx, "tcp", cfg.HTTPAddr)
		if err != nil {
			grpcListener.Close() //nolint:errcheck

			return fmt.Errorf("error listening on %q: %w", cfg.HTTPAddr, err)
		}

		addrs.HTTP = httpListener.Addr()

		mux := http.NewServeMux()
		mux.Handle("/metrics", promhttp.HandlerFor(m.Registry, promhttp.HandlerOpts{}))
		mux.HandleFunc("/healthz", func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "text/plain; charset=utf-8")
			w.Write([]byte("ok\n")) //nolint:errcheck
		})

		httpServer = &http.Server{Handler: mux, ReadHeaderTimeout: 10 * time.Second}

		go func() {
			if err := httpServer.Serve(httpListener); err != nil && !errors.Is(err, http.ErrServerClosed) {
				logger.Error("HTTP server failed", "error", err)
			}
		}()
	}

	var wg sync.WaitGroup

	bgCtx, bgCancel := context.WithCancel(ctx)
	defer bgCancel()

	wg.Go(func() { runGC(bgCtx, st, m, cfg.GCInterval, logger) })

	if cfg.SnapshotPath != "" {
		wg.Go(func() { runSnapshots(bgCtx, st, m, cfg.SnapshotPath, cfg.SnapshotInterval, logger) })
	}

	grpcErr := make(chan error, 1)

	go func() { grpcErr <- grpcServer.Serve(grpcListener) }()

	logger.Info("discovery service started", "grpc", addrs.GRPC.String(), "http", cfg.HTTPAddr, "tls", cfg.TLSCertFile != "", "single_cluster", cfg.ClusterID != "")

	if ready != nil {
		ready(addrs)
	}

	var serveErr error

	select {
	case <-ctx.Done():
	case serveErr = <-grpcErr:
	}

	logger.Info("shutting down")

	close(shutdown)
	stopGRPC(grpcServer, cfg.ShutdownTimeout)

	if httpServer != nil {
		shutdownCtx, cancel := context.WithTimeout(context.Background(), cfg.ShutdownTimeout)
		httpServer.Shutdown(shutdownCtx) //nolint:errcheck,contextcheck
		cancel()
	}

	bgCancel()
	wg.Wait()

	if cfg.SnapshotPath != "" {
		if err := saveSnapshot(st, m, cfg.SnapshotPath); err != nil {
			logger.Error("failed to write final snapshot", "path", cfg.SnapshotPath, "error", err)
		} else {
			logger.Info("wrote final snapshot", "path", cfg.SnapshotPath)
		}
	}

	return serveErr
}

func stopGRPC(s *grpc.Server, timeout time.Duration) {
	done := make(chan struct{})

	go func() {
		s.GracefulStop()
		close(done)
	}()

	select {
	case <-done:
	case <-time.After(timeout):
		s.Stop()
		<-done
	}
}

func runGC(ctx context.Context, st *state.State, m *metrics.Metrics, interval time.Duration, logger *slog.Logger) {
	ticker := time.NewTicker(interval)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}

		res := st.GC()
		m.ObserveGC(res)

		if res.Affiliates > 0 || res.Clusters > 0 {
			logger.Debug("garbage collection", "clusters", res.Clusters, "affiliates", res.Affiliates, "endpoints", res.Endpoints)
		}
	}
}

func runSnapshots(ctx context.Context, st *state.State, m *metrics.Metrics, path string, interval time.Duration, logger *slog.Logger) {
	ticker := time.NewTicker(interval)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}

		if err := saveSnapshot(st, m, path); err != nil {
			logger.Error("failed to write snapshot", "path", path, "error", err)
		}
	}
}

func saveSnapshot(st *state.State, m *metrics.Metrics, path string) error {
	start := time.Now()
	err := st.SaveFile(path)
	m.ObserveSnapshot(time.Since(start), err)

	return err
}
