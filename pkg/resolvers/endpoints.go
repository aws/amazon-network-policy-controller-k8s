package resolvers

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	stderrors "errors"
	"fmt"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"

	policyinfo "github.com/aws/amazon-network-policy-controller-k8s/api/v1alpha1"
	"github.com/aws/amazon-network-policy-controller-k8s/pkg/k8s"
	"github.com/go-logr/logr"
	"github.com/pkg/errors"
	"golang.org/x/exp/maps"
	corev1 "k8s.io/api/core/v1"
	networking "k8s.io/api/networking/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/intstr"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

type EndpointsResolver interface {
	// Resolve returns the resolved endpoints for the given policy ingress, egress rules and pod selector labels.
	Resolve(ctx context.Context, policy *networking.NetworkPolicy) ([]policyinfo.EndpointInfo, []policyinfo.EndpointInfo,
		[]policyinfo.PodEndpoint, error)

	// ResolveGroups is Resolve with the ingress rules and target pods partitioned by the ports
	// each pod resolved. The second return holds the ingress rules that do not vary by pod, and
	// the third the egress rules, both of which apply to every selected pod.
	ResolveGroups(ctx context.Context, policy *networking.NetworkPolicy) ([]IngressGroup,
		[]policyinfo.EndpointInfo, []policyinfo.EndpointInfo, error)

	// ResolvePodPorts resolves a rule's ports against one pod, so a caller that groups pods by
	// what they resolved sees each pod's own ports rather than the union across pods.
	ResolvePodPorts(pod corev1.Pod, ports []networking.NetworkPolicyPort) []policyinfo.Port
}

// NewEndpointsResolver constructs a new defaultEndpointsResolver
func NewEndpointsResolver(k8sClient client.Client, logger logr.Logger) *defaultEndpointsResolver {
	return &defaultEndpointsResolver{
		k8sClient: k8sClient,
		logger:    logger,
	}
}

var _ EndpointsResolver = (*defaultEndpointsResolver)(nil)

type defaultEndpointsResolver struct {
	k8sClient client.Client
	logger    logr.Logger
}

func (r *defaultEndpointsResolver) Resolve(ctx context.Context, policy *networking.NetworkPolicy) ([]policyinfo.EndpointInfo,
	[]policyinfo.EndpointInfo, []policyinfo.PodEndpoint, error) {
	var (
		ingressEndpoints     []policyinfo.EndpointInfo
		egressEndpoints      []policyinfo.EndpointInfo
		podSelectorEndpoints []policyinfo.PodEndpoint
		ingressErr           error
		egressErr            error
		podSelectorErr       error
		wg                   sync.WaitGroup
	)

	wg.Add(3)
	go func() {
		defer wg.Done()
		ingressEndpoints, ingressErr = r.computeIngressEndpoints(ctx, policy)
	}()
	go func() {
		defer wg.Done()
		egressEndpoints, egressErr = r.computeEgressEndpoints(ctx, policy)
	}()
	go func() {
		defer wg.Done()
		podSelectorEndpoints, podSelectorErr = r.computePodSelectorEndpoints(ctx, policy)
	}()
	wg.Wait()

	if err := stderrors.Join(ingressErr, egressErr, podSelectorErr); err != nil {
		return nil, nil, nil, err
	}

	r.logger.Info("Resolved endpoints", "policy", k8s.NamespacedName(policy), "ingress", len(ingressEndpoints), "egress",
		len(egressEndpoints), "pod selector endpoints", len(podSelectorEndpoints))

	return ingressEndpoints, egressEndpoints, podSelectorEndpoints, nil
}

// computeIngressEndpoints resolves ingress rules following the NetworkPolicy schema structure.
// In the NP schema, ports and from (peers) are siblings at the rule level — ports apply equally
// to all peers. This function resolves ports once per rule, then resolves peers using those ports.
func (r *defaultEndpointsResolver) computeIngressEndpoints(ctx context.Context, policy *networking.NetworkPolicy) ([]policyinfo.EndpointInfo, error) {
	endpoints, err := r.buildIngressEndpoints(ctx, policy, func(_ int, rule networking.NetworkPolicyIngressRule) ([]policyinfo.Port, bool) {
		return r.resolveIngressPorts(ctx, policy, rule.Ports), true
	})
	if err != nil {
		return nil, err
	}
	r.logger.V(1).Info("Resolved ingress rules", "policy", k8s.NamespacedName(policy), "addresses", endpoints)
	return endpoints, nil
}

