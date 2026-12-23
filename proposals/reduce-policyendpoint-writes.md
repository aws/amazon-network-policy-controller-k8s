# Reduce PolicyEndpoint writes

Implementation: aws/amazon-network-policy-controller-k8s#301, which depends on #304.

## Summary

Each PolicyEndpoint (PE) or ClusterPolicyEndpoint (CPE) write costs three things:
- an API server and etcd write;
- a watch event to the node agent on every node, which recomputes the whole parent policy;
- part of the controller's client rate limit (20 QPS, burst 100, by default).

The controller issues more of these writes than it needs to. This proposal removes three causes:

1. **Port order.** Named ingress ports came back from the resolver in a varying order. The key that
   matches a stored entry to a desired one depended on that order. So on a reconcile where nothing
   changed, entries stopped matching and were repacked, often into another object.
2. **Placement.** New endpoints went into the first object with room, in random order. They should
   go into objects that are already being written.
3. **Re-merged entries.** A peer allowed by several rules is stored as one merged entry, which
   matches none of the rules' keys. So every reconcile purged it and placed its parts again.

All three causes matter only for a policy spread over more than one object. That happens in two
cases:
- one field of a target group needs more than `--endpoint-chunk-size` entries (default 200);
- objects are left over after the policy shrank.

An A/B on a 700-pod cluster (see "Results") counted writes for three multi-object policies:

| Phase | `main` | This change |
| --- | --- | --- |
| No-op reconciles after creation | 64–118 | 13–17 |
| 60 pod replacements | 498–519 | 377–381 |
| 30 cycles of adding and removing pods | 736–768 | 580–588 |

The A/B predates change 3, so "This change" there covers changes 1 and 2 only.

The cost is controller CPU, and it is accepted. Every key now sorts a port list that is out of
canonical order. See "Success criteria".

## Background

A reconcile runs in three steps. `computePolicyEndpoints` and its ANP and CNP equivalents do the
first two, and `Reconcile` does the third.

1. **Purge.** For each existing object, keep the endpoints that are still desired and drop the rest.
   - An *entry* is one item in `Ingress` or `Egress`. It is matched by its key, which hashes the
     peer and the ports: `getEndpointInfoKey` for a PE, `getClusterEndpointInfoKey` for a CPE.
   - Pod endpoints (`PodSelectorEndpoints`) are matched by value.
2. **Pack.** Place the desired endpoints that were not kept. This runs in three *passes*: ingress,
   then egress, then pod endpoints.
   - Each pass fills existing objects with room, then creates new ones.
   - Finally, each object's entries for the same peer are merged.
3. **Write.** Write an object only if its spec differs from the cached copy, ignoring order.

So an unneeded write happens only when steps 1 and 2 change an object that did not need to change.
That happens in two ways:
- an entry moves to another object;
- a new endpoint goes into an object nothing else touched.

No-op reconciles are common:
- Pod creates and deletes enqueue every policy that selects or references the pod. So do label, IP
  and phase changes.
- Every restart, failover and informer resync reconciles every policy. The resync runs every 10
  hours by default.

## Success criteria

1. **No-op reconciles write nothing.** The exception is a reconcile right after a change, which can
   take one more write to settle a merged entry; see change 3.
2. **A reconcile that changes endpoints touches few new objects.** It writes the objects that lost
   an endpoint. Beyond those, each pass touches as few new objects as can hold its additions, given
   where earlier passes put theirs. This is a per-pass heuristic, not a global minimum; see
   "Changes". There are also two exceptions:
   - Objects are still created only when every existing one is full; see "Alternatives considered".
   - Merged entries still cost a few extra writes under steady churn; see the last row of the
     simulation.
3. **What nodes enforce is unchanged, with #304 applied.** Object sizes are unchanged too, except
   for one transient write when pods move between target groups; see "Risks".
