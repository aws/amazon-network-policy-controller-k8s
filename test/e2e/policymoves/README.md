## Target group moves test

Checks what nodes enforce while a policy's target groups change (`spec.targetGroup`, from named ports that resolve
differently per pod). A client probes every server on every port while each change is applied; a pod that stays must
never lose a port both sides allow, or reach one neither allows.

For NetworkPolicy, ApplicationNetworkPolicy and ClusterNetworkPolicy, it covers: a split into two groups, pods trading
and moving groups, a rule moving between the groups and the shared rules, a return to one group and a split again,
and no-op reconciles (which must write nothing), including overlapping rules. Every change also fails on a reconcile
error. Kwok filler pods, if available, push each group past the chunk size.

Requires CRDs with `spec.targetGroup` (`config/crd/bases`). CNP groups need a node agent with
aws/aws-network-policy-agent#835.

```
make run-policy-moves-test
```

`scripts/run-cyclonus-tests.sh` runs it too when `RUN_POLICY_MOVES_TEST=true` (the default with
`DISABLE_CP_NETWORK_POLICY_CONTROLLER=true`).

| Variable | Default | |
| --- | --- | --- |
| `NPC_MOVES_NAMESPACE` | `npc-moves-e2e` | test namespace, deleted afterwards |
| `NPC_MOVES_IMAGE` | `registry.k8s.io/e2e-test-images/agnhost:2.52` | server and client image |
| `NPC_MOVES_REPLICAS` | `2` | real servers per kind |
| `NPC_MOVES_FILLERS` | `250` | kwok fillers per kind; `0` without kwok |
| `NPC_MOVES_KINDS` | all three | policy kinds to run |
| `NPC_MOVES_SETTLE_TIMEOUT` | `3m` | how long enforcement may take to match a change |
| `NPC_MOVES_KEEP` | `false` | keep the namespace and policies |
