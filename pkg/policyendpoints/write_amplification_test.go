package policyendpoints

import (
	"fmt"
	"math/rand"
	"slices"
	"sort"
	"testing"

	"github.com/go-logr/logr"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	networking "k8s.io/api/networking/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/sets"

	policyinfo "github.com/aws/amazon-network-policy-controller-k8s/api/v1alpha1"
	policyequality "github.com/aws/amazon-network-policy-controller-k8s/pkg/equality"
	"github.com/aws/amazon-network-policy-controller-k8s/pkg/resolvers"
)

// These tests drive the compute functions through repeated reconciles against an in-memory store
// and count the API calls each reconcile would make. The store hands back its objects in a new
// random order every time, because the informer cache does not keep list order stable.

// writeCounter stands in for the API server. A write is a create, a delete, or an update whose
// spec differs from what is stored; Reconcile skips the other updates.
type writeCounter[T any] struct {
	objs    map[string]T
	created int
	rng     *rand.Rand
	name    func(*T) string
	setName func(*T, string)
	equal   func(a, b *T) bool
	clone   func(*T) T
}

func (s *writeCounter[T]) list() []T {
	names := make([]string, 0, len(s.objs))
	for n := range s.objs {
		names = append(names, n)
	}
	sort.Strings(names)
	s.rng.Shuffle(len(names), func(i, j int) { names[i], names[j] = names[j], names[i] })
	out := make([]T, 0, len(names))
	for _, n := range names {
		obj := s.objs[n]
		out = append(out, s.clone(&obj))
	}
	return out
}

func (s *writeCounter[T]) apply(t *testing.T, create, update, del []T) int {
	t.Helper()
	writes := 0
	for i := range create {
		s.created++
		s.setName(&create[i], fmt.Sprintf("obj-%03d", s.created))
		s.objs[s.name(&create[i])] = create[i]
		writes++
	}
	for i := range update {
		stored, ok := s.objs[s.name(&update[i])]
		require.True(t, ok, "update of an object that does not exist: %q", s.name(&update[i]))
		if !s.equal(&stored, &update[i]) {
			s.objs[s.name(&update[i])] = update[i]
			writes++
		}
	}
	for i := range del {
		delete(s.objs, s.name(&del[i]))
		writes++
	}
	return writes
}

func newPECounter(seed int64) *writeCounter[policyinfo.PolicyEndpoint] {
	return &writeCounter[policyinfo.PolicyEndpoint]{
		objs:    map[string]policyinfo.PolicyEndpoint{},
		rng:     rand.New(rand.NewSource(seed)),
		name:    func(pe *policyinfo.PolicyEndpoint) string { return pe.Name },
		setName: func(pe *policyinfo.PolicyEndpoint, n string) { pe.Name = n },
		equal: func(a, b *policyinfo.PolicyEndpoint) bool {
			return policyequality.EqualPolicyEndpointSpec(a.Spec, b.Spec)
		},
		clone: func(pe *policyinfo.PolicyEndpoint) policyinfo.PolicyEndpoint { return *pe.DeepCopy() },
	}
}

func newCPECounter(seed int64) *writeCounter[policyinfo.ClusterPolicyEndpoint] {
	return &writeCounter[policyinfo.ClusterPolicyEndpoint]{
		objs:    map[string]policyinfo.ClusterPolicyEndpoint{},
		rng:     rand.New(rand.NewSource(seed)),
		name:    func(cpe *policyinfo.ClusterPolicyEndpoint) string { return cpe.Name },
		setName: func(cpe *policyinfo.ClusterPolicyEndpoint, n string) { cpe.Name = n },
		equal: func(a, b *policyinfo.ClusterPolicyEndpoint) bool {
			return policyequality.EqualClusterPolicyEndpointSpec(a.Spec, b.Spec)
		},
		clone: func(cpe *policyinfo.ClusterPolicyEndpoint) policyinfo.ClusterPolicyEndpoint {
			return *cpe.DeepCopy()
		},
	}
}

var writeTestNP = &networking.NetworkPolicy{
	ObjectMeta: metav1.ObjectMeta{Name: "np", Namespace: "ns"},
	Spec:       networking.NetworkPolicySpec{PolicyTypes: []networking.PolicyType{networking.PolicyTypeIngress}},
}

var writeTestANP = &policyinfo.ApplicationNetworkPolicy{
	ObjectMeta: metav1.ObjectMeta{Name: "anp", Namespace: "ns"},
	Spec: policyinfo.ApplicationNetworkPolicySpec{
		PolicyTypes: []networking.PolicyType{networking.PolicyTypeIngress},
	},
}

var writeTestCNP = &policyinfo.ClusterNetworkPolicy{
	ObjectMeta: metav1.ObjectMeta{Name: "cnp"},
	Spec:       policyinfo.ClusterNetworkPolicySpec{Tier: "Admin", Priority: 10},
}

func reconcileNP(t *testing.T, m *policyEndpointsManager, s *writeCounter[policyinfo.PolicyEndpoint],
	ingress []policyinfo.EndpointInfo, pods []policyinfo.PodEndpoint) int {
	t.Helper()
	groups := []resolvers.IngressGroup{{Ingress: ingress, PodEndpoints: pods}}
	c, u, d, err := m.computePolicyEndpoints(writeTestNP, s.list(), groups, nil, nil)
	require.NoError(t, err)
	return s.apply(t, c, u, d)
}

func reconcileANP(t *testing.T, m *policyEndpointsManager, s *writeCounter[policyinfo.PolicyEndpoint],
	ingress []policyinfo.EndpointInfo, pods []policyinfo.PodEndpoint) int {
	t.Helper()
	groups := []resolvers.IngressGroup{{Ingress: ingress, PodEndpoints: pods}}
	c, u, d, err := m.computeApplicationNetworkPolicyEndpoints(writeTestANP, s.list(), groups, nil, nil)
	require.NoError(t, err)
	return s.apply(t, c, u, d)
}

func reconcileCNP(t *testing.T, m *policyEndpointsManager, s *writeCounter[policyinfo.ClusterPolicyEndpoint],
	ingress []policyinfo.ClusterEndpointInfo, pods []policyinfo.PodEndpoint) int {
	t.Helper()
	groups := []resolvers.ClusterIngressGroup{{Ingress: ingress, PodEndpoints: pods}}
	c, u, d, err := m.computeClusterPolicyEndpoints(writeTestCNP, s.list(), groups, nil, nil)
	require.NoError(t, err)
	return s.apply(t, c, u, d)
}

var writeTestNPMetadata = PolicyMetadata{Name: "np", Namespace: "ns", PolicyTypes: writeTestNP.Spec.PolicyTypes,
	APIVersion: "networking.k8s.io/v1", Kind: "NetworkPolicy"}

// seedPE stores an existing PolicyEndpoint of writeTestNP with the given content.
func seedPE(s *writeCounter[policyinfo.PolicyEndpoint], m *policyEndpointsManager, name, targetGroup string,
	ingress, egress []policyinfo.EndpointInfo, pods []policyinfo.PodEndpoint) {
	pe := m.newPolicyEndpoint(writeTestNPMetadata, ingress, egress, pods)
	pe.Name = name
	pe.Spec.TargetGroup = targetGroup
	s.objs[name] = pe
}

// peerSet maps each peer to the ports it is allowed on, the way the node agent unions a policy's
// entries across all of its objects. A peer allowed on every port maps to ["all"], so a stored
// entry narrowed to specific ports does not compare equal to it.
func peerSet[E policyinfo.EndpointInfo | policyinfo.ClusterEndpointInfo](entries []E) map[string][]string {
	out := map[string]map[string]bool{}
	for _, e := range entries {
		var peer string
		var ports []policyinfo.Port
		switch v := any(e).(type) {
		case policyinfo.EndpointInfo:
			peer, ports = string(v.CIDR), v.Ports
		case policyinfo.ClusterEndpointInfo:
			peer, ports = string(v.CIDR)+"/"+string(v.Action), v.Ports
		}
		if out[peer] == nil {
			out[peer] = map[string]bool{}
		}
		// No ports means every port, which covers any specific ones.
		if len(ports) == 0 || out[peer]["all"] {
			out[peer] = map[string]bool{"all": true}
			continue
		}
		for _, p := range ports {
			out[peer][fmt.Sprintf("%s/%s/%s", protocolKeyPart(p.Protocol), int32PtrKeyPart(p.Port), int32PtrKeyPart(p.EndPort))] = true
		}
	}
	sorted := map[string][]string{}
	for peer, ports := range out {
		sorted[peer] = []string{}
		for p := range ports {
			sorted[peer] = append(sorted[peer], p)
		}
		sort.Strings(sorted[peer])
	}
	return sorted
}