// buildIngressEndpoints walks the policy's ingress rules and peers, taking each rule's resolved
// ports from portsFor. Shared by the union path and the per-group path so the peer walk has one
// implementation. A rule portsFor declines is left out, which is how the group and shared passes
// each take their half of the rules.
func (r *defaultEndpointsResolver) buildIngressEndpoints(ctx context.Context, policy *networking.NetworkPolicy,
	portsFor func(int, networking.NetworkPolicyIngressRule) ([]policyinfo.Port, bool)) ([]policyinfo.EndpointInfo, error) {
	// The apiserver defaults spec.policyTypes on admission, so a missing entry
	// here means the direction is intentionally not enforced — skip even if
	// spec.ingress is populated.
	if !slices.Contains(policy.Spec.PolicyTypes, networking.PolicyTypeIngress) {
		return nil, nil
	}
	var ingressEndpoints []policyinfo.EndpointInfo
	for i, rule := range policy.Spec.Ingress {
		resolvedPorts, include := portsFor(i, rule)
		if !include {
			continue
		}
		r.logger.V(1).Info("computing ingress addresses", "peers", rule.From)

		if len(rule.Ports) != 0 && len(resolvedPorts) == 0 {
			r.logger.Info("Couldn't resolve any ports for ingress rule, skipping",
				"policy", k8s.NamespacedName(policy), "ports", rule.Ports)
			continue
		}

		// Step 2: Resolve peers using the pre-computed ports.
		if rule.From == nil {
			// nil From means allow from all sources
			ingressEndpoints = append(ingressEndpoints, r.buildAllowAllIngress(resolvedPorts)...)
			continue
		}

		for _, peer := range rule.From {
			if peer.IPBlock != nil {
				ingressEndpoints = append(ingressEndpoints, r.buildIPBlockEndpoint(peer.IPBlock, resolvedPorts))
				continue
			}

			namespaces, err := r.resolvePeerNamespaces(ctx, policy.Namespace, peer)
			if err != nil {
				return nil, fmt.Errorf("resolving ingress peers: %w", err)
			}

			for _, ns := range namespaces {
				pods, err := r.listMatchingPods(ctx, ns, peer.PodSelector)
				if err != nil {
					r.logger.Info("Unable to List Pods", "err", err)
					continue
				}
				for _, pod := range pods {
					if !k8s.IsPodNetworkReady(&pod) {
						continue
					}
					ingressEndpoints = append(ingressEndpoints, policyinfo.EndpointInfo{
						CIDR:  policyinfo.NetworkAddress(k8s.GetPodIP(&pod)),
						Ports: resolvedPorts,
					})
				}
			}
		}
	}
	return ingressEndpoints, nil
}

// resolveIngressPorts resolves the port list for an ingress rule. Named ports are resolved against
// the destination pods (pods the policy applies to).
func (r *defaultEndpointsResolver) resolveIngressPorts(ctx context.Context, policy *networking.NetworkPolicy,
	ports []networking.NetworkPolicyPort) []policyinfo.Port {
	if len(ports) == 0 {
		return nil
	}

	hasNamedPorts := false
	for _, port := range ports {
		if port.Port != nil && port.Port.Type == intstr.String {
			hasNamedPorts = true
			break
		}
	}

	// If all ports are numeric or nil, resolve without listing pods
	if !hasNamedPorts {
		var portList []policyinfo.Port
		for _, port := range ports {
			portInfo := r.convertToPolicyInfoPortForCIDRs(port)
			if portInfo != nil {
				portList = append(portList, *portInfo)
			}
		}
		return portList
	}

	// Has named ports — resolve from destination pods
	return r.getIngressRulesPorts(ctx, policy.Namespace, &policy.Spec.PodSelector, ports)
}

// buildAllowAllIngress returns EndpointInfo entries for 0.0.0.0/0 and ::/0 with the given ports.
func (r *defaultEndpointsResolver) buildAllowAllIngress(ports []policyinfo.Port) []policyinfo.EndpointInfo {
	return []policyinfo.EndpointInfo{
		{CIDR: "0.0.0.0/0", Ports: ports},
		{CIDR: "::/0", Ports: ports},
	}
}

