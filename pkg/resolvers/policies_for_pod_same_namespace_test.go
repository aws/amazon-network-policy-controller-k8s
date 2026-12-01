package resolvers

import (
	"context"
	"fmt"
	"math/rand"
	"testing"

	"github.com/go-logr/logr"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	networking "k8s.io/api/networking/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	policyinfo "github.com/aws/amazon-network-policy-controller-k8s/api/v1alpha1"
	"github.com/aws/amazon-network-policy-controller-k8s/pkg/k8s"
)

// countReads records every Get and List the resolver makes.
func countReads(reads *[]string) interceptor.Funcs {
	return interceptor.Funcs{
		Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
			*reads = append(*reads, fmt.Sprintf("get %T %s", obj, key))
			return c.Get(ctx, key, obj, opts...)
		},
		List: func(ctx context.Context, c client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
			*reads = append(*reads, fmt.Sprintf("list %T", list))
			return c.List(ctx, list, opts...)
		},
	}
}

// sameNamespacePolicies returns 50 policies in the servers namespace, each selecting its own app. p7 selects the pod,
// p20 allows it by a podSelector peer, and p30 by a namespaceSelector peer that selects the servers namespace.
func sameNamespacePolicies() []*networking.NetworkPolicy {
	var policies []*networking.NetworkPolicy
	for i := range 50 {
		policies = append(policies, &networking.NetworkPolicy{
			ObjectMeta: metav1.ObjectMeta{Name: fmt.Sprintf("p%d", i), Namespace: "servers"},
			Spec:       networking.NetworkPolicySpec{PodSelector: *labelSelector("app", fmt.Sprintf("a%d", i))},
		})
	}
	policies[20].Spec.Ingress = []networking.NetworkPolicyIngressRule{{From: []networking.NetworkPolicyPeer{{PodSelector: labelSelector("app", "a7")}}}}
	policies[30].Spec.Ingress = []networking.NetworkPolicyIngressRule{{From: []networking.NetworkPolicyPeer{namespacePeer(labelSelector("team", "a"), labelSelector("app", "a7"))}}}
	return policies
}

// A pod event matches the policies in its namespace against the selectors the policy tracker parsed. It does not list
// the namespace's policies or parse their selectors; it reads the pod's namespace once, and then only the policies
// that match.
func TestPolicyReferenceResolver_GetReferredPoliciesForPod_sameNamespaceReadsOnlyMatchingPolicies(t *testing.T) {
	var reads []string
	objs := []client.Object{namespaceWithLabels("servers", map[string]string{"team": "a"})}
	policies := sameNamespacePolicies()
	for _, p := range policies {
		objs = append(objs, p)
	}
	r, tracker := newFakePolicyReferenceResolver(t, countReads(&reads), objs...)
	for _, p := range policies {
		tracker.UpdatePolicy(p)
	}

	got, err := r.GetReferredPoliciesForPod(context.Background(), podWithLabels("servers", "c", map[string]string{"app": "a7"}), nil)
	require.NoError(t, err)
	assert.Equal(t, []string{"servers/p20", "servers/p30", "servers/p7"}, sortedPolicyNames(got))
	assert.ElementsMatch(t, []string{"get *v1.Namespace /servers", "get *v1.NetworkPolicy servers/p7",
		"get *v1.NetworkPolicy servers/p20", "get *v1.NetworkPolicy servers/p30"}, reads)
}

func TestPolicyReferenceResolver_GetReferredApplicationNetworkPoliciesForPod_sameNamespaceReadsOnlyMatchingPolicies(t *testing.T) {
	var reads []string
	objs := []client.Object{namespaceWithLabels("servers", map[string]string{"team": "a"})}
	rng := rand.New(rand.NewSource(1))
	var anps []*policyinfo.ApplicationNetworkPolicy
	for _, np := range sameNamespacePolicies() {
		anp := anpFromNetworkPolicy(rng, np)
		anps = append(anps, anp)
		objs = append(objs, anp)
	}
	r, tracker := newFakePolicyReferenceResolver(t, countReads(&reads), objs...)
	for _, anp := range anps {
		tracker.UpdateGenericPolicy(anp)
	}

	got, err := r.GetReferredApplicationNetworkPoliciesForPod(context.Background(), podWithLabels("servers", "c", map[string]string{"app": "a7"}), nil)
	require.NoError(t, err)
	assert.Equal(t, []string{"servers/p20", "servers/p30", "servers/p7"}, sortedANPNames(got))
	assert.ElementsMatch(t, []string{"get *v1.Namespace /servers", "get *v1alpha1.ApplicationNetworkPolicy servers/p7",
		"get *v1alpha1.ApplicationNetworkPolicy servers/p20", "get *v1alpha1.ApplicationNetworkPolicy servers/p30"}, reads)
}

