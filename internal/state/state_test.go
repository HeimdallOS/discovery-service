// SPDX-License-Identifier: Apache-2.0
// Copyright The HeimdallOS Authors.

package state_test

import (
	"bytes"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/HeimdallOS/discovery-service/internal/state"
)

type fakeClock struct {
	mu  sync.Mutex
	now time.Time
}

func newClock() *fakeClock { return &fakeClock{now: time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)} }

func (c *fakeClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()

	return c.now
}

func (c *fakeClock) Advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()

	c.now = c.now.Add(d)
}

func newState(t *testing.T, limits state.Limits) (*state.State, *fakeClock) {
	t.Helper()

	clock := newClock()

	return state.New(limits, state.WithClock(clock.Now)), clock
}

func ids(affiliates []state.Affiliate) []string {
	result := make([]string, 0, len(affiliates))
	for _, a := range affiliates {
		result = append(result, a.ID)
	}

	return result
}

func recv(t *testing.T, w *state.Watcher) state.Event {
	t.Helper()

	select {
	case ev, ok := <-w.Events():
		require.True(t, ok, "watcher channel closed")

		return ev
	case <-time.After(time.Second):
		require.FailNow(t, "no event received")

		return state.Event{}
	}
}

func assertNoEvent(t *testing.T, w *state.Watcher) {
	t.Helper()

	select {
	case ev := <-w.Events():
		assert.Failf(t, "unexpected event", "%+v", ev)
	default:
	}
}

func TestUpdateAndList(t *testing.T) {
	t.Parallel()

	st, _ := newState(t, state.DefaultLimits())

	require.NoError(t, st.Update("c1", "b", []byte("data-b"), [][]byte{[]byte("e1")}, time.Minute))
	require.NoError(t, st.Update("c1", "a", []byte("data-a"), nil, time.Minute))
	require.NoError(t, st.Update("c2", "x", []byte("data-x"), nil, time.Minute))

	list, err := st.List("c1")
	require.NoError(t, err)
	assert.Equal(t, []string{"a", "b"}, ids(list))
	assert.Equal(t, []byte("data-b"), list[1].Data)
	assert.Equal(t, [][]byte{[]byte("e1")}, list[1].Endpoints)

	// data is kept when the update carries none, endpoints are merged and deduplicated
	require.NoError(t, st.Update("c1", "b", nil, [][]byte{[]byte("e1"), []byte("e2")}, time.Minute))

	list, err = st.List("c1")
	require.NoError(t, err)
	assert.Equal(t, []byte("data-b"), list[1].Data)
	assert.Equal(t, [][]byte{[]byte("e1"), []byte("e2")}, list[1].Endpoints)

	list, err = st.List("missing")
	require.NoError(t, err)
	assert.Empty(t, list)

	assert.Equal(t, state.Stats{Clusters: 2, Affiliates: 3, Endpoints: 2}, st.Stats())
}

func TestUpdateCopiesInput(t *testing.T) {
	t.Parallel()

	st, _ := newState(t, state.DefaultLimits())

	data := []byte("data")
	ep := []byte("endpoint")

	require.NoError(t, st.Update("c", "a", data, [][]byte{ep}, time.Minute))

	data[0] = 'X'
	ep[0] = 'X'

	list, err := st.List("c")
	require.NoError(t, err)
	assert.Equal(t, []byte("data"), list[0].Data)
	assert.Equal(t, []byte("endpoint"), list[0].Endpoints[0])
}