// assertStoresDesired checks that the stored objects, taken together, carry exactly the desired
// ingress peers and pods. A test that only counts writes would pass a packer that drops endpoints.
func assertStoresDesired(t *testing.T, objs map[string]policyinfo.PolicyEndpoint,
	ingress []policyinfo.EndpointInfo, pods []policyinfo.PodEndpoint) {
	t.Helper()
	var storedIngress []policyinfo.EndpointInfo
	var storedPods []policyinfo.PodEndpoint
	for _, pe := range objs {
		storedIngress = append(storedIngress, pe.Spec.Ingress...)
		storedPods = append(storedPods, pe.Spec.PodSelectorEndpoints...)
	}
	require.Equal(t, peerSet(ingress), peerSet(storedIngress))
	require.ElementsMatch(t, pods, storedPods)
}

func assertStoresDesiredCNP(t *testing.T, objs map[string]policyinfo.ClusterPolicyEndpoint,
	ingress []policyinfo.ClusterEndpointInfo, pods []policyinfo.PodEndpoint) {
	t.Helper()
	var storedIngress []policyinfo.ClusterEndpointInfo
	var storedPods []policyinfo.PodEndpoint
	for _, cpe := range objs {
		storedIngress = append(storedIngress, cpe.Spec.Ingress...)
		storedPods = append(storedPods, cpe.Spec.PodSelectorEndpoints...)
	}
	require.Equal(t, peerSet(ingress), peerSet(storedIngress))
	require.ElementsMatch(t, pods, storedPods)
}

func tcpPort(p int32) policyinfo.Port {
	proto := corev1.ProtocolTCP
	return policyinfo.Port{Protocol: &proto, Port: &p}
}

func peerIP(i int) policyinfo.NetworkAddress {
	return policyinfo.NetworkAddress(fmt.Sprintf("10.9.%d.%d", i/250, i%250))
}

func podEndpoint(i int) policyinfo.PodEndpoint {
	return policyinfo.PodEndpoint{Name: fmt.Sprintf("pod-%d", i), Namespace: "ns",
		PodIP: policyinfo.NetworkAddress(fmt.Sprintf("10.1.%d.%d", i/250, i%250)), HostIP: "192.168.0.1"}
}

func podEndpoints(ids []int) []policyinfo.PodEndpoint {
	out := make([]policyinfo.PodEndpoint, 0, len(ids))
	for _, id := range ids {
		out = append(out, podEndpoint(id))
	}
	return out
}

// peers returns one ingress entry per peer and port set, in the order a resolver walks the rules.
func peers(n int, portSets ...[]policyinfo.Port) []policyinfo.EndpointInfo {
	var out []policyinfo.EndpointInfo
	for _, ports := range portSets {
		for i := range n {
			out = append(out, policyinfo.EndpointInfo{CIDR: peerIP(i), Ports: ports})
		}
	}
	return out
}

func clusterPeers(n int, portSets ...[]policyinfo.Port) []policyinfo.ClusterEndpointInfo {
	var out []policyinfo.ClusterEndpointInfo
	for _, ports := range portSets {
		for i := range n {
			out = append(out, policyinfo.ClusterEndpointInfo{CIDR: peerIP(i), Ports: ports,
				Action: policyinfo.ClusterNetworkPolicyRuleActionAccept})
		}
	}
	return out
}

// shuffledPorts is what dedupPorts hands back for a named port: the same set in any order.
func shuffledPorts(rng *rand.Rand) []policyinfo.Port {
	ports := []policyinfo.Port{tcpPort(80), tcpPort(443), tcpPort(8080)}
	rng.Shuffle(len(ports), func(i, j int) { ports[i], ports[j] = ports[j], ports[i] })
	return ports
}

func seq(n int) []int {
	ids := make([]int, n)
	for i := range ids {
		ids[i] = i
	}
	return ids
}

const noopRounds = 30

func TestWrites_NoOpReconcile_NamedPortsInAnotherOrder(t *testing.T) {
	m := &policyEndpointsManager{endpointChunkSize: 3, logger: logr.Discard()}
	s := newPECounter(1)
	rng := rand.New(rand.NewSource(2))
	pods := podEndpoints(seq(7))

	reconcileNP(t, m, s, peers(8, shuffledPorts(rng)), pods)
	require.Greater(t, len(s.objs), 1, "the policy must span several objects for placement to matter")

	writes := 0
	for range noopRounds {
		ingress := peers(8, shuffledPorts(rng))
		writes += reconcileNP(t, m, s, ingress, pods)
		assertStoresDesired(t, s.objs, ingress, pods)
	}
	assert.Zero(t, writes, "the same ports in another order are the same rule")
}

// ApplicationNetworkPolicy ingress resolves named ports on the same path as NetworkPolicy, so it
// sees the same reordering.
func TestWrites_NoOpReconcile_NamedPortsInAnotherOrder_ANP(t *testing.T) {
	m := &policyEndpointsManager{endpointChunkSize: 3, logger: logr.Discard()}
	s := newPECounter(1)
	rng := rand.New(rand.NewSource(2))
	pods := podEndpoints(seq(7))

	reconcileANP(t, m, s, peers(8, shuffledPorts(rng)), pods)
	require.Greater(t, len(s.objs), 1)

	writes := 0
	for range noopRounds {
		ingress := peers(8, shuffledPorts(rng))
		writes += reconcileANP(t, m, s, ingress, pods)
		assertStoresDesired(t, s.objs, ingress, pods)
	}
	assert.Zero(t, writes)
}

func TestWrites_NoOpReconcile_CNP(t *testing.T) {
	for _, tc := range []struct {
		name    string
		ingress func(rng *rand.Rand) []policyinfo.ClusterEndpointInfo
	}{
		{"ports in another order", func(rng *rand.Rand) []policyinfo.ClusterEndpointInfo {
			return clusterPeers(8, shuffledPorts(rng))
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m := &policyEndpointsManager{endpointChunkSize: 3, logger: logr.Discard()}
			s := newCPECounter(1)
			rng := rand.New(rand.NewSource(2))
			pods := podEndpoints(seq(7))

			reconcileCNP(t, m, s, tc.ingress(rng), pods)
			require.Greater(t, len(s.objs), 1)

			writes := 0
			for range noopRounds {
				ingress := tc.ingress(rng)
				writes += reconcileCNP(t, m, s, ingress, pods)
				assertStoresDesiredCNP(t, s.objs, ingress, pods)
			}
			assert.Zero(t, writes)
		})
	}
}

// replaceOne swaps one random pod for a new one, the way a rolling update does.
func replaceOne(rng *rand.Rand, ids []int, next *int) {
	ids[rng.Intn(len(ids))] = *next
	*next++
}

// Seven pods in chunks of three leave room, so a new pod can land in an object that nothing else
// touched. The object the old pod left is written anyway and has room for the new one.
func TestWrites_PodReplacement_WritesOneObject(t *testing.T) {
	m := &policyEndpointsManager{endpointChunkSize: 3, logger: logr.Discard()}
	s := newPECounter(1)
	rng := rand.New(rand.NewSource(2))
	ids, next := seq(7), 7
	ingress := peers(1, []policyinfo.Port{tcpPort(80)})

	reconcileNP(t, m, s, ingress, podEndpoints(ids))
	const rounds = 50
	writes := 0
	for range rounds {
		replaceOne(rng, ids, &next)
		writes += reconcileNP(t, m, s, ingress, podEndpoints(ids))
		assertStoresDesired(t, s.objs, ingress, podEndpoints(ids))
	}
	assert.Equal(t, rounds, writes, "each replacement should write only the object the old pod left")
	assert.Len(t, s.objs, 3)
}

func TestWrites_PodReplacement_WritesOneObject_CNP(t *testing.T) {
	m := &policyEndpointsManager{endpointChunkSize: 3, logger: logr.Discard()}
	s := newCPECounter(1)
	rng := rand.New(rand.NewSource(2))
	ids, next := seq(7), 7
	ingress := clusterPeers(1, []policyinfo.Port{tcpPort(80)})

	reconcileCNP(t, m, s, ingress, podEndpoints(ids))
	const rounds = 50
	writes := 0
	for range rounds {
		replaceOne(rng, ids, &next)
		writes += reconcileCNP(t, m, s, ingress, podEndpoints(ids))
		assertStoresDesiredCNP(t, s.objs, ingress, podEndpoints(ids))
	}
	assert.Equal(t, rounds, writes)
	assert.Len(t, s.objs, 3)
}