// buildIPBlockEndpoint converts an IPBlock peer into an EndpointInfo entry with the given ports.
func (r *defaultEndpointsResolver) buildIPBlockEndpoint(ipBlock *networking.IPBlock, ports []policyinfo.Port) policyinfo.EndpointInfo {
	var except []policyinfo.NetworkAddress
	for _, ea := range ipBlock.Except {
		except = append(except, policyinfo.NetworkAddress(ea))
	}
	return policyinfo.EndpointInfo{
		CIDR:   policyinfo.NetworkAddress(ipBlock.CIDR),
		Except: except,
		Ports:  ports,
	}
}

// computeEgressEndpoints resolves egress rules following the NetworkPolicy schema structure.
// Ports and to (peers) are siblings at the rule level. Unlike ingress, named ports for egress
// are resolved per destination pod since different pods may expose different container ports.
// Service ClusterIP resolution is fused into the same peer/namespace iteration to avoid
// duplicate resolveNamespaces calls.
func (r *defaultEndpointsResolver) computeEgressEndpoints(ctx context.Context, policy *networking.NetworkPolicy) ([]policyinfo.EndpointInfo, error) {
	if !slices.Contains(policy.Spec.PolicyTypes, networking.PolicyTypeEgress) {
		return nil, nil
	}
	var egressEndpoints []policyinfo.EndpointInfo
	for _, rule := range policy.Spec.Egress {
		r.logger.V(1).Info("computing egress addresses", "peers", rule.To)

		// nil To means allow to all destinations
		if rule.To == nil {
			egressEndpoints = append(egressEndpoints, r.buildAllowAllEgress(rule.Ports)...)
			continue
		}

		// Pre-compute CIDR-compatible ports once per rule (named ports excluded
		// since there's no specific destination to resolve them against).
		var cidrPorts []policyinfo.Port
		for _, port := range rule.Ports {
			if portInfo := r.convertToPolicyInfoPortForCIDRs(port); portInfo != nil {
				cidrPorts = append(cidrPorts, *portInfo)
			}
		}

		for _, peer := range rule.To {
			if peer.IPBlock != nil {
				if len(rule.Ports) != 0 && len(cidrPorts) == 0 {
					r.logger.Info("Couldn't resolve ports from given CIDR list, skipping peer", "peer", peer)
					continue
				}
				egressEndpoints = append(egressEndpoints, r.buildIPBlockEndpoint(peer.IPBlock, cidrPorts))
				continue
			}

			namespaces, err := r.resolvePeerNamespaces(ctx, policy.Namespace, peer)
			if err != nil {
				return nil, fmt.Errorf("resolving egress peers: %w", err)
			}

			for _, ns := range namespaces {
				// Pod endpoints: list matching pods, resolve ports per destination pod
				pods, err := r.listMatchingPods(ctx, ns, peer.PodSelector)
				if err != nil {
					r.logger.Info("Unable to List Pods", "err", err)
				} else {
					for _, pod := range pods {
						if !k8s.IsPodNetworkReady(&pod) {
							continue
						}
						portList := r.getPortList(pod, rule.Ports)
						if len(rule.Ports) != len(portList) && len(portList) == 0 {
							r.logger.Info("Couldn't get matched port list from the pod",
								"pod", k8s.NamespacedName(&pod), "expectedPorts", rule.Ports)
							continue
						}
						egressEndpoints = append(egressEndpoints, policyinfo.EndpointInfo{
							CIDR:  policyinfo.NetworkAddress(k8s.GetPodIP(&pod)),
							Ports: portList,
						})
					}
				}

				// Service ClusterIP resolution for the same namespace.
				// Services whose selector matches the NP peer's podSelector should have
				// their ClusterIPs added to handle eBPF probe limitations post-DNAT.
				egressEndpoints = append(egressEndpoints, r.getMatchingServiceClusterIPs(ctx, peer.PodSelector, ns, rule.Ports)...)
			}
		}
	}
	r.logger.V(1).Info("Resolved egress rules", "policy", k8s.NamespacedName(policy), "addresses", egressEndpoints)
	return egressEndpoints, nil
}

// buildAllowAllEgress returns EndpointInfo entries for 0.0.0.0/0 and ::/0 with the given ports.
// Named ports are skipped since there's no specific destination to resolve them against.
func (r *defaultEndpointsResolver) buildAllowAllEgress(ports []networking.NetworkPolicyPort) []policyinfo.EndpointInfo {
	var portList []policyinfo.Port
	for _, port := range ports {
		if portInfo := r.convertToPolicyInfoPortForCIDRs(port); portInfo != nil {
			portList = append(portList, *portInfo)
		}
	}
	if len(ports) != 0 && len(portList) == 0 {
		return nil
	}
	return []policyinfo.EndpointInfo{
		{CIDR: "0.0.0.0/0", Ports: portList},
		{CIDR: "::/0", Ports: portList},
	}
}