4. **Controller CPU rises, and that is accepted.**
   - The cost is for port lists out of canonical order.
   - A no-op reconcile costs about 6% more with two such ports, and about twice as much with
     twelve.
   - Single-port lists and sorted lists are within 4% of `main`.
   - The controller pays this cost. The writes saved are API server, etcd and node agent work, and
     only for multi-object policies.
   - A follow-up can remove most of the cost.

## Changes

### 1. Hash rule ports in a canonical order

`dedupPorts` (`pkg/resolvers/endpoints.go`) returns `maps.Values(...)`, so its order varies between
calls. It runs whenever named ingress ports are resolved, for NP, ANP and CNP.

`getEndpointInfoKey` hashed ports in slice order. So a stored `{10.0.0.1, [80, 443]}` and a desired
`{10.0.0.1, [443, 80]}` got different keys, and the stored entry was purged and repacked. This
affects ingress rules with a named port and two or more ports in total, such as `[http, metrics]`.

**Change:**
- Both keys hash ports in canonical order: protocol, then port, then end port.
  - A sorted list is hashed as is.
  - An unsorted list is sorted in a stack buffer, or on the heap past 8 ports.
  - The caller's slice is never reordered, because every entry of the rule shares it.
- `dedupPorts` returns its ports sorted.

Keys are never persisted, and the write comparison ignores port order. So an upgrade causes no
writes.

### 2. Pack new endpoints where they cost the least

An object costs one API call, whether it gets one new endpoint or a full chunk. Each pass used to fill
candidates first-fit, in the cache's random list order. So a replacement pod often went into an
object nothing else touched, which cost two writes instead of one.

Each pass now fills candidates cheapest first:

1. **Objects already being written.** These are objects that:
   - lost some of their endpoints in the purge; or
   - received endpoints in an earlier pass.
2. **Emptied objects.** These cost a write either way. One is kept if packing put anything into it,
   and deleted otherwise.
3. **Objects this reconcile creates.**
4. **Untouched objects.** These go most room first, so a batch lands in as few of them as possible.

Rules that go with this order:
- Classes 1 and 2 are ordered by name, so the order no longer depends on the cache's list order.
- The "already being written" set carries across the three passes. Take a new pod that is both
  selected and a peer: its pod endpoint and its entry each go first into objects already being
  written for the other.
- New objects are still created only when every candidate is full, as on `main`.
- A pass with nothing to place returns early.
- Updates go in a fixed order: refilled emptied objects, then objects that kept some endpoints,
  each by name. Refilled objects came first on `main` too. `Reconcile` writes them one at a time.
  So an entry the packer moves from a shrinking object into a refilled one is written to its new
  place before it leaves the old one.

Each pass is greedy, so the passes together can touch more objects than needed.
- Example: two untouched PEs. A has room for two entries and no pod endpoints. B has room for one
  of each.
- A new pod is both selected and a peer. The ingress pass puts its entry in A, which has more room,
  and the pod pass must then use B. B alone could hold both.
- Avoiding this needs a global packing optimizer. The measured savings do not need one.

The same order applies to PEs and CPEs. ANP now packs through the NetworkPolicy code, instead of a
copy of it.

### 3. Match merged entries when purging

A peer allowed by two rules resolves to two entries, `{IP, [80]}` and `{IP, [443]}`. When both land
in one object, the pack step merges them into `{IP, [80, 443]}`. That matches neither key, so the
purge used to drop it, and both entries were placed again.

- **On `main`.** The entries usually land together in another random object and merge again. So the
  merged entry keeps moving.
- **With change 2 alone.** The object that lost the entry is tried first. With two rules per peer,
  each peer's entries settle within a few reconciles, merged in place or split across objects.
  - With three or more, they need not settle. Two objects of three cannot hold a peer's three
    entries without merging two of them. Whatever the purge drops then lands and merges somewhere
    new, so no-op reconciles keep writing.
  - Sorting the keys alone turns this into a cycle of two states.