// An object whose pods all left is written either way, as an update or a delete, so refilling it
// is free. Putting the new pod into the untouched object instead costs a second write.
func TestWrites_EmptiedObjectIsRefilledBeforeAnUntouchedOne(t *testing.T) {
	m := &policyEndpointsManager{endpointChunkSize: 3, logger: logr.Discard()}
	for seed := range int64(10) {
		s := newPECounter(seed)
		for _, name := range []string{"a-untouched", "b-emptied"} {
			pe := m.newPolicyEndpoint(PolicyMetadata{Name: "np", Namespace: "ns",
				PolicyTypes: writeTestNP.Spec.PolicyTypes, APIVersion: "networking.k8s.io/v1", Kind: "NetworkPolicy"}, nil, nil, nil)
			pe.Name = name
			s.objs[name] = pe
		}
		untouched, emptied := s.objs["a-untouched"], s.objs["b-emptied"]
		untouched.Spec.PodSelectorEndpoints = podEndpoints([]int{1})
		emptied.Spec.PodSelectorEndpoints = podEndpoints([]int{2})
		s.objs["a-untouched"], s.objs["b-emptied"] = untouched, emptied

		writes := reconcileNP(t, m, s, nil, podEndpoints([]int{1, 3}))

		assert.Equal(t, 1, writes, "seed %d", seed)
		assert.ElementsMatch(t, podEndpoints([]int{1}), s.objs["a-untouched"].Spec.PodSelectorEndpoints, "seed %d", seed)
		assert.ElementsMatch(t, podEndpoints([]int{3}), s.objs["b-emptied"].Spec.PodSelectorEndpoints, "seed %d", seed)
	}
}

// mustWrite counts the objects that hold a pod or ingress peer that is no longer wanted. Those
// objects are written whatever the packer does, so it is the fewest writes a reconcile can make.
func mustWrite(objs map[string]policyinfo.PolicyEndpoint, pods []policyinfo.PodEndpoint,
	ingress []policyinfo.EndpointInfo) int {
	wantPod := map[policyinfo.PodEndpoint]bool{}
	for _, p := range pods {
		wantPod[p] = true
	}
	wantPeer := map[policyinfo.NetworkAddress]bool{}
	for _, e := range ingress {
		wantPeer[e.CIDR] = true
	}
	n := 0
	for _, pe := range objs {
		stale := false
		for _, p := range pe.Spec.PodSelectorEndpoints {
			stale = stale || !wantPod[p]
		}
		for _, e := range pe.Spec.Ingress {
			stale = stale || !wantPeer[e.CIDR]
		}
		if stale {
			n++
		}
	}
	return n
}

// A policy that selects app=x and allows ingress from app=x holds each pod twice: as a target and
// as a peer. Replacing a pod changes both, and the two halves can sit in different objects. The
// new pod's two halves should go into the objects being written, not into a third.
func TestWrites_PodThatIsTargetAndPeer_WritesOnlyObjectsItLeft(t *testing.T) {
	m := &policyEndpointsManager{endpointChunkSize: 3, logger: logr.Discard()}
	s := newPECounter(1)
	rng := rand.New(rand.NewSource(2))
	ids, next := seq(7), 7
	state := func() ([]policyinfo.EndpointInfo, []policyinfo.PodEndpoint) {
		pods := podEndpoints(ids)
		ingress := make([]policyinfo.EndpointInfo, 0, len(pods))
		for _, p := range pods {
			ingress = append(ingress, policyinfo.EndpointInfo{CIDR: p.PodIP, Ports: []policyinfo.Port{tcpPort(80)}})
		}
		return ingress, pods
	}

	ingress, pods := state()
	reconcileNP(t, m, s, ingress, pods)
	writes, floor := 0, 0
	for range 50 {
		replaceOne(rng, ids, &next)
		ingress, pods = state()
		floor += mustWrite(s.objs, pods, ingress)
		writes += reconcileNP(t, m, s, ingress, pods)
		assertStoresDesired(t, s.objs, ingress, pods)
	}
	assert.Equal(t, floor, writes)
}

// The set of objects being written carries from one packing pass to the next. Here the purge only
// marks a, which has no room. The new peer goes into u, the last object with ingress room, and from
// then on u is being written, so the new pod must follow it there rather than into b, which has
// pod room but would otherwise not be written at all. Each seed lists the objects in another order,
// so the result cannot come from list order putting u before b.
func TestWrites_ObjectFilledInOnePassIsPreferredInTheNext(t *testing.T) {
	m := &policyEndpointsManager{endpointChunkSize: 2, logger: logr.Discard()}
	p80 := []policyinfo.Port{tcpPort(80)}
	peer := func(i int) policyinfo.EndpointInfo { return policyinfo.EndpointInfo{CIDR: peerIP(i), Ports: p80} }
	gone := []policyinfo.EndpointInfo{{CIDR: "10.8.0.1", Ports: p80}}
	ingress := peers(6, p80)
	pods := podEndpoints(seq(5))
	for seed := range int64(10) {
		s := newPECounter(seed)
		seedPE(s, m, "a", "", []policyinfo.EndpointInfo{peer(0), peer(1)}, gone, podEndpoints([]int{0, 1}))
		seedPE(s, m, "b", "", []policyinfo.EndpointInfo{peer(2), peer(3)}, nil, podEndpoints([]int{2}))
		seedPE(s, m, "u", "", []policyinfo.EndpointInfo{peer(4)}, nil, podEndpoints([]int{3}))

		writes := reconcileNP(t, m, s, ingress, pods)

		assert.Equal(t, 2, writes, "seed %d: only a, which lost its egress, and u, which takes the new peer and pod", seed)
		assert.Equal(t, podEndpoints([]int{2}), s.objs["b"].Spec.PodSelectorEndpoints, "seed %d", seed)
		assertStoresDesired(t, s.objs, ingress, pods)
	}
}

// Back to one group, the grouped object is deleted rather than restamped (see retireTargetGroups),
// which costs one more write. Each seed lists the objects in another order.
func TestWrites_UnsplitMovesGroupedObjectsIntoUngroupedOnes(t *testing.T) {
	m := &policyEndpointsManager{endpointChunkSize: 4, logger: logr.Discard()}
	pods := podEndpoints([]int{1, 2, 3, 4})
	for seed := range int64(10) {
		s := newPECounter(seed)
		seedPE(s, m, "b-ungrouped", "", nil, nil, podEndpoints([]int{1}))
		seedPE(s, m, "z-grouped", "g1", nil, nil, podEndpoints([]int{2, 3}))

		writes := reconcileNP(t, m, s, nil, pods)

		assert.Equal(t, 2, writes, "seed %d", seed)
		assert.NotContains(t, s.objs, "z-grouped", "seed %d", seed)
		assert.ElementsMatch(t, pods, s.objs["b-ungrouped"].Spec.PodSelectorEndpoints, "seed %d", seed)
		assertStoresDesired(t, s.objs, nil, pods)
	}
}

// ApplicationNetworkPolicy packs through the same code as NetworkPolicy.
func TestWrites_PodReplacement_WritesOneObject_ANP(t *testing.T) {
	m := &policyEndpointsManager{endpointChunkSize: 3, logger: logr.Discard()}
	s := newPECounter(1)
	rng := rand.New(rand.NewSource(2))
	ids, next := seq(7), 7
	ingress := peers(1, []policyinfo.Port{tcpPort(80)})

	reconcileANP(t, m, s, ingress, podEndpoints(ids))
	const rounds = 50
	writes := 0
	for range rounds {
		replaceOne(rng, ids, &next)
		writes += reconcileANP(t, m, s, ingress, podEndpoints(ids))
		assertStoresDesired(t, s.objs, ingress, podEndpoints(ids))
	}
	assert.Equal(t, rounds, writes, "each replacement should write only the object the old pod left")
	assert.Len(t, s.objs, 3)
}

// removeRandom drops n random ids, the way pods go away during a scale-down or before their
// replacements have an IP.
func removeRandom(rng *rand.Rand, ids []int, n int) []int {
	for range n {
		i := rng.Intn(len(ids))
		ids[i] = ids[len(ids)-1]
		ids = ids[:len(ids)-1]
	}
	return ids
}

