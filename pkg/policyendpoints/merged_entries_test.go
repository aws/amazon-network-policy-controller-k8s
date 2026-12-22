package policyendpoints

import (
	"testing"

	"github.com/go-logr/logr"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"

	policyinfo "github.com/aws/amazon-network-policy-controller-k8s/api/v1alpha1"
)

// The purge keeps a stored entry that matches no rule key only when merging the desired entries it
// covers gives it back exactly. Keeping one that allows more than those entries would let a node
// allow a port the policy no longer does, so each case checks what is kept and what is left to place.
func TestPurge_MergedEntries(t *testing.T) {
	udp := corev1.ProtocolUDP
	ports := func(ps ...int32) []policyinfo.Port {
		out := []policyinfo.Port{}
		for _, p := range ps {
			out = append(out, tcpPort(p))
		}
		return out
	}
	entry := func(cidr string, ps []policyinfo.Port) policyinfo.EndpointInfo {
		return policyinfo.EndpointInfo{CIDR: policyinfo.NetworkAddress(cidr), Ports: ps}
	}
	all := []policyinfo.Port{}

	for _, tc := range []struct {
		name     string
		stored   []policyinfo.EndpointInfo
		desired  []policyinfo.EndpointInfo
		wantKept []policyinfo.EndpointInfo
		wantLeft []policyinfo.EndpointInfo
	}{
		{"exactly the merge of the desired entries is kept",
			[]policyinfo.EndpointInfo{entry("10.0.0.1", ports(80, 81, 82))},
			[]policyinfo.EndpointInfo{entry("10.0.0.1", ports(80)), entry("10.0.0.1", ports(81)), entry("10.0.0.1", ports(82))},
			[]policyinfo.EndpointInfo{entry("10.0.0.1", ports(80, 81, 82))}, nil},
		{"a desired entry the stored one does not cover is left to place",
			[]policyinfo.EndpointInfo{entry("10.0.0.1", ports(80, 81))},
			[]policyinfo.EndpointInfo{entry("10.0.0.1", ports(80)), entry("10.0.0.1", ports(81)), entry("10.0.0.1", ports(82))},
			[]policyinfo.EndpointInfo{entry("10.0.0.1", ports(80, 81))},
			[]policyinfo.EndpointInfo{entry("10.0.0.1", ports(82))}},
		{"a stored port no desired entry asks for drops the entry",
			[]policyinfo.EndpointInfo{entry("10.0.0.1", ports(80, 81))},
			[]policyinfo.EndpointInfo{entry("10.0.0.1", ports(80))},
			nil,
			[]policyinfo.EndpointInfo{entry("10.0.0.1", ports(80))}},
		{"every port is not kept for specific desired ports",
			[]policyinfo.EndpointInfo{entry("10.0.0.1", all)},
			[]policyinfo.EndpointInfo{entry("10.0.0.1", ports(80)), entry("10.0.0.1", ports(81))},
			nil,
			[]policyinfo.EndpointInfo{entry("10.0.0.1", ports(80)), entry("10.0.0.1", ports(81))}},
		{"an entry stored as is absorbs the desired entries inside it",
			[]policyinfo.EndpointInfo{entry("10.0.0.1", nil), entry("10.0.0.2", ports(80, 81, 82))},
			[]policyinfo.EndpointInfo{entry("10.0.0.1", all), entry("10.0.0.1", ports(80)),
				entry("10.0.0.2", ports(80, 81, 82)), entry("10.0.0.2", ports(82)), entry("10.0.0.2", ports(83))},
			[]policyinfo.EndpointInfo{entry("10.0.0.1", nil), entry("10.0.0.2", ports(80, 81, 82))},
			[]policyinfo.EndpointInfo{entry("10.0.0.2", ports(83))}},
		{"a desired every-port entry is not inside specific stored ports",
			[]policyinfo.EndpointInfo{entry("10.0.0.1", ports(80, 81))},
			[]policyinfo.EndpointInfo{entry("10.0.0.1", ports(80)), entry("10.0.0.1", ports(81)), entry("10.0.0.1", all)},
			[]policyinfo.EndpointInfo{entry("10.0.0.1", ports(80, 81))},
			[]policyinfo.EndpointInfo{entry("10.0.0.1", all)}},
		{"another peer's entries do not count",
			[]policyinfo.EndpointInfo{entry("10.0.0.1", ports(80, 81))},
			[]policyinfo.EndpointInfo{entry("10.0.0.1", ports(80)), entry("10.0.0.2", ports(81))},
			nil,
			[]policyinfo.EndpointInfo{entry("10.0.0.1", ports(80)), entry("10.0.0.2", ports(81))}},
		{"the same port number on another protocol does not count",
			[]policyinfo.EndpointInfo{entry("10.0.0.1", ports(80, 81))},
			[]policyinfo.EndpointInfo{entry("10.0.0.1", ports(80)), entry("10.0.0.1", []policyinfo.Port{{Protocol: &udp, Port: ports(81)[0].Port}})},
			nil,
			[]policyinfo.EndpointInfo{entry("10.0.0.1", ports(80)), entry("10.0.0.1", []policyinfo.Port{{Protocol: &udp, Port: ports(81)[0].Port}})}},
		{"a missing protocol is TCP, as when merging",
			[]policyinfo.EndpointInfo{entry("10.0.0.1", ports(80, 81))},
			[]policyinfo.EndpointInfo{entry("10.0.0.1", ports(80)), entry("10.0.0.1", []policyinfo.Port{{Port: ports(81)[0].Port}})},
			[]policyinfo.EndpointInfo{entry("10.0.0.1", ports(80, 81))}, nil},
		{"different excepts are another peer",
			[]policyinfo.EndpointInfo{{CIDR: "10.0.0.0/24", Except: []policyinfo.NetworkAddress{"10.0.0.1/32"}, Ports: ports(80, 81)}},
			[]policyinfo.EndpointInfo{{CIDR: "10.0.0.0/24", Except: []policyinfo.NetworkAddress{"10.0.0.1/32"}, Ports: ports(80)},
				{CIDR: "10.0.0.0/24", Ports: ports(81)}},
			nil,
			[]policyinfo.EndpointInfo{{CIDR: "10.0.0.0/24", Except: []policyinfo.NetworkAddress{"10.0.0.1/32"}, Ports: ports(80)},
				{CIDR: "10.0.0.0/24", Ports: ports(81)}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m := &policyEndpointsManager{endpointChunkSize: 10, logger: logr.Discard()}
			pe := m.newPolicyEndpoint(writeTestNPMetadata, tc.stored, nil, nil)
			pe.Name = "pe-a"
			pe.Spec.PodSelectorEndpoints = podEndpoints([]int{1})

			left, _, _, targets := m.processExistingPolicyEndpoints(writeTestNP.Spec.PolicyTypes,
				[]policyinfo.PolicyEndpoint{pe}, tc.desired, nil, podEndpoints([]int{1}))

			require.Len(t, targets.modified, 1)
			assert.ElementsMatch(t, tc.wantKept, targets.modified[0].Spec.Ingress, "kept")
			var leftList []policyinfo.EndpointInfo
			for _, e := range left {
				leftList = append(leftList, e)
			}
			assert.ElementsMatch(t, tc.wantLeft, leftList, "left to place")
		})
	}
}

