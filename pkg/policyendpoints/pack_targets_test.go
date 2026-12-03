package policyendpoints

import (
	"testing"

	"github.com/go-logr/logr"
	"github.com/stretchr/testify/assert"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	policyinfo "github.com/aws/amazon-network-policy-controller-k8s/api/v1alpha1"
)

// A no-op reconcile runs all three packing passes with nothing to place, and a pod-only change
// runs the ingress and egress passes empty. Such a pass must not order the targets, which costs
// a sort and a scan per pass. Fill order sorts by name, so an untouched list proves it was skipped.
// When nothing is written, result must not order them either.
func TestPack_PassWithNothingToPlaceLeavesTheTargetsAlone(t *testing.T) {
	m := &policyEndpointsManager{endpointChunkSize: 200, logger: logr.Discard()}
	pe := func(name string) policyinfo.PolicyEndpoint {
		return policyinfo.PolicyEndpoint{ObjectMeta: metav1.ObjectMeta{Name: name}}
	}
	targets := newPolicyEndpointTargets()
	targets.modified = []policyinfo.PolicyEndpoint{pe("z"), pe("a")}
	m.packingIngressRules(PolicyMetadata{}, nil, targets)
	m.packingEgressRules(PolicyMetadata{}, map[string]policyinfo.EndpointInfo{}, targets)
	m.packingPodSelectorEndpoints(PolicyMetadata{}, nil, targets)
	assert.Equal(t, []string{"z", "a"}, []string{targets.modified[0].Name, targets.modified[1].Name})
	assert.Empty(t, targets.created)
	_, update, _ := targets.result()
	assert.Equal(t, []string{"z", "a"}, []string{update[0].Name, update[1].Name})

	cpe := func(name string) policyinfo.ClusterPolicyEndpoint {
		return policyinfo.ClusterPolicyEndpoint{ObjectMeta: metav1.ObjectMeta{Name: name}}
	}
	clusterTargets := newClusterPolicyEndpointTargets()
	clusterTargets.modified = []policyinfo.ClusterPolicyEndpoint{cpe("z"), cpe("a")}
	m.packingClusterIngressRules(ClusterPolicyMetadata{}, nil, clusterTargets)
	m.packingClusterEgressRules(ClusterPolicyMetadata{}, map[string]policyinfo.ClusterEndpointInfo{}, clusterTargets)
	m.packingClusterPodSelectorEndpoints(ClusterPolicyMetadata{}, nil, clusterTargets)
	assert.Equal(t, []string{"z", "a"}, []string{clusterTargets.modified[0].Name, clusterTargets.modified[1].Name})
	assert.Empty(t, clusterTargets.created)
	_, clusterUpdate, _ := clusterTargets.result()
	assert.Equal(t, []string{"z", "a"}, []string{clusterUpdate[0].Name, clusterUpdate[1].Name})
}

// addExisting runs once per existing object on every reconcile. Filing an object must not move a
// copy of it to the heap.
func TestPack_AddExistingDoesNotAllocate(t *testing.T) {
	targets := newPolicyEndpointTargets()
	targets.modified = make([]policyinfo.PolicyEndpoint, 0, 16)
	pe := policyinfo.PolicyEndpoint{ObjectMeta: metav1.ObjectMeta{Name: "a"}}
	assert.Zero(t, testing.AllocsPerRun(8, func() { targets.addExisting(pe, false, false) }))
}

// Reconcile patches updates one at a time, in the order result returns. result sets that order
// itself: refilled emptied objects first, then the objects being written, each by name. It must not
// depend on list order, or on how the last packing pass sorted the targets for filling.
func TestPack_ResultSetsTheWriteOrder(t *testing.T) {
	pe := func(name string, pods ...int) policyinfo.PolicyEndpoint {
		return policyinfo.PolicyEndpoint{ObjectMeta: metav1.ObjectMeta{Name: name},
			Spec: policyinfo.PolicyEndpointSpec{PodSelectorEndpoints: podEndpoints(pods)}}
	}
	names := func(pes []policyinfo.PolicyEndpoint) []string {
		out := make([]string, 0, len(pes))
		for i := range pes {
			out = append(out, pes[i].Name)
		}
		return out
	}
	podsHeld := func(pe *policyinfo.PolicyEndpoint) int { return len(pe.Spec.PodSelectorEndpoints) }

	t.Run("no packing pass ran", func(t *testing.T) {
		targets := newPolicyEndpointTargets()
		targets.addExisting(pe("z", 1), false, true)
		targets.addExisting(pe("m", 2), false, false)
		targets.addExisting(pe("a", 3), false, true)
		targets.addExisting(pe("y-refilled"), true, false)
		targets.addExisting(pe("x-deleted"), true, false)
		targets.addExisting(pe("b-refilled"), true, false)
		targets.sortPotentialDeletes()
		for i := range targets.potentialDeletes {
			if targets.potentialDeletes[i].Name != "x-deleted" {
				targets.potentialDeletes[i].Spec.PodSelectorEndpoints = podEndpoints([]int{9})
			}
		}

		_, update, del := targets.result()

		assert.Equal(t, []string{"b-refilled", "y-refilled", "a", "z", "m"}, names(update))
		assert.Equal(t, []string{"x-deleted"}, names(del))
	})

	t.Run("an object filled after the targets were sorted", func(t *testing.T) {
		targets := newPolicyEndpointTargets()
		targets.addExisting(pe("z", 1), false, true)
		targets.addExisting(pe("b", 2, 3), false, false)
		targets.addExisting(pe("a", 4), false, false)
		// Fill order puts z first, being written, then a and b, untouched, fewest pods first.
		targets.fillOrder(podsHeld)
		for i := range targets.modified {
			if targets.modified[i].Name == "b" {
				targets.markWritten(&targets.modified[i])
			}
		}

		_, update, _ := targets.result()

		assert.Equal(t, []string{"b", "z", "a"}, names(update))
	})
}