// Additions often arrive in a reconcile of their own. The pod handler ignores a pod until it has
// an IP, so a replacement's removal and addition can land in different batches, and a scale-up
// only adds. With nothing being written, the new pods belong in the untouched object with the most
// room, so a batch that fits in one object costs one write. Filling untouched objects in name order
// instead keeps the first objects full and leaves the removals' holes scattered, so each batch is
// spread over several objects.
func TestWrites_AdditionsInTheirOwnReconcileWriteOneObject(t *testing.T) {
	for _, seed := range []int64{1, 2, 3} {
		m := &policyEndpointsManager{endpointChunkSize: 200, logger: logr.Discard()}
		s := newPECounter(seed)
		rng := rand.New(rand.NewSource(seed + 10))
		ids, next := seq(900), 900
		ingress := peers(10, []policyinfo.Port{tcpPort(80)})

		reconcileNP(t, m, s, ingress, podEndpoints(ids))
		const rounds = 50
		writes := 0
		for range rounds {
			ids = removeRandom(rng, ids, 10)
			reconcileNP(t, m, s, ingress, podEndpoints(ids))
			for range 10 {
				ids = append(ids, next)
				next++
			}
			writes += reconcileNP(t, m, s, ingress, podEndpoints(ids))
			assertStoresDesired(t, s.objs, ingress, podEndpoints(ids))
		}
		assert.Equal(t, rounds, writes, "seed %d: each batch of additions fits in one object", seed)
		assert.Len(t, s.objs, 5, "seed %d", seed)
	}
}

// applyOneAtATime applies a reconcile's writes in the order Reconcile issues them, creates, then
// updates, then deletes, and calls check on what is stored after each one. A node can apply any of
// those intermediate states, so each must still allow what both the old and the new policy allow.
func applyOneAtATime[T any](s *writeCounter[T], create, update, del []T, check func(step string, objs map[string]T)) {
	for i := range create {
		s.created++
		s.setName(&create[i], fmt.Sprintf("obj-%03d", s.created))
		s.objs[s.name(&create[i])] = create[i]
		check("create "+s.name(&create[i]), s.objs)
	}
	for i := range update {
		s.objs[s.name(&update[i])] = update[i]
		check("update "+s.name(&update[i]), s.objs)
	}
	for i := range del {
		delete(s.objs, s.name(&del[i]))
		check("delete "+s.name(&del[i]), s.objs)
	}
}

// The policy drops 8080 from a peer stored merged as 80, 443 and 8080. One remaining port goes back
// where it was and the other into an emptied object, which must be written first.
func TestWrites_RefilledObjectIsWrittenBeforeObjectsThatShrink(t *testing.T) {
	ports80443and8080 := []policyinfo.Port{tcpPort(80), tcpPort(443), tcpPort(8080)}
	want := []string{"TCP/443/nil", "TCP/80/nil"}

	m := &policyEndpointsManager{endpointChunkSize: 2, logger: logr.Discard()}
	type computeFunc func(existing []policyinfo.PolicyEndpoint, desired []policyinfo.EndpointInfo) (c, u, d []policyinfo.PolicyEndpoint, err error)
	for _, tc := range []struct {
		name     string
		metadata PolicyMetadata
		compute  computeFunc
	}{
		{"PolicyEndpoint for a NetworkPolicy", writeTestNPMetadata,
			func(existing []policyinfo.PolicyEndpoint, desired []policyinfo.EndpointInfo) (c, u, d []policyinfo.PolicyEndpoint, err error) {
				return m.computePolicyEndpoints(writeTestNP, existing, []resolvers.IngressGroup{{Ingress: desired}}, nil, nil)
			}},
		{"PolicyEndpoint for an ApplicationNetworkPolicy",
			PolicyMetadata{Name: writeTestANP.Name, Namespace: writeTestANP.Namespace, PolicyTypes: writeTestANP.Spec.PolicyTypes,
				APIVersion: "networking.k8s.aws/v1alpha1", Kind: "ApplicationNetworkPolicy"},
			func(existing []policyinfo.PolicyEndpoint, desired []policyinfo.EndpointInfo) (c, u, d []policyinfo.PolicyEndpoint, err error) {
				return m.computeApplicationNetworkPolicyEndpoints(writeTestANP, existing, []resolvers.IngressGroup{{Ingress: desired}}, nil, nil)
			}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			pe := func(name string, ingress ...policyinfo.EndpointInfo) policyinfo.PolicyEndpoint {
				obj := m.newPolicyEndpoint(tc.metadata, ingress, nil, nil)
				obj.Name = name
				return obj
			}
			for seed := range int64(5) {
				s := newPECounter(seed)
				s.objs["pe-a"] = pe("pe-a",
					policyinfo.EndpointInfo{CIDR: "10.9.0.2", Ports: []policyinfo.Port{tcpPort(80)}},
					policyinfo.EndpointInfo{CIDR: "10.9.0.1", Ports: ports80443and8080})
				s.objs["pe-b"] = pe("pe-b", policyinfo.EndpointInfo{CIDR: "10.9.0.9", Ports: []policyinfo.Port{tcpPort(80)}})
				desired := []policyinfo.EndpointInfo{
					{CIDR: "10.9.0.2", Ports: []policyinfo.Port{tcpPort(80)}},
					{CIDR: "10.9.0.1", Ports: []policyinfo.Port{tcpPort(80)}},
					{CIDR: "10.9.0.1", Ports: []policyinfo.Port{tcpPort(443)}},
				}

				c, u, d, err := tc.compute(s.list(), desired)
				require.NoError(t, err)
				applyOneAtATime(s, c, u, d, func(step string, objs map[string]policyinfo.PolicyEndpoint) {
					var stored []policyinfo.EndpointInfo
					for _, pe := range objs {
						stored = append(stored, pe.Spec.Ingress...)
					}
					// 8080 may still be allowed until the object holding the old entry is written.
					assert.Subset(t, peerSet(stored)["10.9.0.1"], want, "seed %d, after %s", seed, step)
				})
				assertStoresDesired(t, s.objs, desired, nil)
			}
		})
	}

	t.Run("ClusterPolicyEndpoint", func(t *testing.T) {
		m := &policyEndpointsManager{endpointChunkSize: 2, logger: logr.Discard()}
		accept := policyinfo.ClusterNetworkPolicyRuleActionAccept
		cpe := func(name string, ingress ...policyinfo.ClusterEndpointInfo) policyinfo.ClusterPolicyEndpoint {
			obj := m.newClusterPolicyEndpoint(ClusterPolicyMetadata{Name: writeTestCNP.Name, Tier: writeTestCNP.Spec.Tier,
				Priority: writeTestCNP.Spec.Priority}, ingress, nil, nil)
			obj.Name = name
			return obj
		}
		for seed := range int64(5) {
			s := newCPECounter(seed)
			s.objs["cpe-a"] = cpe("cpe-a",
				policyinfo.ClusterEndpointInfo{CIDR: "10.9.0.2", Action: accept, Ports: []policyinfo.Port{tcpPort(80)}},
				policyinfo.ClusterEndpointInfo{CIDR: "10.9.0.1", Action: accept, Ports: ports80443and8080})
			s.objs["cpe-b"] = cpe("cpe-b",
				policyinfo.ClusterEndpointInfo{CIDR: "10.9.0.9", Action: accept, Ports: []policyinfo.Port{tcpPort(80)}})
			desired := []policyinfo.ClusterEndpointInfo{
				{CIDR: "10.9.0.2", Action: accept, Ports: []policyinfo.Port{tcpPort(80)}},
				{CIDR: "10.9.0.1", Action: accept, Ports: []policyinfo.Port{tcpPort(80)}},
				{CIDR: "10.9.0.1", Action: accept, Ports: []policyinfo.Port{tcpPort(443)}},
			}

			c, u, d, err := m.computeClusterPolicyEndpoints(writeTestCNP, s.list(), []resolvers.ClusterIngressGroup{{Ingress: desired}}, nil, nil)
			require.NoError(t, err)
			applyOneAtATime(s, c, u, d, func(step string, objs map[string]policyinfo.ClusterPolicyEndpoint) {
				var stored []policyinfo.ClusterEndpointInfo
				for _, obj := range objs {
					stored = append(stored, obj.Spec.Ingress...)
				}
				assert.Subset(t, peerSet(stored)["10.9.0.1/"+string(accept)], want, "seed %d, after %s", seed, step)
			})
			assertStoresDesiredCNP(t, s.objs, desired, nil)
		}
	})
}

// seedCPE stores an existing ClusterPolicyEndpoint of writeTestCNP with the given content.
func seedCPE(s *writeCounter[policyinfo.ClusterPolicyEndpoint], m *policyEndpointsManager, name, targetGroup string,
	ingress, egress []policyinfo.ClusterEndpointInfo, pods []policyinfo.PodEndpoint) {
	cpe := m.newClusterPolicyEndpoint(ClusterPolicyMetadata{Name: writeTestCNP.Name, Tier: writeTestCNP.Spec.Tier,
		Priority: writeTestCNP.Spec.Priority}, ingress, egress, pods)
	cpe.Name = name
	cpe.Spec.TargetGroup = targetGroup
	s.objs[name] = cpe
}

