package resolvers

import (
	"context"
	"fmt"
	"math/rand"
	"slices"
	"sort"
	"strings"
	"testing"

	"github.com/go-logr/logr"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/intstr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	policyinfo "github.com/aws/amazon-network-policy-controller-k8s/api/v1alpha1"
)

func cnpNamespacesPeer(kv ...string) policyinfo.ClusterNetworkPolicyIngressPeer {
	return policyinfo.ClusterNetworkPolicyIngressPeer{Namespaces: labelSelector(kv...)}
}

func cnpPodsPeer(ns, pod *metav1.LabelSelector) policyinfo.ClusterNetworkPolicyIngressPeer {
	return policyinfo.ClusterNetworkPolicyIngressPeer{Pods: &policyinfo.NamespacedPod{NamespaceSelector: *ns, PodSelector: *pod}}
}

func cnpEgressPeer(p policyinfo.ClusterNetworkPolicyIngressPeer) policyinfo.ClusterNetworkPolicyEgressPeer {
	return policyinfo.ClusterNetworkPolicyEgressPeer{Namespaces: p.Namespaces, Pods: p.Pods}
}

// clusterPolicy returns a CNP with the subject and one ingress rule and one egress rule for the given peers, each
// omitted when it has none.
func clusterPolicy(name string, subject policyinfo.ClusterNetworkPolicySubject,
	ingress []policyinfo.ClusterNetworkPolicyIngressPeer, egress []policyinfo.ClusterNetworkPolicyEgressPeer) *policyinfo.ClusterNetworkPolicy {
	cnp := &policyinfo.ClusterNetworkPolicy{
		ObjectMeta: metav1.ObjectMeta{Name: name},
		Spec:       policyinfo.ClusterNetworkPolicySpec{Tier: policyinfo.AdminTier, Priority: 10, Subject: subject},
	}
	if len(ingress) > 0 {
		cnp.Spec.Ingress = []policyinfo.ClusterNetworkPolicyIngressRule{{Action: policyinfo.ClusterNetworkPolicyRuleActionAccept, From: ingress}}
	}
	if len(egress) > 0 {
		cnp.Spec.Egress = []policyinfo.ClusterNetworkPolicyEgressRule{{Action: policyinfo.ClusterNetworkPolicyRuleActionAccept, To: egress}}
	}
	return cnp
}

func subjectNamespaces(kv ...string) policyinfo.ClusterNetworkPolicySubject {
	return policyinfo.ClusterNetworkPolicySubject{Namespaces: labelSelector(kv...)}
}

func subjectPods(ns, pod *metav1.LabelSelector) policyinfo.ClusterNetworkPolicySubject {
	return policyinfo.ClusterNetworkPolicySubject{Pods: &policyinfo.NamespacedPod{NamespaceSelector: *ns, PodSelector: *pod}}
}

// invalidSelector does not parse: the In operator needs values.
func invalidSelector() *metav1.LabelSelector {
	return &metav1.LabelSelector{MatchExpressions: []metav1.LabelSelectorRequirement{{Key: "app", Operator: metav1.LabelSelectorOpIn}}}
}

func cnpNames(cnps []policyinfo.ClusterNetworkPolicy) []string {
	var names []string
	for _, cnp := range cnps {
		names = append(names, cnp.Name)
	}
	sort.Strings(names)
	return names
}