**Change:** the purge (`purgeRules`, `pkg/policyendpoints/merged_entries.go`) now runs two passes
per rule field, for PEs and CPEs:
1. **By key, across every object.** This is the old match. A stored entry that is a rule's exact form
   keeps the rule, so a merged entry elsewhere cannot take it.
2. **Merged entries, objects in name order.** For each stored entry left over, take the unmatched
   desired entries with the same combine key whose ports the stored entry covers. The combine key is
   the one the pack step merges by: address and excepts, and for CPEs the action. If merging those
   entries gives back the stored entry exactly, keep the stored entry and take them out of the
   entries still to place. Otherwise drop it as before.

Ports compare the way the merge dedupes them, where a missing protocol is TCP. Every port covers
everything, but specific ports never cover an every-port entry.

**Enforcement.** A kept entry allows exactly the union of the entries it stands for, so what nodes
enforce does not change. An entry that allows a port no desired entry asks for is dropped, as
before.

**Remaining writes.**
- Merged entries that overlap, for example `{IP, [80, 81, 82]}` built from `[81]` and `[80, 82]`,
  can claim a desired entry another merged entry also needs. The other is then dropped, which costs
  one write before the placement settles.
- A desired entry whose ports sit inside a kept entry of the same peer, such as `[82]` inside
  `[80, 81, 82]`, counts as stored too. Placing it again would only merge it away, or cost a write.
- Under churn, each new peer's entries are placed once and then match. On the churn row of the
  simulation this build comes within about 0.5% of its bound, against about 70% before change 3.

This depended on #304's merge fixes, because it makes any merge result stable. #304 is merged.

## Risks and compatibility

- **Enforcement.** The node agent unions every PE of a policy, so placement does not change what NP
  or ANP enforce. CNP depends on #304, which fixes two bugs that this change would make worse:
  - **Merge.** On `main`, `combineClusterRulesEndpoints` narrows an all-ports entry when it merges
    with a specific-port one. Random placement made that narrowing come and go. This change could
    make it persist.
  - **Deduplication.** The resolver drops a rule whose peer, action and port key match an earlier
    rule's, and the key ignored the end of a range. With ranges alone, two ranges that start at the
    same port always collided, and the second was dropped. If both rules also had a named port, it
    depended on `dedupPorts`' order. Sorting the ports makes it happen every time.
  - #301 depends on #304.
- **Brief gaps.** Objects are written one at a time. So a node can briefly miss an entry that moves
  between objects. This also happens on `main`, and this change moves entries less often.
- **Returning to one target group.** The node agent applies a grouped object only to the pods that
  some object of its group lists.
  - `main` restamps the old groups' objects in place. Restamping the object that lists a pod takes
    the pod out of its group. The group's other objects then stop applying to it until they are
    written too.
  - This change packs the policy into its ungrouped objects and new ones, which are written first.
    It deletes the grouped objects last.
  - That costs one write per object the surviving group needs. It happens once each time a policy
    returns to one group.
- **A pod moving between target groups that both stay.** An edit can make a pod resolve its ports
  like another group's pods. One update then drops it from the group it leaves, and another lists
  it in the group it joins.
  - On `main`, if the drop is written first, no object lists the pod until the second write. The
    node agent then stops applying the whole policy to it, including shared rules and egress. With
    no other policy selecting it, that means the agent's default for an unselected pod.
  - This change writes the object a pod or rule moves into before the one it leaves (see
    `orderMoves`); a rule move counts when the ports overlap and the new object covers the old one's
    pods. A one-way move costs nothing extra.
  - A cycle of moves, as when pods trade groups, is broken by first writing one object as stored
    plus final. That costs one write and can briefly exceed `--endpoint-chunk-size`.
  - **Known gaps**, each briefly and only between writes, and each no worse than `main`:
    - ordering is per object, not per group, so a pod leaving or joining a group can briefly get a
      rule another object of that group gains or drops;
    - if every object on a cycle changes its rules, a pod joining one briefly gets its old rules;
    - a pod that regroups while a shared rule changes can briefly lose that rule.

    Closing these needs group-aware ordering with a temporary target group; see "Follow-ups".