func (r *defaultEndpointsResolver) computePodSelectorEndpoints(ctx context.Context, policy *networking.NetworkPolicy) ([]policyinfo.PodEndpoint, error) {
	var podEndpoints []policyinfo.PodEndpoint
	var skippedHostNetworkPods []string
	podSelector, err := metav1.LabelSelectorAsSelector(&policy.Spec.PodSelector)
	if err != nil {
		return nil, errors.Wrap(err, "unable to get pod selector")
	}
	podList := &corev1.PodList{}
	if err := r.k8sClient.List(ctx, podList, &client.ListOptions{
		LabelSelector: podSelector,
		Namespace:     policy.Namespace,
	}); err != nil {
		r.logger.Info("Unable to List Pods", "err", err)
		return nil, err
	}
	for _, pod := range podList.Items {
		if pod.Spec.HostNetwork {
			podName := fmt.Sprintf("%s/%s", pod.Namespace, pod.Name)
			skippedHostNetworkPods = append(skippedHostNetworkPods, podName)
			continue
		}
		if k8s.IsPodNetworkReady(&pod) {
			podIP := k8s.GetPodIP(&pod)
			podEndpoints = append(podEndpoints, policyinfo.PodEndpoint{
				PodIP:     policyinfo.NetworkAddress(podIP),
				HostIP:    policyinfo.NetworkAddress(pod.Status.HostIP),
				Name:      pod.Name,
				Namespace: pod.Namespace,
			})
		}
	}
	if len(skippedHostNetworkPods) > 0 {
		r.logger.Info("Skipped hostNetwork pods", "policy", k8s.NamespacedName(policy), "pods", skippedHostNetworkPods)
	}
	r.logger.V(1).Info("Resolved pod selector endpoints", "policy", k8s.NamespacedName(policy), "pod endpoints", podEndpoints)
	return podEndpoints, nil
}

// getIngressRulesPorts resolves named ports in ingress rules by looking up the actual container ports
// on the policy's destination pods (pods matching policyPodSelector in policyNamespace).
//
// Named ports like "http" are resolved to numeric values via the containerPort declarations of the
// destination pods. Returns a deduplicated list of resolved policyinfo.Port entries.
func (r *defaultEndpointsResolver) getIngressRulesPorts(ctx context.Context, policyNamespace string, policyPodSelector *metav1.LabelSelector, ports []networking.NetworkPolicyPort) []policyinfo.Port {
	podList := &corev1.PodList{}
	if err := r.k8sClient.List(ctx, podList, &client.ListOptions{
		LabelSelector: r.createPodLabelSelector(policyPodSelector),
		Namespace:     policyNamespace,
	}); err != nil {
		r.logger.Info("Unable to List Pods", "err", err)
		return nil
	}

	r.logger.V(2).Info("list pods for ingress", "podList", *podList, "namespace", policyNamespace, "selector", *policyPodSelector)
	var portList []policyinfo.Port
	for _, pod := range podList.Items {
		if !k8s.IsPodNetworkReady(&pod) {
			continue
		}
		portList = append(portList, r.getPortList(pod, ports)...)
		r.logger.V(1).Info("Got ingress port from pod", "pod", types.NamespacedName{Namespace: pod.Namespace, Name: pod.Name}.String())
	}

	// since we pull ports from dst pods, we should deduplicate them
	dedupedPorts := dedupPorts(portList)
	r.logger.V(1).Info("Got ingress ports from dst pods", "port", dedupedPorts)

	return dedupedPorts
}

// portKey identifies one resolved port entry. Shared by dedupPorts and portSetKey so the two
// notions of "the same port" cannot drift.
func portKey(port policyinfo.Port) string {
	prot, p, ep := "", "", ""
	if port.Protocol != nil {
		prot = string(*port.Protocol)
	}
	if port.Port != nil {
		p = strconv.FormatInt(int64(*port.Port), 10)
	}
	if port.EndPort != nil {
		ep = strconv.FormatInt(int64(*port.EndPort), 10)
	}
	return fmt.Sprintf("%s@%s@%s", prot, p, ep)
}