// A pod event queues the CNPs that select the pod, or the pod before the update, through their subject or a peer.
// Egress peers match on namespace alone: their services' ports are resolved against every pod in the namespace.
// CNPs the tracker has not seen, or whose selectors do not parse, are always queued.
func TestPolicyReferenceResolver_GetReferredClusterPoliciesForPod_selectsByPeer(t *testing.T) {
	teamA, teamB := labelSelector("team", "a"), labelSelector("team", "b")
	web, db, old := labelSelector("app", "web"), labelSelector("app", "db"), labelSelector("app", "old")
	cnps := []*policyinfo.ClusterNetworkPolicy{
		clusterPolicy("subject-namespace", subjectNamespaces("team", "a"), nil, nil),
		clusterPolicy("subject-pods", subjectPods(teamA, web), nil, nil),
		clusterPolicy("subject-pods-other-app", subjectPods(teamA, db), nil, nil),
		clusterPolicy("subject-other-namespace", subjectNamespaces("team", "b"), nil, nil),
		clusterPolicy("ingress-pods", subjectNamespaces("team", "b"), []policyinfo.ClusterNetworkPolicyIngressPeer{cnpPodsPeer(teamA, web)}, nil),
		clusterPolicy("ingress-namespace", subjectNamespaces("team", "b"), []policyinfo.ClusterNetworkPolicyIngressPeer{cnpNamespacesPeer("team", "a")}, nil),
		clusterPolicy("ingress-pods-other-app", subjectNamespaces("team", "b"), []policyinfo.ClusterNetworkPolicyIngressPeer{cnpPodsPeer(teamA, db)}, nil),
		clusterPolicy("egress-pods-other-app", subjectNamespaces("team", "b"), nil, []policyinfo.ClusterNetworkPolicyEgressPeer{cnpEgressPeer(cnpPodsPeer(teamA, db))}),
		clusterPolicy("egress-other-namespace", subjectNamespaces("team", "b"), nil, []policyinfo.ClusterNetworkPolicyEgressPeer{cnpEgressPeer(cnpPodsPeer(teamB, web))}),
		clusterPolicy("egress-networks", subjectNamespaces("team", "b"), nil, []policyinfo.ClusterNetworkPolicyEgressPeer{{Networks: []policyinfo.CIDR{"10.0.0.0/8"}}}),
		clusterPolicy("subject-old-labels", subjectPods(teamA, old), nil, nil),
		clusterPolicy("invalid-selector", subjectPods(teamB, invalidSelector()), nil, nil),
	}
	untracked := clusterPolicy("untracked", subjectNamespaces("team", "b"), nil, nil)
	objs := []client.Object{namespaceWithLabels("team-a", map[string]string{"team": "a"}), namespaceWithLabels("team-b", map[string]string{"team": "b"}), untracked}
	for _, cnp := range cnps {
		objs = append(objs, cnp)
	}
	r, tracker := newFakePolicyReferenceResolver(t, interceptor.Funcs{}, objs...)
	for _, cnp := range cnps {
		tracker.UpdateGenericPolicy(cnp)
	}

	pod := podWithLabels("team-a", "pod", map[string]string{"app": "web"})
	podOld := podWithLabels("team-a", "pod", map[string]string{"app": "old"})
	got, err := r.GetReferredClusterPoliciesForPod(context.Background(), pod, podOld)
	require.NoError(t, err)
	assert.Equal(t, []string{"egress-pods-other-app", "ingress-namespace", "ingress-pods", "invalid-selector",
		"subject-namespace", "subject-old-labels", "subject-pods", "untracked"}, cnpNames(got))

	// A pod whose namespace cannot be read queues every CNP, as before.
	got, err = r.GetReferredClusterPoliciesForPod(context.Background(), podWithLabels("missing", "pod", nil), nil)
	require.NoError(t, err)
	assert.Len(t, got, len(cnps)+1)
}

