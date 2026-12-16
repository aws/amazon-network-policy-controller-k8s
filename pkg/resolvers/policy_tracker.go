package resolvers

import (
	"sync"

	policyinfo "github.com/aws/amazon-network-policy-controller-k8s/api/v1alpha1"
	"github.com/aws/amazon-network-policy-controller-k8s/pkg/k8s"
	"github.com/go-logr/logr"
	networking "k8s.io/api/networking/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/sets"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

type PolicyTracker interface {
	UpdatePolicy(policy *networking.NetworkPolicy)
	RemovePolicy(policy *networking.NetworkPolicy)
	UpdateGenericPolicy(obj client.Object)
	RemoveGenericPolicy(obj client.Object)
	GetPoliciesWithNamespaceReferences() sets.Set[types.NamespacedName]
	GetPoliciesWithEgressRules() sets.Set[types.NamespacedName]
	GetApplicationNetworkPoliciesWithNamespaceReferences() sets.Set[types.NamespacedName]
	GetApplicationNetworkPoliciesWithEgressRules() sets.Set[types.NamespacedName]
	// GetPolicyNamespaceSelectorPeers returns the namespaceSelector peers of a NetworkPolicy tracked with namespace
	// references, parsed when the policy was last updated. ok is false if the policy is not tracked. Callers must not
	// modify the returned slice.
	GetPolicyNamespaceSelectorPeers(ref types.NamespacedName) (peers []NamespaceSelectorPeer, ok bool)
	// GetApplicationNetworkPolicyNamespaceSelectorPeers is GetPolicyNamespaceSelectorPeers for an ANP.
	GetApplicationNetworkPolicyNamespaceSelectorPeers(ref types.NamespacedName) (peers []NamespaceSelectorPeer, ok bool)
	// RangeNetworkPolicyPodSelectors calls fn with the name and parsed pod selectors of every NetworkPolicy in
	// namespace. fn must not modify the selectors or call back into the tracker.
	RangeNetworkPolicyPodSelectors(namespace string, fn func(name string, s *PodSelectors))
	// RangeApplicationNetworkPolicyPodSelectors is RangeNetworkPolicyPodSelectors for ApplicationNetworkPolicies.
	RangeApplicationNetworkPolicyPodSelectors(namespace string, fn func(name string, s *PodSelectors))
}

// NamespaceSelectorPeer is a policy peer with a namespaceSelector, with its selectors parsed. Pod is nil when the peer
// has no podSelector, in which case it selects every pod in the namespaces it selects.
type NamespaceSelectorPeer struct {
	Namespace labels.Selector
	Pod       labels.Selector
}

// Matches reports whether the peer selects a pod with podLabels in a namespace with nsLabels.
func (p NamespaceSelectorPeer) Matches(nsLabels, podLabels labels.Set) bool {
	return p.Namespace.Matches(nsLabels) && (p.Pod == nil || p.Pod.Matches(podLabels))
}

func NewPolicyTracker(logger logr.Logger) PolicyTracker {
	return &defaultPolicyTracker{
		logger: logger,
	}
}

var _ PolicyTracker = (*defaultPolicyTracker)(nil)

type defaultPolicyTracker struct {
	logger logr.Logger
	// namespacedPolicies and namespacedANP map each policy with namespace references to its parsed
	// []NamespaceSelectorPeer, so that the pod event path does not read or parse the policy.
	namespacedPolicies  sync.Map
	egressRulesPolicies sync.Map
	namespacedANP       sync.Map
	egressRulesANP      sync.Map
	namespacedCNP       sync.Map
	egressRulesCNP      sync.Map
	// npPodSelectors and anpPodSelectors keep every policy's parsed PodSelectors by namespace, so that the pod event
	// path does not list a namespace's policies or parse their selectors.
	npPodSelectors  podSelectorIndex
	anpPodSelectors podSelectorIndex
}

// TODO: consolidation the tracker for NP, ANP and CNP
// UpdateGenericPolicy handles NetworkPolicy, ApplicationNetworkPolicy, and ClusterNetworkPolicy
func (t *defaultPolicyTracker) UpdateGenericPolicy(obj client.Object) {
	switch policy := obj.(type) {
	case *networking.NetworkPolicy:
		t.UpdatePolicy(policy)
	case *policyinfo.ApplicationNetworkPolicy:
		t.updateANP(policy)
	case *policyinfo.ClusterNetworkPolicy:
		t.updateCNP(policy)
	}
}

// RemoveGenericPolicy handles NetworkPolicy, ApplicationNetworkPolicy, and ClusterNetworkPolicy
func (t *defaultPolicyTracker) RemoveGenericPolicy(obj client.Object) {
	switch policy := obj.(type) {
	case *networking.NetworkPolicy:
		t.RemovePolicy(policy)
	case *policyinfo.ApplicationNetworkPolicy:
		t.removeANP(policy)
	case *policyinfo.ClusterNetworkPolicy:
		t.removeCNP(policy)
	}
}

func (t *defaultPolicyTracker) updateANP(policy *policyinfo.ApplicationNetworkPolicy) {
	selectors := t.applicationNetworkPolicyPodSelectors(policy)
	t.anpPodSelectors.store(policy.Namespace, policy.Name, selectors)
	if t.containsANPNamespaceReference(policy) {
		t.logger.V(1).Info("ANP contains ns references", "policy", k8s.NamespacedName(policy))
		t.namespacedANP.Store(k8s.NamespacedName(policy), selectors.NamespacePeers)
	} else {
		t.logger.V(1).Info("ANP no ns references, remove tracking", "policy", k8s.NamespacedName(policy))
		t.namespacedANP.Delete(k8s.NamespacedName(policy))
	}
	if t.containsANPEgressRules(policy) {
		t.logger.V(1).Info("ANP contains egress rules", "policy", k8s.NamespacedName(policy))
		t.egressRulesANP.Store(k8s.NamespacedName(policy), true)
	} else {
		t.logger.V(1).Info("ANP no egress rules, remove tracking", "policy", k8s.NamespacedName(policy))
		t.egressRulesANP.Delete(k8s.NamespacedName(policy))
	}
}

func (t *defaultPolicyTracker) removeANP(policy *policyinfo.ApplicationNetworkPolicy) {
	t.logger.V(1).Info("remove ANP from tracking", "policy", k8s.NamespacedName(policy))
	t.anpPodSelectors.delete(policy.Namespace, policy.Name)
	t.namespacedANP.Delete(k8s.NamespacedName(policy))
	t.egressRulesANP.Delete(k8s.NamespacedName(policy))
}

func (t *defaultPolicyTracker) containsANPNamespaceReference(policy *policyinfo.ApplicationNetworkPolicy) bool {
	for _, ingRule := range policy.Spec.Ingress {
		for _, peer := range ingRule.From {
			if peer.NamespaceSelector != nil {
				return true
			}
		}
	}
	for _, egrRule := range policy.Spec.Egress {
		for _, peer := range egrRule.To {
			if peer.NamespaceSelector != nil {
				return true
			}
		}
	}
	return false
}

func (t *defaultPolicyTracker) containsANPEgressRules(policy *policyinfo.ApplicationNetworkPolicy) bool {
	return len(policy.Spec.Egress) > 0
}

// UpdatePolicy updates the policy tracker with the given policy
func (t *defaultPolicyTracker) UpdatePolicy(policy *networking.NetworkPolicy) {
	selectors := t.networkPolicyPodSelectors(policy)
	t.npPodSelectors.store(policy.Namespace, policy.Name, selectors)
	if t.containsNamespaceReference(policy) {
		t.logger.V(1).Info("policy contains ns references", "policy", k8s.NamespacedName(policy))
		t.namespacedPolicies.Store(k8s.NamespacedName(policy), selectors.NamespacePeers)
	} else {
		t.logger.V(1).Info("no ns references, remove tracking", "policy", k8s.NamespacedName(policy))
		t.namespacedPolicies.Delete(k8s.NamespacedName(policy))
	}
	if t.containsEgressRules(policy) {
		t.logger.V(1).Info("policy contains egress rules", "policy", k8s.NamespacedName(policy))
		t.egressRulesPolicies.Store(k8s.NamespacedName(policy), true)
	} else {
		t.logger.V(1).Info("no egress rules, remove tracking", "policy", k8s.NamespacedName(policy))
		t.egressRulesPolicies.Delete(k8s.NamespacedName(policy))
	}
}

// RemovePolicy removes the given policy from the policy tracker during deletion
func (t *defaultPolicyTracker) RemovePolicy(policy *networking.NetworkPolicy) {
	t.logger.V(1).Info("remove from tracking", "policy", k8s.NamespacedName(policy))
	t.npPodSelectors.delete(policy.Namespace, policy.Name)
	t.namespacedPolicies.Delete(k8s.NamespacedName(policy))
	t.egressRulesPolicies.Delete(k8s.NamespacedName(policy))
}

// GetPolicyNamespaceSelectorPeers implements PolicyTracker.
func (t *defaultPolicyTracker) GetPolicyNamespaceSelectorPeers(
	ref types.NamespacedName) ([]NamespaceSelectorPeer, bool) {
	return loadNamespaceSelectorPeers(&t.namespacedPolicies, ref)
}

// GetApplicationNetworkPolicyNamespaceSelectorPeers implements PolicyTracker.
func (t *defaultPolicyTracker) GetApplicationNetworkPolicyNamespaceSelectorPeers(
	ref types.NamespacedName) ([]NamespaceSelectorPeer, bool) {
	return loadNamespaceSelectorPeers(&t.namespacedANP, ref)
}

func loadNamespaceSelectorPeers(m *sync.Map, ref types.NamespacedName) ([]NamespaceSelectorPeer, bool) {
	v, ok := m.Load(ref)
	if !ok {
		return nil, false
	}
	peers, ok := v.([]NamespaceSelectorPeer)
	return peers, ok
}

// networkPolicyPodSelectors parses a NetworkPolicy's pod selector and its ingress and egress peers. Its
// NamespacePeers are also the namespaceSelector peers the cross-namespace pod path matches.
func (t *defaultPolicyTracker) networkPolicyPodSelectors(policy *networking.NetworkPolicy) *PodSelectors {
	selectors := t.newPodSelectors(policy, &policy.Spec.PodSelector)
	for _, ingRule := range policy.Spec.Ingress {
		for _, peer := range ingRule.From {
			t.addPodSelectorPeer(selectors, policy, peer.NamespaceSelector, peer.PodSelector)
		}
	}
	for _, egrRule := range policy.Spec.Egress {
		for _, peer := range egrRule.To {
			t.addPodSelectorPeer(selectors, policy, peer.NamespaceSelector, peer.PodSelector)
		}
	}
	return selectors
}

// applicationNetworkPolicyPodSelectors is networkPolicyPodSelectors for an ApplicationNetworkPolicy.
func (t *defaultPolicyTracker) applicationNetworkPolicyPodSelectors(policy *policyinfo.ApplicationNetworkPolicy) *PodSelectors {
	selectors := t.newPodSelectors(policy, &policy.Spec.PodSelector)
	for _, ingRule := range policy.Spec.Ingress {
		for _, peer := range ingRule.From {
			t.addPodSelectorPeer(selectors, policy, peer.NamespaceSelector, peer.PodSelector)
		}
	}
	for _, egrRule := range policy.Spec.Egress {
		for _, peer := range egrRule.To {
			t.addPodSelectorPeer(selectors, policy, peer.NamespaceSelector, peer.PodSelector)
		}
	}
	return selectors
}

// newPodSelectors returns the PodSelectors of a policy with the given pod selector and no peers yet. A pod selector
// that does not parse selects no pod, as before.
func (t *defaultPolicyTracker) newPodSelectors(policy client.Object, podSelector *metav1.LabelSelector) *PodSelectors {
	self, err := metav1.LabelSelectorAsSelector(podSelector)
	if err != nil {
		t.logger.Info("Unable to get pod label selector from policy", "policy", k8s.NamespacedName(policy), "err", err)
		self = nil
	}
	return &PodSelectors{Self: self}
}

// addPodSelectorPeer adds a peer to the policy's PodSelectors. A peer with a namespaceSelector is a namespace peer; a
// peer with only a podSelector selects pods in the policy's own namespace; any other peer selects no pod. A peer whose
// selectors do not parse is left out, since it cannot select any pod.
func (t *defaultPolicyTracker) addPodSelectorPeer(selectors *PodSelectors, policy client.Object,
	nsSelector, podSelector *metav1.LabelSelector) {
	if nsSelector != nil {
		selectors.NamespacePeers = t.appendNamespaceSelectorPeer(selectors.NamespacePeers, policy, nsSelector, podSelector)
		return
	}
	if podSelector == nil {
		return
	}
	pod, err := metav1.LabelSelectorAsSelector(podSelector)
	if err != nil {
		t.logger.Info("Unable to get pod selector", "policy", k8s.NamespacedName(policy), "selector", podSelector,
			"err", err)
		return
	}
	selectors.Pods = append(selectors.Pods, pod)
}

// appendNamespaceSelectorPeer appends the peer with the given selectors if it has a namespaceSelector. A peer whose
// selectors do not parse is left out, since it cannot select any pod.
func (t *defaultPolicyTracker) appendNamespaceSelectorPeer(peers []NamespaceSelectorPeer, policy client.Object,
	nsSelector, podSelector *metav1.LabelSelector) []NamespaceSelectorPeer {
	if nsSelector == nil {
		return peers
	}
	ns, err := metav1.LabelSelectorAsSelector(nsSelector)
	if err != nil {
		t.logger.Info("Unable to get namespace selector", "policy", k8s.NamespacedName(policy), "selector", nsSelector,
			"err", err)
		return peers
	}
	peer := NamespaceSelectorPeer{Namespace: ns}
	if podSelector != nil {
		if peer.Pod, err = metav1.LabelSelectorAsSelector(podSelector); err != nil {
			t.logger.Info("Unable to get pod selector", "policy", k8s.NamespacedName(policy), "selector", podSelector,
				"err", err)
			return peers
		}
	}
	return append(peers, peer)
}

// GetPoliciesWithNamespaceReferences returns the set of policies that have namespace references in the ingress/egress rules
func (t *defaultPolicyTracker) GetPoliciesWithNamespaceReferences() sets.Set[types.NamespacedName] {
	policies := sets.Set[types.NamespacedName]{}
	t.namespacedPolicies.Range(func(k, _ interface{}) bool {
		policies.Insert(k.(types.NamespacedName))
		return true
	})
	return policies
}

// GetPoliciesWithEgressRules returns the set of policies that have egress rules
func (t *defaultPolicyTracker) GetPoliciesWithEgressRules() sets.Set[types.NamespacedName] {
	policies := sets.Set[types.NamespacedName]{}
	t.egressRulesPolicies.Range(func(k, _ interface{}) bool {
		policies.Insert(k.(types.NamespacedName))
		return true
	})
	return policies
}

func (t *defaultPolicyTracker) containsNamespaceReference(policy *networking.NetworkPolicy) bool {
	for _, ingRule := range policy.Spec.Ingress {
		for _, peer := range ingRule.From {
			if peer.NamespaceSelector != nil {
				return true
			}
		}
	}
	for _, egrRule := range policy.Spec.Egress {
		for _, peer := range egrRule.To {
			if peer.NamespaceSelector != nil {
				return true
			}
		}
	}
	return false
}

func (t *defaultPolicyTracker) containsEgressRules(policy *networking.NetworkPolicy) bool {
	return len(policy.Spec.Egress) > 0
}

// GetApplicationNetworkPoliciesWithNamespaceReferences returns the set of ANPs that have namespace references
func (t *defaultPolicyTracker) GetApplicationNetworkPoliciesWithNamespaceReferences() sets.Set[types.NamespacedName] {
	policies := sets.Set[types.NamespacedName]{}
	t.namespacedANP.Range(func(k, _ interface{}) bool {
		policies.Insert(k.(types.NamespacedName))
		return true
	})
	return policies
}

// GetApplicationNetworkPoliciesWithEgressRules returns the set of ANPs that have egress rules
func (t *defaultPolicyTracker) GetApplicationNetworkPoliciesWithEgressRules() sets.Set[types.NamespacedName] {
	policies := sets.Set[types.NamespacedName]{}
	t.egressRulesANP.Range(func(k, _ interface{}) bool {
		policies.Insert(k.(types.NamespacedName))
		return true
	})
	return policies
}

func (t *defaultPolicyTracker) updateCNP(policy *policyinfo.ClusterNetworkPolicy) {
	policyName := types.NamespacedName{Name: policy.Name}
	// CNP is cluster-wide, always assume it has namespace references
	t.logger.V(1).Info("CNP is cluster-wide, tracking for ns references", "policy", policyName)
	t.namespacedCNP.Store(policyName, true)

	if t.containsCNPEgressRules(policy) {
		t.logger.V(1).Info("CNP contains egress rules", "policy", policyName)
		t.egressRulesCNP.Store(policyName, true)
	} else {
		t.logger.V(1).Info("CNP no egress rules, remove tracking", "policy", policyName)
		t.egressRulesCNP.Delete(policyName)
	}
}

func (t *defaultPolicyTracker) removeCNP(policy *policyinfo.ClusterNetworkPolicy) {
	policyName := types.NamespacedName{Name: policy.Name}
	t.logger.V(1).Info("remove CNP from tracking", "policy", policyName)
	t.namespacedCNP.Delete(policyName)
	t.egressRulesCNP.Delete(policyName)
}

func (t *defaultPolicyTracker) containsCNPEgressRules(policy *policyinfo.ClusterNetworkPolicy) bool {
	return len(policy.Spec.Egress) > 0
}

// PodSelectors are a policy's own pod selector and its peers that can select pods in the policy's namespace, parsed
// when the policy was last updated.
type PodSelectors struct {
	// Self is the policy's podSelector, or nil if it does not parse, in which case it selects no pod.
	Self labels.Selector
	// Pods are the podSelectors of the peers without a namespaceSelector. They select pods in the policy's namespace.
	Pods []labels.Selector
	// NamespacePeers are the peers with a namespaceSelector. They select pods in any namespace they match, the
	// policy's own included.
	NamespacePeers []NamespaceSelectorPeer
}

// RangeNetworkPolicyPodSelectors implements PolicyTracker.
func (t *defaultPolicyTracker) RangeNetworkPolicyPodSelectors(namespace string, fn func(name string, s *PodSelectors)) {
	t.npPodSelectors.rangeNamespace(namespace, fn)
}

// RangeApplicationNetworkPolicyPodSelectors implements PolicyTracker.
func (t *defaultPolicyTracker) RangeApplicationNetworkPolicyPodSelectors(namespace string,
	fn func(name string, s *PodSelectors)) {
	t.anpPodSelectors.rangeNamespace(namespace, fn)
}

// podSelectorIndex keeps the PodSelectors of the policies of one kind, by namespace and name. Its zero value is ready
// to use.
type podSelectorIndex struct {
	mu          sync.RWMutex
	byNamespace map[string]map[string]*PodSelectors
}

func (x *podSelectorIndex) store(namespace, name string, s *PodSelectors) {
	x.mu.Lock()
	defer x.mu.Unlock()
	if x.byNamespace == nil {
		x.byNamespace = map[string]map[string]*PodSelectors{}
	}
	policies := x.byNamespace[namespace]
	if policies == nil {
		policies = map[string]*PodSelectors{}
		x.byNamespace[namespace] = policies
	}
	policies[name] = s
}

func (x *podSelectorIndex) delete(namespace, name string) {
	x.mu.Lock()
	defer x.mu.Unlock()
	policies := x.byNamespace[namespace]
	delete(policies, name)
	if len(policies) == 0 {
		delete(x.byNamespace, namespace)
	}
}

// rangeNamespace calls fn for each policy in namespace while holding the read lock, so fn must not call back into
// the tracker.
func (x *podSelectorIndex) rangeNamespace(namespace string, fn func(name string, s *PodSelectors)) {
	x.mu.RLock()
	defer x.mu.RUnlock()
	for name, s := range x.byNamespace[namespace] {
		fn(name, s)
	}
}