- **Upgrade and rollback.** There is no CRD change, and keys are in memory only. So an upgrade
  writes nothing for unchanged state, and a rollback restores `main`'s behavior.
- **Object count.** Refilling an emptied object before an untouched one can keep more objects than
  `main` would.
  - Example: 8 objects of 50 pods each at chunk size 100, with every pod of 4 of the objects
    replaced. This change writes 4 objects and keeps 6. `main` writes 8 and keeps 4.
  - Neither build consolidates objects.
- **Controller CPU.** A policy with long port lists out of canonical order pays for the sort on
  every reconcile. It pays even if it fits in one object and saves no writes.
- **No feature flag.** The new behavior is always on.

## Alternatives considered

- **Merge before the purge.** This makes the stored and desired forms of an entry match. But an
  entry then carries every rule's ports, so the chunk size no longer bounds object size, and CNP
  enforcement changes. Dropped: change 3 makes stored entries match without either.
- **Order candidates by name only.** Additions in a reconcile of their own then top up small holes
  in the first objects, and each batch spills into the next. That wrote about 2–3 times as much as
  `main`.
- **Fill the fullest object that fits, as the EndpointSlice reconciler does.**
  - Take a batch larger than the largest hole, after removals in an earlier reconcile. This rule
    writes one new object where this change writes several, but it ends with one more object.
  - This proposal keeps `main`'s rule that objects are created only when every existing one is full.
  - No simulated scenario hits this case.
- **Lengthen `--pod-update-batch-period-duration`.** This lowers writes per pod, but delays
  enforcement for new pods. It remains an operator knob.

## Results

### Simulation

This command runs the simulation:

```
NPC_WRITE_SIMULATION=1 go test ./pkg/policyendpoints/ -run TestWriteSimulation -v
```

- **What it runs.** The real compute functions, against an in-memory store that lists objects in Go
  map order.
- **What counts as a write.** A create, a delete, or a spec change.
- **Ports.** Both builds get ports in `main`'s `dedupPorts` order.
- **Runs.** Each row is 10 runs at chunk size 200. A cell is the range of total writes.
- **Bound.** The lower bound, per reconcile, is one write per object that lost an endpoint, plus one
  if there were additions and no such object.

Unless a row says otherwise, 900 selected pods fill 5 PEs (4 of them full), and the policy allows 10
peers on a numeric port.

| Scenario | `main` | Bound | This change | Bound |
| --- | --- | --- | --- | --- |
| 50 no-op reconciles; 1000 pods, 900 peers; named ports resolving to 2 / 3 ports | 30–95 / 80–140 | 0 | 0 / 0 | 0 |
| 100 reconciles, 1 pod replaced in each | 146–167 | 100 | 100 | 100 |
| 100 reconciles, 10 pods replaced in each | 449–468 | 434–448 | 425–441 | 425–441 |
| 100 rounds: remove 10 pods, then add 10 in a separate reconcile | 605–685 | 532–547 | 540–556 | 540–556 |
| 50 rounds: scale up by 20, then down by 20 | 343–381 | 293–297 | 295–299 | 295–299 |
| 1000 pods, 450 peers in two rules; no-op reconciles 51–300 | 0–346 | 0 | 0 | 0 |
| 900 pods that are also peers of two rules; 100 rounds of removing 10, then adding 10 | 1684–1717 | 958–979 | 903–922 | 901–917 |

The last row is merged entries under churn. `main` stays about 70% above its bound. Before change 3
this change did too, at 1643–1673 against 950–972. With it, this change comes within about 0.5%.

The "This change" column is from one run with all three changes. Rows other than the last moved by a
few writes from the run before change 3, which is within run-to-run variation.

### Real API server

