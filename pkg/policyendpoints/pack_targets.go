package policyendpoints

import (
	"sort"

	"k8s.io/apimachinery/pkg/util/sets"

	policyinfo "github.com/aws/amazon-network-policy-controller-k8s/api/v1alpha1"
)

// packTargets holds the objects one reconcile can place endpoints into, and which of the existing
// ones it already has to write. T is PolicyEndpoint or ClusterPolicyEndpoint.
type packTargets[T any] struct {
	// modified are existing objects that kept at least one endpoint.
	modified []T
	// potentialDeletes are existing objects left with no endpoints. Each is deleted unless refilled.
	potentialDeletes []T
	// created are the objects this reconcile creates.
	created []T
	// written names the existing objects this reconcile writes so far. It only orders the targets;
	// whether an emptied object is kept depends on what it holds, see result.
	written sets.Set[string]
	name    func(*T) string
	empty   func(*T) bool
}

func newPackTargets[T any](name func(*T) string, empty func(*T) bool) *packTargets[T] {
	return &packTargets[T]{written: sets.New[string](), name: name, empty: empty}
}

func newPolicyEndpointTargets() *packTargets[policyinfo.PolicyEndpoint] {
	return newPackTargets(
		func(pe *policyinfo.PolicyEndpoint) string { return pe.Name },
		func(pe *policyinfo.PolicyEndpoint) bool {
			return len(pe.Spec.Ingress) == 0 && len(pe.Spec.Egress) == 0 && len(pe.Spec.PodSelectorEndpoints) == 0
		})
}

func newClusterPolicyEndpointTargets() *packTargets[policyinfo.ClusterPolicyEndpoint] {
	return newPackTargets(
		func(cpe *policyinfo.ClusterPolicyEndpoint) string { return cpe.Name },
		func(cpe *policyinfo.ClusterPolicyEndpoint) bool {
			return len(cpe.Spec.Ingress) == 0 && len(cpe.Spec.Egress) == 0 && len(cpe.Spec.PodSelectorEndpoints) == 0
		})
}

// markWritten records that obj is written by this reconcile. An object being created has no name
// yet and is written anyway.
func (t *packTargets[T]) markWritten(obj *T) {
	if n := t.name(obj); n != "" {
		t.written.Insert(n)
	}
}

// fillOrder lists the targets cheapest first. An object costs one API call however many of its
// endpoints change, so an endpoint is free in an object already being written, in an emptied one
// (written either way, as an update or a delete) and in one being created. Anywhere else it costs
// a write, so untouched objects go most room first, by held, the entries an object already has in
// the field being filled: a batch then lands in as few of them as possible, and room does not pile
// up in one object while the others stay full. Ties, and the objects being written, go by name, so
// the order does not depend on list order.
func (t *packTargets[T]) fillOrder(held func(*T) int) [][]T {
	t.sortModified(held)
	n := 0
	for n < len(t.modified) && t.written.Has(t.name(&t.modified[n])) {
		n++
	}
	return [][]T{t.modified[:n], t.potentialDeletes, t.created, t.modified[n:]}
}

// result returns the objects to create, update and delete once packing is done. Every modified
// object is an update candidate; the write step skips the ones whose spec did not change. An
// emptied object is kept if packing put anything into it.
//
// Reconcile writes updates one at a time, in the order set here: refilled emptied objects first,
// in name order (see sortPotentialDeletes), then the modified objects being written, by name, then
// the rest by name, which are usually unchanged and skipped. Refilled objects go first so that an
// entry the packer moves from a modified object into a refilled one is written to its new place
// before it leaves the old one. This does not cover every move: an entry that moves out of a
// refilled object, or between two modified objects, can still be briefly missing.
//
// A reconcile that writes nothing, the most common kind, has nothing to order and skips the sort.
func (t *packTargets[T]) result() (create, update, del []T) {
	for i := range t.potentialDeletes {
		if !t.empty(&t.potentialDeletes[i]) {
			update = append(update, t.potentialDeletes[i])
		} else {
			del = append(del, t.potentialDeletes[i])
		}
	}
	if t.written.Len() > 0 {
		t.sortModified(nil)
	}
	update = append(update, t.modified...)
	return t.created, update, del
}

// changedUpdates is how many of result's updates change their object: the refilled ones and the
// modified ones being written, which result puts first.
func (t *packTargets[T]) changedUpdates() int {
	n := 0
	for i := range t.potentialDeletes {
		if !t.empty(&t.potentialDeletes[i]) {
			n++
		}
	}
	for i := range t.modified {
		if t.written.Has(t.name(&t.modified[i])) {
			n++
		}
	}
	return n
}

// sortModified puts the modified objects being written first, by name. The untouched ones follow,
// by held, fewest first, if held is given, and then by name.
func (t *packTargets[T]) sortModified(held func(*T) int) {
	sort.Slice(t.modified, func(i, j int) bool {
		ni, nj := t.name(&t.modified[i]), t.name(&t.modified[j])
		wi, wj := t.written.Has(ni), t.written.Has(nj)
		if wi != wj {
			return wi
		}
		if !wi && held != nil {
			if hi, hj := held(&t.modified[i]), held(&t.modified[j]); hi != hj {
				return hi < hj
			}
		}
		return ni < nj
	})
}

// addExisting files an existing object after the purge step. changed reports whether purging
// altered it, so it has to be written whatever else this reconcile does.
func (t *packTargets[T]) addExisting(obj T, empty, changed bool) {
	switch {
	case empty:
		t.potentialDeletes = append(t.potentialDeletes, obj)
	case changed:
		t.modified = append(t.modified, obj)
		t.markWritten(&t.modified[len(t.modified)-1])
	default:
		t.modified = append(t.modified, obj)
	}
}

// sortPotentialDeletes puts the emptied objects in name order, so which one is refilled does not
// depend on list order.
func (t *packTargets[T]) sortPotentialDeletes() {
	sort.Slice(t.potentialDeletes, func(i, j int) bool {
		return t.name(&t.potentialDeletes[i]) < t.name(&t.potentialDeletes[j])
	})
}
