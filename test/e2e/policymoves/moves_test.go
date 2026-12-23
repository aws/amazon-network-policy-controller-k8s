//go:build e2e

package policymoves

import (
	"context"
	"fmt"
	"maps"
	"slices"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// allowedFor is what the moves policy allows each kind when it names namedPort.
func allowedFor(namedPort string, kinds ...string) allowed {
	a := allowed{}
	for _, k := range serverKinds {
		if len(kinds) == 0 || slices.Contains(kinds, k.name) {
			a[k.name] = []int32{sharedPort, k.ports[namedPort]}
		}
	}
	return a
}

// transition applies change while probing. It fails if a pod that stays loses a port both sides
// allow or reaches one neither allows, or if the controller logs a reconcile error for the policy.
func transition(ctx context.Context, pk policyKind, policy string, before, after allowed, change func() error) {
	servers, err := realServers(ctx)
	Expect(err).NotTo(HaveOccurred())
	stay := map[string]bool{}
	for name, p := range servers {
		k := p.Labels["kind"]
		stay[name] = before[k] != nil && after[k] != nil
	}
	rec := startRecorder(ctx)
	time.Sleep(3 * time.Second)
	start := time.Now()
	Expect(change()).To(Succeed())
	settle, last, waitErr := waitForAllowed(ctx, after, 3)
	probes, errs := rec.stop()
	Expect(waitErr).NotTo(HaveOccurred(), "last round: %v", last)
	Expect(errs).To(BeEmpty())
	v := violations(probes, stay, before, after, settle)
	lines, err := leaderLogs(ctx, start.Add(-time.Second))
	Expect(err).NotTo(HaveOccurred())
	act := activityOf(lines, pk, policy)
	GinkgoWriter.Printf("%d probes, settled %s after the change, %d violations; %d reconciles, %d endpoint writes, %d reconcile errors\n",
		len(probes), settle.Sub(start).Round(time.Second), len(v), act.reconciles, act.writes, act.errors)
	AddReportEntry(CurrentSpecReport().LeafNodeText, fmt.Sprintf("settled in %s, %d endpoint writes, %d reconciles",
		settle.Sub(start).Round(time.Second), act.writes, act.reconciles))
	Expect(v).To(BeEmpty())
	Expect(act.errors).To(BeZero(), "the controller logged reconcile errors for %s", policy)
}

// nonEmptyGroups lists the target groups other than the ungrouped one.
func nonEmptyGroups(eps map[string]endpoint) []string {
	var out []string
	for g := range groups(eps) {
		if g != "" {
			out = append(out, g)
		}
	}
	slices.Sort(out)
	return out
}

func touchK1(ctx context.Context, value string) error {
	pods := &corev1.PodList{}
	if err := k8sClient.List(ctx, pods, client.InNamespace(cfg.namespace),
		client.MatchingLabels{"kind": "k1", fillerLabel: "false"}); err != nil {
		return err
	}
	if len(pods.Items) == 0 {
		return fmt.Errorf("no k1 server")
	}
	p := &pods.Items[0]
	patch := client.MergeFrom(p.DeepCopy())
	p.Labels["npc-moves-touch"] = value
	return k8sClient.Patch(ctx, p, patch)
}

// stableEndpoints waits until a policy's endpoints exist and stay the same for 15s.
func stableEndpoints(ctx context.Context, pk policyKind, policy string) map[string]endpoint {
	var last map[string]endpoint
	Eventually(func(g Gomega) {
		eps, err := pk.endpoints(ctx, policy)
		g.Expect(err).NotTo(HaveOccurred())
		g.Expect(eps).NotTo(BeEmpty())
		prev := last
		last = eps
		g.Expect(eps).To(Equal(prev), "still changing")
	}).WithTimeout(cfg.settleTimeout).WithPolling(15 * time.Second).Should(Succeed())
	return last
}

// Kinds run independently and share the workload BeforeSuite creates.
var _ = Describe("Target group moves", func() {
	ctx := context.Background()

	for _, kindName := range loadConfig().kinds {
		Context(kindName, Ordered, func() {
			var pk policyKind
			var policyName string

			BeforeAll(func() {
				var ok bool
				pk, ok = policyKinds[kindName]
				Expect(ok).To(BeTrue(), "unknown kind %q", kindName)
				policyName = pk.moves(shape{port: "http"}).GetName()
				Expect(scaleKind(ctx, "k3", true)).To(Succeed())
				if kindName == "ClusterNetworkPolicy" {
					Expect(k8sClient.Create(ctx, defaultDeny())).To(Succeed())
				}
			})

			AfterAll(func() {
				Expect(deletePolicy(ctx, pk.moves(shape{port: "http"}))).To(Succeed())
				Expect(deletePolicy(ctx, pk.overlap())).To(Succeed())
				Expect(deletePolicy(ctx, defaultDeny())).To(Succeed())
				Eventually(func() (int, error) {
					eps, err := pk.endpoints(ctx, policyName)
					return len(eps), err
				}).WithTimeout(2 * time.Minute).Should(BeZero())
			})

			It("splits the policy by the port each kind names http", func() {
				Expect(k8sClient.Create(ctx, pk.moves(shape{port: "http"}))).To(Succeed())
				_, last, err := waitForAllowed(ctx, allowedFor("http"), 3)
				Expect(err).NotTo(HaveOccurred(), "the node agent never enforced the %s; last round: %v", kindName, last)
				eps := stableEndpoints(ctx, pk, policyName)
				Expect(nonEmptyGroups(eps)).To(HaveLen(2))
				GinkgoWriter.Printf("%d endpoints, by group: %v\n", len(eps), groups(eps))
			})

			It("keeps every pod covered while two pods trade groups", func() {
				groupsBefore := nonEmptyGroups(stableEndpoints(ctx, pk, policyName))
				transition(ctx, pk, policyName, allowedFor("http"), allowedFor("alt"),
					func() error { return setShape(ctx, pk, shape{port: "alt"}) })
				Expect(nonEmptyGroups(stableEndpoints(ctx, pk, policyName))).To(Equal(groupsBefore), "the trade should keep both groups")
			})

			It("keeps every pod covered while a pod moves to another group", func() {
				groupsBefore := nonEmptyGroups(stableEndpoints(ctx, pk, policyName))
				transition(ctx, pk, policyName, allowedFor("alt"), allowedFor("one"),
					func() error { return setShape(ctx, pk, shape{port: "one"}) })
				Expect(nonEmptyGroups(stableEndpoints(ctx, pk, policyName))).To(Equal(groupsBefore), "the move should keep both groups")
			})

			It("keeps a rule allowed while it moves from the shared rules into the groups", func() {
				transition(ctx, pk, policyName, allowedFor("one"), allowedFor("one"),
					func() error { return setShape(ctx, pk, shape{port: "one", auxNamed: true}) })
				// A group key covers every named rule, so this changes both keys.
				Expect(nonEmptyGroups(stableEndpoints(ctx, pk, policyName))).To(HaveLen(2))
			})

			It("keeps a rule allowed while it moves from the groups to the shared rules", func() {
				transition(ctx, pk, policyName, allowedFor("one"), allowedFor("one"),
					func() error { return setShape(ctx, pk, shape{port: "one"}) })
				// A group key covers every named rule, so this changes both keys.
				Expect(nonEmptyGroups(stableEndpoints(ctx, pk, policyName))).To(HaveLen(2))
			})

			It("keeps every pod covered when the policy returns to one group", func() {
				transition(ctx, pk, policyName, allowedFor("one"), allowedFor("one", "k1", "k2", "k4"),
					func() error { return scaleKind(ctx, "k3", false) })
				Expect(nonEmptyGroups(stableEndpoints(ctx, pk, policyName))).To(BeEmpty())
			})

			It("keeps every pod covered when the policy splits again", func() {
				transition(ctx, pk, policyName, allowedFor("one", "k1", "k2", "k4"), allowedFor("one"),
					func() error { return scaleKind(ctx, "k3", true) })
				Expect(nonEmptyGroups(stableEndpoints(ctx, pk, policyName))).To(HaveLen(2))
			})

			It("writes nothing on no-op reconciles", func() {
				overlap := pk.overlap()
				Expect(k8sClient.Create(ctx, overlap)).To(Succeed())
				// A reconcile right after a change may still write once to settle merged entries.
				for i := range 2 {
					Expect(touchK1(ctx, fmt.Sprintf("settle-%d", i))).To(Succeed())
					time.Sleep(5 * time.Second)
				}
				before := maps.Clone(stableEndpoints(ctx, pk, overlap.GetName()))
				movesBefore := stableEndpoints(ctx, pk, policyName)
				GinkgoWriter.Printf("overlap policy: %d endpoints\n", len(before))

				since := time.Now()
				for i := range 20 {
					Expect(touchK1(ctx, fmt.Sprint(i))).To(Succeed())
					time.Sleep(500 * time.Millisecond)
				}
				time.Sleep(20 * time.Second)

				lines, err := leaderLogs(ctx, since)
				Expect(err).NotTo(HaveOccurred())
				act, movesAct := activityOf(lines, pk, overlap.GetName()), activityOf(lines, pk, policyName)
				GinkgoWriter.Printf("during the touches: %s %+v, %s %+v\n", overlap.GetName(), act, policyName, movesAct)
				Expect(act.reconciles).To(BeNumerically(">=", 3), "the touches should have reconciled the policy")
				after, err := pk.endpoints(ctx, overlap.GetName())
				Expect(err).NotTo(HaveOccurred())
				Expect(after).To(Equal(before), "no-op reconciles wrote the overlap policy's endpoints")
				movesAfter, err := pk.endpoints(ctx, policyName)
				Expect(err).NotTo(HaveOccurred())
				Expect(movesAfter).To(Equal(movesBefore), "no-op reconciles wrote the moves policy's endpoints")
				Expect(act.errors + movesAct.errors).To(BeZero())
			})
		})
	}
})