The A/B ran on kind with kwok, at `567ed7a` against `main` at `37a2470`. That predates change 3, and
the A/B has not been re-run since. Change 3 would mostly affect the "two rules" policy.
- **Cluster.** 700 pods, with two interleaved runs per build.
- **Policies.** Three policies select all the pods, and allow ingress from the same pods. Each spans
  4 to 8 PEs.
  - **named:** ports `[http, metrics]`.
  - **two rules:** port 80 in one rule and port 443 in another.
  - **plain:** port 80. Only placement affects it.
- **Phases:**
  1. 60 no-op label changes.
  2. 60 pod replacements.
  3. 30 cycles of adding 10 pods, then removing 10.
  4. 60 more no-op label changes.

Each cell gives `main`'s two runs, then this change's two runs:

| Phase | named | two rules | plain | All three |
| --- | --- | --- | --- | --- |
| No-op 1 | 44, 104 → 0, 0 | 20, 14 → 13, 17 | 0, 0 → 0, 0 | 64, 118 → 13, 17 |
| Replace | 192, 168 → 102, 105 | 202, 201 → 166, 169 | 125, 129 → 109, 107 | 519, 498 → 377, 381 |
| Split | 208, 207 → 150, 150 | 338, 364 → 288, 281 | 186, 193 → 150, 149 | 736, 768 → 588, 580 |
| No-op 2 | 24, 40 → 0, 0 | 100, 80 → 0, 4 | 0, 0 → 0, 0 | 124, 120 → 0, 4 |

How writes were counted:
- **Per policy:** from PE `metadata.generation` snapshots.
- **All three:** from `apiserver_request_total`. This also counts two short-lived objects per run in
  `main`'s Split phase.

Nearly every write was a patch, and both builds ended with the same object counts.

### CPU

The benchmark ran a no-op reconcile (`computePolicyEndpoints`) of a 25-object policy, with 5,000
peers and 5,000 pods. It was compared with benchstat over 10 interleaved runs, at `f85ec2e`, on an
Apple M3 Pro with one CPU.

| Ports | `main` | This change | Difference |
| --- | --- | --- | --- |
| one | 5.00 ms | 4.95 ms | not significant |
| two, sorted | 5.58 ms | 5.60 ms | not significant |
| two, out of order | 5.59 ms | 5.94 ms | +6% (p = 0.03) |
| twelve, sorted | 10.34 ms | 10.70 ms | +3.5% (p = 0.03) |
| twelve, out of order | 10.40 ms | 21.23 ms | +104% (p < 0.001) |

- **Keys.** The reconcile computes 10,000 keys: one per desired entry and one per stored entry.
- **Two ports.** Sorting costs about 25 ns per key (`BenchmarkEndpointInfoKey`). DNS rules, usually
  written UDP first, are out of order.
- **Past 8 ports.** Each key also copies the list to the heap. With twelve ports, that is 10,000
  more allocations (+6%) and 3.7 MiB more (+53%).
- **Allocations otherwise** match `main`.
- **Change 3.** On the same benchmark it adds about 3% (geomean, 5 runs each, not interleaved), with
  the same allocations. The benchmark stores no merged entries, so the merged-entry pass never runs
  there; it costs more only for objects that hold merged entries.

### Startup scale test

`make run-startup-scale-test` creates 10,000 kwok pods and 10,000 policies, then starts a new leader
with warm caches. It passed all four specs, once on this change and twice on `main`.
- **Same as `main`:** the startup barrier, the time to create all PEs, and the churn probes.
- **Peak RSS:** at or below `main`.
- **Peak heap:** within `main`'s spread in `baseline`. In `mixed`, about 3% above (394 against
  381–384 MiB), from one run.

The `baseline` scenario is bound by the 20 QPS limit, so this is a smoke test.

## Test plan

