// SPDX-License-Identifier: Apache-2.0
// Copyright The HeimdallOS Authors.

package state

// Watcher receives change events for one cluster.
//
// Events are delivered through a bounded buffer. A watcher that does not keep up
// is disconnected: its channel is closed and Lagged reports true. The client is
// expected to open a new watch, which starts with a fresh snapshot.
type Watcher struct {
	state     *State
	clusterID string
	events    chan Event

	// guarded by state.mu
	closed bool
	lagged bool
}

// Events returns the channel with change events. It is closed when the watcher
// is stopped or disconnected for being too slow.
func (w *Watcher) Events() <-chan Event { return w.events }

// Lagged reports whether the watcher was disconnected because its buffer overflowed.
func (w *Watcher) Lagged() bool {
	w.state.mu.Lock()
	defer w.state.mu.Unlock()

	return w.lagged
}

// send must be called with state.mu held.
func (w *Watcher) send(ev Event) {
	if w.closed {
		return
	}

	select {
	case w.events <- ev:
	default:
		w.lagged = true
		w.closeLocked()
	}
}

// closeLocked must be called with state.mu held.
func (w *Watcher) closeLocked() {
	if w.closed {
		return
	}

	w.closed = true
	close(w.events)
	w.state.watchers--

	if c, ok := w.state.clusters[w.clusterID]; ok {
		delete(c.watchers, w)
	}
}

// Stop unregisters the watcher. It is safe to call Stop more than once.
func (w *Watcher) Stop() {
	w.state.mu.Lock()
	defer w.state.mu.Unlock()

	w.closeLocked()
}

// Watch registers a watcher for the cluster and returns it together with the
// current snapshot. No change is lost between the snapshot and the first event:
// both are taken under the same lock.
func (s *State) Watch(clusterID string) (*Watcher, []Affiliate, error) {
	if err := s.validateID("cluster ID", clusterID); err != nil {
		return nil, nil, err
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	// Read the clock under the lock, as List does.
	now := s.now()

	if s.limits.MaxWatchers > 0 && s.watchers >= s.limits.MaxWatchers {
		return nil, nil, limitf(LimitTotalWatchers, "the service already has %d watchers, the limit is %d", s.watchers, s.limits.MaxWatchers)
	}

	c, newCluster, err := s.getOrCreateCluster(clusterID)
	if err != nil {
		return nil, nil, err
	}

	if s.limits.MaxWatchersPerCluster > 0 && len(c.watchers) >= s.limits.MaxWatchersPerCluster {
		return nil, nil, limitf(LimitWatchers, "cluster already has %d watchers, the limit is %d", len(c.watchers), s.limits.MaxWatchersPerCluster)
	}

	if newCluster {
		s.clusters[clusterID] = c
		s.bytes += clusterSize(clusterID)
	}

	s.watchers++

	w := &Watcher{
		state:     s,
		clusterID: clusterID,
		events:    make(chan Event, s.limits.WatchBuffer),
	}

	c.watchers[w] = struct{}{}

	return w, c.snapshot(now), nil
}
