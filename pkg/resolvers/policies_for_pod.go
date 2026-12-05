package resolvers

import (
	"context"

	policyinfo "github.com/aws/amazon-network-policy-controller-k8s/api/v1alpha1"
	"github.com/aws/amazon-network-policy-controller-k8s/pkg/k8s"
	"github.com/pkg/errors"
	corev1 "k8s.io/api/core/v1"
	networking "k8s.io/api/networking/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/sets"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// getReferredPoliciesForPod returns the NetworkPolicies that select the pod, or the pod before the update, as a target
// or a peer. It runs on every pod event, so it matches the selectors the policy tracker parsed when each policy last
// changed, reads the pod's namespace at most once, and reads only the policies that match.
func (r *defaultPolicyReferenceResolver) getReferredPoliciesForPod(ctx context.Context, pod *corev1.Pod, podOld *corev1.Pod) ([]networking.NetworkPolicy, error) {
	nsLabels := r.namespaceLabels(ctx, pod.Namespace)
	refs := policiesSelectingPodInNamespace(pod, podOld, nsLabels, r.policyTracker.RangeNetworkPolicyPodSelectors)
	refs = append(refs, policiesSelectingPodByNamespace(pod, podOld, nsLabels,
		r.policyTracker.GetPoliciesWithNamespaceReferences(), sets.New(refs...), r.policyTracker.GetPolicyNamespaceSelectorPeers)...)

	var referredPolicies []networking.NetworkPolicy
	for _, ref := range refs {
		policy := &networking.NetworkPolicy{}
		if err := r.k8sClient.Get(ctx, ref, policy, client.UnsafeDisableDeepCopy); err != nil {
			if client.IgnoreNotFound(err) != nil {
				return nil, errors.Wrap(err, "failed to get policy")
			}
			r.logger.Info("Policy not found", "reference", ref)
			continue
		}
		referredPolicies = append(referredPolicies, *policy)
	}

	r.logger.V(1).Info("All referred policies", "pod", k8s.NamespacedName(pod), "policies", referredPolicies)
	return referredPolicies, nil
}

// namespaceLabels returns a function that reads the labels of the named namespace the first time it is called. ok is
// false if the namespace cannot be read, in which case no namespaceSelector selects it, as before.
func (r *defaultPolicyReferenceResolver) namespaceLabels(ctx context.Context, name string) func() (labels.Set, bool) {
	var (
		nsLabels labels.Set
		ok       bool
		loaded   bool
	)
	return func() (labels.Set, bool) {
		if !loaded {
			loaded = true
			ns := &corev1.Namespace{}
			if err := r.k8sClient.Get(ctx, types.NamespacedName{Name: name}, ns, client.UnsafeDisableDeepCopy); err != nil {
				r.logger.Info("Unable to get namespace", "ns", name, "err", err)
			} else {
				nsLabels, ok = labels.Set(ns.Labels), true
			}
		}
		return nsLabels, ok
	}
}

// policiesSelectingPodInNamespace returns the policies in the pod's namespace whose own pod selector, or one of whose
// peers, selects the pod or podOld. A pod event that races a policy update may see the previous selectors; the
// update has already queued that policy, and its reconcile resolves the pod from the cache.
func policiesSelectingPodInNamespace(pod, podOld *corev1.Pod, nsLabels func() (labels.Set, bool),
	rangeNamespace func(string, func(string, *PodSelectors))) []types.NamespacedName {
	var matched []types.NamespacedName
	rangeNamespace(pod.Namespace, func(name string, s *PodSelectors) {
		if s.selectsPod(pod, podOld, nsLabels) {
			matched = append(matched, types.NamespacedName{Namespace: pod.Namespace, Name: name})
		}
	})
	return matched
}

// selectsPod reports whether the selectors select the pod, or podOld when it is set. Both are in the policy's namespace.
// A namespaceSelector peer needs the namespace's labels, so they are read only if no other selector matches.
func (s *PodSelectors) selectsPod(pod, podOld *corev1.Pod, nsLabels func() (labels.Set, bool)) bool {
	if s.selectsLabels(pod.Labels) || (podOld != nil && s.selectsLabels(podOld.Labels)) {
		return true
	}
	if len(s.NamespacePeers) == 0 {
		return false
	}
	ns, ok := nsLabels()
	return ok && peersSelectPod(s.NamespacePeers, ns, pod, podOld)
}

func (s *PodSelectors) selectsLabels(podLabels map[string]string) bool {
	set := labels.Set(podLabels)
	if s.Self != nil && s.Self.Matches(set) {
		return true
	}
	for _, pod := range s.Pods {
		if pod.Matches(set) {
			return true
		}
	}
	return false
}

// policiesSelectingPodByNamespace returns the policies in refs, other than those in skip, that have a
// namespaceSelector peer selecting pod or podOld. It matches the peers parsed by the policy tracker. A policy that
// peersOf no longer returns was removed, or lost its namespace references, after refs was read, and is skipped. A pod
// event that races a policy update may see the previous peers; the update has already queued that policy, and its
// reconcile resolves the pod from the cache.
func policiesSelectingPodByNamespace(pod, podOld *corev1.Pod, nsLabels func() (labels.Set, bool),
	refs, skip sets.Set[types.NamespacedName],
	peersOf func(types.NamespacedName) ([]NamespaceSelectorPeer, bool)) []types.NamespacedName {
	var matched []types.NamespacedName
	for ref := range refs {
		if skip.Has(ref) {
			continue
		}
		peers, ok := peersOf(ref)
		if !ok || len(peers) == 0 {
			continue
		}
		ns, ok := nsLabels()
		if !ok {
			return nil
		}
		if peersSelectPod(peers, ns, pod, podOld) {
			matched = append(matched, ref)
		}
	}
	return matched
}

// peersSelectPod reports whether any of the peers selects the pod, or the pod before the update when podOld is set.
func peersSelectPod(peers []NamespaceSelectorPeer, nsLabels labels.Set, pod, podOld *corev1.Pod) bool {
	for _, peer := range peers {
		if peer.Matches(nsLabels, pod.Labels) || (podOld != nil && peer.Matches(nsLabels, podOld.Labels)) {
			return true
		}
	}
	return false
}

// getReferredApplicationNetworkPoliciesForPod is getReferredPoliciesForPod for ApplicationNetworkPolicies.
func (r *defaultPolicyReferenceResolver) getReferredApplicationNetworkPoliciesForPod(ctx context.Context, pod *corev1.Pod, podOld *corev1.Pod) ([]policyinfo.ApplicationNetworkPolicy, error) {
	nsLabels := r.namespaceLabels(ctx, pod.Namespace)
	refs := policiesSelectingPodInNamespace(pod, podOld, nsLabels, r.policyTracker.RangeApplicationNetworkPolicyPodSelectors)
	refs = append(refs, policiesSelectingPodByNamespace(pod, podOld, nsLabels,
		r.policyTracker.GetApplicationNetworkPoliciesWithNamespaceReferences(), sets.New(refs...),
		r.policyTracker.GetApplicationNetworkPolicyNamespaceSelectorPeers)...)

	var referredPolicies []policyinfo.ApplicationNetworkPolicy
	for _, ref := range refs {
		policy := &policyinfo.ApplicationNetworkPolicy{}
		if err := r.k8sClient.Get(ctx, ref, policy, client.UnsafeDisableDeepCopy); err != nil {
			if client.IgnoreNotFound(err) != nil {
				return nil, errors.Wrap(err, "failed to get ANP policy")
			}
			r.logger.Info("ANP Policy not found", "reference", ref)
			continue
		}
		referredPolicies = append(referredPolicies, *policy)
	}

	r.logger.V(1).Info("All referred ANP policies", "pod", k8s.NamespacedName(pod), "policies", referredPolicies)
	return referredPolicies, nil
}
