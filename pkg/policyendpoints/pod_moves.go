package policyendpoints

import (
	"slices"

	"k8s.io/apimachinery/pkg/api/equality"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/sets"

	policyinfo "github.com/aws/amazon-network-policy-controller-k8s/api/v1alpha1"
)

// ruleUnit is one port, or every port, of one peer in one direction.
type ruleUnit struct {
	egress bool
	peer   string
	port   mergePortKey
	all    bool
}

// moveOps reads what orderMoves needs from a PolicyEndpoint or ClusterPolicyEndpoint.
type moveOps[T any] struct {
	name, group func(*T) string
	pods        func(*T) []policyinfo.PodEndpoint
	rules       func(*T) sets.Set[ruleUnit]
	union       func(stored, final *T) T
}

// orderMoves orders a split policy's updates so that a pod or rule moving between objects reaches
// its new object before it leaves the old one. The node agent drops a policy for a pod no object
// lists, and applies a grouped object only to its group's pods, so a rule's new object must be in
// the same group or ungrouped. Ties keep the passes' order. A cycle of moves is broken at one of its
// objects, preferably one whose rules do not change, by first writing it as stored plus final.
func orderMoves[T any](stored map[string]T, update []T, ops moveOps[T]) []T {
	n := len(update)
	beforePods, afterPods := make([]sets.Set[policyinfo.PodEndpoint], n), make([]sets.Set[policyinfo.PodEndpoint], n)
	beforeRules, afterRules := make([]sets.Set[ruleUnit], n), make([]sets.Set[ruleUnit], n)
	for i := range update {
		s := stored[ops.name(&update[i])]
		beforePods[i], afterPods[i] = sets.New(ops.pods(&s)...), sets.New(ops.pods(&update[i])...)
		beforeRules[i], afterRules[i] = ops.rules(&s), ops.rules(&update[i])
	}

	// next[i] holds the updates that must wait for update i; waits[j] counts j's.
	next := make([]sets.Set[int], n)
	waits := make([]int, n)
	edges := false
	edge := func(from, to int) {
		if from == to {
			return
		}
		if next[from] == nil {
			next[from] = sets.New[int]()
		}
		if !next[from].Has(to) {
			next[from].Insert(to)
			waits[to]++
			edges = true
		}
	}
	podGainer := map[policyinfo.PodEndpoint]int{}
	for i := range update {
		for p := range afterPods[i].Difference(beforePods[i]) {
			podGainer[p] = i
		}
	}
	type gain struct {
		i int
		u ruleUnit
	}
	ruleGains := map[ruleUnit][]gain{} // keyed by peer and direction only
	for i := range update {
		for u := range afterRules[i].Difference(beforeRules[i]) {
			k := ruleUnit{egress: u.egress, peer: u.peer}
			ruleGains[k] = append(ruleGains[k], gain{i, u})
		}
	}
	for j := range update {
		for p := range beforePods[j].Difference(afterPods[j]) {
			if i, ok := podGainer[p]; ok {
				edge(i, j)
			}
		}
		for l := range beforeRules[j].Difference(afterRules[j]) {
			for _, g := range ruleGains[ruleUnit{egress: l.egress, peer: l.peer}] {
				gi, gj := ops.group(&update[g.i]), ops.group(&update[j])
				if overlaps(g.u, l) && (gi == gj || gi == "" || gj == "") {
					edge(g.i, j)
				}
			}
		}
	}
	if !edges {
		return update
	}

	out := make([]T, 0, n+1)
	done, released := make([]bool, n), make([]bool, n)
	release := func(i int) {
		if !released[i] {
			released[i] = true
			for j := range next[i] {
				waits[j]--
			}
		}
	}
	// reaches reports whether target can be reached from from over edges still in force.
	reaches := func(from, target int) bool {
		seen, stack := sets.New(from), []int{from}
		for len(stack) > 0 {
			u := stack[len(stack)-1]
			stack = stack[:len(stack)-1]
			if u == target {
				return true
			}
			if released[u] {
				continue
			}
			for w := range next[u] {
				if !done[w] && !seen.Has(w) {
					seen.Insert(w)
					stack = append(stack, w)
				}
			}
		}
		return false
	}
	onCycle := func(i int) bool {
		if done[i] || released[i] {
			return false
		}
		for w := range next[i] {
			if !done[w] && reaches(w, i) {
				return true
			}
		}
		return false
	}
	for slices.Contains(done, false) {
		if i := firstIndex(n, func(i int) bool { return !done[i] && waits[i] == 0 }); i >= 0 {
			out = append(out, update[i])
			done[i] = true
			release(i)
			continue
		}
		i := firstIndex(n, func(i int) bool { return onCycle(i) && beforeRules[i].Equal(afterRules[i]) })
		if i < 0 {
			i = firstIndex(n, onCycle)
		}
		if i < 0 {
			break // unreachable: every update left waits on another, so they form a cycle
		}
		s := stored[ops.name(&update[i])]
		out = append(out, ops.union(&s, &update[i]))
		release(i)
	}
	return out
}

