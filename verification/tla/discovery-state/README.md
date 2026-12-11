<!--
SPDX-License-Identifier: Apache-2.0
Copyright The HeimdallOS Authors.
-->

# Model of the affiliate registry

`DiscoveryState.tla` is a TLA+ model of the part of the discovery service that stores affiliates: how an update merges data and endpoints, how entries expire, how garbage collection removes them, how a snapshot is written and restored, and how `--cluster-id` limits the service to one cluster. TLC, the TLA+ model checker, explores every order of these steps within the bounds below and checks the invariants in every state it reaches.

The model follows the code closely, and every action names the lines it stands for. It keeps only the expiration times of data and endpoints, because the service treats their content as opaque encrypted blobs. Time is one integer clock that only moves forward.

| Code | Action in the model |
|---|---|
| `internal/state/state.go`, `Update` | `Update` |
| `internal/state/state.go`, `Delete` | `Delete` |
| `internal/state/state.go`, `List`; `internal/state/watch.go`, `Watch` | `ListBegin`, `ListEnd` |
| `internal/state/state.go`, `GC` | `GC` |
| `pkg/service/service.go`, periodic and final snapshot | `SaveSnapshot`, `GracefulStop` |
| the process dies between two snapshots | `Crash` |
| `internal/state/snapshot.go`, `ReadSnapshot`, with the restart | `Start` |
| `internal/server/server.go`, `checkCluster` | `Allowed` |

## Invariants

| Invariant | In plain words |
|---|---|
| `NoForeignServed` | A `List` or `Watch` answer never carries affiliates of a cluster other than the one `--cluster-id` names. |
| `NoExpiredServed` | A `List` or `Watch` answer never carries data or an endpoint that had expired by the moment the service read its state. |
| `OwnClusterOnly` | A service restricted to one cluster never holds affiliates of another cluster, also after it restores a snapshot written before the restriction. |
| `OwnClusterAvailable` | The configured cluster is never refused because entries of other clusters fill the cluster limit. |
| `NoResurrection` | An affiliate that a client deleted does not come back, also after a restart, until a client updates it again. |
| `NoLifetimeExtension` | Nothing, a snapshot restore included, keeps data or an endpoint longer than the latest TTL an update granted to it. |
| `TypeOK` | Every variable keeps the shape the model expects. |

## Results

Each configuration states in its first comment what it checks and what outcome is expected. `models.json` one directory up lists the same expectations for the CI job. The numbers come from TLC 2.19 (release v1.7.4) with 8 worker threads; the run times are wall-clock times on one pod of the test cluster.

| Configuration | What it covers | Expected | Distinct states | Depth | Time |
|---|---|---|---|---|---|
| `MC.cfg` | two clusters, one affiliate, one endpoint, TTLs 1 and 2, clock up to 3, cluster limit 1, two restarts with and without `--cluster-id`, graceful restarts | all invariants hold | 1,977,368 | 19 | 51 s |
| `MC_crash.cfg` | as `MC.cfg`, and the process may crash between snapshots | all but `NoResurrection` hold | 2,061,065 | 19 | 49 s |
| `MC_merge.cfg` | one cluster, two endpoints of one affiliate, crashes included | all but `NoResurrection` hold | 645,516 | 16 | 21 s |
| `MC_hunt_stale_clock.cfg` | the clock read before the lock, as before the fix | `NoExpiredServed` is violated | | | |
| `MC_hunt_restore_foreign.cfg` | every cluster restored, as before the fix | `OwnClusterOnly` is violated | | | |
| `MC_hunt_own_cluster_refused.cfg` | as above | `OwnClusterAvailable` is violated | | | |
| `MC_hunt_crash_resurrection.cfg` | a crash between snapshots | `NoResurrection` is violated | | | |

The hunting configurations describe the code before a fix or a known limit, and the CI job fails if they stop finding the violation. That keeps the model able to find the problem again.

## What the model found

- A service restricted with `--cluster-id` restored every cluster from an older snapshot and counted them towards `--max-clusters`, so the configured cluster could be refused (HeimdallOS/heimdall#73, fixed).
- `List` and `Watch` read the clock before taking the lock, so an entry that expired while the call waited could be returned (HeimdallOS/heimdall#74, fixed).
- When the process crashes between two periodic snapshots, a restart restores affiliates deleted after the last snapshot. This is a limit of periodic snapshots, not a defect: the restored entry keeps its original expiration (`NoLifetimeExtension` holds in `MC_crash.cfg`), so it disappears within one TTL, and a graceful stop writes a final snapshot that has no such window.

## What the model leaves out

The model does not cover watch events after the first answer, the per-cluster limits on affiliates, endpoints and watchers, or the sizes of data. The update reads the clock as one atomic step; in the code it read the clock before the lock, which could only shorten the lifetime it granted. The bounds are small, so the result is a proof for these bounds, not for every cluster size.

## Running TLC

TLC needs Java 11 or newer and `tla2tools.jar`:

```bash
curl -sSLo tla2tools.jar https://github.com/tlaplus/tlaplus/releases/download/v1.7.4/tla2tools.jar
echo "936a262061c914694dfd669a543be24573c45d5aa0ff20a8b96b23d01e050e88  tla2tools.jar" | sha256sum -c

# one configuration
cd verification/tla/discovery-state
java -XX:+UseParallelGC -cp ../../../tla2tools.jar tlc2.TLC -workers auto -deadlock -config MC.cfg DiscoveryState.tla

# every configuration, compared with the expected outcome, with a JSON report
python3 verification/tla/run.py --jar tla2tools.jar --out report.json
```

The `heimdall-verify` workflow runs the second command on a GitHub-hosted runner every week and on pull requests that change `internal/state`, `internal/server`, `pkg/service` or the specifications.

The whole set of seven configurations takes about two minutes with 8 worker threads.
