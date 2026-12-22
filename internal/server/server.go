// SPDX-License-Identifier: Apache-2.0
// Copyright The HeimdallOS Authors.

// Package server implements the Cluster gRPC service of the discovery protocol.
package server

import (
	"context"
	"errors"
	"log/slog"
	"net"
	"net/netip"
	"strings"

	serverpb "github.com/siderolabs/discovery-api/api/v1alpha1/server/pb"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/peer"
	"google.golang.org/grpc/status"

	"github.com/HeimdallOS/discovery-service/internal/metrics"
	"github.com/HeimdallOS/discovery-service/internal/state"
)

// Options configures the server.
type Options struct {
	// ClientIPHeader is the request header (gRPC metadata key) that carries the
	// client address set by a trusted reverse proxy, for example "x-real-ip".
	// When empty, the address of the TCP peer is used.
	ClientIPHeader string
	// Metrics is optional.
	Metrics *metrics.Metrics
	// Logger is optional.
	Logger *slog.Logger
	// ClusterID, when set, is the only cluster the server accepts. Requests for
	// any other cluster fail with codes.PermissionDenied, so a service that runs
	// inside one cluster cannot be used as a discovery service by others.
	ClusterID string
}

// Server implements serverpb.ClusterServer on top of state.State.
type Server struct {
	serverpb.UnimplementedClusterServer

	state    *state.State
	opts     Options
	shutdown <-chan struct{}
}

// New creates a server. Watch streams end with codes.Unavailable once shutdown
// is closed, so that a graceful stop of the gRPC server does not wait for them.
func New(st *state.State, shutdown <-chan struct{}, opts Options) *Server {
	if opts.Logger == nil {
		opts.Logger = slog.New(slog.DiscardHandler)
	}

	opts.ClientIPHeader = strings.ToLower(opts.ClientIPHeader)

	return &Server{state: st, opts: opts, shutdown: shutdown}
}

// Hello returns the client address as seen by the server. It never redirects.
func (s *Server) Hello(ctx context.Context, req *serverpb.HelloRequest) (*serverpb.HelloResponse, error) {
	// Hello only reports the client address, so a request without a cluster ID passes.
	if req.GetClusterId() != "" {
		if err := s.checkCluster(req.GetClusterId()); err != nil {
			return nil, err
		}
	}

	if s.opts.Metrics != nil {
		s.opts.Metrics.ObserveHello(req.GetClientVersion())
	}

	resp := &serverpb.HelloResponse{}

	if addr, ok := s.clientAddr(ctx); ok {
		resp.ClientIp = addr.AsSlice()
	}

	return resp, nil
}

// AffiliateUpdate creates or updates an affiliate.
func (s *Server) AffiliateUpdate(ctx context.Context, req *serverpb.AffiliateUpdateRequest) (*serverpb.AffiliateUpdateResponse, error) {
	if err := s.checkCluster(req.GetClusterId()); err != nil {
		return nil, err
	}

	if req.GetTtl() == nil {
		return nil, status.Error(codes.InvalidArgument, "ttl is required")
	}

	if err := req.GetTtl().CheckValid(); err != nil {
		return nil, status.Errorf(codes.InvalidArgument, "invalid ttl: %v", err)
	}

	err := s.state.UpdateFrom(s.clientKey(ctx), req.GetClusterId(), req.GetAffiliateId(), req.AffiliateData, req.GetAffiliateEndpoints(), req.GetTtl().AsDuration())
	if err != nil {
		return nil, s.toStatus(err)
	}

	return &serverpb.AffiliateUpdateResponse{}, nil
}

// AffiliateDelete removes an affiliate.
func (s *Server) AffiliateDelete(_ context.Context, req *serverpb.AffiliateDeleteRequest) (*serverpb.AffiliateDeleteResponse, error) {
	if err := s.checkCluster(req.GetClusterId()); err != nil {
		return nil, err
	}

	if err := s.state.Delete(req.GetClusterId(), req.GetAffiliateId()); err != nil {
		return nil, s.toStatus(err)
	}

	return &serverpb.AffiliateDeleteResponse{}, nil
}

// List returns the affiliates of a cluster.
func (s *Server) List(_ context.Context, req *serverpb.ListRequest) (*serverpb.ListResponse, error) {
	if err := s.checkCluster(req.GetClusterId()); err != nil {
		return nil, err
	}

	affiliates, err := s.state.List(req.GetClusterId())
	if err != nil {
		return nil, s.toStatus(err)
	}

	return &serverpb.ListResponse{Affiliates: toProto(affiliates)}, nil
}