// The ClusterPolicyEndpoint counterpart of TestWrites_UnsplitMovesGroupedObjectsIntoUngroupedOnes.
func TestWrites_UnsplitMovesGroupedObjectsIntoUngroupedOnes_CNP(t *testing.T) {
	m := &policyEndpointsManager{endpointChunkSize: 4, logger: logr.Discard()}
	pods := podEndpoints([]int{1, 2, 3, 4})
	for seed := range int64(10) {
		s := newCPECounter(seed)
		seedCPE(s, m, "b-ungrouped", "", nil, nil, podEndpoints([]int{1}))
		seedCPE(s, m, "z-grouped", "g1", nil, nil, podEndpoints([]int{2, 3}))

		writes := reconcileCNP(t, m, s, nil, pods)

		assert.Equal(t, 2, writes, "seed %d", seed)
		assert.NotContains(t, s.objs, "z-grouped", "seed %d", seed)
		assert.ElementsMatch(t, pods, s.objs["b-ungrouped"].Spec.PodSelectorEndpoints, "seed %d", seed)
		assertStoresDesiredCNP(t, s.objs, nil, pods)
	}
}

// threeRuleSizes are policies whose peers are each allowed by three rules, so some entries are
// always stored merged. Two objects of three cannot hold six entries without a merge.
var threeRuleSizes = []struct {
	name      string
	peers     int
	chunkSize int
}{
	{"two peers in objects of three", 2, 3},
	{"300 peers in objects of 200", 300, 200},
}

var threeRules = [][]policyinfo.Port{{tcpPort(80)}, {tcpPort(81)}, {tcpPort(82)}}

func TestWrites_NoOpReconcile_PeerAllowedByThreeRules(t *testing.T) {
	type reconcileFunc func(t *testing.T, m *policyEndpointsManager, s *writeCounter[policyinfo.PolicyEndpoint],
		rules []policyinfo.EndpointInfo, pods []policyinfo.PodEndpoint) int
	egressNP := func(t *testing.T, m *policyEndpointsManager, s *writeCounter[policyinfo.PolicyEndpoint],
		rules []policyinfo.EndpointInfo, pods []policyinfo.PodEndpoint) int {
		t.Helper()
		groups := []resolvers.IngressGroup{{PodEndpoints: pods}}
		c, u, d, err := m.computePolicyEndpoints(writeTestNP, s.list(), groups, nil, rules)
		require.NoError(t, err)
		return s.apply(t, c, u, d)
	}
	storedEgress := func(objs map[string]policyinfo.PolicyEndpoint) []policyinfo.EndpointInfo {
		var out []policyinfo.EndpointInfo
		for _, pe := range objs {
			out = append(out, pe.Spec.Egress...)
		}
		return out
	}
	for _, kind := range []struct {
		name      string
		reconcile reconcileFunc
		egress    bool
	}{
		{"NetworkPolicy ingress", reconcileNP, false},
		{"NetworkPolicy egress", egressNP, true},
		{"ApplicationNetworkPolicy ingress", reconcileANP, false},
	} {
		for _, size := range threeRuleSizes {
			t.Run(kind.name+"/"+size.name, func(t *testing.T) {
				m := &policyEndpointsManager{endpointChunkSize: size.chunkSize, logger: logr.Discard()}
				rules := peers(size.peers, threeRules...)
				pods := podEndpoints(seq(2))
				for seed := range int64(3) {
					s := newPECounter(seed)
					kind.reconcile(t, m, s, rules, pods)
					require.Greater(t, len(s.objs), 1, "the policy must span several objects for placement to matter")

					writes := 0
					for range noopRounds {
						writes += kind.reconcile(t, m, s, rules, pods)
						if kind.egress {
							require.Equal(t, peerSet(rules), peerSet(storedEgress(s.objs)), "seed %d", seed)
						} else {
							assertStoresDesired(t, s.objs, rules, pods)
						}
					}
					assert.Zero(t, writes, "seed %d", seed)
				}
			})
		}
	}
}

func TestWrites_NoOpReconcile_PeerAllowedByThreeRules_CNP(t *testing.T) {
	egressCNP := func(t *testing.T, m *policyEndpointsManager, s *writeCounter[policyinfo.ClusterPolicyEndpoint],
		rules []policyinfo.ClusterEndpointInfo, pods []policyinfo.PodEndpoint) int {
		t.Helper()
		groups := []resolvers.ClusterIngressGroup{{PodEndpoints: pods}}
		c, u, d, err := m.computeClusterPolicyEndpoints(writeTestCNP, s.list(), groups, nil, rules)
		require.NoError(t, err)
		return s.apply(t, c, u, d)
	}
	storedEgress := func(objs map[string]policyinfo.ClusterPolicyEndpoint) []policyinfo.ClusterEndpointInfo {
		var out []policyinfo.ClusterEndpointInfo
		for _, cpe := range objs {
			out = append(out, cpe.Spec.Egress...)
		}
		return out
	}
	for _, kind := range []struct {
		name      string
		reconcile func(t *testing.T, m *policyEndpointsManager, s *writeCounter[policyinfo.ClusterPolicyEndpoint],
			rules []policyinfo.ClusterEndpointInfo, pods []policyinfo.PodEndpoint) int
		egress bool
	}{
		{"ingress", reconcileCNP, false},
		{"egress", egressCNP, true},
	} {
		for _, size := range threeRuleSizes {
			t.Run(kind.name+"/"+size.name, func(t *testing.T) {
				m := &policyEndpointsManager{endpointChunkSize: size.chunkSize, logger: logr.Discard()}
				rules := clusterPeers(size.peers, threeRules...)
				pods := podEndpoints(seq(2))
				for seed := range int64(3) {
					s := newCPECounter(seed)
					kind.reconcile(t, m, s, rules, pods)
					require.Greater(t, len(s.objs), 1, "the policy must span several objects for placement to matter")

					writes := 0
					for range noopRounds {
						writes += kind.reconcile(t, m, s, rules, pods)
						if kind.egress {
							require.Equal(t, peerSet(rules), peerSet(storedEgress(s.objs)), "seed %d", seed)
						} else {
							assertStoresDesiredCNP(t, s.objs, rules, pods)
						}
					}
					assert.Zero(t, writes, "seed %d", seed)
				}
			})
		}
	}
}

// agentObject is the part of a PolicyEndpoint or ClusterPolicyEndpoint that decides what the node
// agent enforces.
type agentObject[E policyinfo.EndpointInfo | policyinfo.ClusterEndpointInfo] struct {
	group           string
	ingress, egress []E
	pods            []policyinfo.PodEndpoint
}

func peForAgent(pe *policyinfo.PolicyEndpoint) agentObject[policyinfo.EndpointInfo] {
	return agentObject[policyinfo.EndpointInfo]{pe.Spec.TargetGroup, pe.Spec.Ingress, pe.Spec.Egress, pe.Spec.PodSelectorEndpoints}
}

func cpeForAgent(cpe *policyinfo.ClusterPolicyEndpoint) agentObject[policyinfo.ClusterEndpointInfo] {
	return agentObject[policyinfo.ClusterEndpointInfo]{cpe.Spec.TargetGroup, cpe.Spec.Ingress, cpe.Spec.Egress, cpe.Spec.PodSelectorEndpoints}
}

// agentView maps each selected pod to what the node agent allows it (aws-network-policy-agent,
// podIdentifierTargetGroups): a pod is selected while some object lists it, an ungrouped object
// applies to every selected pod, and a grouped one only to pods its group lists.
func agentView[O any, E policyinfo.EndpointInfo | policyinfo.ClusterEndpointInfo](objs map[string]O,
	view func(*O) agentObject[E]) map[string]map[string][]string {
	all := make([]agentObject[E], 0, len(objs))
	for name := range objs {
		obj := objs[name]
		all = append(all, view(&obj))
	}
	groups := map[string]sets.Set[string]{}
	for _, o := range all {
		for _, p := range o.pods {
			pod := p.Namespace + "/" + p.Name
			if groups[pod] == nil {
				groups[pod] = sets.New[string]()
			}
			if o.group != "" {
				groups[pod].Insert(o.group)
			}
		}
	}
	out := map[string]map[string][]string{}
	for pod, in := range groups {
		var ingress, egress []E
		for _, o := range all {
			if o.group == "" || in.Has(o.group) {
				ingress = append(ingress, o.ingress...)
				egress = append(egress, o.egress...)
			}
		}
		allowed := map[string][]string{}
		for peer, ports := range peerSet(ingress) {
			allowed["from "+peer] = ports
		}
		for peer, ports := range peerSet(egress) {
			allowed["to "+peer] = ports
		}
		out[pod] = allowed
	}
	return out
}

