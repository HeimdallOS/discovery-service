// SPDX-License-Identifier: Apache-2.0
// Copyright The HeimdallOS Authors.

package state_test

import (
	"bytes"
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/HeimdallOS/discovery-service/internal/state"
)

// TestTotalBytesStopsMadeUpClusters reproduces HeimdallOS/heimdall#187: one
// client stores 16 KiB records under made-up cluster IDs. Without a total
// budget nothing stops it before the pod runs out of memory.
func TestTotalBytesStopsMadeUpClusters(t *testing.T) {
	t.Parallel()

	limits := state.DefaultLimits()
	limits.MaxTotalBytes = 1 << 20

	st, _ := newState(t, limits)
	data := bytes.Repeat([]byte{1}, limits.MaxAffiliateDataSize)

	var (
		stored int
		err    error
	)

	for i := range 10000 {
		err = st.UpdateFrom(fmt.Sprintf("10.0.%d.%d", i/250, i%250), fmt.Sprintf("cluster-%d", i/1000), fmt.Sprintf("aff-%d", i), data, nil, time.Hour)
		if err != nil {
			break
		}

		stored++
	}

	require.Error(t, err)
	assert.Equal(t, state.LimitTotalBytes, state.LimitOf(err))
	assert.Less(t, stored, 64)
	assert.LessOrEqual(t, st.Stats().Bytes, limits.MaxTotalBytes)

	// The clusters already stored keep working: an affiliate refreshes its
	// data of the same size and its TTL.
	require.NoError(t, st.Update("cluster-0", "aff-0", data, nil, time.Hour))

	// Deleting an affiliate gives its bytes back.
	require.NoError(t, st.Delete("cluster-0", "aff-0"))
	require.NoError(t, st.Update("cluster-0", "new", data, nil, time.Hour))
}

func TestAffiliatesPerClient(t *testing.T) {
	t.Parallel()

	limits := state.DefaultLimits()
	limits.MaxAffiliatesPerClient = 2

	st, clock := newState(t, limits)

	require.NoError(t, st.UpdateFrom("192.0.2.1", "c1", "a", []byte("x"), nil, time.Minute))
	require.NoError(t, st.UpdateFrom("192.0.2.1", "c2", "a", []byte("x"), nil, time.Minute))

	// Updating an existing affiliate is not creating one.
	require.NoError(t, st.UpdateFrom("192.0.2.1", "c1", "a", []byte("y"), nil, time.Minute))

	err := st.UpdateFrom("192.0.2.1", "c3", "a", []byte("x"), nil, time.Minute)
	assert.Equal(t, state.LimitPerClient, state.LimitOf(err))

	// Another client is not affected.
	require.NoError(t, st.UpdateFrom("192.0.2.2", "c3", "a", []byte("x"), nil, time.Minute))

	// A deleted affiliate no longer counts.
	require.NoError(t, st.Delete("c1", "a"))
	require.NoError(t, st.UpdateFrom("192.0.2.1", "c3", "b", []byte("x"), nil, time.Minute))

	// Neither does an expired one.
	clock.Advance(2 * time.Minute)
	st.GC()
	require.NoError(t, st.UpdateFrom("192.0.2.1", "c4", "a", []byte("x"), nil, time.Minute))
	require.NoError(t, st.UpdateFrom("192.0.2.1", "c5", "a", []byte("x"), nil, time.Minute))
}

func TestTotalWatchers(t *testing.T) {
	t.Parallel()

	limits := state.DefaultLimits()
	limits.MaxWatchers = 2

	st, _ := newState(t, limits)

	w1, _, err := st.Watch("c1")
	require.NoError(t, err)

	_, _, err = st.Watch("c2")
	require.NoError(t, err)

	_, _, err = st.Watch("c3")
	assert.Equal(t, state.LimitTotalWatchers, state.LimitOf(err))

	w1.Stop()
	w1.Stop() // a second Stop must not free a second slot

	_, _, err = st.Watch("c3")
	require.NoError(t, err)

	_, _, err = st.Watch("c4")
	assert.Equal(t, state.LimitTotalWatchers, state.LimitOf(err))
}

// TestSnapshotStaysWithinBudget checks the second half of #187: a snapshot
// holding more than the budget must not be loaded whole, or the restarted pod
// runs out of memory again.
func TestSnapshotStaysWithinBudget(t *testing.T) {
	t.Parallel()

	big := state.DefaultLimits()
	big.MaxTotalBytes = 0

	full, _ := newState(t, big)
	data := bytes.Repeat([]byte{1}, big.MaxAffiliateDataSize)

	for i := range 200 {
		require.NoError(t, full.Update(fmt.Sprintf("cluster-%d", i/10), fmt.Sprintf("aff-%d", i), data, nil, time.Hour))
	}

	var buf bytes.Buffer
	require.NoError(t, full.WriteSnapshot(&buf))

	small := state.DefaultLimits()
	small.MaxTotalBytes = 1 << 20

	restored, _ := newState(t, small)

	n, err := restored.ReadSnapshot(&buf)
	require.NoError(t, err)
	assert.Positive(t, n)
	assert.Less(t, n, 200)
	assert.LessOrEqual(t, restored.Stats().Bytes, small.MaxTotalBytes)
}

func TestBytesReturnToZero(t *testing.T) {
	t.Parallel()

	st, clock := newState(t, state.DefaultLimits())

	require.NoError(t, st.Update("c", "a", []byte("data"), [][]byte{[]byte("e1"), []byte("e2")}, time.Minute))
	require.NoError(t, st.Update("c", "a", []byte("longer data"), [][]byte{[]byte("e3")}, 2*time.Minute))
	require.NoError(t, st.Update("c", "b", nil, [][]byte{[]byte("e1")}, time.Minute))

	w, _, err := st.Watch("other")
	require.NoError(t, err)
	w.Stop()

	require.NoError(t, st.Delete("c", "b"))

	clock.Advance(time.Hour)
	st.GC()

	assert.Equal(t, state.Stats{}, st.Stats())
}