func TestValidation(t *testing.T) {
	t.Parallel()

	st, _ := newState(t, state.DefaultLimits())

	for _, tc := range []struct {
		name               string
		cluster, affiliate string
		endpoints          [][]byte
		ttl                time.Duration
	}{
		{name: "no cluster", affiliate: "a", ttl: time.Minute},
		{name: "no affiliate", cluster: "c", ttl: time.Minute},
		{name: "zero ttl", cluster: "c", affiliate: "a"},
		{name: "negative ttl", cluster: "c", affiliate: "a", ttl: -time.Second},
		{name: "empty endpoint", cluster: "c", affiliate: "a", ttl: time.Minute, endpoints: [][]byte{{}}},
	} {
		err := st.Update(tc.cluster, tc.affiliate, []byte("d"), tc.endpoints, tc.ttl)

		var se *state.Error
		require.ErrorAs(t, err, &se, tc.name)
		assert.Equal(t, state.KindInvalidArgument, se.Kind, tc.name)
	}

	_, err := st.List("")
	require.Error(t, err)

	_, _, err = st.Watch("")
	require.Error(t, err)

	require.Error(t, st.Delete("c", ""))
}

func TestLimits(t *testing.T) {
	t.Parallel()

	limits := state.DefaultLimits()
	limits.MaxClusters = 2
	limits.MaxAffiliatesPerCluster = 2
	limits.MaxEndpointsPerAffiliate = 2
	limits.MaxAffiliateDataSize = 4
	limits.MaxEndpointSize = 4
	limits.MaxIDLength = 8
	limits.MaxWatchersPerCluster = 1

	st, _ := newState(t, limits)

	expectLimit := func(err error, limit string) {
		t.Helper()

		require.Error(t, err)
		assert.Equal(t, limit, state.LimitOf(err), err.Error())
	}

	require.NoError(t, st.Update("c1", "a", []byte("1234"), nil, time.Minute))
	expectLimit(st.Update("c1", "a", []byte("12345"), nil, time.Minute), state.LimitDataSize)
	expectLimit(st.Update("c1", "a", nil, [][]byte{[]byte("12345")}, time.Minute), state.LimitEndpointSize)
	expectLimit(st.Update("c1", "a", nil, [][]byte{[]byte("1"), []byte("2"), []byte("3")}, time.Minute), state.LimitEndpoints)
	expectLimit(st.Update("c1", "123456789", nil, nil, time.Minute), state.LimitIDLength)

	// endpoints accumulate across updates up to the limit
	require.NoError(t, st.Update("c1", "a", nil, [][]byte{[]byte("1"), []byte("2")}, time.Minute))
	require.NoError(t, st.Update("c1", "a", nil, [][]byte{[]byte("2")}, time.Minute))
	expectLimit(st.Update("c1", "a", nil, [][]byte{[]byte("3")}, time.Minute), state.LimitEndpoints)

	// a rejected update is not applied at all
	list, err := st.List("c1")
	require.NoError(t, err)
	assert.Equal(t, [][]byte{[]byte("1"), []byte("2")}, list[0].Endpoints)

	require.NoError(t, st.Update("c1", "b", nil, nil, time.Minute))
	expectLimit(st.Update("c1", "c", []byte("d"), nil, time.Minute), state.LimitAffiliates)

	require.NoError(t, st.Update("c2", "a", []byte("d"), nil, time.Minute))
	expectLimit(st.Update("c3", "a", []byte("d"), nil, time.Minute), state.LimitClusters)

	_, _, err = st.Watch("c3")
	expectLimit(err, state.LimitClusters)

	// a rejected cluster is not created
	assert.Equal(t, 2, st.Stats().Clusters)

	w, _, err := st.Watch("c1")
	require.NoError(t, err)

	_, _, err = st.Watch("c1")
	expectLimit(err, state.LimitWatchers)

	w.Stop()

	w, _, err = st.Watch("c1")
	require.NoError(t, err)
	w.Stop()
}