// commonPorts is what two of peerSet's port lists both allow.
func commonPorts(a, b []string) []string {
	switch {
	case slices.Contains(a, "all"):
		return b
	case slices.Contains(b, "all"):
		return a
	}
	var out []string
	for _, p := range a {
		if slices.Contains(b, p) {
			out = append(out, p)
		}
	}
	return out
}

// assertNoGap fails if, at some step, a pod selected before and after is unselected, loses something
// both sides allow, or is allowed something neither side allows.
func assertNoGap(t *testing.T, before, after, now map[string]map[string][]string, msg string) {
	t.Helper()
	for pod, was := range before {
		will, ok := after[pod]
		if !ok {
			continue
		}
		has, ok := now[pod]
		if !assert.True(t, ok, "%s: %s is not selected", msg, pod) {
			continue
		}
		for peer, wasPorts := range was {
			willPorts, ok := will[peer]
			if !ok {
				continue
			}
			for _, p := range commonPorts(wasPorts, willPorts) {
				assert.True(t, allowsPort(has[peer], p), "%s: %s is not allowed %s on %s", msg, pod, peer, p)
			}
		}
	}
	for pod, has := range now {
		if _, stays := after[pod]; before[pod] == nil || !stays {
			continue // a pod joining or leaving the policy briefly gets the other side's rules
		}
		for peer, ports := range has {
			for _, p := range ports {
				assert.True(t, allowsPort(before[pod][peer], p) || allowsPort(after[pod][peer], p),
					"%s: %s is allowed %s on %s, which neither side allows", msg, pod, peer, p)
			}
		}
	}
}

func allowsPort(ports []string, p string) bool {
	return slices.Contains(ports, "all") || slices.Contains(ports, p)
}

// groupSeed is a stored object of a policy whose target groups are about to change.
type groupSeed struct {
	name, group     string
	ingress, egress []policyinfo.EndpointInfo
	pods            []int
}

func toClusterEntries(entries []policyinfo.EndpointInfo) []policyinfo.ClusterEndpointInfo {
	var out []policyinfo.ClusterEndpointInfo
	for _, e := range entries {
		out = append(out, policyinfo.ClusterEndpointInfo{CIDR: e.CIDR, Ports: e.Ports,
			Action: policyinfo.ClusterNetworkPolicyRuleActionAccept})
	}
	return out
}

