// SPDX-License-Identifier: Apache-2.0
// Copyright The HeimdallOS Authors.

package service

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/HeimdallOS/discovery-service/internal/state"
)

func TestMemoryBudget(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	write := func(name, content string) string {
		path := filepath.Join(dir, name)
		require.NoError(t, os.WriteFile(path, []byte(content), 0o600))

		return path
	}

	limited := write("limited", "536870912\n")
	unlimitedV2 := write("max", "max\n")
	unlimitedV1 := write("v1", "9223372036854771712\n")
	missing := filepath.Join(dir, "missing")

	assert.Equal(t, int64(128<<20), memoryBudget([]string{limited}), "a quarter of 512 MiB")
	assert.Equal(t, int64(128<<20), memoryBudget([]string{missing, limited}), "the first file that exists wins")
	assert.Equal(t, int64(state.DefaultMaxTotalBytes), memoryBudget([]string{unlimitedV2}))
	assert.Equal(t, int64(state.DefaultMaxTotalBytes), memoryBudget([]string{unlimitedV1}))
	assert.Equal(t, int64(state.DefaultMaxTotalBytes), memoryBudget([]string{missing}))
}