// Watch sends a snapshot of the cluster, then every change as it happens.
func (s *Server) Watch(req *serverpb.WatchRequest, stream serverpb.Cluster_WatchServer) error {
	if err := s.checkCluster(req.GetClusterId()); err != nil {
		return err
	}

	watcher, snapshot, err := s.state.Watch(req.GetClusterId())
	if err != nil {
		return s.toStatus(err)
	}

	defer watcher.Stop()

	if err = stream.Send(&serverpb.WatchResponse{Affiliates: toProto(snapshot)}); err != nil {
		return err
	}

	ctx := stream.Context()

	for {
		select {
		case <-ctx.Done():
			return nil
		case <-s.shutdown:
			return status.Error(codes.Unavailable, "server is shutting down")
		case ev, ok := <-watcher.Events():
			if !ok {
				if watcher.Lagged() {
					return status.Error(codes.Aborted, "watch stream fell behind the updates; reconnect to receive a fresh snapshot")
				}

				return status.Error(codes.Unavailable, "watch stream closed")
			}

			resp := &serverpb.WatchResponse{
				Affiliates: toProto([]state.Affiliate{ev.Affiliate}),
				Deleted:    ev.Deleted,
			}

			if err = stream.Send(resp); err != nil {
				return err
			}
		}
	}
}

// checkCluster rejects requests for a cluster other than the one the server is
// restricted to.
func (s *Server) checkCluster(clusterID string) error {
	if s.opts.ClusterID == "" || clusterID == s.opts.ClusterID {
		return nil
	}

	if clusterID == "" {
		return status.Error(codes.PermissionDenied, "this discovery service serves a single cluster; the request names no cluster")
	}

	return status.Errorf(codes.PermissionDenied, "this discovery service serves a single cluster, not cluster %q", clusterID)
}

func (s *Server) toStatus(err error) error {
	var se *state.Error
	if !errors.As(err, &se) {
		s.opts.Logger.Error("internal error", "error", err)

		return status.Error(codes.Internal, "internal error")
	}

	switch se.Kind {
	case state.KindLimitExceeded:
		if s.opts.Metrics != nil {
			s.opts.Metrics.ObserveLimit(se.Limit)
		}

		return status.Error(codes.ResourceExhausted, se.Msg)
	case state.KindInvalidArgument:
		return status.Error(codes.InvalidArgument, se.Msg)
	default:
		return status.Error(codes.Internal, se.Msg)
	}
}

// clientKey names the client for Limits.MaxAffiliatesPerClient: its IPv4
// address, or the /64 network of its IPv6 address, because one host usually
// owns a whole /64. It is empty when the address is unknown.
func (s *Server) clientKey(ctx context.Context) string {
	addr, ok := s.clientAddr(ctx)
	if !ok {
		return ""
	}

	if addr.Is6() {
		prefix, err := addr.Prefix(64)
		if err != nil {
			return addr.String()
		}

		return prefix.String()
	}

	return addr.String()
}

// clientAddr returns the client address, from the configured header if present
// and otherwise from the TCP peer.
func (s *Server) clientAddr(ctx context.Context) (netip.Addr, bool) {
	if s.opts.ClientIPHeader != "" {
		if md, ok := metadata.FromIncomingContext(ctx); ok {
			if values := md.Get(s.opts.ClientIPHeader); len(values) > 0 {
				// A proxy appends the address it saw to X-Forwarded-For, so the
				// last element is the one added by the closest (trusted) proxy.
				parts := strings.Split(values[len(values)-1], ",")

				if addr, err := netip.ParseAddr(strings.TrimSpace(parts[len(parts)-1])); err == nil {
					return addr.Unmap(), true
				}
			}
		}
	}

	p, ok := peer.FromContext(ctx)
	if !ok || p.Addr == nil {
		return netip.Addr{}, false
	}

	if tcpAddr, ok := p.Addr.(*net.TCPAddr); ok {
		addr, ok := netip.AddrFromSlice(tcpAddr.IP)

		return addr.Unmap(), ok
	}

	addrPort, err := netip.ParseAddrPort(p.Addr.String())
	if err != nil {
		return netip.Addr{}, false
	}

	return addrPort.Addr().Unmap(), true
}

func toProto(affiliates []state.Affiliate) []*serverpb.Affiliate {
	result := make([]*serverpb.Affiliate, 0, len(affiliates))

	for _, a := range affiliates {
		result = append(result, &serverpb.Affiliate{
			Id:        a.ID,
			Data:      a.Data,
			Endpoints: a.Endpoints,
		})
	}

	return result
}