// portSetKey is an order-independent identity for a port set. A content hash, not an ordinal, so
// adding a workload to a policy does not renumber the groups that did not change.
func portSetKey(ports []policyinfo.Port) string {
	if len(ports) == 0 {
		return "none" // resolved nothing, so the rule allows this pod nothing
	}
	keys := make([]string, 0, len(ports))
	for _, p := range ports {
		keys = append(keys, portKey(p))
	}
	sort.Strings(keys)
	sum := sha256.Sum256([]byte(strings.Join(keys, ",")))
	return hex.EncodeToString(sum[:])[:10]
}

// ResolvePodPorts resolves a rule's ports against one pod's container ports.
func (r *defaultEndpointsResolver) ResolvePodPorts(pod corev1.Pod, ports []networking.NetworkPolicyPort) []policyinfo.Port {
	return dedupPorts(r.getPortList(pod, ports))
}

func (r *defaultEndpointsResolver) getPortList(pod corev1.Pod, ports []networking.NetworkPolicyPort) []policyinfo.Port {
	var portList []policyinfo.Port
	for _, port := range ports {
		protocol := corev1.ProtocolTCP
		if port.Protocol != nil {
			protocol = *port.Protocol
		}
		var portPtr *int32
		if port.Port != nil {
			portVal, _, err := k8s.LookupContainerPortAndName(&pod, *port.Port, protocol)
			if err != nil {
				// Isolate the pod for the port if we are unable to resolve the named port
				r.logger.Info("Unable to lookup container port", "pod", k8s.NamespacedName(&pod),
					"port", *port.Port, "err", err)
				continue
			}
			portPtr = &portVal
		}
		portList = append(portList, policyinfo.Port{
			Protocol: &protocol,
			Port:     portPtr,
			EndPort:  port.EndPort,
		})
	}
	return portList
}

// convertToPolicyInfoPortForCIDRs converts the NetworkPolicyPort to policyinfo.Port. This is used for CIDR based
// rules where it is not possible to resolve the named ports.
func (r *defaultEndpointsResolver) convertToPolicyInfoPortForCIDRs(port networking.NetworkPolicyPort) *policyinfo.Port {
	protocol := corev1.ProtocolTCP
	if port.Protocol != nil {
		protocol = *port.Protocol
	}
	switch {
	case port.Port == nil:
		return &policyinfo.Port{
			Protocol: &protocol,
		}
	case port.Port.Type == intstr.String:
		return nil
	default:
		startPort := int32(port.Port.IntValue())
		return &policyinfo.Port{
			Port:     &startPort,
			Protocol: &protocol,
			EndPort:  port.EndPort,
		}
	}
}

func (r *defaultEndpointsResolver) resolveNamespaces(ctx context.Context, ls *metav1.LabelSelector) ([]string, error) {
	var namespaces []string
	nsSelector, err := metav1.LabelSelectorAsSelector(ls)
	if err != nil {
		return nil, errors.Wrap(err, "unable to get namespace selector")
	}
	nsList := &corev1.NamespaceList{}
	if err := r.k8sClient.List(ctx, nsList, &client.ListOptions{
		LabelSelector: nsSelector,
	}); err != nil {
		return nil, errors.Wrap(err, "unable to list namespaces")
	}
	for _, ns := range nsList.Items {
		namespaces = append(namespaces, ns.Name)
	}
	return namespaces, nil
}

func (r *defaultEndpointsResolver) resolvePeerNamespaces(ctx context.Context, policyNamespace string,
	peer networking.NetworkPolicyPeer) ([]string, error) {
	if peer.NamespaceSelector == nil {
		return []string{policyNamespace}, nil
	}
	return r.resolveNamespaces(ctx, peer.NamespaceSelector)
}

func (r *defaultEndpointsResolver) listMatchingPods(ctx context.Context, namespace string,
	podSelector *metav1.LabelSelector) ([]corev1.Pod, error) {
	podList := &corev1.PodList{}
	if err := r.k8sClient.List(ctx, podList, &client.ListOptions{
		LabelSelector: r.createPodLabelSelector(podSelector),
		Namespace:     namespace,
	}); err != nil {
		return nil, err
	}
	return podList.Items, nil
}

func (r *defaultEndpointsResolver) createPodLabelSelector(ls *metav1.LabelSelector) labels.Selector {
	var podSelector labels.Selector
	if ls == nil {
		podSelector = labels.Everything()
	} else {
		var err error
		if podSelector, err = metav1.LabelSelectorAsSelector(ls); err != nil {
			r.logger.Info("Unable to get pod selector", "err", err)
			return nil
		}
	}
	return podSelector
}