// Target groups change while objects are written one at a time. Each case is checked against the
// node agent's view after every write, over several store orders.
func TestWrites_TargetGroupChangeKeepsWhatBothSidesAllow(t *testing.T) {
	tcp := func(cidr string, port int32) policyinfo.EndpointInfo {
		return policyinfo.EndpointInfo{CIDR: policyinfo.NetworkAddress(cidr), Ports: []policyinfo.Port{tcpPort(port)}}
	}
	x80, x8080, x9000 := tcp("10.9.0.1", 80), tcp("10.9.0.1", 8080), tcp("10.9.0.1", 9000)
	y80, y8080 := tcp("10.9.0.2", 80), tcp("10.9.0.2", 8080)
	z9090, z9091 := tcp("10.9.0.3", 9090), tcp("10.9.0.3", 9091)
	w443 := tcp("10.9.0.4", 443)
	dns := tcp("10.8.0.1", 53)
	x443, v9090 := tcp("10.9.0.1", 443), tcp("10.9.0.5", 9090)
	x80443and8080 := policyinfo.EndpointInfo{CIDR: "10.9.0.1", Ports: []policyinfo.Port{tcpPort(80), tcpPort(443), tcpPort(8080)}}
	in := func(e ...policyinfo.EndpointInfo) []policyinfo.EndpointInfo { return e }
	group := func(key string, ingress []policyinfo.EndpointInfo, pods ...int) resolvers.IngressGroup {
		return resolvers.IngressGroup{Key: key, Ingress: ingress, PodEndpoints: podEndpoints(pods)}
	}

	cases := []struct {
		name           string
		seeds          []groupSeed
		groups         []resolvers.IngressGroup
		shared, egress []policyinfo.EndpointInfo
	}{
		{
			// The review's case: writing pe-a first takes pod 1 out of g1, so pe-b, still in g1,
			// stops applying to it and y:80 is gone until pe-b is written.
			name: "unsplit, one object of the group lists the pods",
			seeds: []groupSeed{
				{name: "pe-a", group: "g1", ingress: in(x80), pods: []int{1}},
				{name: "pe-b", group: "g1", ingress: in(y80)},
				{name: "pe-c", group: "g2", ingress: in(x8080), pods: []int{2}},
			},
			groups: []resolvers.IngressGroup{group("", in(x80, y80), 1)},
		},
		{
			// No order of in-place writes works: whichever of pe-a and pe-b goes first takes its pod
			// out of g1 while the other still carries one of the rules in g1.
			name: "unsplit, two objects of the group list pods",
			seeds: []groupSeed{
				{name: "pe-a", group: "g1", ingress: in(x80), pods: []int{1}},
				{name: "pe-b", group: "g1", ingress: in(y80), pods: []int{3}},
				{name: "pe-c", group: "g2", ingress: in(x8080), pods: []int{2}},
			},
			groups: []resolvers.IngressGroup{group("", in(x80, y80), 1, 3)},
		},
		{
			// An edit drops the rule the groups resolved differently. Both groups carry x:80, the
			// purge keeps whichever copy it sees first, and the other group's pod loses x:80 if
			// its own copy is written away first.
			name: "unsplit after an edit, both groups carry an entry",
			seeds: []groupSeed{
				{name: "pe-a", group: "g1", ingress: in(x80, z9090), pods: []int{1}},
				{name: "pe-c", group: "g2", ingress: in(x80, z9091), pods: []int{2}},
			},
			groups: []resolvers.IngressGroup{group("", in(x80), 1, 2)},
		},
		{
			name: "unsplit, with shared rules and egress",
			seeds: []groupSeed{
				{name: "pe-s", ingress: in(w443), egress: in(dns)},
				{name: "pe-a", group: "g1", ingress: in(x80), pods: []int{1}},
				{name: "pe-b", group: "g1", ingress: in(y80), pods: []int{3}},
				{name: "pe-c", group: "g2", ingress: in(x8080), pods: []int{2}},
			},
			groups: []resolvers.IngressGroup{group("", in(x80, y80, w443), 1, 3)},
			egress: in(dns),
		},
		{
			// The object kept so the policy still has one must not be a grouped one with its old
			// contents.
			name: "every pod leaves a split policy",
			seeds: []groupSeed{
				{name: "pe-a", group: "g1", ingress: in(x80), pods: []int{1}},
				{name: "pe-c", group: "g2", ingress: in(x8080), pods: []int{2}},
			},
			groups: []resolvers.IngressGroup{group("", nil)},
		},
		{
			name: "split from ungrouped",
			seeds: []groupSeed{
				{name: "pe-a", ingress: in(x80, y80), pods: []int{1}},
				{name: "pe-b", ingress: in(w443), egress: in(dns), pods: []int{3}},
			},
			groups: []resolvers.IngressGroup{group("g1", in(x80, y80), 1, 3), group("g2", in(x8080, y8080), 2)},
			shared: in(w443),
			egress: in(dns),
		},
		{
			name: "a group goes away and two stay",
			seeds: []groupSeed{
				{name: "pe-s", ingress: in(w443)},
				{name: "pe-a", group: "g1", ingress: in(x80), pods: []int{1}},
				{name: "pe-b", group: "g2", ingress: in(x8080), pods: []int{2}},
				{name: "pe-c", group: "g3", ingress: in(x9000), pods: []int{3}},
			},
			groups: []resolvers.IngressGroup{group("g1", in(x80), 1), group("g2", in(x8080), 2)},
			shared: in(w443),
		},
		{
			name: "every group key changes",
			seeds: []groupSeed{
				{name: "pe-s", ingress: in(w443)},
				{name: "pe-a", group: "g1", ingress: in(x80), pods: []int{1}},
				{name: "pe-b", group: "g1", ingress: in(y80)},
				{name: "pe-c", group: "g2", ingress: in(x8080), pods: []int{2}},
			},
			groups: []resolvers.IngressGroup{group("g3", in(x80, y80, z9090), 1), group("g4", in(x8080, y8080, z9091), 2)},
			shared: in(w443),
		},
		{
			// An edit makes pod 3 resolve like g2's pods. g1 comes first, so its object is written
			// first, and pod 3 is listed in no object until pe-b is written: the node agent then
			// drops the whole policy for it, shared rules included.
			name: "a pod moves to another group that stays, the group it leaves first",
			seeds: []groupSeed{
				{name: "pe-s", ingress: in(w443)},
				{name: "pe-a", group: "g1", ingress: in(x80), pods: []int{1, 3}},
				{name: "pe-b", group: "g2", ingress: in(x8080), pods: []int{2}},
			},
			groups: []resolvers.IngressGroup{group("g1", in(x80), 1), group("g2", in(x8080), 2, 3)},
			shared: in(w443),
		},
		{
			// While pod 3 is still listed in g1, g1 must not already carry y:80, which pod 3 is
			// allowed neither before nor after.
			name: "a pod moves while both groups gain a rule",
			seeds: []groupSeed{
				{name: "pe-a", group: "g1", ingress: in(x80), pods: []int{1, 3}},
				{name: "pe-b", group: "g2", ingress: in(x8080), pods: []int{2}},
			},
			groups: []resolvers.IngressGroup{group("g1", in(x80, y80), 1), group("g2", in(x8080, y8080), 2, 3)},
		},
		{
			// Pods 3 and 4 trade groups. Each object loses one pod and takes the other in, so no
			// order of the two writes keeps both pods listed.
			name: "two pods swap groups that stay",
			seeds: []groupSeed{
				{name: "pe-s", ingress: in(w443)},
				{name: "pe-a", group: "g1", ingress: in(x80), pods: []int{1, 3}},
				{name: "pe-b", group: "g2", ingress: in(x8080), pods: []int{2, 4}},
			},
			groups: []resolvers.IngressGroup{group("g1", in(x80), 1, 4), group("g2", in(x8080), 2, 3)},
			shared: in(w443),
		},
		{
			// x moves from a no-port shared rule into the groups while y moves the other way, so pe-s
			// is written first for y; it must still wait for the groups to take x in.
			name: "peers swap between the shared rules and the groups",
			seeds: []groupSeed{
				{name: "pe-s", ingress: in(policyinfo.EndpointInfo{CIDR: "10.9.0.1"})},
				{name: "pe-a", group: "g1", ingress: in(y80), pods: []int{1}},
				{name: "pe-b", group: "g2", ingress: in(y8080), pods: []int{2}},
			},
			groups: []resolvers.IngressGroup{group("g1", in(x80), 1), group("g2", in(x8080), 2)},
			shared: in(policyinfo.EndpointInfo{CIDR: "10.9.0.2"}),
		},
		{
			// pe-r is refilled with one of x's ports, which pe-m drops. pe-r also drops pod 3, which
			// pe-y takes in, so pe-r waits for pe-y; pe-m must still wait for pe-r.
			name: "a refilled object that drops a moving pod",
			seeds: []groupSeed{
				{name: "pe-m", group: "g1", ingress: in(y80, x80443and8080), pods: []int{1, 2}},
				{name: "pe-r", group: "g1", pods: []int{3}},
				{name: "pe-y", group: "g2", ingress: in(v9090), pods: []int{4}},
			},
			groups: []resolvers.IngressGroup{group("g1", in(y80, x80, x443), 1, 2), group("g2", in(v9090), 4, 3)},
		},
		{
			// Breaking the trade at pe-a would give pod 4 z:9090, which pe-a drops; pe-b's rules
			// do not change, so it is the one to break at.
			name: "two pods trade groups and one group drops a rule",
			seeds: []groupSeed{
				{name: "pe-a", group: "g1", ingress: in(x80, z9090), pods: []int{1, 3}},
				{name: "pe-b", group: "g2", ingress: in(x8080), pods: []int{2, 4}},
			},
			groups: []resolvers.IngressGroup{group("g1", in(x80), 1, 4), group("g2", in(x8080), 2, 3)},
		},
		{
			// x's rule stops naming a port, so x:80 moves from g1's object to the ungrouped one,
			// which must be written first.
			name: "a rule moves from a group to the shared rules",
			seeds: []groupSeed{
				{name: "pe-s", ingress: in(w443)},
				{name: "pe-a", group: "g1", ingress: in(x80, y80), pods: []int{1}},
				{name: "pe-b", group: "g2", ingress: in(x8080, y8080), pods: []int{2}},
			},
			groups: []resolvers.IngressGroup{group("g1", in(y80), 1), group("g2", in(y8080), 2)},
			shared: in(w443, x80),
		},
	}

	anpMetadata := PolicyMetadata{Name: writeTestANP.Name, Namespace: writeTestANP.Namespace,
		PolicyTypes: writeTestANP.Spec.PolicyTypes, APIVersion: "networking.k8s.aws/v1alpha1", Kind: "ApplicationNetworkPolicy"}
	m := &policyEndpointsManager{endpointChunkSize: 2, logger: logr.Discard()}
	peKinds := []struct {
		name     string
		metadata PolicyMetadata
		compute  func([]policyinfo.PolicyEndpoint, []resolvers.IngressGroup, []policyinfo.EndpointInfo,
			[]policyinfo.EndpointInfo) ([]policyinfo.PolicyEndpoint, []policyinfo.PolicyEndpoint, []policyinfo.PolicyEndpoint, error)
	}{
		{"NetworkPolicy", writeTestNPMetadata, func(existing []policyinfo.PolicyEndpoint, groups []resolvers.IngressGroup,
			shared, egress []policyinfo.EndpointInfo) ([]policyinfo.PolicyEndpoint, []policyinfo.PolicyEndpoint, []policyinfo.PolicyEndpoint, error) {
			return m.computePolicyEndpoints(writeTestNP, existing, groups, shared, egress)
		}},
		{"ApplicationNetworkPolicy", anpMetadata, func(existing []policyinfo.PolicyEndpoint, groups []resolvers.IngressGroup,
			shared, egress []policyinfo.EndpointInfo) ([]policyinfo.PolicyEndpoint, []policyinfo.PolicyEndpoint, []policyinfo.PolicyEndpoint, error) {
			return m.computeApplicationNetworkPolicyEndpoints(writeTestANP, existing, groups, shared, egress)
		}},
	}

	for _, tc := range cases {
		// What the policy allows each pod once every write has landed, whatever the objects.
		desired := map[string]agentObject[policyinfo.EndpointInfo]{"shared": {ingress: tc.shared, egress: tc.egress}}
		clusterDesired := map[string]agentObject[policyinfo.ClusterEndpointInfo]{
			"shared": {ingress: toClusterEntries(tc.shared), egress: toClusterEntries(tc.egress)}}
		var clusterGroups []resolvers.ClusterIngressGroup
		for i, g := range tc.groups {
			desired[fmt.Sprint(i)] = agentObject[policyinfo.EndpointInfo]{group: g.Key, ingress: g.Ingress, pods: g.PodEndpoints}
			clusterDesired[fmt.Sprint(i)] = agentObject[policyinfo.ClusterEndpointInfo]{group: g.Key,
				ingress: toClusterEntries(g.Ingress), pods: g.PodEndpoints}
			clusterGroups = append(clusterGroups, resolvers.ClusterIngressGroup{Key: g.Key,
				Ingress: toClusterEntries(g.Ingress), PodEndpoints: g.PodEndpoints})
		}
		want := agentView(desired, func(o *agentObject[policyinfo.EndpointInfo]) agentObject[policyinfo.EndpointInfo] { return *o })
		clusterWant := agentView(clusterDesired,
			func(o *agentObject[policyinfo.ClusterEndpointInfo]) agentObject[policyinfo.ClusterEndpointInfo] {
				return *o
			})

		for _, kind := range peKinds {
			t.Run(tc.name+"/"+kind.name, func(t *testing.T) {
				for seed := range int64(10) {
					s := newPECounter(seed)
					for _, o := range tc.seeds {
						pe := m.newPolicyEndpoint(kind.metadata, o.ingress, o.egress, podEndpoints(o.pods))
						pe.Name, pe.Spec.TargetGroup = o.name, o.group
						s.objs[o.name] = pe
					}
					before := agentView(s.objs, peForAgent)
					c, u, d, err := kind.compute(s.list(), tc.groups, tc.shared, tc.egress)
					require.NoError(t, err)
					applyOneAtATime(s, c, u, d, func(step string, objs map[string]policyinfo.PolicyEndpoint) {
						assertNoGap(t, before, want, agentView(objs, peForAgent), fmt.Sprintf("seed %d, after %s", seed, step))
					})
					require.Equal(t, want, agentView(s.objs, peForAgent), "seed %d", seed)
				}
			})
		}
		t.Run(tc.name+"/ClusterNetworkPolicy", func(t *testing.T) {
			for seed := range int64(10) {
				s := newCPECounter(seed)
				for _, o := range tc.seeds {
					seedCPE(s, m, o.name, o.group, toClusterEntries(o.ingress), toClusterEntries(o.egress), podEndpoints(o.pods))
				}
				before := agentView(s.objs, cpeForAgent)
				c, u, d, err := m.computeClusterPolicyEndpoints(writeTestCNP, s.list(), clusterGroups,
					toClusterEntries(tc.shared), toClusterEntries(tc.egress))
				require.NoError(t, err)
				applyOneAtATime(s, c, u, d, func(step string, objs map[string]policyinfo.ClusterPolicyEndpoint) {
					assertNoGap(t, before, clusterWant, agentView(objs, cpeForAgent), fmt.Sprintf("seed %d, after %s", seed, step))
				})
				require.Equal(t, clusterWant, agentView(s.objs, cpeForAgent), "seed %d", seed)
			}
		})
	}
}

