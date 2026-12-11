\* SPDX-License-Identifier: Apache-2.0
\* Copyright The HeimdallOS Authors.
---------------------------- MODULE DiscoveryState ----------------------------
(*****************************************************************************)
(* A model of the affiliate registry of the discovery service:              *)
(*   internal/state/state.go     Update, Delete, List, GC                    *)
(*   internal/state/snapshot.go  WriteSnapshot, ReadSnapshot                 *)
(*   internal/server/server.go   checkCluster (the --cluster-id restriction) *)
(*   pkg/service/service.go      restore on start, periodic and final save   *)
(*                                                                           *)
(* Affiliate data and endpoints are opaque blobs in the service, so the     *)
(* model keeps only their expiration times: 0 means "absent". Time is a     *)
(* global integer clock that only moves forward.                             *)
(*****************************************************************************)
EXTENDS Integers, FiniteSets

CONSTANTS
    Clusters,          \* cluster IDs
    Affs,              \* affiliate IDs
    Eps,               \* endpoint blobs
    TTLs,              \* TTLs clients may request (already capped by --max-ttl)
    MaxTime,           \* bound on the clock
    MaxClusters,       \* Limits.MaxClusters
    Configs,           \* values of --cluster-id the service may be started with
    NONE,              \* --cluster-id not set
    MaxRestarts,       \* bound on restarts
    CrashEnabled,      \* the process may die without writing the final snapshot
    ClockUnderLock,    \* List/Watch read the clock after taking the lock
    RestoreOwnClusterOnly \* ReadSnapshot skips clusters other than --cluster-id

ASSUME MaxClusters >= 1 /\ NONE \notin Clusters /\ Configs \subseteq Clusters \cup {NONE}

MaxExp == MaxTime + 2 * MaxTime  \* generous bound for expiration values
Max(a, b) == IF a >= b THEN a ELSE b

Entry == [present: BOOLEAN, dExp: 0..MaxExp, eps: [Eps -> 0..MaxExp]]
Empty == [present |-> FALSE, dExp |-> 0, eps |-> [e \in Eps |-> 0]]
EmptyState == [c \in Clusters |-> [a \in Affs |-> Empty]]

VARIABLES
    clock,      \* current time
    up,         \* the process is running
    cfg,        \* --cluster-id of the running process
    mem,        \* State.clusters
    snap,       \* the snapshot file on disk
    pending,    \* List calls that read the clock but wait for the lock: cluster -> time or -1
    lastList,   \* the last List response (ghost)
    deleted,    \* ghost: the affiliate was deleted by a client and not updated since
    granted,    \* ghost: the latest expiration any Update granted to the affiliate
    refusedOwn, \* ghost: an Update for the configured cluster failed on the cluster limit
    restarts

vars == <<clock, up, cfg, mem, snap, pending, lastList, deleted, granted, refusedOwn, restarts>>

NoList == [c |-> NONE, at |-> 0, items |-> {}]

ClusterPresent(m, c) == \E a \in Affs : m[c][a].present
NumClusters(m) == Cardinality({c \in Clusters : ClusterPresent(m, c)})

\* server.go:181-191 checkCluster
Allowed(c) == cfg = NONE \/ cfg = c

Init ==
    /\ clock = 0
    /\ up = FALSE
    /\ cfg = NONE
    /\ mem = EmptyState
    /\ snap = EmptyState
    /\ pending = [c \in Clusters |-> -1]
    /\ lastList = NoList
    /\ deleted = [c \in Clusters |-> [a \in Affs |-> FALSE]]
    /\ granted = [c \in Clusters |-> [a \in Affs |-> 0]]
    /\ refusedOwn = FALSE
    /\ restarts = 0

Tick ==
    /\ clock < MaxTime
    /\ clock' = clock + 1
    /\ UNCHANGED <<up, cfg, mem, snap, pending, lastList, deleted, granted, refusedOwn, restarts>>