// getMatchingServiceClusterIPs returns the clusterIPs of the services with service.spec.Selector matching the pod selector
// in the egress rules. This serves as a workaround for the network agent in case of the policy enforcement for egress traffic
// from the pod to the cluster IPs. The network agent limitation arises since it attaches the ebpf probes to the TC hook of the
// pod veth interface and thus unable to see the pod IP after the DNAT happens for the clusterIPs. The current version is limited
// to tracking the services where the service.spec.Selector matches the pod selector in the egress rules.
func (r *defaultEndpointsResolver) getMatchingServiceClusterIPs(ctx context.Context, npPodSelector *metav1.LabelSelector, namespace string,
	npPorts []networking.NetworkPolicyPort) []policyinfo.EndpointInfo {
	var networkPeers []policyinfo.EndpointInfo
	var headlessServiceList []string
	var nonMatchingPodSelectorList []string
	var headlessServiceCount int
	var nonMatchingPodSelectorCount int
	const maxSampleSize = 50
	if npPodSelector == nil {
		npPodSelector = &metav1.LabelSelector{}
	}
	svcSelector, err := metav1.LabelSelectorAsSelector(npPodSelector)
	if err != nil {
		r.logger.Info("Unable to get pod selector", "err", err)
		return nil
	}
	svcList := &corev1.ServiceList{}
	if err := r.k8sClient.List(ctx, svcList, &client.ListOptions{
		Namespace: namespace,
	}); err != nil {
		r.logger.Info("Unable to list services", "err", err)
		return nil
	}

	// Lazily fetch all pods in namespace once to avoid repeated cache iterations
	var allPods []corev1.Pod
	getAllPods := func() ([]corev1.Pod, error) {
		if allPods != nil {
			return allPods, nil
		}
		podList := &corev1.PodList{}
		if err := r.k8sClient.List(ctx, podList, &client.ListOptions{
			Namespace: namespace,
		}); err != nil {
			return nil, err
		}
		allPods = podList.Items
		return allPods, nil
	}

	for i := range svcList.Items {
		svc := &svcList.Items[i]
		// do not add headless services to policy endpoints
		if k8s.IsServiceHeadless(svc) {
			if headlessServiceCount < maxSampleSize {
				headlessServiceList = append(headlessServiceList, fmt.Sprintf("%s/%s", svc.Namespace, svc.Name))
			}
			headlessServiceCount++
			r.logger.V(1).Info("skipping headless service when populating EndpointInfo", "serviceName", svc.Name, "serviceNamespace", svc.Namespace)
			continue
		}
		// do not add services if their pod selector is not matching with the pod selector defined in the network policy
		if !svcSelector.Matches(labels.Set(svc.Spec.Selector)) {
			if nonMatchingPodSelectorCount < maxSampleSize {
				nonMatchingPodSelectorList = append(nonMatchingPodSelectorList, fmt.Sprintf("%s/%s (expectedPS: %s)", svc.Namespace, svc.Name, svcSelector.String()))
			}
			nonMatchingPodSelectorCount++
			r.logger.V(1).Info("skipping pod selector mismatched service when populating EndpointInfo", "serviceName", svc.Name, "serviceNamespace", svc.Namespace, "expectedPS", svcSelector)
			continue
		}

		var portList []policyinfo.Port
		for _, npPort := range npPorts {
			npProto := corev1.ProtocolTCP
			if npPort.Protocol != nil {
				npProto = *npPort.Protocol
			}
			var portPtr *int32
			if npPort.Port != nil {
				portVal, err := r.getMatchingServicePort(svc, npPort.Port, npProto, getAllPods)
				if err != nil {
					r.logger.V(1).Info("Unable to lookup service port", "err", err)
					continue
				}
				// Check whether traffic allowed to ClusterIP:portVal can be DNAT'd by
				// kube-proxy to a container port the policy does not allow on some backing
				// pod. Runs for numeric and named policy ports, since either the service's
				// targetPort or the policy's own named port can resolve differently per pod.
				if r.hasTargetPortBypass(svc, portVal, npProto, npPorts, getAllPods) {
					r.logger.Info("Skipping service ClusterIP port (DNAT may reach a container port the policy does not allow)",
						"serviceName", svc.Name, "serviceNamespace", svc.Namespace,
						"servicePort", portVal)
					continue
				}
				portPtr = &portVal
			}
			portList = append(portList, policyinfo.Port{
				Protocol: &npProto,
				Port:     portPtr,
				EndPort:  npPort.EndPort,
			})
		}
		if len(npPorts) != len(portList) && len(portList) == 0 {
			r.logger.V(1).Info("Couldn't find matching port for the service", "service", k8s.NamespacedName(svc))
			continue
		}
		networkPeers = append(networkPeers, policyinfo.EndpointInfo{
			CIDR:  policyinfo.NetworkAddress(svc.Spec.ClusterIP),
			Ports: portList,
		})
	}
	if headlessServiceCount > 0 {
		r.logger.Info("Skipped headless services", "count", headlessServiceCount)
		r.logger.Info("Sample of headless services (up to 50)", "services", headlessServiceList)
	}
	if nonMatchingPodSelectorCount > 0 {
		r.logger.Info("Skipped pod selector mismatched services", "count", nonMatchingPodSelectorCount)
		r.logger.Info("Sample of pod selector mismatched services (up to 50)", "services", nonMatchingPodSelectorList)
	}
	return networkPeers
}

