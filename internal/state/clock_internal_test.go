// SPDX-License-Identifier: Apache-2.0
// Copyright The HeimdallOS Authors.

package state

import (
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestListReadsClockUnderLock checks that List and Watch decide what has
// expired at the moment they take the lock, not when the call started: an
// entry that expires while the call waits for the lock is not returned
// (found by verification/tla/discovery-state, NoExpiredServed).
func TestListReadsClockUnderLock(t *testing.T) {
	t.Parallel()

	for _, call := range []struct {
		name string
		run  func(s *State) []Affiliate
	}{
		{"List", func(s *State) []Affiliate {
			list, err := s.List("c")
			require.NoError(t, err)

			return list
		}},
		{"Watch", func(s *State) []Affiliate {
			w, snapshot, err := s.Watch("c")
			require.NoError(t, err)
			w.Stop()

			return snapshot
		}},
	} {
		t.Run(call.name, func(t *testing.T) {
			t.Parallel()

			var (
				mu      sync.Mutex
				now     = time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
				armed   bool
				clocked = make(chan struct{}, 1)
			)

			clock := func() time.Time {
				mu.Lock()
				defer mu.Unlock()

				if armed {
					select {
					case clocked <- struct{}{}:
					default:
					}
				}

				return now
			}

			s := New(DefaultLimits(), WithClock(clock))
			require.NoError(t, s.Update("c", "a", []byte("x"), nil, time.Second))

			// Hold the lock so that the call has to wait for it.
			s.mu.Lock()

			mu.Lock()
			armed = true
			mu.Unlock()

			result := make(chan []Affiliate, 1)

			go func() { result <- call.run(s) }()

			// Code that reads the clock before the lock does it now; code that
			// reads it under the lock cannot, and the wait just times out.
			select {
			case <-clocked:
			case <-time.After(time.Second):
			}

			// The entry expires while the call waits for the lock.
			mu.Lock()
			now = now.Add(2 * time.Second)
			mu.Unlock()

			s.mu.Unlock()

			assert.Empty(t, <-result, "an entry which expired before the call took the lock was returned")
		})
	}
}
