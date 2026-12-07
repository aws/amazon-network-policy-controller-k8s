package policyendpoints

import (
	"crypto/sha256"
	"encoding/hex"

	"github.com/samber/lo"
	"golang.org/x/exp/maps"
	"k8s.io/apimachinery/pkg/api/equality"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/sets"

	policyinfo "github.com/aws/amazon-network-policy-controller-k8s/api/v1alpha1"
)

// ClusterPolicyMetadata contains metadata for creating ClusterPolicyEndpoints
type ClusterPolicyMetadata struct {
	Name     string
	UID      types.UID
	Tier     policyinfo.Tier
	Priority int32
	Subject  policyinfo.ClusterNetworkPolicySubject
}

// processExistingClusterPolicyEndpoints processes existing CPE objects and converts them to maps for efficient chunking
func (m *policyEndpointsManager) processExistingClusterPolicyEndpoints(
	existingCPEs []policyinfo.ClusterPolicyEndpoint,
	ingressRules []policyinfo.ClusterEndpointInfo,
	egressRules []policyinfo.ClusterEndpointInfo,
	podSelectorEndpoints []policyinfo.PodEndpoint,
	metadata ClusterPolicyMetadata) (
	map[string]policyinfo.ClusterEndpointInfo,
	map[string]policyinfo.ClusterEndpointInfo,
	sets.Set[policyinfo.PodEndpoint],
	*packTargets[policyinfo.ClusterPolicyEndpoint]) {

	// Create maps for new rules
	ingressEndpointsMap := make(map[string]policyinfo.ClusterEndpointInfo)
	for _, rule := range ingressRules {
		key := m.getClusterEndpointInfoKey(rule)
		ingressEndpointsMap[key] = rule
	}

	egressEndpointsMap := make(map[string]policyinfo.ClusterEndpointInfo)
	for _, rule := range egressRules {
		key := m.getClusterEndpointInfoKey(rule)
		egressEndpointsMap[key] = rule
	}

	podSelectorEndpointSet := sets.New(podSelectorEndpoints...)

	targets := newClusterPolicyEndpointTargets()

	// Process existing CPEs (following the same logic as regular PE processing)
	for i := range existingCPEs {
		// Filter ingress rules - keep only those that exist in the new rules
		ingEndpointList := make([]policyinfo.ClusterEndpointInfo, 0, len(existingCPEs[i].Spec.Ingress))
		for _, ingRule := range existingCPEs[i].Spec.Ingress {
			ruleKey := m.getClusterEndpointInfoKey(ingRule)
			if _, exists := ingressEndpointsMap[ruleKey]; exists {
				ingEndpointList = append(ingEndpointList, ingRule)
				delete(ingressEndpointsMap, ruleKey)
			}
		}

		// Filter egress rules - keep only those that exist in the new rules
		egEndpointList := make([]policyinfo.ClusterEndpointInfo, 0, len(existingCPEs[i].Spec.Egress))
		for _, egRule := range existingCPEs[i].Spec.Egress {
			ruleKey := m.getClusterEndpointInfoKey(egRule)
			if _, exists := egressEndpointsMap[ruleKey]; exists {
				egEndpointList = append(egEndpointList, egRule)
				delete(egressEndpointsMap, ruleKey)
			}
		}

		// Filter pod selector endpoints - keep only those that exist in the new endpoints
		podSelectorEndpointList := make([]policyinfo.PodEndpoint, 0, len(existingCPEs[i].Spec.PodSelectorEndpoints))
		for _, ps := range existingCPEs[i].Spec.PodSelectorEndpoints {
			if podSelectorEndpointSet.Has(ps) {
				podSelectorEndpointList = append(podSelectorEndpointList, ps)
				podSelectorEndpointSet.Delete(ps)
			}
		}

		// Check if tier, priority, or subject changed (subject change will trigger pod endpoint changes)
		tierChanged := existingCPEs[i].Spec.Tier != metadata.Tier
		priorityChanged := existingCPEs[i].Spec.Priority != metadata.Priority
		subjectChanged := !equality.Semantic.DeepEqual(existingCPEs[i].Spec.Subject, metadata.Subject)

		// Update tier, priority, and subject to match current CNP spec
		existingCPEs[i].Spec.Tier = metadata.Tier
		existingCPEs[i].Spec.Priority = metadata.Priority
		existingCPEs[i].Spec.Subject = metadata.Subject

		// An emptied CPE is a potential delete; one that lost endpoints or whose metadata changed
		// has to be written.
		empty := len(ingEndpointList) == 0 && len(egEndpointList) == 0 && len(podSelectorEndpointList) == 0
		changed := len(existingCPEs[i].Spec.Ingress) != len(ingEndpointList) ||
			len(existingCPEs[i].Spec.Egress) != len(egEndpointList) ||
			len(existingCPEs[i].Spec.PodSelectorEndpoints) != len(podSelectorEndpointList) ||
			tierChanged || priorityChanged || subjectChanged
		if empty || changed {
			existingCPEs[i].Spec.Ingress = ingEndpointList
			existingCPEs[i].Spec.Egress = egEndpointList
			existingCPEs[i].Spec.PodSelectorEndpoints = podSelectorEndpointList
		}
		targets.addExisting(existingCPEs[i], empty, changed)
	}
	targets.sortPotentialDeletes()

	return ingressEndpointsMap, egressEndpointsMap, podSelectorEndpointSet, targets
}

