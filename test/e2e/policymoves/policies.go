//go:build e2e

package policymoves

import (
	"context"
	"fmt"
	"os/exec"
	"regexp"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	networking "k8s.io/api/networking/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/intstr"
	"sigs.k8s.io/controller-runtime/pkg/client"

	policyinfo "github.com/aws/amazon-network-policy-controller-k8s/api/v1alpha1"
)

// overlapPorts are the overlap policy's rules. They overlap per peer, so most entries are stored merged.
var overlapPorts = [][]int32{{6061}, {6061, 6062, 6063}, {6062, 6063}}

// endpoint is the part of a PolicyEndpoint or ClusterPolicyEndpoint the suite checks.
type endpoint struct{ group, resourceVersion string }

// shape is the moves policy's rules: one names port; the other allows sharedPort, via the named
// port aux (grouped) if auxNamed, else by number (shared).
type shape struct {
	port     string
	auxNamed bool
}

// policyKind builds one kind of policy: the moves policy over every server, and the overlap
// policy over k1, allowing every filler on overlapPorts.
type policyKind struct {
	kind      string
	logPrefix string // of the controller's "<prefix> reconcile phase durations" line
	moves     func(shape) client.Object
	overlap   func() client.Object
	setShape  func(obj client.Object, sh shape)
	endpoints func(ctx context.Context, policy string) (map[string]endpoint, error)
}

func selector(labels map[string]string) metav1.LabelSelector {
	return metav1.LabelSelector{MatchLabels: labels}
}

var (
	serverSelector = selector(map[string]string{"app": appLabel, "role": serverRole})
	k1Selector     = selector(map[string]string{"app": appLabel, "role": serverRole, "kind": "k1"})
	clientSelector = selector(map[string]string{"app": appLabel, "role": clientRole})
	fillerSelector = selector(map[string]string{"app": appLabel, "role": serverRole, fillerLabel: "true"})
)

func npIngress(sh shape) []networking.NetworkPolicyIngressRule {
	tcp := corev1.ProtocolTCP
	named, shared := intstr.FromString(sh.port), intstr.FromInt32(sharedPort)
	if sh.auxNamed {
		shared = intstr.FromString("aux")
	}
	from := []networking.NetworkPolicyPeer{{PodSelector: &clientSelector}}
	return []networking.NetworkPolicyIngressRule{
		{From: from, Ports: []networking.NetworkPolicyPort{{Protocol: &tcp, Port: &named}}},
		{From: from, Ports: []networking.NetworkPolicyPort{{Protocol: &tcp, Port: &shared}}},
	}
}

func npOverlapIngress() []networking.NetworkPolicyIngressRule {
	tcp := corev1.ProtocolTCP
	var rules []networking.NetworkPolicyIngressRule
	for _, ports := range overlapPorts {
		rule := networking.NetworkPolicyIngressRule{From: []networking.NetworkPolicyPeer{{PodSelector: &fillerSelector}}}
		for _, p := range ports {
			port := intstr.FromInt32(p)
			rule.Ports = append(rule.Ports, networking.NetworkPolicyPort{Protocol: &tcp, Port: &port})
		}
		rules = append(rules, rule)
	}
	return rules
}

func cnpPeer(pods metav1.LabelSelector) []policyinfo.ClusterNetworkPolicyIngressPeer {
	return []policyinfo.ClusterNetworkPolicyIngressPeer{{Pods: &policyinfo.NamespacedPod{
		NamespaceSelector: selector(map[string]string{"kubernetes.io/metadata.name": cfg.namespace}), PodSelector: pods}}}
}

func cnpSubject(pods metav1.LabelSelector) policyinfo.ClusterNetworkPolicySubject {
	return policyinfo.ClusterNetworkPolicySubject{Pods: &policyinfo.NamespacedPod{
		NamespaceSelector: selector(map[string]string{"kubernetes.io/metadata.name": cfg.namespace}), PodSelector: pods}}
}

func cnpIngress(sh shape) []policyinfo.ClusterNetworkPolicyIngressRule {
	named, aux := sh.port, "aux"
	shared := []policyinfo.ClusterNetworkPolicyPort{{PortNumber: &policyinfo.CNPPort{Protocol: corev1.ProtocolTCP, Port: sharedPort}}}
	if sh.auxNamed {
		shared = []policyinfo.ClusterNetworkPolicyPort{{NamedPort: &aux}}
	}
	return []policyinfo.ClusterNetworkPolicyIngressRule{
		{Name: "named", Action: policyinfo.ClusterNetworkPolicyRuleActionAccept, From: cnpPeer(clientSelector),
			Ports: &[]policyinfo.ClusterNetworkPolicyPort{{NamedPort: &named}}},
		{Name: "shared", Action: policyinfo.ClusterNetworkPolicyRuleActionAccept, From: cnpPeer(clientSelector),
			Ports: &shared},
	}
}