func TestTotalBytesLimit(t *testing.T) {
	t.Parallel()

	// An affiliate costs 128 bytes + its ID + its data, and 64 bytes + its size per endpoint.
	limits := state.DefaultLimits()
	limits.MaxTotalBytes = 332

	st, clock := newState(t, limits)

	expectLimit := func(err error) {
		t.Helper()

		require.Error(t, err)
		assert.Equal(t, state.LimitTotalBytes, state.LimitOf(err), err.Error())
	}

	// affiliates of every cluster count against one budget: 199 + 133 bytes
	require.NoError(t, st.Update("c1", "a", []byte("1234"), [][]byte{[]byte("e1")}, time.Minute))
	require.NoError(t, st.Update("c2", "a", []byte("1234"), nil, time.Minute))
	expectLimit(st.Update("c3", "a", []byte("123"), nil, time.Minute))
	expectLimit(st.Update("c1", "a", nil, [][]byte{[]byte("e2"), []byte("e3")}, time.Minute))

	// a rejected update is not applied, and replacing data with data of the same size fits
	require.NoError(t, st.Update("c1", "a", []byte("abcd"), nil, time.Minute))
	list, err := st.List("c1")
	require.NoError(t, err)
	assert.Equal(t, [][]byte{[]byte("e1")}, list[0].Endpoints)

	// deleting frees the budget
	require.NoError(t, st.Delete("c2", "a"))
	require.NoError(t, st.Update("c3", "a", []byte("1234"), nil, time.Minute))

	// expiry frees the budget
	clock.Advance(2 * time.Minute)
	st.GC()
	require.NoError(t, st.Update("c4", "a", bytes.Repeat([]byte("x"), 203), nil, time.Minute))
	expectLimit(st.Update("c4", "b", []byte("1"), nil, time.Minute))

	// records without payload still cost their overhead
	require.NoError(t, st.Delete("c4", "a"))

	for _, id := range []string{"a", "b"} {
		require.NoError(t, st.Update("c4", id, []byte{}, nil, time.Minute))
	}

	expectLimit(st.Update("c4", "c", []byte{}, nil, time.Minute))
	require.NoError(t, st.Delete("c4", "b"))
	require.NoError(t, st.Delete("c4", "a"))
	require.NoError(t, st.Update("c4", "a", bytes.Repeat([]byte("x"), 203), nil, time.Minute))

	// a snapshot restores only what fits into the budget
	var buf bytes.Buffer
	require.NoError(t, st.WriteSnapshot(&buf))

	limits.MaxTotalBytes = 200
	small := state.New(limits, state.WithClock(clock.Now))

	n, err := small.ReadSnapshot(&buf)
	require.NoError(t, err)
	assert.Zero(t, n)
}

func TestWatchersLimit(t *testing.T) {
	t.Parallel()

	limits := state.DefaultLimits()
	limits.MaxWatchers = 2

	st, _ := newState(t, limits)

	w1, _, err := st.Watch("c1")
	require.NoError(t, err)

	w2, _, err := st.Watch("c2")
	require.NoError(t, err)

	_, _, err = st.Watch("c3")
	require.Error(t, err)
	assert.Equal(t, state.LimitTotalWatchers, state.LimitOf(err), err.Error())

	// stopping a watcher, also twice, frees exactly one slot
	w1.Stop()
	w1.Stop()

	w3, _, err := st.Watch("c3")
	require.NoError(t, err)

	_, _, err = st.Watch("c4")
	require.Error(t, err)

	w2.Stop()
	w3.Stop()
}

func TestTTLCap(t *testing.T) {
	t.Parallel()

	limits := state.DefaultLimits()
	limits.MaxTTL = time.Minute

	st, clock := newState(t, limits)

	require.NoError(t, st.Update("c", "a", []byte("d"), nil, 24*time.Hour))

	clock.Advance(61 * time.Second)
	st.GC()

	list, err := st.List("c")
	require.NoError(t, err)
	assert.Empty(t, list)
}