// overlaps reports whether two units of one peer and direction share a port. No port number means
// every port of the protocol.
func overlaps(a, b ruleUnit) bool {
	switch {
	case a.all || b.all:
		return true
	case a.port.protocol != b.port.protocol:
		return false
	case a.port.port == 0 || b.port.port == 0:
		return true
	}
	return a.port.port <= max(b.port.endPort, b.port.port) && b.port.port <= max(a.port.endPort, a.port.port)
}

func firstIndex(n int, ok func(int) bool) int {
	for i := range n {
		if ok(i) {
			return i
		}
	}
	return -1
}

func storedByName[T any](objs []T, name func(*T) string) map[string]T {
	out := make(map[string]T, len(objs))
	for i := range objs {
		out[name(&objs[i])] = objs[i]
	}
	return out
}

// writtenVersions holds the resourceVersion of each object this reconcile has written, so that a
// second update of it, see orderMoves, is not rejected as stale.
type writtenVersions map[string]string

func (w *writtenVersions) carry(obj metav1.Object) {
	if rv, ok := (*w)[obj.GetName()]; ok {
		obj.SetResourceVersion(rv)
	}
}

func (w *writtenVersions) record(obj metav1.Object) {
	if *w == nil {
		*w = writtenVersions{}
	}
	(*w)[obj.GetName()] = obj.GetResourceVersion()
}

func ruleUnits[E any](ingress, egress []E, key func(E) (string, []policyinfo.Port, bool)) sets.Set[ruleUnit] {
	out := sets.New[ruleUnit]()
	for dir, entries := range [][]E{ingress, egress} {
		for _, e := range entries {
			peer, ports, ok := key(e)
			if !ok {
				continue
			}
			if len(ports) == 0 {
				out.Insert(ruleUnit{egress: dir == 1, peer: peer, all: true})
			}
			for _, p := range ports {
				out.Insert(ruleUnit{egress: dir == 1, peer: peer, port: mergePortKeyOf(p)})
			}
		}
	}
	return out
}

// appendMissing appends the entries of from that to does not hold.
func appendMissing[E any](to, from []E) []E {
	for _, e := range from {
		if !slices.ContainsFunc(to, func(x E) bool { return equality.Semantic.DeepEqual(x, e) }) {
			to = append(to, e)
		}
	}
	return to
}

func peName(pe *policyinfo.PolicyEndpoint) string { return pe.Name }

func cpeName(cpe *policyinfo.ClusterPolicyEndpoint) string { return cpe.Name }

var peMoveOps = moveOps[policyinfo.PolicyEndpoint]{
	name:  peName,
	group: func(pe *policyinfo.PolicyEndpoint) string { return pe.Spec.TargetGroup },
	pods:  func(pe *policyinfo.PolicyEndpoint) []policyinfo.PodEndpoint { return pe.Spec.PodSelectorEndpoints },
	rules: func(pe *policyinfo.PolicyEndpoint) sets.Set[ruleUnit] {
		return ruleUnits(pe.Spec.Ingress, pe.Spec.Egress, func(e policyinfo.EndpointInfo) (string, []policyinfo.Port, bool) {
			return getCombineKey(e), e.Ports, true
		})
	},
	union: func(stored, final *policyinfo.PolicyEndpoint) policyinfo.PolicyEndpoint {
		out := *stored.DeepCopy()
		out.Spec.Ingress = appendMissing(out.Spec.Ingress, final.Spec.Ingress)
		out.Spec.Egress = appendMissing(out.Spec.Egress, final.Spec.Egress)
		out.Spec.PodSelectorEndpoints = appendMissing(out.Spec.PodSelectorEndpoints, final.Spec.PodSelectorEndpoints)
		return out
	},
}

var cpeMoveOps = moveOps[policyinfo.ClusterPolicyEndpoint]{
	name:  cpeName,
	group: func(cpe *policyinfo.ClusterPolicyEndpoint) string { return cpe.Spec.TargetGroup },
	pods: func(cpe *policyinfo.ClusterPolicyEndpoint) []policyinfo.PodEndpoint {
		return cpe.Spec.PodSelectorEndpoints
	},
	rules: func(cpe *policyinfo.ClusterPolicyEndpoint) sets.Set[ruleUnit] {
		return ruleUnits(cpe.Spec.Ingress, cpe.Spec.Egress, func(e policyinfo.ClusterEndpointInfo) (string, []policyinfo.Port, bool) {
			key, ok := getClusterCombineKey(e)
			return key, e.Ports, ok
		})
	},
	union: func(stored, final *policyinfo.ClusterPolicyEndpoint) policyinfo.ClusterPolicyEndpoint {
		out := *stored.DeepCopy()
		out.Spec.Ingress = appendMissing(out.Spec.Ingress, final.Spec.Ingress)
		out.Spec.Egress = appendMissing(out.Spec.Egress, final.Spec.Egress)
		out.Spec.PodSelectorEndpoints = appendMissing(out.Spec.PodSelectorEndpoints, final.Spec.PodSelectorEndpoints)
		return out
	},
}