func cnpOverlapIngress() []policyinfo.ClusterNetworkPolicyIngressRule {
	var rules []policyinfo.ClusterNetworkPolicyIngressRule
	for i, ports := range overlapPorts {
		var ps []policyinfo.ClusterNetworkPolicyPort
		for _, p := range ports {
			ps = append(ps, policyinfo.ClusterNetworkPolicyPort{PortNumber: &policyinfo.CNPPort{Protocol: corev1.ProtocolTCP, Port: p}})
		}
		rules = append(rules, policyinfo.ClusterNetworkPolicyIngressRule{Name: fmt.Sprintf("overlap-%d", i),
			Action: policyinfo.ClusterNetworkPolicyRuleActionAccept, From: cnpPeer(fillerSelector), Ports: &ps})
	}
	return rules
}

func peEndpoints(kind string) func(ctx context.Context, policy string) (map[string]endpoint, error) {
	return func(ctx context.Context, policy string) (map[string]endpoint, error) {
		list := &policyinfo.PolicyEndpointList{}
		if err := k8sClient.List(ctx, list, client.InNamespace(cfg.namespace)); err != nil {
			return nil, err
		}
		out := map[string]endpoint{}
		for _, pe := range list.Items {
			if pe.Spec.PolicyRef.Name == policy && len(pe.OwnerReferences) > 0 && pe.OwnerReferences[0].Kind == kind {
				out[pe.Name] = endpoint{pe.Spec.TargetGroup, pe.ResourceVersion}
			}
		}
		return out, nil
	}
}

var policyKinds = map[string]policyKind{
	"NetworkPolicy": {
		kind: "NetworkPolicy", logPrefix: "NP",
		moves: func(sh shape) client.Object {
			return &networking.NetworkPolicy{ObjectMeta: metav1.ObjectMeta{Name: "moves-np", Namespace: cfg.namespace},
				Spec: networking.NetworkPolicySpec{PodSelector: serverSelector,
					PolicyTypes: []networking.PolicyType{networking.PolicyTypeIngress}, Ingress: npIngress(sh)}}
		},
		overlap: func() client.Object {
			return &networking.NetworkPolicy{ObjectMeta: metav1.ObjectMeta{Name: "moves-np-overlap", Namespace: cfg.namespace},
				Spec: networking.NetworkPolicySpec{PodSelector: k1Selector,
					PolicyTypes: []networking.PolicyType{networking.PolicyTypeIngress}, Ingress: npOverlapIngress()}}
		},
		setShape: func(obj client.Object, sh shape) {
			obj.(*networking.NetworkPolicy).Spec.Ingress = npIngress(sh)
		},
		endpoints: peEndpoints("NetworkPolicy"),
	},
	"ApplicationNetworkPolicy": {
		kind: "ApplicationNetworkPolicy", logPrefix: "ANP",
		moves: func(sh shape) client.Object {
			return &policyinfo.ApplicationNetworkPolicy{ObjectMeta: metav1.ObjectMeta{Name: "moves-anp", Namespace: cfg.namespace},
				Spec: policyinfo.ApplicationNetworkPolicySpec{PodSelector: serverSelector,
					PolicyTypes: []networking.PolicyType{networking.PolicyTypeIngress}, Ingress: npIngress(sh)}}
		},
		overlap: func() client.Object {
			return &policyinfo.ApplicationNetworkPolicy{ObjectMeta: metav1.ObjectMeta{Name: "moves-anp-overlap", Namespace: cfg.namespace},
				Spec: policyinfo.ApplicationNetworkPolicySpec{PodSelector: k1Selector,
					PolicyTypes: []networking.PolicyType{networking.PolicyTypeIngress}, Ingress: npOverlapIngress()}}
		},
		setShape: func(obj client.Object, sh shape) {
			obj.(*policyinfo.ApplicationNetworkPolicy).Spec.Ingress = npIngress(sh)
		},
		endpoints: peEndpoints("ApplicationNetworkPolicy"),
	},
	"ClusterNetworkPolicy": {
		kind: "ClusterNetworkPolicy", logPrefix: "CNP",
		moves: func(sh shape) client.Object {
			return &policyinfo.ClusterNetworkPolicy{ObjectMeta: metav1.ObjectMeta{Name: "moves-cnp"},
				Spec: policyinfo.ClusterNetworkPolicySpec{Tier: policyinfo.AdminTier, Priority: 77,
					Subject: cnpSubject(serverSelector), Ingress: cnpIngress(sh)}}
		},
		overlap: func() client.Object {
			return &policyinfo.ClusterNetworkPolicy{ObjectMeta: metav1.ObjectMeta{Name: "moves-cnp-overlap"},
				Spec: policyinfo.ClusterNetworkPolicySpec{Tier: policyinfo.AdminTier, Priority: 78,
					Subject: cnpSubject(k1Selector), Ingress: cnpOverlapIngress()}}
		},
		setShape: func(obj client.Object, sh shape) {
			obj.(*policyinfo.ClusterNetworkPolicy).Spec.Ingress = cnpIngress(sh)
		},
		endpoints: func(ctx context.Context, policy string) (map[string]endpoint, error) {
			list := &policyinfo.ClusterPolicyEndpointList{}
			if err := k8sClient.List(ctx, list); err != nil {
				return nil, err
			}
			out := map[string]endpoint{}
			for _, cpe := range list.Items {
				if cpe.Spec.PolicyRef.Name == policy {
					out[cpe.Name] = endpoint{cpe.Spec.TargetGroup, cpe.ResourceVersion}
				}
			}
			return out, nil
		},
	},
}