// packingClusterIngressRules chunks cluster ingress rules across CPE objects
func (m *policyEndpointsManager) packingClusterIngressRules(metadata ClusterPolicyMetadata,
	rulesMap map[string]policyinfo.ClusterEndpointInfo, targets *packTargets[policyinfo.ClusterPolicyEndpoint]) {
	if len(rulesMap) == 0 {
		return
	}

	chunkStartIdx := 0
	chunkEndIdx := 0
	ingressList := maps.Keys(rulesMap)

	// Fill the targets cheapest first, then create new CPEs if needed
	for _, sliceToCheck := range targets.fillOrder(func(pe *policyinfo.ClusterPolicyEndpoint) int { return len(pe.Spec.Ingress) }) {
		for i := range sliceToCheck {
			chunkStartIdx = chunkEndIdx
			if len(sliceToCheck[i].Spec.Ingress) < m.endpointChunkSize && chunkEndIdx < len(ingressList) {
				for len(sliceToCheck[i].Spec.Ingress)+(chunkEndIdx-chunkStartIdx+1) < m.endpointChunkSize && chunkEndIdx < len(ingressList)-1 {
					chunkEndIdx++
				}
				sliceToCheck[i].Spec.Ingress = append(sliceToCheck[i].Spec.Ingress, m.getClusterEndpointInfoFromHashes(lo.Slice(ingressList, chunkStartIdx, chunkEndIdx+1), rulesMap)...)
				chunkEndIdx++
			}
			if chunkStartIdx != chunkEndIdx {
				targets.markWritten(&sliceToCheck[i])
			}
		}
	}

	// Create new CPEs for remaining rules
	if chunkEndIdx < len(ingressList) && m.endpointChunkSize > 0 {
		ingressRuleChunks := lo.Chunk(ingressList[chunkEndIdx:], m.endpointChunkSize)
		for _, chunk := range ingressRuleChunks {
			newCPE := m.newClusterPolicyEndpoint(metadata, m.getClusterEndpointInfoFromHashes(chunk, rulesMap), nil, nil)
			targets.created = append(targets.created, newCPE)
		}
	}
}

// packingClusterEgressRules chunks cluster egress rules across CPE objects
func (m *policyEndpointsManager) packingClusterEgressRules(metadata ClusterPolicyMetadata,
	rulesMap map[string]policyinfo.ClusterEndpointInfo, targets *packTargets[policyinfo.ClusterPolicyEndpoint]) {
	if len(rulesMap) == 0 {
		return
	}

	chunkStartIdx := 0
	chunkEndIdx := 0
	egressList := maps.Keys(rulesMap)

	// Fill the targets cheapest first, then create new CPEs if needed
	for _, sliceToCheck := range targets.fillOrder(func(pe *policyinfo.ClusterPolicyEndpoint) int { return len(pe.Spec.Egress) }) {
		for i := range sliceToCheck {
			chunkStartIdx = chunkEndIdx
			if len(sliceToCheck[i].Spec.Egress) < m.endpointChunkSize && chunkEndIdx < len(egressList) {
				for len(sliceToCheck[i].Spec.Egress)+(chunkEndIdx-chunkStartIdx+1) < m.endpointChunkSize && chunkEndIdx < len(egressList)-1 {
					chunkEndIdx++
				}
				sliceToCheck[i].Spec.Egress = append(sliceToCheck[i].Spec.Egress, m.getClusterEndpointInfoFromHashes(lo.Slice(egressList, chunkStartIdx, chunkEndIdx+1), rulesMap)...)
				chunkEndIdx++
			}
			if chunkStartIdx != chunkEndIdx {
				targets.markWritten(&sliceToCheck[i])
			}
		}
	}

	// Create new CPEs for remaining rules
	if chunkEndIdx < len(egressList) && m.endpointChunkSize > 0 {
		egressRuleChunks := lo.Chunk(egressList[chunkEndIdx:], m.endpointChunkSize)
		for _, chunk := range egressRuleChunks {
			newCPE := m.newClusterPolicyEndpoint(metadata, nil, m.getClusterEndpointInfoFromHashes(chunk, rulesMap), nil)
			targets.created = append(targets.created, newCPE)
		}
	}
}

