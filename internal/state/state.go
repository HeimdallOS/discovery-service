// SPDX-License-Identifier: Apache-2.0
// Copyright The HeimdallOS Authors.

// Package state keeps the in-memory registry of clusters and their affiliates.
//
// The service never decrypts anything: affiliate data and endpoints are opaque
// blobs produced by the nodes. The state only tracks them by cluster ID and
// affiliate ID, expires them by TTL and notifies watchers about changes.
package state

import (
	"bytes"
	"errors"
	"fmt"
	"slices"
	"sync"
	"time"
)

// Limits bounds the resources a single client or cluster can consume.
type Limits struct {
	// MaxClusters is the maximum number of clusters kept in memory.
	MaxClusters int
	// MaxAffiliatesPerCluster is the maximum number of affiliates in one cluster.
	MaxAffiliatesPerCluster int
	// MaxEndpointsPerAffiliate is the maximum number of endpoints stored for one affiliate.
	MaxEndpointsPerAffiliate int
	// MaxWatchersPerCluster is the maximum number of concurrent watch streams for one cluster.
	MaxWatchersPerCluster int
	// MaxAffiliateDataSize is the maximum size of the encrypted affiliate data in bytes.
	MaxAffiliateDataSize int
	// MaxEndpointSize is the maximum size of one encrypted endpoint in bytes.
	MaxEndpointSize int
	// MaxIDLength is the maximum length of cluster and affiliate IDs.
	MaxIDLength int
	// MaxTTL caps the TTL requested by clients.
	MaxTTL time.Duration
	// WatchBuffer is the number of events buffered per watcher before it is disconnected as too slow.
	WatchBuffer int
	// MaxTotalBytes bounds the memory that all clusters and affiliates take
	// together, as estimated by the state. Zero disables the bound.
	MaxTotalBytes int64
	// MaxWatchers is the maximum number of open watch streams for all clusters together.
	MaxWatchers int
	// MaxAffiliatesPerClient is the maximum number of live affiliates that one
	// client address has created. Affiliates restored from a snapshot belong to
	// no client.
	MaxAffiliatesPerClient int
}

// DefaultMaxTotalBytes is the memory budget used when the service cannot
// derive one from its memory limit.
const DefaultMaxTotalBytes = 128 << 20

// Estimated memory taken by the bookkeeping of one cluster, affiliate and
// endpoint besides their IDs and data: map entries, structs and slice headers.
const (
	clusterOverhead   = 256
	affiliateOverhead = 192
	endpointOverhead  = 64
)

// DefaultLimits returns limits suitable for a small to medium installation.
func DefaultLimits() Limits {
	return Limits{
		MaxClusters:              10000,
		MaxAffiliatesPerCluster:  1024,
		MaxEndpointsPerAffiliate: 64,
		MaxWatchersPerCluster:    1024,
		MaxAffiliateDataSize:     16 * 1024,
		MaxEndpointSize:          512,
		MaxIDLength:              256,
		MaxTTL:                   time.Hour,
		WatchBuffer:              256,
		MaxTotalBytes:            DefaultMaxTotalBytes,
		MaxWatchers:              16384,
		MaxAffiliatesPerClient:   4096,
	}
}

// ErrorKind classifies errors returned by the state.
type ErrorKind int

// Error kinds.
const (
	// KindInvalidArgument means the request is malformed.
	KindInvalidArgument ErrorKind = iota
	// KindLimitExceeded means the request would exceed one of the configured limits.
	KindLimitExceeded
)

// Error is returned by State methods for invalid requests and exceeded limits.
type Error struct {
	Kind ErrorKind
	// Limit names the exceeded limit when Kind is KindLimitExceeded.
	Limit string
	Msg   string
}

func (e *Error) Error() string { return e.Msg }

func invalidf(format string, args ...any) error {
	return &Error{Kind: KindInvalidArgument, Msg: fmt.Sprintf(format, args...)}
}

func limitf(limit, format string, args ...any) error {
	return &Error{Kind: KindLimitExceeded, Limit: limit, Msg: fmt.Sprintf(format, args...)}
}

