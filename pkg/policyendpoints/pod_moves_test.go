package policyendpoints

import (
	"context"
	"testing"

	"github.com/go-logr/logr"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	networking "k8s.io/api/networking/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	policyinfo "github.com/aws/amazon-network-policy-controller-k8s/api/v1alpha1"
	"github.com/aws/amazon-network-policy-controller-k8s/pkg/resolvers"
)

type tradeNPResolver struct {
	stubEndpointsResolver
	groups []resolvers.IngressGroup
}

func (r tradeNPResolver) ResolveGroups(context.Context, *networking.NetworkPolicy) ([]resolvers.IngressGroup,
	[]policyinfo.EndpointInfo, []policyinfo.EndpointInfo, error) {
	return r.groups, nil, nil, nil
}

type tradeANPResolver struct {
	stubANPResolver
	groups []resolvers.IngressGroup
}

func (r tradeANPResolver) ResolveApplicationNetworkPolicyGroups(context.Context, *policyinfo.ApplicationNetworkPolicy) (
	[]resolvers.IngressGroup, []policyinfo.EndpointInfo, []policyinfo.EndpointInfo, error) {
	return r.groups, nil, nil, nil
}

type tradeCNPResolver struct {
	groups []resolvers.ClusterIngressGroup
}

func (tradeCNPResolver) ResolveClusterNetworkPolicy(context.Context, *policyinfo.ClusterNetworkPolicy) (
	[]policyinfo.ClusterEndpointInfo, []policyinfo.ClusterEndpointInfo, []policyinfo.PodEndpoint, error) {
	return nil, nil, nil, nil
}

func (r tradeCNPResolver) ResolveClusterNetworkPolicyGroups(context.Context, *policyinfo.ClusterNetworkPolicy) (
	[]resolvers.ClusterIngressGroup, []policyinfo.ClusterEndpointInfo, []policyinfo.ClusterEndpointInfo, error) {
	return r.groups, nil, nil, nil
}