(* state.go:247-366 Update. The clock is read before the lock (state.go:282),  *)
(* but a stale "now" only shortens the lifetime the update grants, so the      *)
(* update is modelled as one atomic step with the current clock.              *)
Update(c, a, withData, newEps, ttl) ==
    /\ up /\ Allowed(c)
    /\ LET now == clock
           exp == now + ttl
           old == mem[c][a]
           \* state.go:306-312: expired endpoints are dropped
           kept == [e \in Eps |-> IF old.eps[e] > now THEN old.eps[e] ELSE 0]
           \* state.go:314-326: known endpoints keep the later expiration, new ones get exp
           merged == [e \in Eps |-> IF e \in newEps THEN Max(kept[e], exp) ELSE kept[e]]
           \* state.go:335-342: expired data is treated as absent
           liveData == IF old.dExp > now THEN old.dExp ELSE 0
           \* state.go:344-351: new data always takes the new expiration
           newData == IF withData THEN exp ELSE liveData
       IN IF ~ClusterPresent(mem, c) /\ NumClusters(mem) >= MaxClusters
          THEN \* state.go:229-231: the cluster limit refuses the request
               /\ refusedOwn' = (refusedOwn \/ c = cfg)
               /\ UNCHANGED <<mem, deleted, granted>>
          ELSE /\ mem' = [mem EXCEPT ![c][a] = [present |-> TRUE, dExp |-> newData, eps |-> merged]]
               /\ deleted' = [deleted EXCEPT ![c][a] = FALSE]
               /\ granted' = [granted EXCEPT ![c][a] = Max(@, exp)]
               /\ UNCHANGED refusedOwn
    /\ UNCHANGED <<clock, up, cfg, snap, pending, lastList, restarts>>

\* state.go:369-398 Delete
Delete(c, a) ==
    /\ up /\ Allowed(c)
    /\ mem' = [mem EXCEPT ![c][a] = Empty]
    /\ deleted' = [deleted EXCEPT ![c][a] = TRUE]
    /\ UNCHANGED <<clock, up, cfg, snap, pending, lastList, granted, refusedOwn, restarts>>

\* state.go:421-456 cluster.snapshot: what List and Watch return for one cluster
Served(m, c, now) ==
    LET live(a) == {m[c][a].dExp} \cup {m[c][a].eps[e] : e \in Eps}
    IN UNION {{<<a, y>> : y \in {z \in live(a) : z > now}} : a \in Affs}

\* state.go:401-417 List. Before the fix the clock is read before the lock (state.go:406).
ListBegin(c) ==
    /\ up /\ Allowed(c) /\ pending[c] = -1
    /\ IF ClockUnderLock
       THEN /\ lastList' = [c |-> c, at |-> clock, items |-> Served(mem, c, clock)]
            /\ UNCHANGED pending
       ELSE /\ pending' = [pending EXCEPT ![c] = clock]
            /\ UNCHANGED lastList
    /\ UNCHANGED <<clock, up, cfg, mem, snap, deleted, granted, refusedOwn, restarts>>

\* the stale List takes the lock and answers; "at" is the time of the answer
ListEnd(c) ==
    /\ up /\ pending[c] # -1
    /\ lastList' = [c |-> c, at |-> clock, items |-> Served(mem, c, pending[c])]
    /\ pending' = [pending EXCEPT ![c] = -1]
    /\ UNCHANGED <<clock, up, cfg, mem, snap, deleted, granted, refusedOwn, restarts>>

\* state.go:468-518 GC
Prune(x) == IF x > clock THEN x ELSE 0
GCEntry(en) ==
    LET d == Prune(en.dExp)
        ep == [e \in Eps |-> Prune(en.eps[e])]
    IN IF d = 0 /\ \A e \in Eps : ep[e] = 0 THEN Empty
       ELSE [present |-> TRUE, dExp |-> d, eps |-> ep]

GC ==
    /\ up
    /\ mem' = [c \in Clusters |-> [a \in Affs |-> GCEntry(mem[c][a])]]
    /\ mem' # mem
    /\ UNCHANGED <<clock, up, cfg, snap, pending, lastList, deleted, granted, refusedOwn, restarts>>

\* service.go:299-314 periodic snapshot; snapshot.go:46-78 writes entries as they are
SaveSnapshot ==
    /\ up /\ snap # mem
    /\ snap' = mem
    /\ UNCHANGED <<clock, up, cfg, mem, pending, lastList, deleted, granted, refusedOwn, restarts>>