// An entry stored as is keeps its rule even when a merged entry elsewhere covers its ports, so a
// stable placement is not disturbed. Matching a's merged entry first would take the 80 rule from b
// and empty it. Each seed lists the objects in another order.
func TestPurge_ExactMatchesComeBeforeMergedOnes(t *testing.T) {
	m := &policyEndpointsManager{endpointChunkSize: 10, logger: logr.Discard()}
	p := func(ps ...int32) []policyinfo.Port {
		out := []policyinfo.Port{}
		for _, x := range ps {
			out = append(out, tcpPort(x))
		}
		return out
	}
	desired := []policyinfo.EndpointInfo{{CIDR: "10.0.0.1", Ports: p(81)}, {CIDR: "10.0.0.1", Ports: p(80, 82)},
		{CIDR: "10.0.0.1", Ports: p(80)}}
	for seed := range int64(8) {
		s := newPECounter(seed)
		// a holds the 81 and 80+82 rules merged; b holds the 80 rule as is.
		seedPE(s, m, "a", "", []policyinfo.EndpointInfo{{CIDR: "10.0.0.1", Ports: p(80, 81, 82)}}, nil, nil)
		seedPE(s, m, "b", "", []policyinfo.EndpointInfo{{CIDR: "10.0.0.1", Ports: p(80)}}, nil, nil)
		assert.Zero(t, reconcileNP(t, m, s, desired, nil), "seed %d", seed)
		assert.Len(t, s.objs, 2, "seed %d", seed)
	}
}

// The ClusterPolicyEndpoint purge matches merged entries the same way, and an action is part of the
// peer: a stored Accept entry is not what Deny rules merge into.
func TestPurge_MergedEntries_CNP(t *testing.T) {
	accept, deny := policyinfo.ClusterNetworkPolicyRuleActionAccept, policyinfo.ClusterNetworkPolicyRuleActionDeny
	entry := func(action policyinfo.ClusterNetworkPolicyRuleAction, ps ...int32) policyinfo.ClusterEndpointInfo {
		e := policyinfo.ClusterEndpointInfo{CIDR: "10.0.0.1", Action: action, Ports: []policyinfo.Port{}}
		for _, p := range ps {
			e.Ports = append(e.Ports, tcpPort(p))
		}
		return e
	}
	for _, tc := range []struct {
		name     string
		desired  []policyinfo.ClusterEndpointInfo
		wantKept []policyinfo.ClusterEndpointInfo
		wantLeft []policyinfo.ClusterEndpointInfo
	}{
		{"same action", []policyinfo.ClusterEndpointInfo{entry(accept, 80), entry(accept, 81)},
			[]policyinfo.ClusterEndpointInfo{entry(accept, 80, 81)}, nil},
		{"another action", []policyinfo.ClusterEndpointInfo{entry(deny, 80), entry(deny, 81)},
			nil, []policyinfo.ClusterEndpointInfo{entry(deny, 80), entry(deny, 81)}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m := &policyEndpointsManager{endpointChunkSize: 10, logger: logr.Discard()}
			metadata := ClusterPolicyMetadata{Name: writeTestCNP.Name, Tier: writeTestCNP.Spec.Tier, Priority: writeTestCNP.Spec.Priority}
			cpe := m.newClusterPolicyEndpoint(metadata, []policyinfo.ClusterEndpointInfo{entry(accept, 80, 81)}, nil,
				podEndpoints([]int{1}))
			cpe.Name = "cpe-a"

			left, _, _, targets := m.processExistingClusterPolicyEndpoints([]policyinfo.ClusterPolicyEndpoint{cpe},
				tc.desired, nil, podEndpoints([]int{1}), metadata)

			require.Len(t, targets.modified, 1)
			assert.ElementsMatch(t, tc.wantKept, targets.modified[0].Spec.Ingress, "kept")
			var leftList []policyinfo.ClusterEndpointInfo
			for _, e := range left {
				leftList = append(leftList, e)
			}
			assert.ElementsMatch(t, tc.wantLeft, leftList, "left to place")
		})
	}
}