// defaultDeny isolates the servers, so a CNP spec denies what its CNP does not accept.
func defaultDeny() *networking.NetworkPolicy {
	return &networking.NetworkPolicy{ObjectMeta: metav1.ObjectMeta{Name: "moves-default-deny", Namespace: cfg.namespace},
		Spec: networking.NetworkPolicySpec{PodSelector: serverSelector, PolicyTypes: []networking.PolicyType{networking.PolicyTypeIngress}}}
}

// setShape edits the moves policy's rules.
func setShape(ctx context.Context, pk policyKind, sh shape) error {
	obj := pk.moves(sh)
	if err := k8sClient.Get(ctx, client.ObjectKeyFromObject(obj), obj); err != nil {
		return err
	}
	patch := client.MergeFrom(obj.DeepCopyObject().(client.Object))
	pk.setShape(obj, sh)
	return k8sClient.Patch(ctx, obj, patch)
}

func deletePolicy(ctx context.Context, obj client.Object) error {
	if err := k8sClient.Delete(ctx, obj); err != nil && !apierrors.IsNotFound(err) {
		return err
	}
	return nil
}

// groups returns the distinct target groups of a policy's endpoints.
func groups(eps map[string]endpoint) map[string]int {
	out := map[string]int{}
	for _, e := range eps {
		out[e.group]++
	}
	return out
}

// leaderLogs returns the controller leader's log lines since t.
func leaderLogs(ctx context.Context, since time.Time) ([]string, error) {
	out, err := exec.CommandContext(ctx, "kubectl", "get", "lease", "-n", "kube-system",
		"amazon-network-policy-controller-k8s", "-o", "jsonpath={.spec.holderIdentity}").Output()
	if err != nil {
		return nil, err
	}
	leader, _, _ := strings.Cut(string(out), "_")
	logs, err := exec.CommandContext(ctx, "kubectl", "logs", "-n", "kube-system", leader,
		"--since-time="+since.UTC().Format(time.RFC3339)).Output()
	if err != nil {
		return nil, err
	}
	return strings.Split(string(logs), "\n"), nil
}

// controllerActivity is what the leader logged about one policy.
type controllerActivity struct {
	reconciles, writes, errors int
}

// activityOf counts a policy's reconciles, endpoint writes and reconcile errors in lines.
func activityOf(lines []string, pk policyKind, policy string) controllerActivity {
	var a controllerActivity
	write := regexp.MustCompile(`"msg":"(Created|Updated|Deleted) [a-zA-Z ]*policy endpoint"`)
	endpointName := regexp.MustCompile(`[/"]` + regexp.QuoteMeta(policy) + `-[a-z0-9]{5}"`)
	for _, line := range lines {
		switch {
		case strings.Contains(line, `"msg":"`+pk.logPrefix+` reconcile phase durations"`) && strings.Contains(line, `"policy":"`+policy+`"`):
			a.reconciles++
		case write.MatchString(line) && endpointName.MatchString(line):
			a.writes++
		case strings.Contains(line, `"msg":"Reconciler error"`) && strings.Contains(line, `"name":"`+policy+`"`):
			a.errors++
		}
	}
	return a
}