// A namespace event queues the CNPs with a namespace selector, in the subject or any peer, that selects the namespace
// before or after the update. Pod selectors are not checked: a namespace change can select any of its pods.
func TestPolicyReferenceResolver_GetReferredClusterPoliciesForNamespace_selectsByNamespaceSelector(t *testing.T) {
	teamA, teamB, teamC := labelSelector("team", "a"), labelSelector("team", "b"), labelSelector("team", "c")
	db := labelSelector("app", "db")
	cnps := []*policyinfo.ClusterNetworkPolicy{
		clusterPolicy("subject-namespace", subjectNamespaces("team", "a"), nil, nil),
		clusterPolicy("subject-pods-any-app", subjectPods(teamA, db), nil, nil),
		clusterPolicy("ingress-old-labels", subjectNamespaces("team", "b"), []policyinfo.ClusterNetworkPolicyIngressPeer{cnpPodsPeer(teamC, db)}, nil),
		clusterPolicy("egress-namespace", subjectNamespaces("team", "b"), nil, []policyinfo.ClusterNetworkPolicyEgressPeer{cnpEgressPeer(cnpNamespacesPeer("team", "a"))}),
		clusterPolicy("other-namespace", subjectNamespaces("team", "b"), []policyinfo.ClusterNetworkPolicyIngressPeer{cnpPodsPeer(teamB, db)}, nil),
		clusterPolicy("invalid-selector", subjectPods(invalidSelector(), db), nil, nil),
	}
	untracked := clusterPolicy("untracked", subjectNamespaces("team", "b"), nil, nil)
	objs := []client.Object{untracked}
	for _, cnp := range cnps {
		objs = append(objs, cnp)
	}
	r, tracker := newFakePolicyReferenceResolver(t, interceptor.Funcs{}, objs...)
	for _, cnp := range cnps {
		tracker.UpdateGenericPolicy(cnp)
	}

	ns := namespaceWithLabels("ns", map[string]string{"team": "a"})
	nsOld := namespaceWithLabels("ns", map[string]string{"team": "c"})
	got, err := r.GetReferredClusterPoliciesForNamespace(context.Background(), ns, nsOld)
	require.NoError(t, err)
	assert.Equal(t, []string{"egress-namespace", "ingress-old-labels", "invalid-selector", "subject-namespace",
		"subject-pods-any-app", "untracked"}, cnpNames(got))
}

func TestPolicyTracker_tracksClusterNetworkPolicySelectors(t *testing.T) {
	tracker := NewPolicyTracker(logr.Discard())
	ref := func(name string) string { return name }
	cnp := clusterPolicy("cnp", subjectPods(labelSelector("team", "a"), labelSelector("app", "web")),
		[]policyinfo.ClusterNetworkPolicyIngressPeer{cnpNamespacesPeer("team", "b")},
		[]policyinfo.ClusterNetworkPolicyEgressPeer{cnpEgressPeer(cnpPodsPeer(labelSelector("team", "c"), labelSelector("app", "db"))), {Networks: []policyinfo.CIDR{"10.0.0.0/8"}}})
	tracker.UpdateGenericPolicy(cnp)

	peers, ok := tracker.GetClusterNetworkPolicySelectors(ref("cnp"))
	require.True(t, ok)
	require.Len(t, peers, 3, "subject, ingress peer and egress pods peer; the networks peer selects no pods")
	assert.Equal(t, "team=a", peers[0].Namespace.String())
	assert.Equal(t, "app=web", peers[0].Pod.String())
	assert.Equal(t, "team=b", peers[1].Namespace.String())
	assert.Nil(t, peers[1].Pod)
	assert.Equal(t, "team=c", peers[2].Namespace.String())
	assert.Nil(t, peers[2].Pod, "an egress peer matches on namespace alone")

	// A selector that does not parse selects everything, so the CNP is queued on every event.
	tracker.UpdateGenericPolicy(clusterPolicy("cnp", subjectPods(labelSelector("team", "a"), invalidSelector()), nil, nil))
	peers, ok = tracker.GetClusterNetworkPolicySelectors(ref("cnp"))
	require.True(t, ok)
	require.Len(t, peers, 1)
	assert.True(t, peers[0].Namespace.Empty())
	assert.Nil(t, peers[0].Pod)

	tracker.RemoveGenericPolicy(cnp)
	_, ok = tracker.GetClusterNetworkPolicySelectors(ref("cnp"))
	assert.False(t, ok)
}