// hasTargetPortBypass reports whether traffic allowed to ClusterIP:matchedListenPort can be
// DNAT'd by kube-proxy to a container port that the NetworkPolicy does not allow on some
// backing pod.
//
// Two things can diverge across backends. A named targetPort on the service resolves per pod,
// so the destination container port differs. A named port in the policy also resolves per pod,
// so the allowed set differs. Either one is enough for the destination port and the allowed
// set to disagree on at least one backend, so both are resolved per pod here.
//
// A numeric targetPort combined with numeric policy ports cannot diverge, because every
// backend receives the same port and the allowed set is pod independent. That case returns
// early so the common port remapping setup, service port 80 to targetPort 8080, keeps working.
func (r *defaultEndpointsResolver) hasTargetPortBypass(svc *corev1.Service, matchedListenPort int32,
	protocol corev1.Protocol, policyPorts []networking.NetworkPolicyPort,
	getAllPods func() ([]corev1.Pod, error)) bool {
	// Find the targetPort backing the matched service port.
	var targetPort intstr.IntOrString
	foundServicePort := false
	for _, sp := range svc.Spec.Ports {
		spProto := sp.Protocol
		if spProto == "" {
			spProto = corev1.ProtocolTCP
		}
		if sp.Port == matchedListenPort && spProto == protocol {
			targetPort = sp.TargetPort
			foundServicePort = true
			break
		}
	}
	if !foundServicePort {
		return false
	}
	if targetPort.Type == intstr.Int && !hasNamedPolicyPort(policyPorts, protocol) {
		return false
	}

	allPods, err := getAllPods()
	if err != nil {
		r.logger.Error(err, "Unable to list pods for bypass check")
		return true // conservative: assume bypass on error
	}

	svcSelector := labels.Set(svc.Spec.Selector).AsSelector()
	for i := range allPods {
		pod := &allPods[i]
		if !svcSelector.Matches(labels.Set(pod.Labels)) {
			continue
		}
		destPort, containerName, exposed := resolveTargetPortOnPod(pod, targetPort, matchedListenPort, protocol)
		if !exposed {
			// The pod does not expose this targetPort, so it is not an endpoint for this
			// service port and cannot be reached through it.
			continue
		}
		if !isPortAllowedOnPod(destPort, protocol, policyPorts, pod) {
			r.logger.Info("Service port DNATs to a container port the policy does not allow",
				"service", k8s.NamespacedName(svc),
				"pod", k8s.NamespacedName(pod),
				"container", containerName,
				"servicePort", matchedListenPort,
				"containerPort", destPort, "protocol", protocol)
			return true
		}
	}
	return false
}

// resolveTargetPortOnPod returns the container port that a service targetPort resolves to on
// the given pod. A named targetPort is looked up in the pod's container ports. An unset
// targetPort defaults to the service listen port, matching Kubernetes.
func resolveTargetPortOnPod(pod *corev1.Pod, targetPort intstr.IntOrString, listenPort int32,
	protocol corev1.Protocol) (int32, string, bool) {
	if targetPort.Type == intstr.String {
		cp, containerName, found := firstNamedPort(pod, targetPort.StrVal, protocol)
		if !found {
			return 0, "", false
		}
		return cp.ContainerPort, containerName, true
	}
	if targetPort.IntVal != 0 {
		return targetPort.IntVal, "", true
	}
	return listenPort, "", true
}