// Limit names used in errors and metrics.
const (
	LimitClusters      = "clusters"
	LimitAffiliates    = "affiliates_per_cluster"
	LimitEndpoints     = "endpoints_per_affiliate"
	LimitWatchers      = "watchers_per_cluster"
	LimitDataSize      = "affiliate_data_size"
	LimitEndpointSize  = "endpoint_size"
	LimitIDLength      = "id_length"
	LimitTotalBytes    = "total_bytes"
	LimitTotalWatchers = "total_watchers"
	LimitPerClient     = "affiliates_per_client"
	limitUnknownReason = "unknown"
)

// LimitOf returns the limit name if err is a limit error, and an empty string otherwise.
func LimitOf(err error) string {
	var e *Error
	if errors.As(err, &e) && e.Kind == KindLimitExceeded {
		if e.Limit == "" {
			return limitUnknownReason
		}

		return e.Limit
	}

	return ""
}

// Affiliate is a read-only view of an affiliate.
type Affiliate struct {
	ID        string
	Data      []byte
	Endpoints [][]byte
}

// Event describes a change of one affiliate.
type Event struct {
	Affiliate Affiliate
	// Deleted is set when the affiliate was removed; only Affiliate.ID is valid then.
	Deleted bool
}

// Stats is a point-in-time summary of the state.
type Stats struct {
	Clusters   int
	Affiliates int
	Endpoints  int
	Watchers   int
	// Bytes is the estimated memory that clusters and affiliates take.
	Bytes int64
}

// GCResult reports what a garbage collection pass removed.
type GCResult struct {
	Clusters   int
	Affiliates int
	Endpoints  int
}

type endpoint struct {
	data    []byte
	expires time.Time
}

type affiliate struct {
	data        []byte
	dataExpires time.Time // zero when data was never set
	endpoints   []endpoint
	// client is the address of the client that created the affiliate, empty
	// for affiliates restored from a snapshot.
	client string
}

// affiliateSize estimates the memory an affiliate with the given ID, data and endpoints takes.
func affiliateSize(id string, data []byte, endpoints []endpoint) int64 {
	size := int64(affiliateOverhead + len(id) + len(data))
	for _, ep := range endpoints {
		size += int64(endpointOverhead + len(ep.data))
	}

	return size
}

func clusterSize(id string) int64 { return int64(clusterOverhead + len(id)) }

func (a *affiliate) hasData() bool { return !a.dataExpires.IsZero() }

func (a *affiliate) view(id string) Affiliate {
	view := Affiliate{ID: id, Data: a.data}

	if len(a.endpoints) > 0 {
		view.Endpoints = make([][]byte, len(a.endpoints))
		for i := range a.endpoints {
			view.Endpoints[i] = a.endpoints[i].data
		}
	}

	return view
}

type cluster struct {
	affiliates map[string]*affiliate
	watchers   map[*Watcher]struct{}
}

// State is the in-memory registry. It is safe for concurrent use.
//
// Stored byte slices are never modified in place: every change replaces them,
// so views handed out to callers stay valid without copying.
type State struct {
	limits Limits
	now    func() time.Time
	// onlyCluster, when set, is the only cluster ReadSnapshot restores.
	onlyCluster string

	mu       sync.Mutex
	clusters map[string]*cluster
	// bytes is the estimated memory of all clusters and affiliates.
	bytes int64
	// watchers is the number of open watchers in all clusters.
	watchers int
	// perClient counts live affiliates by the address of the client that created them.
	perClient map[string]int
}

// Option configures a State.
type Option func(*State)

// WithClock overrides the time source, for tests.
func WithClock(now func() time.Time) Option {
	return func(s *State) { s.now = now }
}

// WithOnlyCluster makes ReadSnapshot restore only the given cluster and skip
// the others. A service restricted to one cluster uses it, so that a snapshot
// written before the restriction neither brings back other clusters nor lets
// them use up Limits.MaxClusters.
func WithOnlyCluster(clusterID string) Option {
	return func(s *State) { s.onlyCluster = clusterID }
}

// New creates an empty state.
func New(limits Limits, opts ...Option) *State {
	if limits.WatchBuffer <= 0 {
		limits.WatchBuffer = DefaultLimits().WatchBuffer
	}

	s := &State{
		limits:    limits,
		now:       time.Now,
		clusters:  map[string]*cluster{},
		perClient: map[string]int{},
	}

	for _, opt := range opts {
		opt(s)
	}

	return s
}

