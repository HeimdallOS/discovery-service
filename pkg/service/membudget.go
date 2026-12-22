// SPDX-License-Identifier: Apache-2.0
// Copyright The HeimdallOS Authors.

package service

import (
	"os"
	"strconv"
	"strings"

	"github.com/HeimdallOS/discovery-service/internal/state"
)

// cgroupMemoryFiles are the files that hold the memory limit of the container,
// for cgroup v2 and v1.
var cgroupMemoryFiles = []string{
	"/sys/fs/cgroup/memory.max",
	"/sys/fs/cgroup/memory/memory.limit_in_bytes",
}

// memoryBudget returns the memory budget for the state: a quarter of the
// memory limit of the container, so that the state, a snapshot being written
// and the Go runtime fit into the limit together. Without a limit it returns
// state.DefaultMaxTotalBytes.
func memoryBudget(files []string) int64 {
	for _, path := range files {
		raw, err := os.ReadFile(path)
		if err != nil {
			continue
		}

		limit, err := strconv.ParseInt(strings.TrimSpace(string(raw)), 10, 64)
		// "max" in cgroup v2 and a huge number in cgroup v1 mean no limit.
		if err != nil || limit <= 0 || limit >= 1<<60 {
			return state.DefaultMaxTotalBytes
		}

		return limit / 4
	}

	return state.DefaultMaxTotalBytes
}
