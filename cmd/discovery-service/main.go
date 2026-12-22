// SPDX-License-Identifier: Apache-2.0
// Copyright The HeimdallOS Authors.

// Command discovery-service runs a cluster discovery service compatible with
// the discovery protocol used by HeimdallOS and Talos Linux nodes.
package main

import (
	"context"
	"flag"
	"fmt"
	"log/slog"
	"os"
	"os/signal"
	"syscall"

	"github.com/HeimdallOS/discovery-service/pkg/service"
)

// version is set at build time with -ldflags "-X main.version=...".
var version = "dev"

func main() {
	if err := run(); err != nil {
		fmt.Fprintln(os.Stderr, "error:", err)
		os.Exit(1)
	}
}

func run() error {
	cfg := service.DefaultConfig()

	fs := flag.NewFlagSet("discovery-service", flag.ContinueOnError)

	fs.StringVar(&cfg.ListenAddr, "listen-addr", cfg.ListenAddr, "gRPC listen address")
	fs.StringVar(&cfg.HTTPAddr, "metrics-addr", cfg.HTTPAddr, "HTTP listen address for /metrics and /healthz (empty disables it)")
	fs.StringVar(&cfg.TLSCertFile, "tls-cert-file", "", "PEM certificate for the gRPC listener; enables TLS together with --tls-key-file")
	fs.StringVar(&cfg.TLSKeyFile, "tls-key-file", "", "PEM private key for the gRPC listener")
	fs.StringVar(&cfg.ClientIPHeader, "client-ip-header", "",
		"request header with the client address set by a trusted reverse proxy, for example x-real-ip (empty uses the TCP peer address)")
	fs.StringVar(&cfg.ClusterID, "cluster-id", "", "accept only this cluster ID and reject requests for others (empty accepts every cluster)")
	fs.StringVar(&cfg.SnapshotPath, "snapshot-path", "", "file to save the state to periodically and restore it from on start (empty disables snapshots)")
	fs.DurationVar(&cfg.SnapshotInterval, "snapshot-interval", cfg.SnapshotInterval, "interval between state snapshots")
	fs.DurationVar(&cfg.GCInterval, "gc-interval", cfg.GCInterval, "interval between removals of expired affiliates and endpoints")
	fs.IntVar(&cfg.MaxRecvMsgSize, "max-request-size", cfg.MaxRecvMsgSize, "maximum size of one gRPC request in bytes")

	fs.IntVar(&cfg.Limits.MaxClusters, "max-clusters", cfg.Limits.MaxClusters, "maximum number of clusters")
	fs.IntVar(&cfg.Limits.MaxAffiliatesPerCluster, "max-affiliates-per-cluster", cfg.Limits.MaxAffiliatesPerCluster, "maximum number of affiliates (nodes) in one cluster")
	fs.IntVar(&cfg.Limits.MaxEndpointsPerAffiliate, "max-endpoints-per-affiliate", cfg.Limits.MaxEndpointsPerAffiliate, "maximum number of endpoints stored for one affiliate")
	fs.IntVar(&cfg.Limits.MaxWatchersPerCluster, "max-watchers-per-cluster", cfg.Limits.MaxWatchersPerCluster, "maximum number of open watch streams for one cluster")
	fs.IntVar(&cfg.Limits.MaxAffiliateDataSize, "max-affiliate-data-size", cfg.Limits.MaxAffiliateDataSize, "maximum size of encrypted affiliate data in bytes")
	fs.Int64Var(&cfg.Limits.MaxTotalBytes, "max-total-bytes", cfg.Limits.MaxTotalBytes,
		"memory budget in bytes for all clusters together; requests over it fail with RESOURCE_EXHAUSTED (0 uses a quarter of the container memory limit, or 128 MiB without a limit)")
	fs.IntVar(&cfg.Limits.MaxWatchers, "max-watchers", cfg.Limits.MaxWatchers, "maximum number of open watch streams for all clusters together")
	fs.IntVar(&cfg.Limits.MaxAffiliatesPerClient, "max-affiliates-per-client", cfg.Limits.MaxAffiliatesPerClient,
		"maximum number of affiliates that one client address (an IPv6 /64) may create")
	fs.DurationVar(&cfg.Limits.MaxTTL, "max-ttl", cfg.Limits.MaxTTL, "upper bound for the TTL requested by clients")

	logLevel := fs.String("log-level", "info", "log level: debug, info, warn or error")
	showVersion := fs.Bool("version", false, "print the version and exit")

	if err := fs.Parse(os.Args[1:]); err != nil {
		if err == flag.ErrHelp {
			return nil
		}

		return err
	}

	if *showVersion {
		fmt.Println(version)

		return nil
	}

	var level slog.Level
	if err := level.UnmarshalText([]byte(*logLevel)); err != nil {
		return fmt.Errorf("invalid --log-level: %w", err)
	}

	logger := slog.New(slog.NewJSONHandler(os.Stderr, &slog.HandlerOptions{Level: level}))
	logger.Info("starting discovery-service", "version", version)

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	return service.Run(ctx, cfg, logger, nil)
}
