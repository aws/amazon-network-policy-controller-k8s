## Controller startup scale test

Reproduces the controller failing to start on large clusters. controller-runtime waits for every initial
informer event to go through the event handlers before starting reconcile workers, and gives up after
`CacheSyncTimeout` (2m by default). On large clusters the pod event handler's initial pass takes longer than
that, so the manager exits and the pod ends up in CrashLoopBackOff.

The test:

1. Installs [kwok](https://kwok.sigs.k8s.io) (`kwok.yaml` + `stage-fast.yaml`) if it isn't already installed.
2. Scales the existing controller deployment to 0.
3. Creates kwok nodes and the workload of the selected scenario (10k kwok pods and 10k policies by default, spread
   over namespaces, with services, ApplicationNetworkPolicies and ClusterNetworkPolicies depending on the scenario),
   and waits for every pod to be Running with an IP.
4. Takes the controller's leader lease under a test identity, scales the controller back up, and waits
   `NPC_CACHE_WARMUP` so the caches are fully synced. A leader that wins the lease on a cold start usually
   replays pod events before the NetworkPolicy cache fills, which hides the cost. The warm takeover is the
   failover case, and also what happens on clusters where the policy list syncs before the pod list.
5. Releases the lease, then polls the controller pods, the lease, PolicyEndpoints and ClusterPolicyEndpoints, and the
   leader's metrics (reconciles, queue depth, memory).

The main check is the startup barrier itself: the time from the leader acquiring the lease (the lease's
`acquireTime`) to the policy controller logging `Starting workers`, which controller-runtime only does once every
source's initial events have been handled. A healthy build clears it within a second whatever the workload. A build
that does expensive work per initial event stalls for tens of seconds or more, and only restarts once the stall
exceeds `CacheSyncTimeout` (2m), which depends on the workload shape and the node's CPU. So the test fails as soon as
the barrier exceeds `NPC_STARTUP_BARRIER_TIMEOUT`, rather than waiting for a restart.

It passes only if the controller never restarts, clears the barrier within `NPC_STARTUP_BARRIER_TIMEOUT`, creates its
first PolicyEndpoint within `NPC_FIRST_RECONCILE_TIMEOUT` of becoming leader, and creates endpoints for every policy
within `NPC_STARTUP_TIMEOUT`. Both startup bounds must stay below 2m; the test refuses values that are not. On affected
builds it reports the barrier, the restart reason and previous container logs, and how long the leader held the lease
before the first PolicyEndpoint appeared.

### Pod churn

Once the controller has started, a second spec checks that new pods keep reaching their PolicyEndpoints while pods
churn (issue #288). The pod event handler resolves every pod event on the pod informer's single event-delivery
goroutine, and each event is checked against every policy with a namespaceSelector peer. A handler slower than the event
rate builds a backlog that only grows, and new pods stop reaching their PolicyEndpoints while reconciles, the work
queue, the lease and the health checks all look healthy. The startup spec cannot see this, because the initial-list pod
events are not handled at startup.

The spec creates a probe NetworkPolicy in a `probe-<NPC_SCALE_NAMESPACE>` namespace. Its ingress peer has a
namespaceSelector that only the `probe-peer-<NPC_SCALE_NAMESPACE>` namespace matches. The spec then creates
`NPC_CHURN_PROBES` pairs of probe pods, a target that the policy's podSelector selects and a peer that its ingress peer
selects, and records how long each takes to appear in the policy's PolicyEndpoints without churn. No generated policy
selects the probe pods, so this time is the pod event handling plus one reconcile, whatever the workload.

It then creates `NPC_CHURN_RATE` pods per second in the `churn-<NPC_SCALE_NAMESPACE>` namespace, which no generated
policy selects, and deletes each after `NPC_CHURN_POD_LIFETIME`. These pods cost the pod handler the same as any other
pod event but change no PolicyEndpoint. After `NPC_CHURN_WARMUP` it repeats the probes. It fails if:

- the slowest probe is more than `NPC_CHURN_MAX_DELAY` slower than the slowest probe without churn,
- the median probe time rises by more than `NPC_CHURN_MAX_DELAY`,
- the churn reached less than 80% of `NPC_CHURN_RATE`, which would make the result meaningless, or
- a controller pod restarted or was replaced.

It reports both sets of probe times, the churn rate reached and the leader pod's CPU. The churn and probe namespaces
are deleted at the end of the spec even with `NPC_SCALE_KEEP_RESOURCES`, since they hold only what the spec created.

### No writes on failover

The last spec deletes the leader once the endpoints settle; the new leader's reconciles must write no endpoint. Needs
two controller replicas.

### Scenarios

`NPC_SCALE_SCENARIOS` lists the workload shapes to run, one after the other; each one exercises a different
controller code path (see `scenarios.go`). The default, `baseline,mixed`, runs the worst case for the pod handler
(every policy in one namespace, so every pod event is checked against all of them) and then the shape that covers the
namespace, service, ANP and CNP handlers. The individual `NPC_SCALE_*` variables below override every preset.

| Scenario | Shape |
|---|---|
| `baseline` | one namespace, policies select pods by app label, 10% use a namespaceSelector peer |
| `multi-namespace` | the same policies spread over 50 namespaces in 5 groups |
| `namespace-selector` | every policy references the pods of another namespace group |
| `broad` | adds 50 policies that select every pod and allow egress to every test pod |
| `services` | adds 10 services per namespace behind the egress targets |
| `anp` | every policy is an ApplicationNetworkPolicy |
| `cnp` | adds 50 ClusterNetworkPolicies |
| `ipblock` | every policy has 50 ipBlock egress peers |
| `large-except` | every policy has one ipBlock `0.0.0.0/0` with 6,600 `/32` excepts; run with fewer policies (see below) |
| `split` | every policy names a port that resolves to two numbers (two target groups) and has overlapping rules; run with `NPC_STARTUP_TIMEOUT=45m`, since its ~3 objects per policy take ~25 minutes at 20 QPS |
| `mixed` | all of the above at lower ratios |

The test uses the controller deployment that is already in the cluster. It must be able to win the leader lease,
so disable the EKS control plane controller (`enable-network-policy-controller: "false"` in the `amazon-vpc-cni`
ConfigMap) and run without `--enable-configmap-check=true`. `deploy-controller-on-dataplane.sh` does both; the
test fails fast if either is missing.

```bash
NP_CONTROLLER_IMAGE=<repo> NP_CONTROLLER_TAG=<tag> ./scripts/deploy-controller-on-dataplane.sh
make run-startup-scale-test
```

| Variable | Default | Description |
|---|---|---|
| `NPC_SCALE_SCENARIOS` | `baseline,mixed` | comma-separated workload presets to run, see above |
| `NPC_SCALE_PODS` | `10000` | kwok pods to create |
| `NPC_SCALE_POLICIES` | `10000` | NetworkPolicies and ApplicationNetworkPolicies to create |
| `NPC_SCALE_APP_LABELS` | `50` | distinct `app` labels per namespace shared by pods and policy selectors |
| `NPC_SCALE_KWOK_NODES` | `20` | kwok nodes (each gets a /22 pod CIDR and holds up to 1000 pods) |
| `NPC_SCALE_NAMESPACE` | `npc-startup-scale` | test namespace, or the prefix of the test namespaces when there are several |
| `NPC_SCALE_NAMESPACES` / `NPC_SCALE_NAMESPACE_GROUPS` | preset | namespaces, and the groups namespace selectors pick from |
| `NPC_SCALE_NS_SELECTOR_PERCENT` | preset | percent of policies with a namespaceSelector peer |
| `NPC_SCALE_BROAD_POLICIES` | preset | extra select-everything policies |
| `NPC_SCALE_SERVICES_PER_NAMESPACE` | preset | services per namespace |
| `NPC_SCALE_ANP_PERCENT` | preset | percent of policies created as ApplicationNetworkPolicies |
| `NPC_SCALE_CNPS` | preset | ClusterNetworkPolicies |
| `NPC_SCALE_IPBLOCKS_PER_POLICY` | preset | ipBlock egress peers per policy |
| `NPC_SCALE_EXCEPTS_PER_IPBLOCK` | preset | when set, every ipBlock is `0.0.0.0/0` with this many `/32` excepts |
| `NPC_SCALE_NAMED_PORT_PERCENT` | preset | percent of policies whose ingress names a port the pods resolve differently |
| `NPC_SCALE_OVERLAP_RULES` | preset | `true` adds ingress rules whose ports overlap for the same peers |
| `NPC_SCALE_KEEP_RESOURCES` | `false` | skip deleting the namespace and kwok nodes afterwards |
| `NPC_SCALE_CREATE_CONCURRENCY` | `64` | parallel create requests |
| `NPC_SCALE_POD_CREATE_RATE` | `25` | kwok pods created per second, `0` for unlimited; keep it below the control plane's pod scheduling rate |
| `NPC_STARTUP_TIMEOUT` | `20m` | how long the controller has to reconcile every policy after the lease is released |
| `NPC_STARTUP_BARRIER_TIMEOUT` | `15s` | how long the leader may take from acquiring the lease to starting the policy controller workers; must be below 2m |
| `NPC_FIRST_RECONCILE_TIMEOUT` | `30s` | how long the leader may hold the lease before creating its first PolicyEndpoint; must be below 2m |
| `NPC_CACHE_WARMUP` | `1m` | how long the controller pods sync caches before the lease is released |
| `NPC_CHURN_RATE` | `25` | pods created, and later deleted, per second by the pod churn spec; `0` skips the spec |
| `NPC_CHURN_POD_LIFETIME` | `30s` | how long each churn pod lives |
| `NPC_CHURN_WARMUP` | `2m` | how long pods churn before the probes are repeated |
| `NPC_CHURN_PROBES` | `3` | target and peer probe pod pairs, run without and with churn; each pod gets its own kwok node |
| `NPC_CHURN_MAX_DELAY` | `15s` | how much pod churn may add to the slowest and to the median probe time |
| `NPC_NAMESPACE` / `NPC_DEPLOYMENT` | `kube-system` / `amazon-network-policy-controller-k8s` | controller deployment |
| `KWOK_VERSION` | `v0.8.0` | kwok release to install |
| `KWOK_SKIP_INSTALL` | `false` | don't install kwok |
| `KWOK_UNINSTALL` | `false` | uninstall kwok afterwards if the test installed it |

In CI this test runs on the IPv4 leg of the `/test e2e <sha>` PR workflow (`.github/workflows/pr-e2e-tests.yaml`), after the cyclonus suite.

### Large except lists

`large-except` measures how long a new leader takes to reconcile policies whose ipBlock has a large `except` list
(for example an IP blocklist). Each policy object is about 100 KB, so run it with a few hundred policies:

```bash
NPC_SCALE_SCENARIOS=large-except NPC_SCALE_POLICIES=300 NPC_SCALE_PODS=500 NPC_SCALE_KWOK_NODES=1 \
  make run-startup-scale-test
```

At this size the takeover is bound by API calls, so compare `leader peak usage` between builds. To make the per-policy
compute dominate, use fewer, larger policies and compare `allPolicyEndpoints` in `startup timings`:

```bash
NPC_SCALE_SCENARIOS=large-except NPC_SCALE_POLICIES=30 NPC_SCALE_EXCEPTS_PER_IPBLOCK=40000 NPC_SCALE_PODS=500 \
  NPC_SCALE_KWOK_NODES=1 make run-startup-scale-test
```