// For random CNPs, pods, services and namespaces, every pod or namespace event must queue each CNP whose resolved
// endpoints it changes. The real CNP resolver decides what changed, before and after the event is applied.
func TestPolicyReferenceResolver_GetReferredClusterPolicies_queuesEveryAffectedCNP(t *testing.T) {
	queued, total := 0, 0
	for seed := range int64(4) {
		rng := rand.New(rand.NewSource(seed))
		w := newRandomCNPWorkload(rng)
		r, tracker := newFakePolicyReferenceResolver(t, interceptor.Funcs{}, w.objects()...)
		for _, cnp := range w.cnps {
			tracker.UpdateGenericPolicy(cnp)
		}
		cnpResolver := NewClusterNetworkPolicyEndpointsResolver(r.k8sClient, logr.Discard())
		ctx := context.Background()
		resolveAll := func() map[string]string {
			out := map[string]string{}
			for _, cnp := range w.cnps {
				ingress, egress, pods, err := cnpResolver.ResolveClusterNetworkPolicy(ctx, cnp)
				require.NoError(t, err)
				out[cnp.Name] = canonicalCNPResolution(ingress, egress, pods)
			}
			return out
		}

		before := resolveAll()
		for i := range 40 {
			event, referred := w.applyRandomEvent(t, ctx, rng, r)
			after := resolveAll()
			names := cnpNames(referred)
			for _, cnp := range w.cnps {
				if before[cnp.Name] != after[cnp.Name] {
					assert.Contains(t, names, cnp.Name, "seed %d event %d (%s) changed %s, which was not queued", seed, i, event, cnp.Name)
				}
			}
			queued += len(names)
			total += len(w.cnps)
			before = after
		}
	}
	t.Logf("queued %d of %d CNP reconciles that queueing every CNP would have made", queued, total)
	assert.Less(t, queued, total, "the events should not queue every CNP")
}

type randomCNPWorkload struct {
	namespaces []*corev1.Namespace
	pods       []*corev1.Pod
	services   []*corev1.Service
	cnps       []*policyinfo.ClusterNetworkPolicy
	nextPod    int
}

var cnpNamespaceLabels = map[string][]string{"team": {"a", "b", "c"}, "env": {"prod", "dev"}}
var cnpPodLabels = map[string][]string{"app": {"p0", "p1", "p2", "p3"}, "tier": {"web", "db"}}

// sortedLabels returns random labels from the given keys and values, walking the keys in a fixed order so that a
// seed always gives the same workload.
func sortedLabels(rng *rand.Rand, keys map[string][]string) map[string]string {
	names := make([]string, 0, len(keys))
	for k := range keys {
		names = append(names, k)
	}
	sort.Strings(names)
	out := map[string]string{}
	for _, k := range names {
		if rng.Intn(3) > 0 {
			out[k] = keys[k][rng.Intn(len(keys[k]))]
		}
	}
	return out
}

func randomCNPSelector(rng *rand.Rand, keys map[string][]string) *metav1.LabelSelector {
	names := []string{}
	for k := range keys {
		names = append(names, k)
	}
	sort.Strings(names)
	key := names[rng.Intn(len(names))]
	vals := keys[key]
	switch rng.Intn(6) {
	case 0:
		return &metav1.LabelSelector{}
	case 1:
		return &metav1.LabelSelector{MatchExpressions: []metav1.LabelSelectorRequirement{{Key: key, Operator: metav1.LabelSelectorOpNotIn, Values: []string{vals[rng.Intn(len(vals))]}}}}
	case 2:
		return &metav1.LabelSelector{MatchExpressions: []metav1.LabelSelectorRequirement{{Key: key, Operator: metav1.LabelSelectorOpExists}}}
	default:
		return &metav1.LabelSelector{MatchLabels: map[string]string{key: vals[rng.Intn(len(vals))]}}
	}
}

func randomCNPPeer(rng *rand.Rand) policyinfo.ClusterNetworkPolicyIngressPeer {
	if rng.Intn(3) == 0 {
		return policyinfo.ClusterNetworkPolicyIngressPeer{Namespaces: randomCNPSelector(rng, cnpNamespaceLabels)}
	}
	return policyinfo.ClusterNetworkPolicyIngressPeer{Pods: &policyinfo.NamespacedPod{
		NamespaceSelector: *randomCNPSelector(rng, cnpNamespaceLabels), PodSelector: *randomCNPSelector(rng, cnpPodLabels)}}
}