func (s *State) validateID(kind, id string) error {
	if id == "" {
		return invalidf("%s is required", kind)
	}

	if s.limits.MaxIDLength > 0 && len(id) > s.limits.MaxIDLength {
		return limitf(LimitIDLength, "%s is %d bytes long, the limit is %d bytes", kind, len(id), s.limits.MaxIDLength)
	}

	return nil
}

// getOrCreateCluster must be called with s.mu held.
func (s *State) getOrCreateCluster(clusterID string) (*cluster, bool, error) {
	if c, ok := s.clusters[clusterID]; ok {
		return c, false, nil
	}

	if s.limits.MaxClusters > 0 && len(s.clusters) >= s.limits.MaxClusters {
		return nil, false, limitf(LimitClusters, "the service already holds %d clusters, the limit is %d", len(s.clusters), s.limits.MaxClusters)
	}

	if err := s.checkBytes(clusterSize(clusterID)); err != nil {
		return nil, false, err
	}

	c := &cluster{
		affiliates: map[string]*affiliate{},
		watchers:   map[*Watcher]struct{}{},
	}

	return c, true, nil
}

// checkBytes reports a limit error if growing the state by delta bytes would
// exceed Limits.MaxTotalBytes. Must be called with s.mu held.
func (s *State) checkBytes(delta int64) error {
	if s.limits.MaxTotalBytes <= 0 || delta <= 0 || s.bytes+delta <= s.limits.MaxTotalBytes {
		return nil
	}

	return limitf(LimitTotalBytes, "the service holds about %d bytes and the request needs %d more, the limit is %d bytes", s.bytes, delta, s.limits.MaxTotalBytes)
}

// removeAffiliate forgets an affiliate in the accounting. Must be called with s.mu held.
func (s *State) removeAffiliate(id string, aff *affiliate) {
	s.bytes -= affiliateSize(id, aff.data, aff.endpoints)

	if aff.client != "" {
		if s.perClient[aff.client] <= 1 {
			delete(s.perClient, aff.client)
		} else {
			s.perClient[aff.client]--
		}
	}
}

// removeCluster deletes an empty cluster. Must be called with s.mu held.
func (s *State) removeCluster(id string) {
	delete(s.clusters, id)
	s.bytes -= clusterSize(id)
}

// Update creates or updates an affiliate. It is UpdateFrom without a client address.
func (s *State) Update(clusterID, affiliateID string, data []byte, endpoints [][]byte, ttl time.Duration) error {
	return s.UpdateFrom("", clusterID, affiliateID, data, endpoints, ttl)
}