func TestExpiry(t *testing.T) {
	t.Parallel()

	st, clock := newState(t, state.DefaultLimits())

	require.NoError(t, st.Update("c", "a", []byte("d"), [][]byte{[]byte("e1")}, time.Minute))

	clock.Advance(30 * time.Second)

	// refresh data and add an endpoint with a longer TTL; e1 keeps its own expiration
	require.NoError(t, st.Update("c", "a", []byte("d"), [][]byte{[]byte("e2")}, 2*time.Minute))

	clock.Advance(40 * time.Second) // e1 expired at 60s

	// List hides expired endpoints even before GC removes them
	list, err := st.List("c")
	require.NoError(t, err)
	require.Len(t, list, 1)
	assert.Equal(t, [][]byte{[]byte("e2")}, list[0].Endpoints)

	w, snapshot, err := st.Watch("c")
	require.NoError(t, err)

	defer w.Stop()

	require.Len(t, snapshot, 1)
	assert.Equal(t, [][]byte{[]byte("e2")}, snapshot[0].Endpoints)

	res := st.GC()
	assert.Equal(t, state.GCResult{Endpoints: 1}, res)

	ev := recv(t, w)
	assert.False(t, ev.Deleted)
	assert.Equal(t, [][]byte{[]byte("e2")}, ev.Affiliate.Endpoints)

	clock.Advance(2 * time.Minute)

	res = st.GC()
	assert.Equal(t, state.GCResult{Affiliates: 1, Endpoints: 1}, res)

	ev = recv(t, w)
	assert.True(t, ev.Deleted)
	assert.Equal(t, "a", ev.Affiliate.ID)

	// the cluster is kept while somebody watches it
	assert.Equal(t, 1, st.Stats().Clusters)

	w.Stop()

	res = st.GC()
	assert.Equal(t, 1, res.Clusters)
	assert.Equal(t, state.Stats{}, st.Stats())
}

func TestDataExpiresBeforeEndpoints(t *testing.T) {
	t.Parallel()

	st, clock := newState(t, state.DefaultLimits())

	require.NoError(t, st.Update("c", "a", []byte("d"), nil, time.Minute))
	// another node reports an endpoint of "a" with a longer TTL
	require.NoError(t, st.Update("c", "a", nil, [][]byte{[]byte("e")}, 5*time.Minute))

	clock.Advance(2 * time.Minute)
	st.GC()

	list, err := st.List("c")
	require.NoError(t, err)
	require.Len(t, list, 1)
	assert.Nil(t, list[0].Data)
	assert.Equal(t, [][]byte{[]byte("e")}, list[0].Endpoints)
}

func TestWatchFanOut(t *testing.T) {
	t.Parallel()

	st, _ := newState(t, state.DefaultLimits())

	require.NoError(t, st.Update("c", "a", []byte("a1"), nil, time.Minute))

	watchers := make([]*state.Watcher, 3)

	for i := range watchers {
		w, snapshot, err := st.Watch("c")
		require.NoError(t, err)

		defer w.Stop()

		assert.Equal(t, []string{"a"}, ids(snapshot))

		watchers[i] = w
	}

	other, _, err := st.Watch("other")
	require.NoError(t, err)

	defer other.Stop()

	assert.Equal(t, 4, st.Stats().Watchers)

	require.NoError(t, st.Update("c", "b", []byte("b1"), nil, time.Minute))
	// refreshing the same data and endpoints is not a change
	require.NoError(t, st.Update("c", "a", []byte("a1"), nil, time.Minute))
	require.NoError(t, st.Update("c", "a", []byte("a2"), nil, time.Minute))
	require.NoError(t, st.Delete("c", "b"))
	// deleting a missing affiliate is a no-op
	require.NoError(t, st.Delete("c", "b"))

	for _, w := range watchers {
		ev := recv(t, w)
		assert.Equal(t, "b", ev.Affiliate.ID)
		assert.Equal(t, []byte("b1"), ev.Affiliate.Data)
		assert.False(t, ev.Deleted)

		ev = recv(t, w)
		assert.Equal(t, "a", ev.Affiliate.ID)
		assert.Equal(t, []byte("a2"), ev.Affiliate.Data)

		ev = recv(t, w)
		assert.Equal(t, "b", ev.Affiliate.ID)
		assert.True(t, ev.Deleted)

		assertNoEvent(t, w)
	}

	assertNoEvent(t, other)
}