func randomCNPPorts(rng *rand.Rand) *[]policyinfo.ClusterNetworkPolicyPort {
	http := "http"
	switch rng.Intn(4) {
	case 0:
		return nil
	case 1:
		return &[]policyinfo.ClusterNetworkPolicyPort{{NamedPort: &http}}
	case 2:
		return &[]policyinfo.ClusterNetworkPolicyPort{{PortNumber: &policyinfo.CNPPort{Protocol: corev1.ProtocolTCP, Port: 8080}}}
	default:
		return &[]policyinfo.ClusterNetworkPolicyPort{{NamedPort: &http}, {PortNumber: &policyinfo.CNPPort{Protocol: corev1.ProtocolTCP, Port: 9090}}}
	}
}

func (w *randomCNPWorkload) newPod(rng *rand.Rand) *corev1.Pod {
	w.nextPod++
	port := int32(8080 + rng.Intn(2))
	return &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: fmt.Sprintf("pod-%d", w.nextPod), Namespace: w.namespaces[rng.Intn(len(w.namespaces))].Name,
			Labels: sortedLabels(rng, cnpPodLabels)},
		Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: "c", Ports: []corev1.ContainerPort{{Name: "http", ContainerPort: port, Protocol: corev1.ProtocolTCP}}}}},
		Status: corev1.PodStatus{Phase: corev1.PodRunning, PodIP: fmt.Sprintf("10.1.%d.%d", w.nextPod/250, w.nextPod%250),
			HostIP: "192.168.0.1", Conditions: []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionTrue}}},
	}
}

func newRandomCNPWorkload(rng *rand.Rand) *randomCNPWorkload {
	w := &randomCNPWorkload{}
	for i := range 4 {
		w.namespaces = append(w.namespaces, namespaceWithLabels(fmt.Sprintf("ns-%d", i), sortedLabels(rng, cnpNamespaceLabels)))
	}
	for range 20 {
		w.pods = append(w.pods, w.newPod(rng))
	}
	for i := range 4 {
		targetPort := intstr.FromString("http")
		if rng.Intn(2) == 0 {
			targetPort = intstr.FromInt32(8080)
		}
		w.services = append(w.services, &corev1.Service{
			ObjectMeta: metav1.ObjectMeta{Name: fmt.Sprintf("svc-%d", i), Namespace: w.namespaces[rng.Intn(len(w.namespaces))].Name},
			Spec: corev1.ServiceSpec{ClusterIP: fmt.Sprintf("172.20.0.%d", i+1), Selector: sortedLabels(rng, cnpPodLabels),
				Ports: []corev1.ServicePort{{Port: 80, TargetPort: targetPort, Protocol: corev1.ProtocolTCP}}},
		})
	}
	for i := range 10 {
		var subject policyinfo.ClusterNetworkPolicySubject
		if rng.Intn(3) == 0 {
			subject = policyinfo.ClusterNetworkPolicySubject{Namespaces: randomCNPSelector(rng, cnpNamespaceLabels)}
		} else {
			subject = policyinfo.ClusterNetworkPolicySubject{Pods: &policyinfo.NamespacedPod{
				NamespaceSelector: *randomCNPSelector(rng, cnpNamespaceLabels), PodSelector: *randomCNPSelector(rng, cnpPodLabels)}}
		}
		cnp := clusterPolicy(fmt.Sprintf("cnp-%d", i), subject, nil, nil)
		for range rng.Intn(3) {
			var from []policyinfo.ClusterNetworkPolicyIngressPeer
			for range 1 + rng.Intn(2) {
				from = append(from, randomCNPPeer(rng))
			}
			cnp.Spec.Ingress = append(cnp.Spec.Ingress, policyinfo.ClusterNetworkPolicyIngressRule{
				Action: policyinfo.ClusterNetworkPolicyRuleActionAccept, From: from, Ports: randomCNPPorts(rng)})
		}
		for range rng.Intn(3) {
			var to []policyinfo.ClusterNetworkPolicyEgressPeer
			for range 1 + rng.Intn(2) {
				if rng.Intn(4) == 0 {
					to = append(to, policyinfo.ClusterNetworkPolicyEgressPeer{Networks: []policyinfo.CIDR{"10.2.0.0/16"}})
				} else {
					to = append(to, cnpEgressPeer(randomCNPPeer(rng)))
				}
			}
			cnp.Spec.Egress = append(cnp.Spec.Egress, policyinfo.ClusterNetworkPolicyEgressRule{
				Action: policyinfo.ClusterNetworkPolicyRuleActionAccept, To: to, Ports: randomCNPPorts(rng)})
		}
		w.cnps = append(w.cnps, cnp)
	}
	return w
}

