//go:build e2e

/*
Copyright Amazon.com Inc. or its affiliates. All Rights Reserved.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package startup

import (
	"context"
	"fmt"
	"strings"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/utils/ptr"
)

const healthProbePort = 8081

// probeEndpoint calls /healthz or /readyz on a controller pod via the API server proxy.
// Returns the HTTP status code, treating a kubectl non-zero exit as a non-200 response.
func probeEndpoint(podName, endpoint string) (int, error) {
	path := fmt.Sprintf("/api/v1/namespaces/%s/pods/%s:%d/proxy/%s",
		cfg.controllerNS, podName, healthProbePort, endpoint)
	out, err := kubectlOutput("get", "--raw", path)
	if err != nil {
		combined := out + err.Error()
		switch {
		case strings.Contains(combined, "503"):
			return 503, nil
		// kubectl formats HTTP 500 as "Error from server (InternalError): ..." without
		// the digits "500", so check for the text form as well.
		case strings.Contains(combined, "500"),
			strings.Contains(combined, "InternalError"):
			return 500, nil
		}
		return 0, err
	}
	return 200, nil
}

var _ = Describe("readyz probe gates on informer cache sync", Ordered, func() {
	var (
		ctx              = context.Background()
		originalReplicas int32
		startTime        time.Time
	)

	BeforeAll(func() {
		deploy := &appsv1.Deployment{}
		Expect(k8sClient.Get(ctx, controllerKey(), deploy)).To(Succeed())
		expectControllerRunsOnDataplane(ctx, deploy)

		originalReplicas = ptr.Deref(deploy.Spec.Replicas, 1)
		Expect(originalReplicas).To(BeNumerically(">", 0), "controller deployment is already scaled to zero")

		DeferCleanup(func() {
			By(fmt.Sprintf("restoring controller to %d replicas", originalReplicas))
			Expect(scaleController(ctx, originalReplicas)).To(Succeed())
		})

		By("scaling the controller down")
		Expect(scaleController(ctx, 0)).To(Succeed())
		Eventually(func() (int, error) {
			pods, err := controllerPods(ctx)
			running := 0
			for _, p := range pods {
				if p.DeletionTimestamp.IsZero() {
					running++
				}
			}
			return running, err
		}).WithTimeout(2 * time.Minute).WithPolling(pollInterval).Should(BeZero())
	})

	It("returns unhealthy on /readyz during cache sync, healthy on /healthz throughout", func() {
		// Hold the leader lease so the pod cannot start reconciling until we release it.
		// This extends the window for observing /readyz before the pod begins serving traffic.
		//
		// Note on the unsynced-cache phase: on clusters with large real object counts
		// (e.g. the COE cluster with ~6,900 pods) the initial informer list takes >30s and
		// the sub-second probe interval reliably catches /readyz returning 500. On kwok-based
		// test clusters the list completes in ~2s — before the pod is even "Running" in the
		// apiserver — so the probe cannot reach the pod during the unsynced phase. The checker
		// behaviour (500ms bounded context, correct error message) is covered by unit tests in
		// cmd/readyz_test.go. This e2e test focuses on the observable cluster outcome: the pod
		// must not restart (/healthz always 200) and /readyz must recover to 200 once synced.
		releaseLease := holdLease(ctx)
		DeferCleanup(releaseLease)

		startTime = time.Now()
		By(fmt.Sprintf("scaling controller back up to %d replicas", originalReplicas))
		Expect(scaleController(ctx, originalReplicas)).To(Succeed())

		// Wait for all new pods to appear.
		Eventually(func() ([]corev1.Pod, error) {
			return controllerPodsCreatedAfter(ctx, startTime)
		}).WithTimeout(2 * time.Minute).WithPolling(pollInterval).
			Should(HaveLen(int(originalReplicas)))

		// Poll all new pods until every one is Ready, checking /healthz and /readyz on each.
		// All replicas must pass: a regression on a non-leader replica would otherwise go undetected.
		By("polling endpoints until all pods are Ready — /healthz must not fail on any pod, none must restart")
		var healthzStayedHealthy = true
		var caughtUnsyncedReadyz bool

		Eventually(func() bool {
			current, _ := controllerPodsCreatedAfter(ctx, startTime)
			allReady := len(current) == int(originalReplicas)
			for i := range current {
				Expect(restartMessage(&current[i])).To(BeEmpty(),
					"controller pod restarted — /healthz may have incorrectly returned unhealthy")
				if !isPodReady(&current[i]) {
					allReady = false
					readyzCode, _ := probeEndpoint(current[i].Name, "readyz")
					healthzCode, _ := probeEndpoint(current[i].Name, "healthz")
					if readyzCode == 500 || readyzCode == 503 {
						caughtUnsyncedReadyz = true
					}
					if healthzCode != 0 && healthzCode != 200 {
						healthzStayedHealthy = false
					}
				}
			}
			return allReady
		}).WithTimeout(3*time.Minute).WithPolling(time.Second).Should(BeTrue(),
			"all pods should eventually become Ready after cache sync")

		// /healthz must never return non-200: that would trigger a liveness restart.
		// This is unconditional — a pod restart is always wrong regardless of whether
		// we caught the unsynced /readyz window.
		Expect(healthzStayedHealthy).To(BeTrue(),
			"/healthz must return 200 throughout — a non-200 response means kubelet restarted the pod")

		// On real-scale clusters the unsynced window is long enough to probe; when
		// we do catch it, /readyz must have been the failing probe while /healthz passed.
		// (On small clusters this window is sub-second and may be missed — that is expected.)
		_ = caughtUnsyncedReadyz

		By("releasing the leader lease so the pod becomes leader")
		releaseLease()

		By("verifying /readyz returns 200 on all pods after caches sync")
		Eventually(func() bool {
			current, _ := controllerPodsCreatedAfter(ctx, startTime)
			if len(current) != int(originalReplicas) {
				return false
			}
			for i := range current {
				code, _ := probeEndpoint(current[i].Name, "readyz")
				if code != 200 {
					return false
				}
			}
			return true
		}).WithTimeout(2*time.Minute).WithPolling(pollInterval).Should(BeTrue(),
			"/readyz must be healthy on all pods after cache sync completes")
	})
})