\* service.go:233-258: gRPC stops first, then the final snapshot is written
GracefulStop ==
    /\ up
    /\ snap' = mem
    /\ mem' = EmptyState
    /\ up' = FALSE
    /\ pending' = [c \in Clusters |-> -1]
    /\ lastList' = NoList
    /\ UNCHANGED <<clock, cfg, deleted, granted, refusedOwn, restarts>>

\* the process dies between two periodic snapshots
Crash ==
    /\ CrashEnabled /\ up
    /\ mem' = EmptyState
    /\ up' = FALSE
    /\ pending' = [c \in Clusters |-> -1]
    /\ lastList' = NoList
    /\ UNCHANGED <<clock, cfg, snap, deleted, granted, refusedOwn, restarts>>

\* snapshot.go:128-158: expired data and endpoints are skipped, empty affiliates too
RestoreEntry(en, now) ==
    LET d == IF en.dExp > now THEN en.dExp ELSE 0
        ep == [e \in Eps |-> IF en.eps[e] > now THEN en.eps[e] ELSE 0]
    IN IF d = 0 /\ \A e \in Eps : ep[e] = 0 THEN Empty
       ELSE [present |-> TRUE, dExp |-> d, eps |-> ep]

Restored(now) == [c \in Clusters |-> [a \in Affs |-> RestoreEntry(snap[c][a], now)]]

\* service.go:121-130 + snapshot.go:85-168 ReadSnapshot. The cluster limit stops
\* the restore after MaxClusters clusters, in the order of the file (any order).
Start(k) ==
    /\ ~up /\ restarts < MaxRestarts
    /\ LET r == Restored(clock)
           candidates == {c \in Clusters :
                            /\ ClusterPresent(r, c)
                            /\ (RestoreOwnClusterOnly /\ k # NONE) => c = k}
       IN \E keep \in SUBSET candidates :
            /\ Cardinality(keep) = IF Cardinality(candidates) > MaxClusters
                                   THEN MaxClusters ELSE Cardinality(candidates)
            /\ mem' = [c \in Clusters |-> IF c \in keep THEN r[c] ELSE [a \in Affs |-> Empty]]
    /\ up' = TRUE
    /\ cfg' = k
    /\ restarts' = restarts + 1
    /\ UNCHANGED <<clock, snap, pending, lastList, deleted, granted, refusedOwn>>

Next ==
    \/ Tick
    \/ \E c \in Clusters, a \in Affs, wd \in BOOLEAN, E \in SUBSET Eps, t \in TTLs :
         Update(c, a, wd, E, t)
    \/ \E c \in Clusters, a \in Affs : Delete(c, a)
    \/ \E c \in Clusters : ListBegin(c) \/ ListEnd(c)
    \/ GC
    \/ SaveSnapshot
    \/ GracefulStop
    \/ Crash
    \/ \E k \in Configs : Start(k)

Spec == Init /\ [][Next]_vars

-----------------------------------------------------------------------------
(* Invariants *)

TypeOK ==
    /\ clock \in 0..MaxTime
    /\ mem \in [Clusters -> [Affs -> Entry]]
    /\ snap \in [Clusters -> [Affs -> Entry]]

\* A List or Watch answer never carries an affiliate of another cluster.
NoForeignServed ==
    lastList.c # NONE => Allowed(lastList.c)

\* A List or Watch answer never carries data or an endpoint that has already
\* expired at the moment of the answer.
NoExpiredServed ==
    \A it \in lastList.items : it[2] > lastList.at

\* A service restricted to one cluster never holds affiliates of other clusters.
OwnClusterOnly ==
    (up /\ cfg # NONE) => \A c \in Clusters : c # cfg => ~ClusterPresent(mem, c)

\* The configured cluster is never refused because of other clusters' entries.
OwnClusterAvailable == ~refusedOwn

\* An affiliate deleted by a client stays deleted until the client updates it again.
NoResurrection ==
    \A c \in Clusters, a \in Affs : deleted[c][a] => ~mem[c][a].present

\* Nothing (a restore included) extends a lifetime beyond what an update granted.
NoLifetimeExtension ==
    \A c \in Clusters, a \in Affs :
        /\ mem[c][a].dExp <= granted[c][a]
        /\ \A e \in Eps : mem[c][a].eps[e] <= granted[c][a]
=============================================================================