func (w *randomCNPWorkload) objects() []client.Object {
	var objs []client.Object
	for _, ns := range w.namespaces {
		objs = append(objs, ns)
	}
	for _, pod := range w.pods {
		objs = append(objs, pod)
	}
	for _, svc := range w.services {
		objs = append(objs, svc)
	}
	for _, cnp := range w.cnps {
		objs = append(objs, cnp)
	}
	return objs
}

// applyRandomEvent applies one pod create, delete or update, or one namespace label update, to the store, and returns
// a description of it and the CNPs the resolver refers for it.
func (w *randomCNPWorkload) applyRandomEvent(t *testing.T, ctx context.Context, rng *rand.Rand,
	r *defaultPolicyReferenceResolver) (string, []policyinfo.ClusterNetworkPolicy) {
	t.Helper()
	var referred []policyinfo.ClusterNetworkPolicy
	var err error
	switch kind := rng.Intn(5); {
	case kind == 0:
		pod := w.newPod(rng)
		require.NoError(t, r.k8sClient.Create(ctx, pod.DeepCopy()))
		w.pods = append(w.pods, pod)
		referred, err = r.GetReferredClusterPoliciesForPod(ctx, pod, nil)
		require.NoError(t, err)
		return "create " + pod.Name, referred
	case kind == 1 && len(w.pods) > 0:
		i := rng.Intn(len(w.pods))
		pod := w.pods[i]
		require.NoError(t, r.k8sClient.Delete(ctx, pod.DeepCopy()))
		w.pods = slices.Delete(w.pods, i, i+1)
		referred, err = r.GetReferredClusterPoliciesForPod(ctx, pod, nil)
		require.NoError(t, err)
		return "delete " + pod.Name, referred
	case kind == 2:
		ns := w.namespaces[rng.Intn(len(w.namespaces))]
		old := ns.DeepCopy()
		ns.Labels = sortedLabels(rng, cnpNamespaceLabels)
		stored := &corev1.Namespace{}
		require.NoError(t, r.k8sClient.Get(ctx, client.ObjectKeyFromObject(ns), stored))
		stored.Labels = ns.Labels
		require.NoError(t, r.k8sClient.Update(ctx, stored))
		referred, err = r.GetReferredClusterPoliciesForNamespace(ctx, ns, old)
		require.NoError(t, err)
		return "relabel namespace " + ns.Name, referred
	default:
		if len(w.pods) == 0 {
			return "none", nil
		}
		pod := w.pods[rng.Intn(len(w.pods))]
		old := pod.DeepCopy()
		pod.Labels = sortedLabels(rng, cnpPodLabels)
		stored := &corev1.Pod{}
		require.NoError(t, r.k8sClient.Get(ctx, client.ObjectKeyFromObject(pod), stored))
		stored.Labels = pod.Labels
		require.NoError(t, r.k8sClient.Update(ctx, stored))
		referred, err = r.GetReferredClusterPoliciesForPod(ctx, pod, old)
		require.NoError(t, err)
		return "relabel " + pod.Name, referred
	}
}

// canonicalCNPResolution renders a CNP's resolved endpoints independently of their order.
func canonicalCNPResolution(ingress, egress []policyinfo.ClusterEndpointInfo, pods []policyinfo.PodEndpoint) string {
	entry := func(e policyinfo.ClusterEndpointInfo) string {
		var ports []string
		for _, p := range e.Ports {
			ports = append(ports, fmt.Sprintf("%v/%v/%v", deref(p.Protocol), deref(p.Port), deref(p.EndPort)))
		}
		sort.Strings(ports)
		return fmt.Sprintf("%s|%s|%s|%s", e.CIDR, e.DomainName, e.Action, strings.Join(ports, ","))
	}
	var in, out, ps []string
	for _, e := range ingress {
		in = append(in, entry(e))
	}
	for _, e := range egress {
		out = append(out, entry(e))
	}
	for _, p := range pods {
		ps = append(ps, fmt.Sprintf("%s/%s/%s", p.Namespace, p.Name, p.PodIP))
	}
	sort.Strings(in)
	sort.Strings(out)
	sort.Strings(ps)
	return strings.Join(in, ";") + "#" + strings.Join(out, ";") + "#" + strings.Join(ps, ";")
}