- **Write-count tests** (`write_amplification_test.go`) run repeated reconciles against an in-memory
  store. The store returns objects in a new order each time, and named ports come shuffled.
  - 17 of the 18 tests fail on `main`. The other checks the order of updates, which `main` already
    gets right. Tests whose result could come from list order run over several store orders.
  - Most also check that the stored objects carry exactly the desired peers and pods.
  - They cover:
    - no-op reconciles with reordered named ports (NP, ANP, CNP);
    - single pod replacements (NP, ANP, CNP);
    - additions in a reconcile of their own;
    - refilling emptied objects;
    - a pod that is both selected and a peer;
    - the carry across passes;
    - returning to one target group (NP, CNP);
    - target group changes, checked after every single write against a model of the node agent
      (NP, ANP, CNP), including pods and rules that move between objects;
    - what moves between groups cost in writes;
    - no-op reconciles over random peers whose rules overlap;
    - no-op reconciles where each peer is allowed by three rules, so merged entries cannot be
      avoided (NP and CNP, ingress and egress, and ANP ingress);
    - writing refilled objects before ones that shrink, after every single write.
- **Unit tests** cover:
  - the order-insensitive keys;
  - the sorted `dedupPorts`;
  - allocation counts;
  - an empty pass;
  - the order of updates;
  - which merged entries the purge keeps (`merged_entries_test.go`), including the ones it must
    drop because they allow a port no rule asks for.
  - a pod trade through `Reconcile`, against a fake API server that checks `resourceVersion`.
- **Fuzzing.** `FuzzGetEndpointInfoKeyMatchesFmt` checks the key encoder against a plain `fmt`
  version.
- **Reproducing the results.** `TestWriteSimulation` and the benchmarks reproduce the results.
  - For `main`'s numbers, copy them and `write_amplification_test.go` onto `main`.

## Out of scope

- **Pod event filter.** Filtering phase changes other than to a terminal phase would save
  reconciles, not writes.
- **One write per referencing policy.** A pod that is a peer in P policies costs P writes per change.
  Fixing that needs a shared address-set object, plus node agent support.
- **Regrouping.** When a pod's named port resolves differently, the policy can split into new target
  groups, which repacks the whole policy. A split costs the same on both builds. A return to one
  group costs more on this change; see "Risks".

## Follow-ups

- **Stop merging.**
  - The node agent already unions entries for the same address across PEs, since at least v1.0.8.
  - Single-object policies would grow.
  - How domain-name entries are consumed needs a decision first.
- **Sort port lists once, in the resolvers.** This removes most of the CPU cost.
  - Desired keys then skip the sort.
  - The purge would keep the desired form of a matched entry. Stored lists would then be sorted the
    next time their object is written.
  - In a prototype, twelve-port no-op reconciles came within about 15% of `main`. Until the stored
    lists were rewritten, they ran about 50% above it.
- **Write objects that gain entries before those that only lose them.** Watch events arrive in
  order. So this closes the brief gap described in "Risks" for a one-way move, where the
  destination can be written first.
  - It cannot close a swap. Take A, which loses X and gains Y, and B, which loses Y and gains X.
    Whichever is written first briefly removes one of the two entries.
  - Covering swaps needs an intermediate write that keeps both old entries until both destinations
    have them.

- **Group-aware write ordering.** Order writes by target group, and break cycles through a temporary
  target group holding the moving pods with their old rules, so no write ever allows what neither
  side allows.

## Bugs found, to fix separately

#304 fixes three CNP bugs, and #301 needs it first:
- `combineClusterRulesEndpoints` narrows an all-ports entry merged with a specific-port one.
- `portsToString` ignores the end of a range.
- An egress rule to a domain that lists only named ports resolves to an entry with no ports, which
  matches every port. #304's merge fix would otherwise make that visible whenever the entry shares
  a CPE with a numeric rule for the same domain.

These remain:
- `Cleanup` and `CleanupANP` list PEs by a label they never carry, so they delete nothing.
  Owner-reference garbage collection deletes the objects instead.
- `RuntimeConfig.SyncPeriod` is never passed to the manager, so the resync interval cannot be
  configured.