// withInvalidSelectors gives some policies a podSelector that does not parse, and some a podSelector peer whose
// selector does not parse. Neither selects any pod.
func withInvalidSelectors(rng *rand.Rand, policies []*networking.NetworkPolicy) []*networking.NetworkPolicy {
	for _, p := range policies {
		if rng.Intn(6) == 0 {
			p.Spec.PodSelector = *expressionSelector("tier", metav1.LabelSelectorOpIn)
		}
		if rng.Intn(6) == 0 {
			p.Spec.Ingress = append(p.Spec.Ingress, networking.NetworkPolicyIngressRule{
				From: []networking.NetworkPolicyPeer{{PodSelector: expressionSelector("team", metav1.LabelSelectorOpIn)}}})
		}
	}
	return policies
}

// Policies also live in a namespace whose Namespace object cannot be read, as while it is being deleted. For pods in
// that namespace, the per-event scan still matched the policies' own podSelector and their podSelector peers; only
// the namespaceSelector peers failed. The result must match the per-event scan for random policies and pod events.
func TestPolicyReferenceResolver_GetReferredPoliciesForPod_matchesPerEventScanWithUnreadableNamespace(t *testing.T) {
	rng := rand.New(rand.NewSource(20261201))
	for round := range 6 {
		r, tracker, namespaces := newRandomPolicyReferenceResolver(t, rng)
		for _, p := range withInvalidSelectors(rng, randomNetworkPolicies(rng, append([]string{"ns-missing"}, namespaces...), 30)) {
			require.NoError(t, r.k8sClient.Create(context.Background(), p))
			tracker.UpdatePolicy(p)
		}
		for i, ev := range randomPodEvents(rng, namespaces, 30) {
			want, err := referenceGetReferredPoliciesForPod(context.Background(), r, ev.pod, ev.podOld)
			require.NoError(t, err)
			got, err := r.GetReferredPoliciesForPod(context.Background(), ev.pod, ev.podOld)
			require.NoError(t, err)
			assert.Equal(t, sortedPolicyNames(want), sortedPolicyNames(got), "round %d pod %d %s labels=%v old=%v",
				round, i, k8s.NamespacedName(ev.pod), ev.pod.Labels, ev.podOld != nil)
		}
	}
}

func TestPolicyReferenceResolver_GetReferredApplicationNetworkPoliciesForPod_matchesPerEventScanWithUnreadableNamespace(t *testing.T) {
	rng := rand.New(rand.NewSource(20261202))
	for round := range 6 {
		r, tracker, namespaces := newRandomPolicyReferenceResolver(t, rng)
		for _, np := range withInvalidSelectors(rng, randomNetworkPolicies(rng, append([]string{"ns-missing"}, namespaces...), 30)) {
			anp := anpFromNetworkPolicy(rng, np)
			require.NoError(t, r.k8sClient.Create(context.Background(), anp))
			tracker.UpdateGenericPolicy(anp)
		}
		for i, ev := range randomPodEvents(rng, namespaces, 30) {
			want, err := referenceGetReferredANPsForPod(context.Background(), r, ev.pod, ev.podOld)
			require.NoError(t, err)
			got, err := r.GetReferredApplicationNetworkPoliciesForPod(context.Background(), ev.pod, ev.podOld)
			require.NoError(t, err)
			assert.Equal(t, sortedANPNames(want), sortedANPNames(got), "round %d pod %d %s labels=%v old=%v",
				round, i, k8s.NamespacedName(ev.pod), ev.pod.Labels, ev.podOld != nil)
		}
	}
}