func deref[T any](p *T) any {
	if p == nil {
		return "nil"
	}
	return *p
}

// An egress pods peer reaches the services in its namespaces, and those are resolved against every pod in the
// namespace. Here a new pod backs the peer's service without matching the peer's pod selector, and its http port
// is one the policy does not allow, so the service's ClusterIP must be dropped. The CNP must be queued.
func TestPolicyReferenceResolver_GetReferredClusterPoliciesForPod_egressServiceBackedByUnselectedPod(t *testing.T) {
	podWithHTTP := func(name string, l map[string]string, ip string, port int32) *corev1.Pod {
		return &corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "team-a", Labels: l},
			Spec:       corev1.PodSpec{Containers: []corev1.Container{{Name: "c", Ports: []corev1.ContainerPort{{Name: "http", ContainerPort: port, Protocol: corev1.ProtocolTCP}}}}},
			Status: corev1.PodStatus{Phase: corev1.PodRunning, PodIP: ip, HostIP: "192.168.0.1",
				Conditions: []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionTrue}}},
		}
	}
	notY := &metav1.LabelSelector{MatchExpressions: []metav1.LabelSelectorRequirement{{Key: "app", Operator: metav1.LabelSelectorOpNotIn, Values: []string{"y"}}}}
	cnp := clusterPolicy("egress-to-service", subjectNamespaces("team", "b"), nil,
		[]policyinfo.ClusterNetworkPolicyEgressPeer{cnpEgressPeer(cnpPodsPeer(labelSelector("team", "a"), notY))})
	cnp.Spec.Egress[0].Ports = &[]policyinfo.ClusterNetworkPolicyPort{{PortNumber: &policyinfo.CNPPort{Protocol: corev1.ProtocolTCP, Port: 8080}}}
	svc := &corev1.Service{
		ObjectMeta: metav1.ObjectMeta{Name: "web", Namespace: "team-a"},
		Spec: corev1.ServiceSpec{ClusterIP: "172.20.0.10", Selector: map[string]string{"tier": "web"},
			Ports: []corev1.ServicePort{{Port: 80, TargetPort: intstr.FromString("http"), Protocol: corev1.ProtocolTCP}}},
	}
	r, tracker := newFakePolicyReferenceResolver(t, interceptor.Funcs{},
		namespaceWithLabels("team-a", map[string]string{"team": "a"}), namespaceWithLabels("team-b", map[string]string{"team": "b"}),
		podWithHTTP("selected", map[string]string{"app": "x", "tier": "web"}, "10.1.0.1", 8080), svc, cnp)
	tracker.UpdateGenericPolicy(cnp)
	cnpResolver := NewClusterNetworkPolicyEndpointsResolver(r.k8sClient, logr.Discard())
	ctx := context.Background()
	resolve := func() string {
		ingress, egress, pods, err := cnpResolver.ResolveClusterNetworkPolicy(ctx, cnp)
		require.NoError(t, err)
		return canonicalCNPResolution(ingress, egress, pods)
	}

	before := resolve()
	unselected := podWithHTTP("unselected", map[string]string{"app": "y", "tier": "web"}, "10.1.0.2", 9090)
	require.NoError(t, r.k8sClient.Create(ctx, unselected.DeepCopy()))
	require.NotEqual(t, before, resolve(), "test setup: the unselected pod must change the CNP's egress")

	got, err := r.GetReferredClusterPoliciesForPod(ctx, unselected, nil)
	require.NoError(t, err)
	assert.Equal(t, []string{"egress-to-service"}, cnpNames(got))
}