// isPortAllowedOnPod checks whether a given numeric port+protocol is allowed by the policy
// ports list for one specific pod. A nil-port entry (protocol only, no port number) means
// "allow all ports" for that protocol. Numeric entries are checked directly, including port
// ranges via EndPort. A named entry is resolved against this pod's container ports, which is
// what makes the result per backend rather than per policy.
func isPortAllowedOnPod(port int32, protocol corev1.Protocol,
	policyPorts []networking.NetworkPolicyPort, pod *corev1.Pod) bool {
	for _, pp := range policyPorts {
		ppProto := corev1.ProtocolTCP
		if pp.Protocol != nil {
			ppProto = *pp.Protocol
		}
		if ppProto != protocol {
			continue
		}
		// nil port means "allow all ports" for this protocol
		if pp.Port == nil {
			return true
		}
		if pp.Port.Type == intstr.String {
			if cp, _, found := firstNamedPort(pod, pp.Port.StrVal, protocol); found && cp.ContainerPort == port {
				return true
			}
			continue
		}
		startPort := pp.Port.IntVal
		endPort := startPort
		if pp.EndPort != nil {
			endPort = *pp.EndPort
		}
		if port >= startPort && port <= endPort {
			return true
		}
	}
	return false
}

// hasNamedPolicyPort reports whether any policy port entry for this protocol names its port.
func hasNamedPolicyPort(policyPorts []networking.NetworkPolicyPort, protocol corev1.Protocol) bool {
	for _, pp := range policyPorts {
		ppProto := corev1.ProtocolTCP
		if pp.Protocol != nil {
			ppProto = *pp.Protocol
		}
		if ppProto == protocol && pp.Port != nil && pp.Port.Type == intstr.String {
			return true
		}
	}
	return false
}

// firstNamedPort returns the first container port matching the given name and protocol in a pod.
// This mirrors how Kubernetes EndpointSlice controller resolves named targetPorts — it picks the
// first matching container port across all containers in declaration order.
func firstNamedPort(pod *corev1.Pod, portName string, protocol corev1.Protocol) (corev1.ContainerPort, string, bool) {
	for i := range pod.Spec.Containers {
		for j := range pod.Spec.Containers[i].Ports {
			cp := pod.Spec.Containers[i].Ports[j]
			cpProto := cp.Protocol
			if cpProto == "" {
				cpProto = corev1.ProtocolTCP
			}
			if cp.Name == portName && cpProto == protocol {
				return cp, pod.Spec.Containers[i].Name, true
			}
		}
	}
	return corev1.ContainerPort{}, "", false
}

// getMatchingServicePort finds the service listen port that matches the given port specification.
// It first tries direct lookup, then falls back to checking pod specs.
func (r *defaultEndpointsResolver) getMatchingServicePort(svc *corev1.Service, npPort *intstr.IntOrString, npProtocol corev1.Protocol, getAllPods func() ([]corev1.Pod, error)) (int32, error) {
	if npPort == nil {
		return 0, errors.New("unable to lookup service listen port, input port is nil")
	}
	if portVal, err := k8s.LookupServiceListenPort(svc, *npPort, npProtocol); err == nil {
		return portVal, nil
	} else {
		r.logger.V(1).Info("Unable to lookup service port", "err", err)
	}

	allPods, err := getAllPods()
	if err != nil {
		return 0, err
	}

	// Filter pods in-memory using service selector
	svcSelector := labels.Set(svc.Spec.Selector).AsSelector()
	for i := range allPods {
		pod := &allPods[i]
		if !svcSelector.Matches(labels.Set(pod.Labels)) {
			continue
		}
		if portVal, err := k8s.LookupListenPortFromPodSpec(svc, pod, *npPort, npProtocol); err == nil {
			return portVal, nil
		} else {
			r.logger.V(1).Info("The pod doesn't have port matched", "err", err, "pod", pod.Name)
		}
	}
	return 0, fmt.Errorf("unable to find matching service listen port %s for service %s", npPort.String(), k8s.NamespacedName(svc))
}

func dedupPorts(policyPorts []policyinfo.Port) []policyinfo.Port {
	ports := make(map[string]policyinfo.Port)
	for _, port := range policyPorts {
		ports[portKey(port)] = port
	}
	if len(ports) > 0 {
		return maps.Values(ports)
	}
	return nil
}
