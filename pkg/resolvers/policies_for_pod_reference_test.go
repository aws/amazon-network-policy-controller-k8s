package resolvers

import (
	"context"

	policyinfo "github.com/aws/amazon-network-policy-controller-k8s/api/v1alpha1"
	"github.com/aws/amazon-network-policy-controller-k8s/pkg/k8s"
	corev1 "k8s.io/api/core/v1"
	networking "k8s.io/api/networking/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// The per-event matching that the pod event path used before it matched the selectors parsed by the policy tracker.
// referenceGetReferredPoliciesForPod and referenceGetReferredANPsForPod build the previous per-event scan from these,
// and the tests compare the tracked-selector path against it.

func (r *defaultPolicyReferenceResolver) isPodMatchesPolicySelector(pod *corev1.Pod, podOld *corev1.Pod, policy *networking.NetworkPolicy) bool {
	ps, err := metav1.LabelSelectorAsSelector(&policy.Spec.PodSelector)
	if err != nil {
		r.logger.Info("Unable to get pod label selector from policy", "policy", k8s.NamespacedName(policy), "err", err)
		return false
	}
	if ps.Matches(labels.Set(pod.Labels)) {
		return true
	}
	if podOld != nil && ps.Matches(labels.Set(podOld.Labels)) {
		return true
	}
	return false
}

func (r *defaultPolicyReferenceResolver) isPodReferredOnIngressEgress(ctx context.Context, pod *corev1.Pod, policy *networking.NetworkPolicy) bool {
	for _, ingRule := range policy.Spec.Ingress {
		for _, peer := range ingRule.From {
			if r.isPodLabelMatchPeer(ctx, pod, &peer, policy.Namespace) {
				return true
			}
		}
	}
	for _, egrRule := range policy.Spec.Egress {
		for _, peer := range egrRule.To {
			if r.isPodLabelMatchPeer(ctx, pod, &peer, policy.Namespace) {
				return true
			}
		}
	}
	return false
}

// TODO: Consider using generics or interfaces to reduce duplication between
// isPodLabelMatchPeer and isPodLabelMatchApplicationNetworkPolicyPeer.
// Both functions have nearly identical logic but work with different peer types.
func (r *defaultPolicyReferenceResolver) isPodLabelMatchPeer(ctx context.Context, pod *corev1.Pod, peer *networking.NetworkPolicyPeer, policyNamespace string) bool {
	if peer.NamespaceSelector != nil {
		ns := &corev1.Namespace{}
		if err := r.k8sClient.Get(ctx, types.NamespacedName{Name: pod.Namespace}, ns, client.UnsafeDisableDeepCopy); err != nil {
			r.logger.Info("Unable to get namespace", "ns", pod.Namespace, "err", err)
			return false
		}
		nsSelector, err := metav1.LabelSelectorAsSelector(peer.NamespaceSelector)
		if err != nil {
			r.logger.Info("Unable to get namespace selector", "selector", peer.NamespaceSelector, "err", err)
			return false
		}
		if !nsSelector.Matches(labels.Set(ns.Labels)) {
			return false
		}

		if peer.PodSelector == nil {
			r.logger.V(1).Info("nsSelector matches ns labels", "selector", nsSelector,
				"ns", ns)
			return true
		}
	} else if pod.Namespace != policyNamespace {
		r.logger.V(1).Info("Pod and policy namespace mismatch", "pod", k8s.NamespacedName(pod),
			"policy ns", policyNamespace)
		return false
	}
	podSelector, err := metav1.LabelSelectorAsSelector(peer.PodSelector)
	if err != nil {
		r.logger.Info("Unable to get pod selector", "err", err)
		return false
	}
	if podSelector.Matches(labels.Set(pod.Labels)) {
		return true
	}
	return false
}

func (r *defaultPolicyReferenceResolver) isPodMatchesANPPolicySelector(pod *corev1.Pod, podOld *corev1.Pod, policy *policyinfo.ApplicationNetworkPolicy) bool {
	ps, err := metav1.LabelSelectorAsSelector(&policy.Spec.PodSelector)
	if err != nil {
		r.logger.Info("Unable to get pod label selector from ANP policy", "policy", k8s.NamespacedName(policy), "err", err)
		return false
	}
	if ps.Matches(labels.Set(pod.Labels)) {
		return true
	}
	if podOld != nil && ps.Matches(labels.Set(podOld.Labels)) {
		return true
	}
	return false
}

func (r *defaultPolicyReferenceResolver) isPodReferredOnANPIngressEgress(ctx context.Context, pod *corev1.Pod, policy *policyinfo.ApplicationNetworkPolicy) bool {
	for _, ingRule := range policy.Spec.Ingress {
		for _, peer := range ingRule.From {
			if r.isPodLabelMatchPeer(ctx, pod, &peer, policy.Namespace) {
				return true
			}
		}
	}
	for _, egrRule := range policy.Spec.Egress {
		for _, peer := range egrRule.To {
			if r.isPodLabelMatchApplicationNetworkPolicyPeer(ctx, pod, &peer, policy.Namespace) {
				return true
			}
		}
	}
	return false
}

func (r *defaultPolicyReferenceResolver) isPodLabelMatchApplicationNetworkPolicyPeer(ctx context.Context, pod *corev1.Pod, peer *policyinfo.ApplicationNetworkPolicyPeer, policyNamespace string) bool {
	if peer.NamespaceSelector != nil {
		ns := &corev1.Namespace{}
		if err := r.k8sClient.Get(ctx, types.NamespacedName{Name: pod.Namespace}, ns, client.UnsafeDisableDeepCopy); err != nil {
			r.logger.Info("Unable to get namespace", "ns", pod.Namespace, "err", err)
			return false
		}
		nsSelector, err := metav1.LabelSelectorAsSelector(peer.NamespaceSelector)
		if err != nil {
			r.logger.Info("Unable to get namespace selector", "selector", peer.NamespaceSelector, "err", err)
			return false
		}
		if !nsSelector.Matches(labels.Set(ns.Labels)) {
			return false
		}

		if peer.PodSelector == nil {
			r.logger.Info("nsSelector matches ns labels", "selector", nsSelector,
				"ns", ns)
			return true
		}
	} else if pod.Namespace != policyNamespace {
		r.logger.Info("Pod and ANP policy namespace mismatch", "pod", k8s.NamespacedName(pod),
			"policy ns", policyNamespace)
		return false
	}
	podSelector, err := metav1.LabelSelectorAsSelector(peer.PodSelector)
	if err != nil {
		r.logger.Info("Unable to get pod selector", "err", err)
		return false
	}
	if podSelector.Matches(labels.Set(pod.Labels)) {
		return true
	}
	return false
}