// packingClusterPodSelectorEndpoints chunks pod selector endpoints across CPE objects
func (m *policyEndpointsManager) packingClusterPodSelectorEndpoints(metadata ClusterPolicyMetadata,
	psList []policyinfo.PodEndpoint, targets *packTargets[policyinfo.ClusterPolicyEndpoint]) {
	if len(psList) == 0 {
		return
	}

	chunkStartIdx := 0
	chunkEndIdx := 0

	// Fill the targets cheapest first, then create new CPEs if needed
	for _, sliceToCheck := range targets.fillOrder(func(pe *policyinfo.ClusterPolicyEndpoint) int { return len(pe.Spec.PodSelectorEndpoints) }) {
		for i := range sliceToCheck {
			chunkStartIdx = chunkEndIdx
			if len(sliceToCheck[i].Spec.PodSelectorEndpoints) < m.endpointChunkSize && chunkEndIdx < len(psList) {
				for len(sliceToCheck[i].Spec.PodSelectorEndpoints)+(chunkEndIdx-chunkStartIdx+1) < m.endpointChunkSize && chunkEndIdx < len(psList)-1 {
					chunkEndIdx++
				}
				sliceToCheck[i].Spec.PodSelectorEndpoints = append(sliceToCheck[i].Spec.PodSelectorEndpoints, lo.Slice(psList, chunkStartIdx, chunkEndIdx+1)...)
				chunkEndIdx++
			}
			if chunkStartIdx != chunkEndIdx {
				targets.markWritten(&sliceToCheck[i])
			}
		}
	}

	// Create new CPEs for remaining pod selectors
	if chunkEndIdx < len(psList) && m.endpointChunkSize > 0 {
		psChunks := lo.Chunk(psList[chunkEndIdx:], m.endpointChunkSize)
		for _, chunk := range psChunks {
			newCPE := m.newClusterPolicyEndpoint(metadata, nil, nil, chunk)
			targets.created = append(targets.created, newCPE)
		}
	}
}

// newClusterPolicyEndpoint creates a new ClusterPolicyEndpoint object
func (m *policyEndpointsManager) newClusterPolicyEndpoint(metadata ClusterPolicyMetadata,
	ingressRules []policyinfo.ClusterEndpointInfo, egressRules []policyinfo.ClusterEndpointInfo,
	podSelectorEndpoints []policyinfo.PodEndpoint) policyinfo.ClusterPolicyEndpoint {

	blockOwnerDeletion := true
	isController := true
	return policyinfo.ClusterPolicyEndpoint{
		ObjectMeta: metav1.ObjectMeta{
			GenerateName: metadata.Name + "-",
			OwnerReferences: []metav1.OwnerReference{
				{
					APIVersion:         "networking.k8s.aws/v1alpha1",
					Kind:               kindClusterNetworkPolicy,
					Name:               metadata.Name,
					UID:                metadata.UID,
					BlockOwnerDeletion: &blockOwnerDeletion,
					Controller:         &isController,
				},
			},
		},
		Spec: policyinfo.ClusterPolicyEndpointSpec{
			PolicyRef: policyinfo.ClusterPolicyReference{
				Name: metadata.Name,
			},
			Tier:                 metadata.Tier,
			Priority:             metadata.Priority,
			Subject:              metadata.Subject,
			PodSelectorEndpoints: podSelectorEndpoints,
			Ingress:              ingressRules,
			Egress:               egressRules,
		},
	}
}

// getClusterEndpointInfoFromHashes converts hash keys back to ClusterEndpointInfo objects
func (m *policyEndpointsManager) getClusterEndpointInfoFromHashes(hashes []string, epInfo map[string]policyinfo.ClusterEndpointInfo) []policyinfo.ClusterEndpointInfo {
	var ruleList []policyinfo.ClusterEndpointInfo
	for _, key := range hashes {
		ruleList = append(ruleList, epInfo[key])
	}
	return ruleList
}

// getClusterEndpointInfoKey generates a hash key for ClusterEndpointInfo.
// Every field is written delimited and self-describing. The previous encoding
// concatenated fields with no separator AND rendered ports with
// string(rune(port)) (the Unicode code point, not the decimal text), so
// different rules could collide silently. "field=value|" framing with decimal
// ports removes both problems.
func (m *policyEndpointsManager) getClusterEndpointInfoKey(info policyinfo.ClusterEndpointInfo) string {
	hasher := sha256.New()
	// Each "field=value|" record is assembled in a small scratch buffer and written straight to
	// the hasher, as in getEndpointInfoKey. This writes the same bytes fmt would, without fmt's
	// printer pool, so the key costs a fixed number of allocations.
	var scratch [96]byte
	write := func(field, value string) {
		hasher.Write(append(append(append(scratch[:0], field...), value...), '|'))
	}
	write("cidr=", string(info.CIDR))
	write("domainName=", string(info.DomainName))
	write("action=", string(info.Action))
	var portScratch [8]policyinfo.Port
	for _, port := range canonicalPortOrder(info.Ports, portScratch[:]) {
		write("proto=", protocolKeyPart(port.Protocol))
		write("port=", int32PtrKeyPart(port.Port))
		write("endPort=", int32PtrKeyPart(port.EndPort))
	}
	return hex.EncodeToString(hasher.Sum(nil))
}