// What keeping a moving pod listed costs. The object that takes a pod in is written before the one
// that drops it, so a one-way move costs nothing extra, and nor does a first split, whose pods move
// into created objects. Only a trade needs one object written twice.
func TestWrites_PodMovingBetweenGroupsThatStay(t *testing.T) {
	m := &policyEndpointsManager{endpointChunkSize: 3, logger: logr.Discard()}
	tcp := func(cidr string, port int32) policyinfo.EndpointInfo {
		return policyinfo.EndpointInfo{CIDR: policyinfo.NetworkAddress(cidr), Ports: []policyinfo.Port{tcpPort(port)}}
	}
	x80, x8080, y80, y8080, w443 := tcp("10.9.0.1", 80), tcp("10.9.0.1", 8080), tcp("10.9.0.2", 80), tcp("10.9.0.2", 8080), tcp("10.9.0.4", 443)
	in := func(e ...policyinfo.EndpointInfo) []policyinfo.EndpointInfo { return e }
	group := func(key string, ingress []policyinfo.EndpointInfo, pods ...int) resolvers.IngressGroup {
		return resolvers.IngressGroup{Key: key, Ingress: ingress, PodEndpoints: podEndpoints(pods)}
	}
	for _, tc := range []struct {
		name       string
		seeds      []groupSeed
		groups     []resolvers.IngressGroup
		shared     []policyinfo.EndpointInfo
		wantWrites int
	}{
		{"one pod moves",
			[]groupSeed{{name: "pe-a", group: "g1", ingress: in(x80), pods: []int{1, 3}},
				{name: "pe-b", group: "g2", ingress: in(x8080), pods: []int{2}}},
			[]resolvers.IngressGroup{group("g1", in(x80), 1), group("g2", in(x8080), 2, 3)}, nil, 2},
		{"one pod moves and both groups gain a rule",
			[]groupSeed{{name: "pe-a", group: "g1", ingress: in(x80), pods: []int{1, 3}},
				{name: "pe-b", group: "g2", ingress: in(x8080), pods: []int{2}}},
			[]resolvers.IngressGroup{group("g1", in(x80, y80), 1), group("g2", in(x8080, y8080), 2, 3)}, nil, 2},
		{"first split",
			[]groupSeed{{name: "pe-a", ingress: in(x80, w443), pods: []int{1, 2}}},
			[]resolvers.IngressGroup{group("g1", in(x80), 1), group("g2", in(x8080), 2)}, in(w443), 3},
		{"two pods trade groups",
			[]groupSeed{{name: "pe-a", group: "g1", ingress: in(x80), pods: []int{1, 3}},
				{name: "pe-b", group: "g2", ingress: in(x8080), pods: []int{2, 4}}},
			[]resolvers.IngressGroup{group("g1", in(x80), 1, 4), group("g2", in(x8080), 2, 3)}, nil, 3},
		{"a trade breaks at an object on the cycle",
			// B and C trade pods 2 and 4; C also takes pod 6 from D, and D pod 8 from E. Only B or
			// C needs a second write.
			[]groupSeed{{name: "d", group: "g3", ingress: in(w443), pods: []int{5, 6}},
				{name: "e", group: "g4", ingress: in(y8080), pods: []int{7, 8}},
				{name: "b", group: "g1", ingress: in(x80), pods: []int{1, 2}},
				{name: "c", group: "g2", ingress: in(x8080), pods: []int{3, 4}}},
			[]resolvers.IngressGroup{group("g3", in(w443), 5, 8), group("g4", in(y8080), 7),
				group("g1", in(x80), 1, 4), group("g2", in(x8080), 3, 2, 6)}, nil, 5},
	} {
		t.Run(tc.name, func(t *testing.T) {
			for seed := range int64(5) {
				s := newPECounter(seed)
				for _, o := range tc.seeds {
					seedPE(s, m, o.name, o.group, o.ingress, o.egress, podEndpoints(o.pods))
				}
				c, u, d, err := m.computePolicyEndpoints(writeTestNP, s.list(), tc.groups, tc.shared, nil)
				require.NoError(t, err)
				assert.Equal(t, tc.wantWrites, s.apply(t, c, u, d), "seed %d", seed)
			}
		})
	}
}

// Peers allowed by rules whose ports overlap, such as [82] and [80, 81, 82]. A desired entry inside a
// stored one must count as stored, or it is placed again on every reconcile and costs a write
// whenever it lands in another object. Only the first two reconciles may write.
func TestWrites_NoOpReconcile_OverlappingRules(t *testing.T) {
	subsets := [][]policyinfo.Port{{tcpPort(80)}, {tcpPort(81)}, {tcpPort(82)}, {tcpPort(80), tcpPort(81)},
		{tcpPort(81), tcpPort(82)}, {tcpPort(80), tcpPort(81), tcpPort(82)}, {}}
	for seed := range int64(400) {
		rng := rand.New(rand.NewSource(seed))
		m := &policyEndpointsManager{endpointChunkSize: 1 + rng.Intn(4), logger: logr.Discard()}
		var ingress []policyinfo.EndpointInfo
		for peer := range 1 + rng.Intn(4) {
			for _, i := range rng.Perm(len(subsets))[:1+rng.Intn(3)] {
				ingress = append(ingress, policyinfo.EndpointInfo{CIDR: peerIP(peer), Ports: subsets[i]})
			}
		}
		s := newPECounter(seed)
		for round := range 12 {
			writes := reconcileNP(t, m, s, ingress, nil)
			assertStoresDesired(t, s.objs, ingress, nil)
			if round >= 2 {
				require.Zero(t, writes, "seed %d, round %d", seed, round)
			}
		}
	}
}

// A no-op reconcile of a split policy may cost more per object than an unsplit one, but not per
// entry: nothing should walk the entries of objects nothing changed.
func TestComputePolicyEndpoints_SplitNoOpCostPerEntry(t *testing.T) {
	m := &policyEndpointsManager{endpointChunkSize: 200, logger: logr.Discard()}
	measure := func(n int, split bool) (float64, int) {
		ingress := peers(n, []policyinfo.Port{tcpPort(80)})
		groups := []resolvers.IngressGroup{{Ingress: ingress, PodEndpoints: podEndpoints([]int{1, 2})}}
		if split {
			groups = []resolvers.IngressGroup{{Key: "g1", Ingress: ingress, PodEndpoints: podEndpoints([]int{1})},
				{Key: "g2", Ingress: ingress, PodEndpoints: podEndpoints([]int{2})}}
		}
		s := newPECounter(1)
		c, u, d, err := m.computePolicyEndpoints(writeTestNP, s.list(), groups, nil, nil)
		require.NoError(t, err)
		s.apply(t, c, u, d)
		stored, entries := s.list(), 0
		for _, pe := range stored {
			entries += len(pe.Spec.Ingress)
		}
		allocs := testing.AllocsPerRun(3, func() {
			existing := make([]policyinfo.PolicyEndpoint, len(stored))
			for i := range stored {
				existing[i] = *stored[i].DeepCopy()
			}
			_, _, _, _ = m.computePolicyEndpoints(writeTestNP, existing, groups, nil, nil)
		})
		return allocs, entries
	}
	perEntry := func(split bool) float64 {
		a1, e1 := measure(400, split)
		a2, e2 := measure(800, split)
		return (a2 - a1) / float64(e2-e1)
	}
	split, unsplit := perEntry(true), perEntry(false)
	t.Logf("allocations per stored entry: split %.2f, unsplit %.2f", split, unsplit)
	assert.LessOrEqual(t, split, unsplit*1.25+0.5)
}