// Pods 3 and 4 trade groups, so one object is written twice in one reconcile. The second write
// must not be rejected for carrying the resourceVersion the first write replaced.
func TestReconcile_PodTradeWritesAnObjectTwice(t *testing.T) {
	x80 := []policyinfo.EndpointInfo{{CIDR: "10.9.0.1", Ports: []policyinfo.Port{tcpPort(80)}}}
	x8080 := []policyinfo.EndpointInfo{{CIDR: "10.9.0.1", Ports: []policyinfo.Port{tcpPort(8080)}}}
	groups := []resolvers.IngressGroup{
		{Key: "g1", Ingress: x80, PodEndpoints: podEndpoints([]int{1, 4})},
		{Key: "g2", Ingress: x8080, PodEndpoints: podEndpoints([]int{2, 3})},
	}
	pe := func(m *policyEndpointsManager, md PolicyMetadata, name, group string, ingress []policyinfo.EndpointInfo, pods ...int) client.Object {
		obj := m.newPolicyEndpoint(md, ingress, nil, podEndpoints(pods))
		obj.Name, obj.Spec.TargetGroup = name, group
		return &obj
	}
	assertPods := func(t *testing.T, c client.Client, namespace, name string, want ...int) {
		t.Helper()
		got := &policyinfo.PolicyEndpoint{}
		require.NoError(t, c.Get(context.Background(), client.ObjectKey{Namespace: namespace, Name: name}, got))
		assert.ElementsMatch(t, podEndpoints(want), got.Spec.PodSelectorEndpoints, name)
	}

	t.Run("NetworkPolicy", func(t *testing.T) {
		np := &networking.NetworkPolicy{ObjectMeta: metav1.ObjectMeta{Name: "np", Namespace: "ns", UID: "np-uid"},
			Spec: networking.NetworkPolicySpec{PolicyTypes: []networking.PolicyType{networking.PolicyTypeIngress}}}
		md := PolicyMetadata{Name: np.Name, Namespace: np.Namespace, UID: np.UID, PolicyTypes: np.Spec.PolicyTypes,
			APIVersion: "networking.k8s.io/v1", Kind: kindNetworkPolicy}
		m := &policyEndpointsManager{endpointChunkSize: 2, logger: logr.Discard(), endpointsResolver: tradeNPResolver{groups: groups}}
		m.k8sClient = newFakeClient(t, &opRecorder{}, pe(m, md, "pe-a", "g1", x80, 1, 3), pe(m, md, "pe-b", "g2", x8080, 2, 4))

		require.NoError(t, m.Reconcile(context.Background(), np))
		assertPods(t, m.k8sClient, "ns", "pe-a", 1, 4)
		assertPods(t, m.k8sClient, "ns", "pe-b", 2, 3)
	})

	t.Run("ApplicationNetworkPolicy", func(t *testing.T) {
		anp := &policyinfo.ApplicationNetworkPolicy{ObjectMeta: metav1.ObjectMeta{Name: "anp", Namespace: "ns", UID: "anp-uid"},
			Spec: policyinfo.ApplicationNetworkPolicySpec{PolicyTypes: []networking.PolicyType{networking.PolicyTypeIngress}}}
		md := PolicyMetadata{Name: anp.Name, Namespace: anp.Namespace, UID: anp.UID, PolicyTypes: anp.Spec.PolicyTypes,
			APIVersion: "networking.k8s.aws/v1alpha1", Kind: kindApplicationNetworkPolicy}
		m := &policyEndpointsManager{endpointChunkSize: 2, logger: logr.Discard(), anpEndpointsResolver: tradeANPResolver{groups: groups}}
		m.k8sClient = newFakeClient(t, &opRecorder{}, pe(m, md, "pe-a", "g1", x80, 1, 3), pe(m, md, "pe-b", "g2", x8080, 2, 4))

		require.NoError(t, m.ReconcileANP(context.Background(), anp))
		assertPods(t, m.k8sClient, "ns", "pe-a", 1, 4)
		assertPods(t, m.k8sClient, "ns", "pe-b", 2, 3)
	})

	t.Run("ClusterNetworkPolicy", func(t *testing.T) {
		cnp := &policyinfo.ClusterNetworkPolicy{ObjectMeta: metav1.ObjectMeta{Name: "cnp", UID: "cnp-uid"},
			Spec: policyinfo.ClusterNetworkPolicySpec{Tier: "Admin", Priority: 10}}
		md := ClusterPolicyMetadata{Name: cnp.Name, UID: cnp.UID, Tier: cnp.Spec.Tier, Priority: cnp.Spec.Priority}
		var cgroups []resolvers.ClusterIngressGroup
		for _, g := range groups {
			cgroups = append(cgroups, resolvers.ClusterIngressGroup{Key: g.Key, Ingress: toClusterEntries(g.Ingress), PodEndpoints: g.PodEndpoints})
		}
		m := &policyEndpointsManager{endpointChunkSize: 2, logger: logr.Discard(), cnpEndpointsResolver: tradeCNPResolver{groups: cgroups}}
		cpe := func(name, group string, ingress []policyinfo.EndpointInfo, pods ...int) client.Object {
			obj := m.newClusterPolicyEndpoint(md, toClusterEntries(ingress), nil, podEndpoints(pods))
			obj.Name, obj.Spec.TargetGroup = name, group
			return &obj
		}
		m.k8sClient = newFakeClient(t, &opRecorder{}, cpe("cpe-a", "g1", x80, 1, 3), cpe("cpe-b", "g2", x8080, 2, 4))

		require.NoError(t, m.ReconcileCNP(context.Background(), cnp))
		for name, want := range map[string][]int{"cpe-a": {1, 4}, "cpe-b": {2, 3}} {
			got := &policyinfo.ClusterPolicyEndpoint{}
			require.NoError(t, m.k8sClient.Get(context.Background(), client.ObjectKey{Name: name}, got))
			assert.ElementsMatch(t, podEndpoints(want), got.Spec.PodSelectorEndpoints, name)
		}
	})
}

// A rule's move counts when its old and new ports overlap at all, not only when they are equal:
// pe-s drops x on a range or on every port, and pe-a gains x:85, so pe-a goes first.
func TestOrderMoves_OverlappingPortsMove(t *testing.T) {
	m := &policyEndpointsManager{endpointChunkSize: 10, logger: logr.Discard()}
	pe := func(name, group string, ingress ...policyinfo.EndpointInfo) policyinfo.PolicyEndpoint {
		obj := m.newPolicyEndpoint(writeTestNPMetadata, ingress, nil, nil)
		obj.Name, obj.Spec.TargetGroup = name, group
		return obj
	}
	tcp := corev1.ProtocolTCP
	from, to := int32(80), int32(90)
	for name, lost := range map[string]policyinfo.EndpointInfo{
		"a range":    {CIDR: "10.9.0.1", Ports: []policyinfo.Port{{Protocol: &tcp, Port: &from, EndPort: &to}}},
		"every port": {CIDR: "10.9.0.1"},
	} {
		t.Run(name, func(t *testing.T) {
			stored := map[string]policyinfo.PolicyEndpoint{"pe-s": pe("pe-s", "", lost), "pe-a": pe("pe-a", "g1")}
			update := []policyinfo.PolicyEndpoint{pe("pe-s", ""), pe("pe-a", "g1", policyinfo.EndpointInfo{CIDR: "10.9.0.1", Ports: []policyinfo.Port{tcpPort(85)}})}
			var names []string
			for _, o := range orderMoves(stored, update, peMoveOps) {
				names = append(names, o.Name)
			}
			assert.Equal(t, []string{"pe-a", "pe-s"}, names)
		})
	}
}