func TestWatchLagging(t *testing.T) {
	t.Parallel()

	limits := state.DefaultLimits()
	limits.WatchBuffer = 2

	st, _ := newState(t, limits)

	w, _, err := st.Watch("c")
	require.NoError(t, err)

	for i := range 3 {
		require.NoError(t, st.Update("c", "a", []byte{byte(i)}, nil, time.Minute))
	}

	recv(t, w)
	recv(t, w)

	_, ok := <-w.Events()
	assert.False(t, ok)
	assert.True(t, w.Lagged())
	assert.Equal(t, 0, st.Stats().Watchers)

	w.Stop() // safe after disconnect
}

func TestConcurrentAccess(t *testing.T) {
	t.Parallel()

	st, _ := newState(t, state.DefaultLimits())

	var wg sync.WaitGroup

	for i := range 8 {
		wg.Go(func() {
			w, _, err := st.Watch("c")
			if !assert.NoError(t, err) {
				return
			}

			defer w.Stop()

			id := string(rune('a' + i))

			for j := range 100 {
				assert.NoError(t, st.Update("c", id, []byte{byte(j)}, [][]byte{{byte(j % 4)}}, time.Minute))

				if j%10 == 0 {
					assert.NoError(t, st.Delete("c", id))
				}

				_, err := st.List("c")
				assert.NoError(t, err)

				st.GC()
				st.Stats()
			}
		})
	}

	wg.Wait()
}

func TestSnapshotRoundTrip(t *testing.T) {
	t.Parallel()

	st, clock := newState(t, state.DefaultLimits())

	require.NoError(t, st.Update("c1", "a", []byte("data-a"), [][]byte{[]byte("e1")}, time.Minute))
	require.NoError(t, st.Update("c1", "a", nil, [][]byte{[]byte("e2")}, 10*time.Minute))
	require.NoError(t, st.Update("c1", "b", nil, [][]byte{[]byte("e3")}, time.Minute))
	require.NoError(t, st.Update("c2", "x", []byte("data-x"), nil, 10*time.Minute))
	require.NoError(t, st.Update("c3", "short", []byte("gone"), nil, 10*time.Second))

	path := filepath.Join(t.TempDir(), "state.json")
	require.NoError(t, st.SaveFile(path))

	// restore 30 seconds later: c3 has expired in the meantime
	clock.Advance(30 * time.Second)

	restored := state.New(state.DefaultLimits(), state.WithClock(clock.Now))

	n, err := restored.LoadFile(path)
	require.NoError(t, err)
	assert.Equal(t, 3, n)

	for _, clusterID := range []string{"c1", "c2", "c3"} {
		want, err := st.List(clusterID)
		require.NoError(t, err)

		got, err := restored.List(clusterID)
		require.NoError(t, err)

		assert.Equal(t, want, got, clusterID)
	}

	// expiration times survive the round trip
	clock.Advance(time.Minute)
	restored.GC()

	list, err := restored.List("c1")
	require.NoError(t, err)
	require.Len(t, list, 1)
	assert.Equal(t, "a", list[0].ID)
	assert.Nil(t, list[0].Data)
	assert.Equal(t, [][]byte{[]byte("e2")}, list[0].Endpoints)

	// restoring into a non-empty state is refused
	_, err = restored.LoadFile(path)
	require.Error(t, err)
}

func TestSnapshotMissingAndBroken(t *testing.T) {
	t.Parallel()

	st, _ := newState(t, state.DefaultLimits())

	n, err := st.LoadFile(filepath.Join(t.TempDir(), "missing.json"))
	require.NoError(t, err)
	assert.Zero(t, n)

	_, err = st.ReadSnapshot(bytes.NewBufferString("not json"))
	require.Error(t, err)

	_, err = st.ReadSnapshot(bytes.NewBufferString(`{"version": 99}`))
	require.ErrorContains(t, err, "unsupported snapshot version")
}
