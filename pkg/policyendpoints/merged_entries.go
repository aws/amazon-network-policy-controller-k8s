package policyendpoints

import (
	"slices"
	"sort"

	policyinfo "github.com/aws/amazon-network-policy-controller-k8s/api/v1alpha1"
)

// mergePortKey is how the combine step dedupes ports: no protocol is TCP, no port is 0.
type mergePortKey struct {
	protocol      string
	port, endPort int32
}

func mergePortKeyOf(p policyinfo.Port) mergePortKey {
	k := mergePortKey{protocol: "TCP"}
	if p.Protocol != nil {
		k.protocol = string(*p.Protocol)
	}
	if p.Port != nil {
		k.port = *p.Port
	}
	if p.EndPort != nil {
		k.endPort = *p.EndPort
	}
	return k
}

// mergedEntryMatcher recognises stored entries the combine step merged from several desired ones,
// which match none of their keys. Purging those repacks them on every reconcile, forever with three
// or more rules per peer. T is policyinfo.EndpointInfo or policyinfo.ClusterEndpointInfo.
type mergedEntryMatcher[T any] struct {
	// desired holds the unmatched desired entries by rule key; what is left is packed.
	desired    map[string]T
	combineKey func(T) (string, bool)
	ports      func(T) []policyinfo.Port
	peer       func(T) string
	// byCombineKey lists desired's keys by combine key, built on first use.
	byCombineKey map[string][]string
}

func newEndpointInfoMatcher(desired map[string]policyinfo.EndpointInfo) *mergedEntryMatcher[policyinfo.EndpointInfo] {
	return &mergedEntryMatcher[policyinfo.EndpointInfo]{
		desired:    desired,
		combineKey: func(e policyinfo.EndpointInfo) (string, bool) { return getCombineKey(e), true },
		ports:      func(e policyinfo.EndpointInfo) []policyinfo.Port { return e.Ports },
		peer:       func(e policyinfo.EndpointInfo) string { return string(e.CIDR) + string(e.DomainName) },
	}
}

func newClusterEndpointInfoMatcher(desired map[string]policyinfo.ClusterEndpointInfo) *mergedEntryMatcher[policyinfo.ClusterEndpointInfo] {
	return &mergedEntryMatcher[policyinfo.ClusterEndpointInfo]{
		desired:    desired,
		combineKey: getClusterCombineKey,
		ports:      func(e policyinfo.ClusterEndpointInfo) []policyinfo.Port { return e.Ports },
		peer:       func(e policyinfo.ClusterEndpointInfo) string { return string(e.CIDR) + string(e.DomainName) },
	}
}

// index builds byCombineKey, sorted so map order does not decide which stored entry takes what.
func (mm *mergedEntryMatcher[T]) index() {
	if mm.byCombineKey != nil {
		return
	}
	mm.byCombineKey = make(map[string][]string, len(mm.desired))
	for k, e := range mm.desired {
		if c, ok := mm.combineKey(e); ok {
			mm.byCombineKey[c] = append(mm.byCombineKey[c], k)
		}
	}
	for _, keys := range mm.byCombineKey {
		sort.Strings(keys)
	}
}