func TestPolicyTracker_keepsPodSelectorsOfEveryPolicyByNamespace(t *testing.T) {
	tracker := NewPolicyTracker(logr.Discard())
	collect := func(namespace string, anp bool) map[string]string {
		out := map[string]string{}
		fn := func(name string, s *PodSelectors) {
			desc := "self=nil"
			if s.Self != nil {
				desc = "self=" + s.Self.String()
			}
			for _, p := range s.Pods {
				desc += " pod=" + p.String()
			}
			for _, p := range s.NamespacePeers {
				desc += " ns=" + p.Namespace.String()
				if p.Pod != nil {
					desc += "/" + p.Pod.String()
				}
			}
			out[name] = desc
		}
		if anp {
			tracker.RangeApplicationNetworkPolicyPodSelectors(namespace, fn)
		} else {
			tracker.RangeNetworkPolicyPodSelectors(namespace, fn)
		}
		return out
	}

	np := &networking.NetworkPolicy{
		ObjectMeta: metav1.ObjectMeta{Name: "p", Namespace: "a"},
		Spec: networking.NetworkPolicySpec{
			PodSelector: *labelSelector("app", "x"),
			Ingress: []networking.NetworkPolicyIngressRule{{From: []networking.NetworkPolicyPeer{
				{PodSelector: labelSelector("app", "y")},
				namespacePeer(labelSelector("team", "b"), labelSelector("app", "z")),
				{IPBlock: &networking.IPBlock{CIDR: "10.0.0.0/8"}},
				{PodSelector: expressionSelector("team", metav1.LabelSelectorOpIn)},
			}}},
		},
	}
	tracker.UpdatePolicy(np)
	assert.Equal(t, map[string]string{"p": "self=app=x pod=app=y ns=team=b/app=z"}, collect("a", false),
		"the ipBlock peer and the peer that does not parse select no pod")
	assert.Empty(t, collect("b", false))

	np.Spec.PodSelector = *expressionSelector("tier", metav1.LabelSelectorOpIn)
	np.Spec.Ingress = nil
	tracker.UpdatePolicy(np)
	assert.Equal(t, map[string]string{"p": "self=nil"}, collect("a", false), "a podSelector that does not parse selects no pod")

	tracker.RemovePolicy(np)
	assert.Empty(t, collect("a", false))

	anp := &policyinfo.ApplicationNetworkPolicy{
		ObjectMeta: metav1.ObjectMeta{Name: "q", Namespace: "a"},
		Spec: policyinfo.ApplicationNetworkPolicySpec{
			PodSelector: *labelSelector("app", "x"),
			Egress: []policyinfo.ApplicationNetworkPolicyEgressRule{{To: []policyinfo.ApplicationNetworkPolicyPeer{
				{PodSelector: labelSelector("app", "y")},
				{DomainNames: []policyinfo.DomainName{"example.com"}},
			}}},
		},
	}
	tracker.UpdateGenericPolicy(anp)
	assert.Equal(t, map[string]string{"q": "self=app=x pod=app=y"}, collect("a", true))
	assert.Empty(t, collect("a", false), "NetworkPolicies and ApplicationNetworkPolicies are kept apart")
	tracker.RemoveGenericPolicy(anp)
	assert.Empty(t, collect("a", true))
}

// BenchmarkPolicyReferenceResolver_GetReferredPoliciesForPod_sameNamespace runs one pod event against 10,000 policies
// in the pod's namespace, as in the startup scale test's baseline scenario: the policies select pods by 50 app labels,
// allow ingress from another app, and 10% also allow a namespaceSelector peer. The reference scan lists the
// namespace's policies and parses their selectors; the fake client also deep-copies every listed policy, which the
// informer cache does not, so the reference-scan row overstates the real cost of the List.
func BenchmarkPolicyReferenceResolver_GetReferredPoliciesForPod_sameNamespace(b *testing.B) {
	objs := []client.Object{namespaceWithLabels("apps", map[string]string{"team": "a"})}
	var policies []*networking.NetworkPolicy
	for i := range 10000 {
		peers := []networking.NetworkPolicyPeer{{PodSelector: labelSelector("app", fmt.Sprintf("a%d", (i+1)%50))}}
		if i%10 == 0 {
			peers = append(peers, namespacePeer(labelSelector("team", "b"), nil))
		}
		p := networkPolicyWithPeers("apps", fmt.Sprintf("p%d", i), peers, nil)
		p.Spec.PodSelector = *labelSelector("app", fmt.Sprintf("a%d", i%50))
		policies = append(policies, p)
		objs = append(objs, p)
	}
	pod := podWithLabels("apps", "x", map[string]string{"app": "a7"})

	b.Run("reference-scan", func(b *testing.B) {
		r, tracker := newFakePolicyReferenceResolver(b, interceptor.Funcs{}, objs...)
		for _, p := range policies {
			tracker.UpdatePolicy(p)
		}
		b.ReportAllocs()
		b.ResetTimer()
		for range b.N {
			if _, err := referenceGetReferredPoliciesForPod(context.Background(), r, pod, nil); err != nil {
				b.Fatal(err)
			}
		}
	})
	b.Run("tracked-selectors", func(b *testing.B) {
		r, tracker := newFakePolicyReferenceResolver(b, interceptor.Funcs{}, objs...)
		for _, p := range policies {
			tracker.UpdatePolicy(p)
		}
		b.ReportAllocs()
		b.ResetTimer()
		for range b.N {
			if _, err := r.GetReferredPoliciesForPod(context.Background(), pod, nil); err != nil {
				b.Fatal(err)
			}
		}
	})
}