// UpdateFrom creates or updates an affiliate on behalf of the client with the
// given address. An affiliate counts against Limits.MaxAffiliatesPerClient of
// the client that created it; an empty address is not limited.
//
// data is replaced when it is non-nil and kept as is otherwise. endpoints are merged
// with the stored ones; each endpoint expires on its own. ttl is capped by Limits.MaxTTL.
//
//nolint:gocognit,gocyclo,cyclop
func (s *State) UpdateFrom(client, clusterID, affiliateID string, data []byte, endpoints [][]byte, ttl time.Duration) error {
	if err := s.validateID("cluster ID", clusterID); err != nil {
		return err
	}

	if err := s.validateID("affiliate ID", affiliateID); err != nil {
		return err
	}

	if ttl <= 0 {
		return invalidf("TTL must be positive, got %s", ttl)
	}

	if s.limits.MaxTTL > 0 && ttl > s.limits.MaxTTL {
		ttl = s.limits.MaxTTL
	}

	if s.limits.MaxAffiliateDataSize > 0 && len(data) > s.limits.MaxAffiliateDataSize {
		return limitf(LimitDataSize, "affiliate data is %d bytes, the limit is %d bytes", len(data), s.limits.MaxAffiliateDataSize)
	}

	if s.limits.MaxEndpointsPerAffiliate > 0 && len(endpoints) > s.limits.MaxEndpointsPerAffiliate {
		return limitf(LimitEndpoints, "request carries %d endpoints, the limit is %d per affiliate", len(endpoints), s.limits.MaxEndpointsPerAffiliate)
	}

	for i, ep := range endpoints {
		if len(ep) == 0 {
			return invalidf("endpoint %d is empty", i)
		}

		if s.limits.MaxEndpointSize > 0 && len(ep) > s.limits.MaxEndpointSize {
			return limitf(LimitEndpointSize, "endpoint %d is %d bytes, the limit is %d bytes", i, len(ep), s.limits.MaxEndpointSize)
		}
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	// The clock is read under the lock, so that the expiration checks below
	// happen at the moment the update takes effect.
	now := s.now()
	expires := now.Add(ttl)

	c, newCluster, err := s.getOrCreateCluster(clusterID)
	if err != nil {
		return err
	}

	aff, exists := c.affiliates[affiliateID]
	if !exists {
		if s.limits.MaxAffiliatesPerCluster > 0 && len(c.affiliates) >= s.limits.MaxAffiliatesPerCluster {
			return limitf(LimitAffiliates, "cluster already has %d affiliates, the limit is %d", len(c.affiliates), s.limits.MaxAffiliatesPerCluster)
		}

		if client != "" && s.limits.MaxAffiliatesPerClient > 0 && s.perClient[client] >= s.limits.MaxAffiliatesPerClient {
			return limitf(LimitPerClient, "this client already created %d affiliates, the limit is %d", s.perClient[client], s.limits.MaxAffiliatesPerClient)
		}

		aff = &affiliate{client: client}
	}

	// Merge endpoints into a new slice: expired ones are dropped, known ones get the later expiration.
	merged := make([]endpoint, 0, len(aff.endpoints)+len(endpoints))
	changed := !exists

	for _, ep := range aff.endpoints {
		if ep.expires.After(now) {
			merged = append(merged, ep)
		} else {
			changed = true
		}
	}

	for _, data := range endpoints {
		idx := slices.IndexFunc(merged, func(ep endpoint) bool { return bytes.Equal(ep.data, data) })
		if idx >= 0 {
			if expires.After(merged[idx].expires) {
				merged[idx].expires = expires
			}

			continue
		}

		merged = append(merged, endpoint{data: bytes.Clone(data), expires: expires})
		changed = true
	}

	if s.limits.MaxEndpointsPerAffiliate > 0 && len(merged) > s.limits.MaxEndpointsPerAffiliate {
		return limitf(LimitEndpoints, "affiliate would have %d endpoints, the limit is %d", len(merged), s.limits.MaxEndpointsPerAffiliate)
	}

	newData := aff.data
	newDataExpires := aff.dataExpires

	if newDataExpires.IsZero() || !newDataExpires.After(now) {
		// expired data is treated as absent
		if !newDataExpires.IsZero() {
			changed = true
		}

		newData, newDataExpires = nil, time.Time{}
	}

	if data != nil {
		if newDataExpires.IsZero() || !bytes.Equal(newData, data) {
			newData = bytes.Clone(data)
			changed = true
		}

		newDataExpires = expires
	}

	var oldSize int64
	if exists {
		oldSize = affiliateSize(affiliateID, aff.data, aff.endpoints)
	}

	newSize := affiliateSize(affiliateID, newData, merged)

	clusterBytes := int64(0)
	if newCluster {
		clusterBytes = clusterSize(clusterID)
	}

	if err := s.checkBytes(clusterBytes + newSize - oldSize); err != nil {
		return err
	}

	// Everything is validated, apply.
	if newCluster {
		s.clusters[clusterID] = c
	}

	s.bytes += clusterBytes + newSize - oldSize

	if !exists && client != "" {
		s.perClient[client]++
	}

	aff.data, aff.dataExpires, aff.endpoints = newData, newDataExpires, merged
	c.affiliates[affiliateID] = aff

	if changed {
		c.broadcast(Event{Affiliate: aff.view(affiliateID)})
	}

	return nil
}

// Delete removes an affiliate. Deleting a missing affiliate is not an error.
func (s *State) Delete(clusterID, affiliateID string) error {
	if err := s.validateID("cluster ID", clusterID); err != nil {
		return err
	}

	if err := s.validateID("affiliate ID", affiliateID); err != nil {
		return err
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	c, ok := s.clusters[clusterID]
	if !ok {
		return nil
	}

	if _, ok = c.affiliates[affiliateID]; !ok {
		return nil
	}

	s.removeAffiliate(affiliateID, c.affiliates[affiliateID])
	delete(c.affiliates, affiliateID)
	c.broadcast(Event{Affiliate: Affiliate{ID: affiliateID}, Deleted: true})

	if len(c.affiliates) == 0 && len(c.watchers) == 0 {
		s.removeCluster(clusterID)
	}

	return nil
}

// List returns the live affiliates of a cluster sorted by ID.
func (s *State) List(clusterID string) ([]Affiliate, error) {
	if err := s.validateID("cluster ID", clusterID); err != nil {
		return nil, err
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	// Read the clock under the lock: an entry which expires while the call
	// waits for the lock must not be returned.
	now := s.now()

	c, ok := s.clusters[clusterID]
	if !ok {
		return []Affiliate{}, nil
	}

	return c.snapshot(now), nil
}

// snapshot returns live affiliates sorted by ID, hiding expired data and endpoints
// that the next GC pass has not removed yet. Must be called with s.mu held.
func (c *cluster) snapshot(now time.Time) []Affiliate {
	result := make([]Affiliate, 0, len(c.affiliates))

	for id, aff := range c.affiliates {
		view := Affiliate{ID: id}

		if aff.hasData() && aff.dataExpires.After(now) {
			view.Data = aff.data
		}

		for _, ep := range aff.endpoints {
			if ep.expires.After(now) {
				view.Endpoints = append(view.Endpoints, ep.data)
			}
		}

		if view.Data == nil && len(view.Endpoints) == 0 {
			continue
		}

		result = append(result, view)
	}

	slices.SortFunc(result, func(a, b Affiliate) int {
		switch {
		case a.ID < b.ID:
			return -1
		case a.ID > b.ID:
			return 1
		default:
			return 0
		}
	})

	return result
}

// broadcast must be called with s.mu held.
func (c *cluster) broadcast(ev Event) {
	for w := range c.watchers {
		w.send(ev)
	}
}

// GC removes expired endpoints, data and affiliates, and clusters left without affiliates and watchers.
//
//nolint:gocognit
func (s *State) GC() GCResult {
	var result GCResult

	s.mu.Lock()
	defer s.mu.Unlock()

	now := s.now()

	for clusterID, c := range s.clusters {
		for id, aff := range c.affiliates {
			changed := false
			oldSize := affiliateSize(id, aff.data, aff.endpoints)

			if aff.hasData() && !aff.dataExpires.After(now) {
				aff.data, aff.dataExpires = nil, time.Time{}
				changed = true
			}

			live := aff.endpoints[:0:0]

			for _, ep := range aff.endpoints {
				if ep.expires.After(now) {
					live = append(live, ep)
				} else {
					result.Endpoints++
				}
			}

			if len(live) != len(aff.endpoints) {
				aff.endpoints = live
				changed = true
			}

			s.bytes += affiliateSize(id, aff.data, aff.endpoints) - oldSize

			switch {
			case !aff.hasData() && len(aff.endpoints) == 0:
				s.removeAffiliate(id, aff)
				delete(c.affiliates, id)
				result.Affiliates++

				c.broadcast(Event{Affiliate: Affiliate{ID: id}, Deleted: true})
			case changed:
				c.broadcast(Event{Affiliate: aff.view(id)})
			}
		}

		if len(c.affiliates) == 0 && len(c.watchers) == 0 {
			s.removeCluster(clusterID)
			result.Clusters++
		}
	}

	return result
}

// Stats returns current counters.
func (s *State) Stats() Stats {
	s.mu.Lock()
	defer s.mu.Unlock()

	stats := Stats{Clusters: len(s.clusters), Bytes: s.bytes}

	for _, c := range s.clusters {
		stats.Affiliates += len(c.affiliates)
		stats.Watchers += len(c.watchers)

		for _, aff := range c.affiliates {
			stats.Endpoints += len(aff.endpoints)
		}
	}

	return stats
}