// match reports whether stored is exactly the merge of the unmatched desired entries with its
// combine key whose ports it covers, and if so takes them out of desired. A kept entry allows
// exactly the union of the entries it stands for, so enforcement does not change.
func (mm *mergedEntryMatcher[T]) match(stored T) bool {
	ck, ok := mm.combineKey(stored)
	if !ok || len(mm.desired) == 0 {
		return false
	}
	mm.index()

	storedPorts := mm.ports(stored)
	allPorts := len(storedPorts) == 0
	want := make([]mergePortKey, len(storedPorts))
	for i, p := range storedPorts {
		want[i] = mergePortKeyOf(p)
	}
	covered := make([]bool, len(want))
	coversAllPorts := false
	var members []string
	var idx []int
	for _, k := range mm.byCombineKey[ck] {
		e, ok := mm.desired[k]
		if !ok {
			continue // another stored entry took it
		}
		ports := mm.ports(e)
		if len(ports) == 0 {
			// Every port is inside stored only if stored is every port too.
			if allPorts {
				coversAllPorts = true
				members = append(members, k)
			}
			continue
		}
		if allPorts {
			// Merged with an every-port entry, specific ports leave every port.
			members = append(members, k)
			continue
		}
		idx = idx[:0]
		for _, p := range ports {
			i := indexOfPortKey(want, mergePortKeyOf(p))
			if i < 0 {
				break
			}
			idx = append(idx, i)
		}
		if len(idx) != len(ports) {
			continue // a port stored does not allow: merging this entry in would change stored
		}
		members = append(members, k)
		for _, i := range idx {
			covered[i] = true
		}
	}

	if allPorts {
		if !coversAllPorts {
			return false
		}
	} else {
		for _, c := range covered {
			if !c {
				return false // stored allows a port none of the entries ask for
			}
		}
	}
	for _, k := range members {
		delete(mm.desired, k)
	}
	return true
}

func indexOfPortKey(keys []mergePortKey, k mergePortKey) int {
	for i := range keys {
		if keys[i] == k {
			return i
		}
	}
	return -1
}

// namesInOrder returns objs' indexes by name, so matching does not depend on list order.
func namesInOrder[T any](objs []T, name func(*T) string) []int {
	order := make([]int, len(objs))
	for i := range order {
		order[i] = i
	}
	sort.Slice(order, func(a, b int) bool { return name(&objs[order[a]]) < name(&objs[order[b]]) })
	return order
}

// purgeRules returns each object's stored entries of one rule field that are still desired, and
// takes them out of desired. Exact keys match first, across all objects, then merged entries.
func purgeRules[O, T any](objs []O, name func(*O) string, field func(*O) []T, key func(T) string,
	desired map[string]T, newMatcher func(map[string]T) *mergedEntryMatcher[T]) [][]T {
	kept := make([][]T, len(objs))
	var unmatched [][]T
	for i := range objs {
		stored := field(&objs[i])
		kept[i] = make([]T, 0, len(stored))
		for _, e := range stored {
			k := key(e)
			if _, ok := desired[k]; ok {
				kept[i] = append(kept[i], e)
				delete(desired, k)
				continue
			}
			if unmatched == nil {
				unmatched = make([][]T, len(objs))
			}
			unmatched[i] = append(unmatched[i], e)
		}
	}
	if len(desired) == 0 {
		return kept
	}
	mm := newMatcher(desired)
	if unmatched != nil {
		for _, i := range namesInOrder(objs, name) {
			for _, e := range unmatched[i] {
				if mm.match(e) {
					kept[i] = append(kept[i], e)
				}
			}
		}
	}
	mm.absorb(kept)
	return kept
}

// absorb takes out of desired the entries a kept entry covers: same combine key, ports inside its
// own. Merging one in would not change the kept entry, so placing it would only cost a write.
func (mm *mergedEntryMatcher[T]) absorb(kept [][]T) {
	if len(mm.desired) == 0 {
		return
	}
	peers := make(map[string]struct{}, len(mm.desired))
	for _, e := range mm.desired {
		peers[mm.peer(e)] = struct{}{}
	}
	mm.index()
	for _, entries := range kept {
		for _, e := range entries {
			if _, ok := peers[mm.peer(e)]; !ok {
				continue
			}
			ck, ok := mm.combineKey(e)
			if !ok {
				continue
			}
			for _, k := range mm.byCombineKey[ck] {
				if d, ok := mm.desired[k]; ok && portsCover(mm.ports(e), mm.ports(d)) {
					delete(mm.desired, k)
				}
			}
		}
	}
}

// portsCover reports whether merging ports b into a leaves a unchanged. No ports means every port.
func portsCover(a, b []policyinfo.Port) bool {
	if len(a) == 0 {
		return true
	}
	if len(b) == 0 {
		return false
	}
	for _, p := range b {
		k := mergePortKeyOf(p)
		if !slices.ContainsFunc(a, func(q policyinfo.Port) bool { return mergePortKeyOf(q) == k }) {
			return false
		}
	}
	return true
}
